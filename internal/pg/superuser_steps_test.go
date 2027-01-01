package pg

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// superuserSteps is the reviewed list: every function that runs SQL or a PostgreSQL
// tool with the rights of a superuser, how often it does so, in which databases,
// and why nothing an app controls runs there.
const superuserSteps = "testdata/superuser_steps.txt"

// superuserCalls are the helpers that run SQL as the superuser. A new helper has to
// start psql somehow, and that puts it on the list as well.
var superuserCalls = map[string]bool{
	"runPsql": true, "runPsqlTx": true, "runPsqlStmtsTx": true, "runPsqlScript": true, "queryJSON": true, "scalarCount": true,
	"psql": true, "psqlScalar": true, "runScript": true,
}

var postgresTool = regexp.MustCompile(`^(psql|pg_.*|pgbackrest|vacuumdb|reindexdb|clusterdb|createdb|dropdb|createuser|dropuser|postgres|initdb)$`)

// Nothing that runs as a superuser in an app's database may run code the app
// controls. No test can prove that for a query it has never seen, so this one makes
// sure somebody looked: it fails when a function starts to use the superuser, or
// uses it more often, without an entry that says why that is safe.
//
// Before you add an entry, check the query against these rules:
//   - It names what it reads: schema-qualified tables, functions, operators and
//     types, or the pinned search_path of the helpers.
//   - It converts single columns of built-in types, never a whole catalog row or a
//     column of type anyarray, whose values bring the casts of app types along.
//   - It never reads from an app's view, never writes to an app's table and never
//     calls an app's function. To read app data use the temporary login that
//     CountTarget uses.
//   - Names reach SQL and psql only through core.QuoteIdent, core.QuoteLiteral and
//     core.LibpqDBName.
func TestSuperuserStepsAreReviewed(t *testing.T) {
	found := findSuperuserSteps(t, "..")
	require.Greater(t, len(found), 50, "the search finds the known functions")

	data, err := os.ReadFile(superuserSteps)
	require.NoError(t, err)
	reviewed := map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, " | ")
		require.Len(t, f, 4, "%s:%d: function | calls | database | why it is safe", superuserSteps, i+1)
		require.NotContains(t, reviewed, f[0], "listed twice")
		require.Contains(t, []string{"app", "postgres", "none", "any", "source"}, f[2], "%s:%d", superuserSteps, i+1)
		require.NotEmpty(t, strings.TrimSpace(f[3]))
		reviewed[f[0]] = f[1]
	}
	for _, name := range sortedKeys(found) {
		if got, ok := reviewed[name]; !ok {
			t.Errorf("not reviewed: %s | %s (%s)", name, found[name].calls(), found[name].pos)
		} else if got != found[name].calls() {
			t.Errorf("changed since the review: %s (%s)\n  reviewed: %s\n  now:      %s", name, found[name].pos, got, found[name].calls())
		}
	}
	for _, name := range sortedKeys(reviewed) {
		if _, ok := found[name]; !ok {
			t.Errorf("gone, take it off the list: %s", name)
		}
	}
}

type superuserStep struct {
	pos    string
	counts map[string]int
}

func (s superuserStep) calls() string {
	parts := make([]string, 0, len(s.counts))
	for _, name := range sortedKeys(s.counts) {
		parts = append(parts, fmt.Sprintf("%s x%d", name, s.counts[name]))
	}
	return strings.Join(parts, ", ")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// findSuperuserSteps reads the syntax tree of every Go file under root.
func findSuperuserSteps(t *testing.T, root string) map[string]superuserStep {
	t.Helper()
	steps := map[string]superuserStep{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		pkg := filepath.ToSlash(strings.TrimPrefix(filepath.Dir(path), root+string(filepath.Separator)))
		for _, decl := range file.Decls {
			name := pkg + ".(package level)"
			if f, ok := decl.(*ast.FuncDecl); ok {
				name = pkg + "." + f.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if use := superuserUse(n); use != "" {
					step, ok := steps[name]
					if !ok {
						step = superuserStep{fmt.Sprintf("%s:%d", path, files.Position(decl.Pos()).Line), map[string]int{}}
						steps[name] = step
					}
					step.counts[use]++
				}
				return true
			})
		}
		return nil
	})
	require.NoError(t, err)
	return steps
}

// superuserUse names the superuser helper or PostgreSQL tool a piece of code uses.
func superuserUse(n ast.Node) string {
	switch n := n.(type) {
	case *ast.SelectorExpr:
		// Also a helper that is passed on as a value.
		if superuserCalls[n.Sel.Name] {
			return n.Sel.Name
		}
		if x, ok := n.X.(*ast.Ident); ok && x.Name == "pgx" && strings.HasPrefix(n.Sel.Name, "Connect") {
			return "pgx." + n.Sel.Name
		}
	case *ast.CompositeLit:
		sel, ok := n.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "RunSpec" {
			return ""
		}
		tool, asUser := "", false
		for _, e := range n.Elts {
			kv, ok := e.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			switch key, _ := kv.Key.(*ast.Ident); {
			case key == nil:
			case key.Name == "AsUser":
				asUser = true
			case key.Name == "Name":
				tool = "(computed)"
				if lit, ok := kv.Value.(*ast.BasicLit); ok {
					tool, _ = strconv.Unquote(lit.Value)
				}
			}
		}
		if postgresTool.MatchString(tool) || asUser {
			return "tool " + tool
		}
	}
	return ""
}

// A catalog row converted as a whole takes every column along. Some hold values of
// the app's own types (pg_attribute.attmissingval, the statistics), and converting
// those calls the app's casts.
func TestNoWholeCatalogRowIsConverted(t *testing.T) {
	conversion := regexp.MustCompile(`(?i)\b(to_jsonb?|row_to_json|jsonb?_agg|hstore)\s*\(\s*([a-z_][a-z0-9_]*)(\.\*)?\s*[,)]`)
	statistics := regexp.MustCompile(`(?i)\b(attmissingval|stavalues\d|most_common_vals|most_common_elems|histogram_bounds|pg_statistic\b|pg_stats\b|pg_stats_ext)`)
	rowOf := func(sql, alias string) bool {
		return regexp.MustCompile(`(?i)\b(from|join)\s+(only\s+)?[a-z_."]+\s+(as\s+)?` + alias + `\b|\)\s+(as\s+)?` + alias + `\b`).MatchString(sql)
	}
	// pg_database has columns of built-in types only, and which ones it has differs
	// between versions.
	reviewed := map[string]bool{"restricted.go d": true, "replacement.go d": true}
	check := func(path, text string) {
		for _, m := range conversion.FindAllStringSubmatch(text, -1) {
			if rowOf(text, m[2]) && !reviewed[filepath.Base(path)+" "+m[2]] {
				t.Errorf("%s converts the whole row %q: name the columns it needs", path, m[0])
			}
		}
		if m := statistics.FindString(text); m != "" {
			t.Errorf("%s reads %s, which holds values of an app's types", path, m)
		}
	}
	for _, dir := range []string{"../migrate", ".", "admin", "../backup"} {
		paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			require.NoError(t, err)
			ast.Inspect(file, func(n ast.Node) bool {
				if b, ok := n.(*ast.BinaryExpr); ok && b.Op == token.ADD {
					if text, any := joinedLiterals(b); any {
						check(path, text)
						return false
					}
				}
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					text, err := strconv.Unquote(lit.Value)
					require.NoError(t, err)
					check(path, text)
				}
				return true
			})
		}
	}
	script, err := os.ReadFile("../../scripts/migrate-push.sh")
	require.NoError(t, err)
	check("../../scripts/migrate-push.sh", string(script))
}

// joinedLiterals returns the string literals of a concatenation as one text.
func joinedLiterals(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.BinaryExpr:
		l, a := joinedLiterals(e.X)
		r, b := joinedLiterals(e.Y)
		return l + r, a || b
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			text, err := strconv.Unquote(e.Value)
			return text, err == nil
		}
	case *ast.ParenExpr:
		return joinedLiterals(e.X)
	}
	return " ", false
}
