package migrate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// A dump is content from another server, so nothing in it runs with superuser
// rights on this one. pg_restore logs in as a temporary role that may only
// create objects in the one target database. The superuser connection is used
// for statements this file builds itself: creating that role, the extensions of
// restoreExtensions, handing the restored objects to their owners, and removing
// the role again. Statements read back from the dump (owners, default
// privileges) are checked word by word before they are used.
//
// RestoreOpts.Trusted skips all of this and restores as the superuser.

const (
	restoreRolePrefix = "indiepg_restore_"
	checkDBPrefix     = "indiepg_check_"
	// restoreRoleValidity only matters when a crash leaves the role behind: its
	// random password is gone with the process, and it expires as well.
	restoreRoleValidity = "7 days"
	maxListedBlockers   = 25
	// reasonPrefix starts each reason in the message of a refused import; the
	// panel splits on it.
	reasonPrefix = "\n- "
)

var (
	restoreRoleRE = regexp.MustCompile(`^` + restoreRolePrefix + `[0-9a-f]{16}$`)
	checkDBRE     = regexp.MustCompile(`^` + checkDBPrefix + `[0-9a-f]{16}$`)
	progressRE    = regexp.MustCompile(`(?m)^pg_restore: (creating|connecting|processing|implied) .*\n?`)
	tocEntryRE    = regexp.MustCompile(`^\d+; \d+ \d+ (.+)$`)
	tocDataRE     = regexp.MustCompile(`^(TABLE DATA|SEQUENCE SET|BLOBS|MATERIALIZED VIEW DATA) `)
)

// databaseOwnerRole is PostgreSQL's own role whose one member is the owner of
// the current database. It owns imported code that would otherwise belong to a
// superuser: whoever owns the database can use, change and drop it.
const databaseOwnerRole = "pg_database_owner"

// restoreExtensions are the extensions a restore creates by itself. They ship
// with PostgreSQL, or are as common as pgvector, and give the roles of a database
// no way to reach files, programs, other servers or other databases.
var restoreExtensions = map[string]bool{
	"btree_gin": true, "btree_gist": true, "citext": true, "cube": true, "dict_int": true,
	"earthdistance": true, "fuzzystrmatch": true, "hstore": true, "intarray": true, "isn": true,
	"lo": true, "ltree": true, "pg_stat_statements": true, "pg_trgm": true, "pgcrypto": true,
	"plpgsql": true, "seg": true, "tablefunc": true, "tcn": true, "tsm_system_rows": true,
	"tsm_system_time": true, "unaccent": true, "uuid-ossp": true, "vector": true,
}

// dumpExtension is one extension a dump asks for.
type dumpExtension struct{ name, schema string }

// extensionCommentRE reads the comment a dump puts on an extension. Only a superuser owns one.
var extensionCommentRE = regexp.MustCompile(`(?s)^COMMENT ON EXTENSION ("(?:[^"]|"")+"|[a-z_][a-z0-9_]*) IS '((?:[^']|'')*)';?$`)

// ownerChange is one "ALTER ... OWNER TO role" of a dump, without the role.
type ownerChange struct{ object, role string }

// restorePlan is what a restricted restore needs to know about a dump.
type restorePlan struct {
	extensions  []dumpExtension
	comments    map[string]string // of extensions
	owners      []ownerChange
	publicOwner string
	grants      []string
	defaultACLs []string
	entries     []string      // TOC entries left to the temporary role
	refresh     []ownerChange // materialized views holding data, in the order to fill them
	filled      []string      // the entries of all materialized views holding data: "schema name owner"
	closed      []string      // statements that close functions and types to PUBLIC
	opened      []string      // other objects that the dump closes to PUBLIC
	bypassRLS   bool
	blockers    []string // what cannot be restored without superuser rights
	unowned     []string // objects whose owner statement has an unknown form
}

// liveRestores holds the temporary roles and scratch databases in use by this
// process. Imports into different databases may overlap, and the cleanup of one
// must not take them from another.
var liveRestores sync.Map

func randomSuffix() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", core.InternalError("no random numbers available").Wrap(err)
	}
	return hex.EncodeToString(b), nil
}

// readPlan reads the table of contents of a dump and the statements behind it,
// without the data. It connects to no server.
func (e *engine) readPlan(ctx context.Context, conn ConnInfo, dumpPath string, withOwners bool) (*restorePlan, error) {
	_, asUser, _, _ := conn.connArgs()
	run := func(args ...string) (string, error) {
		res, err := e.runner.Run(ctx, exec.RunSpec{Name: "pg_restore", AsUser: asUser, Args: append(args, dumpPath), Sensitive: true})
		if err != nil {
			return "", core.ExecError("the dump could not be read").
				WithDetail("stderr", SanitizeRestoreStderr(res.Stderr)).Wrap(err)
		}
		return res.Stdout, nil
	}
	toc, err := run("-l")
	if err != nil {
		return nil, err
	}
	var schema []string
	for _, line := range strings.Split(toc, "\n") {
		if m := tocEntryRE.FindStringSubmatch(line); m != nil && !tocDataRE.MatchString(m[1]) {
			schema = append(schema, line)
		}
	}
	listPath := dumpPath + ".list"
	defer os.Remove(listPath)
	if err := writePrivateFile(listPath, strings.Join(schema, "\n")+"\n"); err != nil {
		return nil, err
	}
	ddl, err := run("-L", listPath, "-f", "-")
	if err != nil {
		return nil, err
	}
	return parsePlan(toc, ddl, withOwners), nil
}

func writePrivateFile(path, content string) error {
	err := createPrivateFile(path)
	if err == nil {
		err = os.WriteFile(path, []byte(content), 0o600)
	}
	if err != nil {
		return core.InternalError("cannot prepare the restore").Wrap(err)
	}
	return nil
}

// dumpStatements splits the script pg_restore writes for a dump into statements.
// Quoted text, dollar-quoted bodies and comments never end a statement.
func dumpStatements(sql string) []string {
	var out []string
	start, n := 0, len(sql)
	until := func(i int, end string) int {
		if j := strings.Index(sql[i:], end); j >= 0 {
			return i + j + len(end)
		}
		return n
	}
	for i := 0; i < n; {
		c := sql[i]
		switch {
		case c == '\\' && strings.TrimSpace(sql[start:i]) == "", c == '-' && strings.HasPrefix(sql[i:], "--"):
			// psql's own commands and comments between statements belong to none.
			blank := strings.TrimSpace(sql[start:i]) == ""
			i = until(i, "\n")
			if blank {
				start = i
			}
		case c == '/' && strings.HasPrefix(sql[i:], "/*"):
			i = until(i+2, "*/")
		case c == '\'' && isEscapeStringStart(sql, i):
			for i++; i < n && sql[i] != '\''; i++ {
				if sql[i] == '\\' {
					i++
				}
			}
			i++
		case c == '\'' || c == '"':
			// A doubled quote reads as two strings in a row, which ends the same.
			i = until(i+1, string(c))
		case c == '$' && (i == 0 || !isWordByte(sql[i-1])):
			j := i + 1
			for j < n && isWordByte(sql[j]) {
				j++
			}
			if j < n && sql[j] == '$' {
				i = until(j+1, sql[i:j+1])
			} else {
				i++
			}
		case c == ';':
			i++
			out = append(out, strings.TrimSpace(sql[start:i]))
			start = i
		default:
			i++
		}
	}
	return out
}

// renderTokens writes tokens back as SQL. Only names, keywords and punctuation
// survive tokenizing, so what is rendered cannot carry anything else.
func renderTokens(toks []globalsToken) string {
	var b strings.Builder
	prev := false
	for _, t := range toks {
		word := isWordToken(t)
		if word && prev {
			b.WriteByte(' ')
		}
		if t.quoted {
			b.WriteString(core.QuoteIdent(t.val))
		} else {
			b.WriteString(t.val)
		}
		prev = word
	}
	return b.String()
}

func isWordToken(t globalsToken) bool {
	return t.quoted || (t.val != "" && isWordByte(t.val[0]))
}

func parsePlan(toc, ddl string, withOwners bool) *restorePlan {
	p := &restorePlan{comments: map[string]string{}}
	extSchemas, schemas := map[string]bool{}, []string{}
	views := map[string]ownerChange{} // and tables, for want of a difference
	block := func(format string, args ...any) { p.blockers = append(p.blockers, fmt.Sprintf(format, args...)) }
	for _, stmt := range dumpStatements(ddl) {
		if m := extensionCommentRE.FindStringSubmatch(stmt); m != nil {
			name := m[1]
			if strings.HasPrefix(name, `"`) {
				name = strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
			}
			p.comments[name] = strings.ReplaceAll(m[2], "''", "'")
			continue
		}
		head := strings.ToUpper(stmt[:min(len(stmt), 7)])
		if !strings.HasPrefix(head, "CREATE ") && !strings.HasPrefix(head, "REVOKE ") &&
			(!withOwners || (!strings.HasPrefix(head, "ALTER ") && !strings.HasPrefix(head, "GRANT "))) {
			continue
		}
		toks := tokenizeStatement(stmt)
		if n := len(toks); n > 0 && !toks[n-1].quoted && toks[n-1].val == ";" {
			toks = toks[:n-1]
		}
		n := len(toks)
		switch {
		case isKeyword(toks, 0, "create"):
			if isKeyword(toks, 1, "schema") && n == 3 {
				schemas = append(schemas, toks[2].val)
			}
			if !isKeyword(toks, 1, "extension") {
				continue
			}
			ext, ok := extensionStatement(toks)
			if !ok || !restoreExtensions[ext.name] {
				block("extension %s: not one that indiepg installs by itself", core.QuoteIdent(ext.name))
				continue
			}
			p.extensions = append(p.extensions, ext)
			extSchemas[ext.schema] = true
		case isKeyword(toks, 0, "grant") || isKeyword(toks, 0, "revoke"):
			valid := validGrant(toks)
			if valid && closesObject(toks) {
				p.closed = append(p.closed, renderTokens(toks))
			} else if object := closedToAll(toks); object != "" && !slices.Contains(p.opened, object) {
				p.opened = append(p.opened, object)
			}
			if !withOwners {
				continue
			}
			if !valid {
				block("a grant on an object that is not part of the database's own schemas")
				continue
			}
			p.grants = append(p.grants, renderTokens(toks))
		case isKeyword(toks, 1, "default") && isKeyword(toks, 2, "privileges"):
			if !validDefaultPrivileges(toks) {
				block("default privileges in an unknown form")
				continue
			}
			p.defaultACLs = append(p.defaultACLs, renderTokens(toks))
		case isKeyword(toks, n-3, "owner") && isKeyword(toks, n-2, "to"):
			object, ok := ownedObject(toks[1 : n-3])
			switch {
			case !ok:
				p.unowned = append(p.unowned, renderTokens(toks[1:n-3]))
			case object == "schema public" || object == `schema "public"`:
				p.publicOwner = toks[n-1].val
			default:
				change := ownerChange{object: object, role: toks[n-1].val}
				p.owners = append(p.owners, change)
				// Before PostgreSQL 16 pg_restore writes ALTER TABLE for a view too.
				name, isTable := strings.CutPrefix(object, "table ")
				if isTable && n == 8 || isKeyword(toks, 1, "materialized") && n == 9 {
					if isTable {
						change.object = "materialized view " + name
					}
					// How the table of contents names it: "schema name owner".
					key := strings.NewReplacer("\n", " ", "\r", " ").Replace(toks[n-6].val + " " + toks[n-4].val + " " + change.role)
					views[key] = change
				}
			}
		}
	}
	var policies, matviews bool
	for _, line := range strings.Split(toc, "\n") {
		m := tocEntryRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		rest := m[1]
		skip := false
		// The database itself, extensions, grants, and a schema already made for an
		// extension are the superuser's part.
		for _, prefix := range []string{"EXTENSION ", "COMMENT - EXTENSION ", "DATABASE ", "DATABASE PROPERTIES ",
			"ACL ", "COMMENT - DATABASE ", "DEFAULT ACL "} {
			skip = skip || strings.HasPrefix(rest, prefix)
		}
		if name, ok := strings.CutPrefix(rest, "SCHEMA - "); ok {
			// The entry is "name owner" and both may contain spaces.
			var schema string
			for _, s := range schemas {
				if len(s) > len(schema) && strings.HasPrefix(name, s+" ") {
					schema = s
				}
			}
			skip = schema != "public" && extSchemas[schema]
		}
		policies = policies || strings.HasPrefix(rest, "ROW SECURITY ")
		if key, ok := strings.CutPrefix(rest, "MATERIALIZED VIEW DATA "); ok {
			matviews = true
			p.filled = append(p.filled, key)
			if v, ok := views[key]; ok {
				p.refresh = append(p.refresh, v)
			}
		}
		if !skip {
			p.entries = append(p.entries, line)
		}
	}
	// Filling a materialized view reads tables whose row security may already be
	// in force for their owner. A superuser is exempt, the temporary role is not.
	// Views that belong to an ordinary role are filled again as that role, see
	// refreshAsOwners.
	p.bypassRLS = policies && matviews
	// The plan is run as UTF-8 (see scriptHeader).
	if m := dumpEncodingRE.FindStringSubmatch(ddl); m != nil && m[1] != "UTF8" && !p.plainNames(m[1] == "SQL_ASCII") {
		block("names outside ASCII in a dump with the encoding %s: take the dump with pg_dump --encoding=UTF8", m[1])
	}
	return p
}

var dumpEncodingRE = regexp.MustCompile(`(?m)^SET client_encoding = '([A-Za-z0-9_]+)';$`)

// plainNames reports whether every name in the plan is ASCII, or at least UTF-8.
func (p *restorePlan) plainNames(utf8OK bool) bool {
	names := append(append([]string{p.publicOwner}, p.grants...), p.defaultACLs...)
	for _, x := range p.extensions {
		names = append(names, x.name, x.schema)
	}
	for _, o := range p.owners {
		names = append(names, o.object, o.role)
	}
	all := strings.Join(names, " ")
	if utf8OK {
		return utf8.ValidString(all)
	}
	return strings.IndexFunc(all, func(r rune) bool { return r >= utf8.RuneSelf }) < 0
}

// extensionStatement reads CREATE EXTENSION [IF NOT EXISTS] name [WITH SCHEMA s].
func extensionStatement(toks []globalsToken) (dumpExtension, bool) {
	i := 2
	if isKeyword(toks, i, "if") {
		i += 3
	}
	if i >= len(toks) {
		return dumpExtension{}, false
	}
	ext := dumpExtension{name: toks[i].val, schema: "public"}
	i++
	if isKeyword(toks, i, "with") {
		i++
	}
	if isKeyword(toks, i, "schema") && i+1 < len(toks) {
		ext.schema = toks[i+1].val
		i += 2
	}
	return ext, i >= len(toks) && (ext.schema == "pg_catalog" || !systemSchema(ext.schema))
}

// ownerKinds are the objects whose owner pg_dump records.
var ownerKinds = map[string]bool{
	"table": true, "view": true, "materialized view": true, "sequence": true, "schema": true, "type": true,
	"domain": true, "function": true, "procedure": true, "aggregate": true, "operator": true, "collation": true,
	"conversion": true, "statistics": true, "large object": true, "publication": true,
	"text search dictionary": true, "text search configuration": true,
}

// ownedObject checks and renders the "<kind> <name>[(arguments)]" of an owner
// statement. A second clause or an object of the system schemas is refused.
func ownedObject(toks []globalsToken) (string, bool) {
	kind, i := "", 0
	for ; i < len(toks) && i < 3 && !ownerKinds[kind]; i++ {
		kind = strings.TrimSpace(kind + " " + toks[i].val)
	}
	if !ownerKinds[kind] || i >= len(toks) || systemSchema(toks[i].val) {
		return "", false
	}
	depth, closed, word := 0, false, false
	signs := "" // an operator's name; a comment sign cannot be part of one
	for _, t := range toks[i:] {
		isWord := isWordToken(t)
		switch {
		case !t.quoted && t.val == "(":
			depth++
		case !t.quoted && t.val == ")":
			depth, closed = depth-1, true
		case !t.quoted && t.val == ";", depth < 0:
			return "", false
		// Outside the argument list: nothing after it, no second name, and no two
		// words in a row, which would be another clause.
		case depth == 0 && (closed || (!t.quoted && t.val == ",") || (isWord && word)):
			return "", false
		}
		word = isWord
		if signs += t.val; isWord {
			signs = ""
		}
		if strings.Contains(signs, "--") || strings.Contains(signs, "/*") {
			return "", false
		}
	}
	return renderTokens(toks), depth == 0
}

func systemSchema(name string) bool {
	return name == "information_schema" || strings.HasPrefix(name, "pg_")
}

// grantKinds are the objects a dump may grant on, and whether their name needs a
// schema.
var grantKinds = map[string]bool{
	"table": true, "sequence": true, "function": true, "procedure": true, "type": true, "domain": true,
	"schema": false, "large": false,
}

// validGrant accepts GRANT/REVOKE privileges ON <kind> <name>[(arguments)] TO|FROM
// roles, for one object outside the system schemas.
func validGrant(toks []globalsToken) bool {
	depth, on := 0, -1
	for i, t := range toks {
		if t.quoted || isWordByte(t.val[0]) {
			if on < 0 && depth == 0 && isKeyword(toks, i, "on") {
				on = i
			}
			continue
		}
		if !strings.Contains(".,()[]*", t.val) {
			return false
		}
		depth += strings.Count(t.val, "(") - strings.Count(t.val, ")")
	}
	if on < 0 || depth != 0 || on+3 >= len(toks) || toks[on+1].quoted {
		return false
	}
	kind := toks[on+1].val
	qualified, ok := grantKinds[kind]
	i := on + 2
	if kind == "large" {
		i++
	}
	if !ok || systemSchema(toks[i].val) {
		return false
	}
	i++
	if qualified {
		if i+1 >= len(toks) || toks[i].quoted || toks[i].val != "." {
			return false
		}
		i += 2
	}
	if i < len(toks) && !toks[i].quoted && toks[i].val == "(" {
		for depth = 0; i < len(toks); i++ {
			if !toks[i].quoted && toks[i].val == "(" {
				depth++
			} else if !toks[i].quoted && toks[i].val == ")" {
				if depth--; depth == 0 {
					i++
					break
				}
			}
		}
	}
	return isKeyword(toks, i, "to") || isKeyword(toks, i, "from")
}

// validDefaultPrivileges accepts ALTER DEFAULT PRIVILEGES FOR ROLE ... made of
// names, keywords and commas only; that grammar has no place for an expression.
func validDefaultPrivileges(toks []globalsToken) bool {
	for _, t := range toks {
		if !isWordToken(t) && t.val != "," {
			return false
		}
	}
	return isKeyword(toks, 3, "for") && isKeyword(toks, 4, "role")
}

// blockedError lists what needs superuser rights and says how to go on. Every
// reason is a line of its own behind reasonPrefix: the panel shows them as a list.
func blockedError(blockers []string, state string) error {
	list := blockers
	if len(list) > maxListedBlockers {
		list = append(append([]string{}, list[:maxListedBlockers]...), fmt.Sprintf("and %d more", len(blockers)-maxListedBlockers))
	}
	var b strings.Builder
	for _, reason := range list {
		// Object names come from the source; one with a line break in it must not
		// pass for a line of its own.
		b.WriteString(reasonPrefix + strings.Join(strings.Fields(reason), " "))
	}
	if err := newerRelease(b.String(), state); err != nil {
		return err
	}
	return core.ValidationError("this database cannot be imported as it is without superuser rights%s%s", state, b.String()).
		WithHint("fix or remove these objects on the source. Only if you made this dump yourself or fully trust everyone who could change that database: " +
			"import again as a trusted source; everything in it can then run with full rights on this server")
}

// newerRelease explains a restore that failed because this server's minor version is too
// old: newer ones note a version on every column, and older ones refuse that.
func newerRelease(stderr, state string) error {
	if !strings.Contains(stderr, `unrecognized parameter "pg_attver"`) {
		return nil
	}
	return core.ValidationError("the source runs a newer minor version of PostgreSQL than this server, which cannot read what that version notes on every column (pg_attver)%s", state).
		WithHint("install the PostgreSQL updates on this server so that it runs at least the minor version of the source, then import again")
}

// restoreBlockers turns pg_restore's messages into "object: reason" lines.
func restoreBlockers(stderr string) []string {
	var out []string
	entry := ""
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if _, rest, ok := strings.Cut(line, "from TOC entry "); ok {
			if m := tocEntryRE.FindStringSubmatch(rest); m != nil {
				entry = m[1]
				// "<kind> <name> <owner>"; the owner only distracts here.
				if i := strings.LastIndex(entry, " "); i > 0 {
					entry = entry[:i]
				}
			}
			continue
		}
		if _, reason, ok := strings.Cut(line, "ERROR:"); ok {
			out = append(out, strings.TrimPrefix(entry+": "+strings.TrimSpace(reason), ": "))
		}
	}
	return out
}

// CheckRestore proves that a dump can be restored without superuser rights by
// restoring its schema into a scratch database that is removed again. The target
// database is not touched.
func (e *engine) CheckRestore(ctx context.Context, conn ConnInfo, dumpPath string, opts RestoreOpts) error {
	if opts.Trusted {
		return nil
	}
	p, err := e.readPlan(ctx, conn, dumpPath, !opts.NoOwner)
	if err != nil {
		return err
	}
	var facts *databaseFacts
	if opts.Source != nil {
		if facts, err = e.readDatabaseFacts(ctx, *opts.Source, opts.Source.Database, opts.Source.Database); err != nil {
			return err
		}
		for _, s := range facts.Settings {
			if s.Role == "postgres" || protectedGlobalsRoles[s.Role] {
				p.blockers = append(p.blockers, "database settings of the role "+core.QuoteIdent(s.Role))
			}
		}
	}
	suffix, err := randomSuffix()
	if err != nil {
		return err
	}
	if opts.Source != nil {
		// Policies may name roles that the migration has yet to create.
		p.entries = slices.DeleteFunc(p.entries, func(line string) bool {
			m := tocEntryRE.FindStringSubmatch(line)
			return m != nil && (strings.HasPrefix(m[1], "POLICY ") || strings.HasPrefix(m[1], "COMMENT ") && strings.Contains(m[1], " POLICY "))
		})
	}
	scratch := checkDBPrefix + suffix
	if opts.CreateAs != "" {
		scratch = opts.CreateAs
	}
	liveRestores.Store(scratch, true)
	defer liveRestores.Delete(scratch)
	if err := e.createLike(ctx, facts, conn, scratch, true); err != nil {
		return carryStderr(core.ExecError("the import could not be checked; nothing was changed"), err).Wrap(err)
	}
	err = e.runScript(ctx, conn, "postgres", []string{"COMMENT ON DATABASE " + scratch + " IS " + core.QuoteLiteral(tempMark)}, true)
	if err == nil && opts.CreateAs != "" {
		err = e.CloseDatabase(ctx, conn, scratch)
	}
	if err != nil {
		if derr := e.DropDatabase(context.WithoutCancel(ctx), conn, scratch); derr != nil {
			e.log.Warn("could not drop the scratch database of an import check", "database", scratch, "error", derr)
		}
		return carryStderr(core.ExecError("the import could not be checked; nothing was changed"), err).Wrap(err)
	}
	// Roles and tablespaces of a cluster do not exist yet at this point, so owners
	// and grants are left out; the plan above has already looked at them.
	stderr, err := e.restoreAs(ctx, conn, dumpPath, scratch, p, facts, RestoreOpts{NoOwner: true, scratch: true})
	blockers := p.blockers
	for _, b := range restoreBlockers(stderr) {
		// Without an extension everything that uses it fails as well, which would
		// bury what the reader has to look at.
		if len(p.blockers) == 0 || strings.Contains(b, "permission denied") || strings.Contains(b, "superuser") {
			blockers = append(blockers, b)
		}
	}
	if len(blockers) == 0 {
		blockers = p.unowned
	}
	if len(blockers) > 0 {
		return blockedError(blockers, "; nothing was changed")
	}
	var ce *core.Error
	if err == nil || (errors.As(err, &ce) && ce.Hint != "") {
		return err
	}
	return carryStderr(core.ExecError("the import could not be checked; nothing was changed"), err).Wrap(err)
}

// CheckSource is CheckRestore for one database of a cluster migration. All of
// them are checked before anything is written, so it dumps the schema only. scratch is the
// name for the database it restores into.
func (e *engine) CheckSource(ctx context.Context, src, tgt ConnInfo, workDir, scratch string) error {
	path := filepath.Join(workDir, "check.dump")
	defer os.Remove(path)
	if _, err := e.Dump(ctx, src, src.Database, path, DumpOpts{schemaOnly: true}); err != nil {
		return err
	}
	return e.CheckRestore(ctx, tgt, path, RestoreOpts{Source: &src, CreateAs: scratch})
}

// restoreRestricted is Restore for a dump that is not trusted.
func (e *engine) restoreRestricted(ctx context.Context, conn ConnInfo, dumpPath, database string, opts RestoreOpts) error {
	p, err := e.readPlan(ctx, conn, dumpPath, !opts.NoOwner)
	if err != nil {
		return err
	}
	if blockers := append(p.blockers, p.unowned...); len(blockers) > 0 {
		return blockedError(blockers, "")
	}
	var facts *databaseFacts
	if opts.Create {
		if facts, database, err = e.createFrom(ctx, conn, opts); err != nil {
			return err
		}
	}
	_, err = e.restoreAs(ctx, conn, dumpPath, database, p, facts, opts)
	return err
}

// createFrom creates the database of a whole-server import like the one of the source.
func (e *engine) createFrom(ctx context.Context, conn ConnInfo, opts RestoreOpts) (*databaseFacts, string, error) {
	if opts.Source == nil || opts.OnCreated == nil || opts.CreateAs == "" {
		return nil, "", core.InternalError("creating a database from a dump needs its source and a name to begin with")
	}
	facts, err := e.readDatabaseFacts(ctx, *opts.Source, opts.Source.Database, opts.Source.Database)
	if err != nil {
		return nil, "", err
	}
	if err := e.createLike(ctx, facts, conn, opts.CreateAs, false); err != nil {
		return nil, "", err
	}
	database := opts.Source.Database
	if opts.As != "" {
		database = opts.As
	}
	return facts, database, opts.OnCreated(ctx)
}

// restoreAs creates the temporary role, restores the plan's entries as that role
// and hands the result over. The role is removed on every path; when the restore
// failed, so are the objects it had created. A scratch database is dropped here.
func (e *engine) restoreAs(ctx context.Context, conn ConnInfo, dumpPath, database string, p *restorePlan, facts *databaseFacts, opts RestoreOpts) (stderr string, err error) {
	var role string
	var target struct {
		Public   string
		PublicID string
		Spaces   []string
		Defaults []string
		Room     *int
		Have     []string
	}
	attrs := "NOINHERIT"
	if p.bypassRLS {
		attrs += " BYPASSRLS"
	}
	jobs := opts.Jobs
	if jobs <= 0 {
		jobs = 4
	}
	login, err := newTempLogin(attrs, jobs+2)
	if err != nil {
		return "", err
	}
	defer func() {
		// Each step has a time limit of its own. DROP DATABASE waits for a running
		// archive_command, which can take minutes, and the role must lose its login
		// even then.
		if opts.scratch {
			// Dropped first, so that nothing is left for the role to own.
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), targetCleanupTimeout)
			defer cancel()
			if derr := e.DropDatabase(dctx, conn, database); derr != nil {
				e.log.Warn("could not drop the scratch database of an import check; the next import does", "database", database, "error", derr)
			}
		}
		if role == "" {
			return
		}
		defer liveRestores.Delete(role)
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), targetCleanupTimeout)
		defer cancel()
		if derr := e.dropRestoreRole(rctx, conn, role); derr != nil {
			e.log.Warn("could not remove the temporary restore role; the next import removes it", "role", role, "error", derr)
		}
		if err == nil || opts.scratch {
			return
		}
		// They belong to the superuser, so they didn't go with the role.
		for _, x := range slices.Backward(p.extensions) {
			if !slices.Contains(target.Have, x.name) {
				if derr := e.runScript(rctx, conn, database, []string{"DROP EXTENSION IF EXISTS " + core.QuoteIdent(x.name)}, true); derr != nil {
					e.log.Warn("could not remove an extension that a failed import had added", "database", database, "extension", x.name, "error", derr)
				}
			}
		}
	}()
	defaults := "NULL" // a whole server brings its own grants
	if facts == nil {
		defaults = creatorDefaults(login.role)
	}
	out, err := e.psqlScalar(ctx, conn, database, `SELECT json_build_object(
 'public', (SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname = 'public'),
 'publicid', (SELECT nspowner::text FROM pg_namespace WHERE nspname = 'public'),
 'defaults', (`+defaults+`),
 'have', (SELECT json_agg(extname) FROM pg_extension),
 'spaces', (SELECT json_agg(spcname) FROM pg_tablespace WHERE spcname NOT IN ('pg_default', 'pg_global')),
 'room', (SELECT datconnlimit - (SELECT count(*) FROM pg_stat_activity a WHERE a.datid = d.oid AND a.pid <> pg_backend_pid())
   FROM pg_database d WHERE d.datname = current_database() AND d.datconnlimit >= 0))`)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal([]byte(out), &target); err != nil {
		return "", core.InternalError("malformed database state").Wrap(err)
	}
	if target.Room != nil && *target.Room < jobs {
		jobs = 1 // the connection limit of the database counts for the temporary role
	}
	role = login.role
	liveRestores.Store(role, true)
	setup := append(login.create(target.PublicID),
		fmt.Sprintf("GRANT CONNECT, CREATE, TEMPORARY ON DATABASE %s TO %s", core.QuoteIdent(database), role))
	if target.Public != "" {
		setup = append(setup, "ALTER SCHEMA public OWNER TO "+role)
	}
	setup = append(append(setup, target.Defaults...), closedFunctions(role))
	for _, space := range target.Spaces {
		setup = append(setup, fmt.Sprintf("GRANT CREATE ON TABLESPACE %s TO %s", core.QuoteIdent(space), role))
	}
	for _, x := range p.extensions {
		if x.schema != "public" && x.schema != "pg_catalog" {
			setup = append(setup, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s AUTHORIZATION %s", core.QuoteIdent(x.schema), role))
		}
		setup = append(setup, fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS %s WITH SCHEMA %s", core.QuoteIdent(x.name), core.QuoteIdent(x.schema)))
		if c, ok := p.comments[x.name]; ok {
			setup = append(setup, "COMMENT ON EXTENSION "+core.QuoteIdent(x.name)+" IS "+core.QuoteLiteral(c))
		}
	}
	if err := e.runScript(ctx, conn, database, setup, true); err != nil {
		return errorStderr(err), carryStderr(core.ExecError("preparing the restore into %s failed", core.QuoteIdent(database)), err).Wrap(err)
	}
	if stderr, err := e.runRestoreAs(ctx, conn, role, login.password, dumpPath, database, p, opts, jobs); err != nil {
		return stderr, err
	}
	if facts != nil {
		if err := e.applyDatabaseFacts(ctx, conn, database, role, facts, opts); err != nil {
			return errorStderr(err), carryStderr(core.ExecError("applying the settings of %s failed", core.QuoteIdent(database)), err).Wrap(err)
		}
	}
	if opts.scratch {
		return "", nil
	}
	again, err := e.openAgain(ctx, conn, opts.Replaces)
	if err == nil {
		err = e.runScript(ctx, conn, database, []string{openFunctions(role, facts != nil), again, closeObjects(p.closed)}, true)
	}
	if err != nil {
		return "", carryStderr(core.ExecError("setting who may call the functions in %s failed", core.QuoteIdent(database)), err).Wrap(err)
	}
	if err := e.handOver(ctx, conn, database, role, target.Public, p, opts.Rights); err != nil {
		return "", err
	}
	if facts != nil {
		if err := e.withholdRights(ctx, conn, database, opts.Rights); err != nil {
			return "", err
		}
	}
	return "", e.refreshAsOwners(ctx, conn, database, login, p)
}

// refreshAsOwners fills the materialized views again that now belong to ordinary
// roles. What a view holds can depend on who fills it: row security and
// current_user see its owner. pg_restore filled them as the temporary role, and
// other views may already have read them. The temporary role does this too, as a
// member of the owners, so the queries in the views never run in a session of a
// superuser. Views whose owner is privileged keep what they have: there the
// temporary role, which row security does not apply to, comes closest.
func (e *engine) refreshAsOwners(ctx context.Context, conn ConnInfo, database string, login tempLogin, p *restorePlan) error {
	if len(p.refresh) == 0 {
		return nil
	}
	privileged, err := e.privilegedRoles(ctx, conn, database)
	if err != nil {
		return err
	}
	grants := []string{"ALTER ROLE " + login.role + " INHERIT",
		"GRANT CONNECT ON DATABASE " + core.QuoteIdent(database) + " TO " + login.role} // closed to its owner
	var refresh []string
	for _, v := range p.refresh {
		if !privileged[v.role] && v.role != databaseOwnerRole {
			grants = append(grants, "GRANT "+core.QuoteIdent(v.role)+" TO "+login.role)
			refresh = append(refresh, "REFRESH "+v.object)
		}
	}
	if len(refresh) == 0 {
		return nil
	}
	if err := e.runScript(ctx, conn, database, grants, true); err != nil {
		return carryStderr(core.ExecError("preparing the materialized views in %s failed", core.QuoteIdent(database)), err).Wrap(err)
	}
	member := conn
	member.User, member.Password = login.role, login.password
	member.Host, member.SSLMode = passwordHost(conn)
	if err := e.runScript(ctx, member, database, refresh, false); err != nil {
		return carryStderr(core.ExecError("filling the materialized views in %s with their owners' rights failed", core.QuoteIdent(database)), err).Wrap(err)
	}
	return nil
}

// privilegedRoles returns the roles no imported code may run as.
func (e *engine) privilegedRoles(ctx context.Context, conn ConnInfo, database string) (map[string]bool, error) {
	out, err := e.psqlScalar(ctx, conn, database, privilegedRoleList)
	if err != nil {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal([]byte(out), &names); err != nil {
		return nil, core.InternalError("malformed role list").Wrap(err)
	}
	privileged := map[string]bool{}
	for _, n := range names {
		privileged[n] = true
	}
	for n := range protectedGlobalsRoles {
		privileged[n] = true
	}
	return privileged, nil
}

// creatorDefaults selects the statements that give role the default privileges of the
// owner of the database, who gets what role creates.
func creatorDefaults(role string) string {
	return defaultPrivileges(core.QuoteLiteral("ALTER DEFAULT PRIVILEGES FOR ROLE "+role), currentOwner)
}

// defaultPrivileges selects the statements that repeat the default privileges
// matching where. forRole is the SQL expression each statement starts with.
func defaultPrivileges(forRole, where string) string {
	return `SELECT json_agg(stmt) FROM (
  SELECT ` + forRole + ` || CASE WHEN d.defaclnamespace <> 0 THEN ' IN SCHEMA ' || quote_ident(n.nspname) ELSE '' END ||
    ' GRANT ' || a.privilege_type || ' ON ' || k.kind || ' TO ' ||
    CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(a.grantee)) END ||
    CASE WHEN a.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END AS stmt
  FROM pg_default_acl d JOIN pg_roles r ON r.oid = d.defaclrole AND (` + where + `)
    JOIN (VALUES ('r', 'TABLES'), ('S', 'SEQUENCES'), ('f', 'FUNCTIONS'), ('T', 'TYPES'), ('n', 'SCHEMAS')) k(type, kind) ON k.type = d.defaclobjtype::text
    LEFT JOIN pg_namespace n ON n.oid = d.defaclnamespace, aclexplode(d.defaclacl) a
  WHERE a.grantee <> d.defaclrole
  UNION ALL
  SELECT ` + forRole + ` || ' REVOKE ALL ON ' || k.kind || ' FROM PUBLIC'
  FROM pg_default_acl d JOIN pg_roles r ON r.oid = d.defaclrole AND (` + where + `)
    JOIN (VALUES ('f', 'FUNCTIONS'), ('T', 'TYPES')) k(type, kind) ON k.type = d.defaclobjtype::text
  WHERE d.defaclnamespace = 0 AND NOT EXISTS (SELECT 1 FROM aclexplode(d.defaclacl) a WHERE a.grantee = 0)) s`
}

// tempLogin is a role indiepg creates for one step and drops right after it, so
// that the step runs without superuser rights.
type tempLogin struct {
	role, password string
	attrs          string
	verifier       string
	connections    int
}

func newTempLogin(attrs string, connections int) (tempLogin, error) {
	suffix, err := randomSuffix()
	if err != nil {
		return tempLogin{}, err
	}
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		return tempLogin{}, core.InternalError("no random numbers available").Wrap(err)
	}
	l := tempLogin{role: restoreRolePrefix + suffix, password: hex.EncodeToString(secret), attrs: attrs, connections: connections}
	l.verifier, err = core.ScramVerifier(l.password)
	return l, err
}

// create returns the statements that make the role. Its comment proves that it
// is one of ours and keeps the object id of the role that owned the schema
// public, so that a cleanup after a crash gives the schema back to that very role
// and not to another one that has its name by then.
func (l tempLogin) create(publicOwner string) []string {
	return []string{
		fmt.Sprintf("DO $r$ BEGIN EXECUTE format('CREATE ROLE %s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION %s CONNECTION LIMIT %d PASSWORD %%L VALID UNTIL %%L', %s, now() + interval '%s'); END $r$",
			l.role, l.attrs, l.connections, core.QuoteLiteral(l.verifier), restoreRoleValidity),
		"COMMENT ON ROLE " + l.role + " IS " + core.QuoteLiteral(tempMark+publicOwner),
	}
}

// tempMark starts the comment of every role and scratch database indiepg makes
// for an import. A cleanup leaves alone what does not carry it.
const tempMark = "temporary, made by indiepg for an import; schema public belongs to: "

// passwordHost is where a temporary login connects. Password logins need TCP;
// a local connection is the panel's own server on this host.
func passwordHost(conn ConnInfo) (host, sslmode string) {
	if conn.Local() {
		return "127.0.0.1", "disable"
	}
	return conn.Host, effectiveRemoteSSLMode(conn.SSLMode)
}

func passwordLoginHint(host string) string {
	return "PostgreSQL on " + host + " must accept password logins from this server: check pg_hba.conf and listen_addresses"
}

// errorStderr returns the command output attached to an error.
func errorStderr(err error) string {
	var ce *core.Error
	if errors.As(err, &ce) {
		if s, ok := ce.Details["stderr"].(string); ok {
			return s
		}
	}
	return ""
}

// runRestoreAs runs pg_restore logged in as role. The password travels in a
// password file, because sudo drops the environment and an argument is visible.
func (e *engine) runRestoreAs(ctx context.Context, conn ConnInfo, role, password, dumpPath, database string, p *restorePlan, opts RestoreOpts, jobs int) (string, error) {
	_, asUser, _, _ := conn.connArgs()
	host, sslmode := passwordHost(conn)
	port := conn.Port
	if port == "" {
		port = "5432"
	}
	base := filepath.Join(filepath.Dir(dumpPath), role)
	passPath, listPath := base+".pass", base+".list"
	defer os.Remove(passPath)
	defer os.Remove(listPath)
	if err := writePrivateFile(passPath, "*:*:*:"+role+":"+password+"\n"); err != nil {
		return "", err
	}
	if err := writePrivateFile(listPath, strings.Join(p.entries, "\n")+"\n"); err != nil {
		return "", err
	}
	args := []string{"-d", fmt.Sprintf("host=%s port=%s user=%s dbname=%s passfile=%s sslmode=%s connect_timeout=%d",
		conninfoValue(host), port, role, conninfoValue(database), conninfoValue(passPath), sslmode, remoteConnectTimeoutSecs),
		"--no-owner", "--no-acl", "-L", listPath}
	if opts.scratch {
		// Verbose: otherwise an error does not say which object it is about.
		args = append(args, "--schema-only", "--no-tablespaces", "--verbose")
	} else {
		// What comes after the first error may be meant for an object of the import and
		// reach one that was here before, like the position of a sequence.
		args = append(args, "--exit-on-error", "-j", strconv.Itoa(jobs))
	}
	res, err := e.runner.Run(ctx, exec.RunSpec{Name: "pg_restore", AsUser: asUser, Args: append(args, dumpPath), Sensitive: true})
	if err == nil {
		return "", nil
	}
	stderr := SanitizeRestoreStderr(strings.ReplaceAll(res.Stderr, password, "[redacted]"))
	stderr = progressRE.ReplaceAllString(stderr, "")
	if strings.Contains(stderr, "connection to server") {
		return stderr, core.ExecError("the import could not log in to PostgreSQL as its temporary role").
			WithHint(passwordLoginHint(host)).
			WithDetail("stderr", stderr).Wrap(err)
	}
	// Unlike a superuser's restore, a warning here may mean something was left out.
	return stderr, core.ExecError("pg_restore into %s failed", core.QuoteIdent(database)).WithDetail("stderr", stderr).Wrap(err)
}

// conninfoValue quotes a value of a libpq connection string.
func conninfoValue(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// importedCode is true when a role owns something that carries code of its own:
// functions, views and rules, checks of domains, or expressions in statistics. What came
// with PostgreSQL or an extension doesn't count.
const importedCode = `SELECT EXISTS (SELECT 1 FROM pg_proc p WHERE proowner = r.oid AND p.oid >= 16384
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e'))
 OR EXISTS (SELECT 1 FROM pg_rewrite w JOIN pg_class c ON c.oid = w.ev_class WHERE c.relowner = r.oid AND c.oid >= 16384
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'))
 OR EXISTS (SELECT 1 FROM pg_constraint k JOIN pg_type t ON t.oid = k.contypid WHERE t.typowner = r.oid AND t.oid >= 16384)
 OR EXISTS (SELECT 1 FROM pg_statistic_ext WHERE stxowner = r.oid AND stxexprs IS NOT NULL)
 FROM pg_roles r WHERE r.rolname = `

// privilegedRoleList selects the roles whose rights reach beyond a database: they are
// superusers, can make themselves one, or can use the server's files. So is whoever is a
// member of such a role.
const privilegedRoleList = `SELECT json_agg(rolname) FROM pg_roles r WHERE rolsuper OR rolcreaterole
 OR (starts_with(rolname::text, 'pg_') AND rolname <> 'pg_database_owner')
 OR EXISTS (SELECT 1 FROM pg_roles g WHERE (g.rolsuper OR g.rolcreaterole
   OR g.rolname IN ('pg_execute_server_program', 'pg_read_server_files', 'pg_write_server_files'))
  AND pg_has_role(r.oid, g.oid, 'MEMBER'))`

// lendsNothing matches the objects whose owner's rights PostgreSQL never uses to run anything.
var lendsNothing = regexp.MustCompile(`^(schema|type|domain|aggregate|operator|collation|conversion|statistics|publication|text search|large object) `)

// harmless selects what else never runs imported code with its owner's rights, as ALTER names
// it: functions that run as their caller, and plain tables. ANALYZE, REINDEX and VACUUM
// call what indexes, statistics and column types need as the owner of the table. So do the
// checks of foreign keys, for casts, and their cascades, for triggers, constraints and defaults.
// A sequence goes with its table.
const harmless = `WITH RECURSIVE imported AS MATERIALIZED (
  SELECT k.classid, k.oid FROM (SELECT 'pg_proc'::regclass AS classid, oid FROM pg_proc UNION ALL SELECT 'pg_operator'::regclass, oid FROM pg_operator
    UNION ALL SELECT 'pg_opclass'::regclass, oid FROM pg_opclass UNION ALL SELECT 'pg_type'::regclass, oid FROM pg_type WHERE typtype <> 'e'
      AND NOT EXISTS (SELECT 1 FROM pg_type e WHERE e.oid = pg_type.typelem AND e.typtype = 'e')) k
  WHERE k.oid >= 16384 AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = k.classid AND d.objid = k.oid
    AND (d.deptype = 'e' OR d.deptype = 'i' AND d.classid = 'pg_proc'::regclass)) -- PostgreSQL's own functions of a range type
), uses AS MATERIALIZED (
  SELECT d.classid, d.objid FROM pg_depend d JOIN imported i ON i.classid = d.refclassid AND i.oid = d.refobjid
), compares AS MATERIALIZED (
  SELECT EXISTS (SELECT 1 FROM imported WHERE classid = 'pg_opclass'::regclass) AS always,
    EXISTS (SELECT 1 FROM pg_cast c JOIN imported i ON i.classid = 'pg_proc'::regclass AND i.oid = c.castfunc) AS casts
)
SELECT json_agg(h.name) FROM (
 SELECT CASE prokind WHEN 'p' THEN 'procedure ' ELSE 'function ' END || format('%I.%I(%s)', nspname, proname, pg_get_function_identity_arguments(p.oid)) AS name
 FROM pg_proc p JOIN pg_namespace n ON n.oid = pronamespace WHERE p.oid >= 16384 AND NOT prosecdef
 UNION ALL SELECT kind || format('%I.%I', nspname, s.relname) FROM pg_class s JOIN pg_namespace n ON n.oid = s.relnamespace
  LEFT JOIN pg_depend w ON s.relkind = 'S' AND w.classid = 'pg_class'::regclass AND w.objid = s.oid AND w.refclassid = 'pg_class'::regclass AND w.deptype IN ('a', 'i')
  JOIN pg_class c ON c.oid = coalesce(w.refobjid, s.oid), compares, unnest(ARRAY['table ', 'sequence ']) kind
 WHERE s.oid >= 16384 AND (c.relkind = 'S' OR (c.relkind IN ('r', 'p') AND NOT always
  AND NOT EXISTS (SELECT 1 FROM pg_rewrite WHERE ev_class = c.oid)
  AND NOT EXISTS (SELECT 1 FROM uses WHERE (classid = 'pg_class'::regclass AND (objid = c.oid OR objid IN (SELECT indexrelid FROM pg_index WHERE indrelid = c.oid)))
    OR (classid = 'pg_statistic_ext'::regclass AND objid IN (SELECT oid FROM pg_statistic_ext WHERE stxrelid = c.oid)))
  AND NOT (casts AND EXISTS (SELECT 1 FROM pg_constraint WHERE contype = 'f' AND c.oid IN (conrelid, confrelid)))
  AND NOT (EXISTS (SELECT 1 FROM pg_constraint WHERE contype = 'f' AND conrelid = c.oid AND (confdeltype IN ('c', 'n', 'd') OR confupdtype IN ('c', 'n', 'd')))
    AND EXISTS (SELECT 1 FROM (SELECT c.oid AS relid UNION SELECT relid FROM pg_partition_tree(c.oid)) m WHERE EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = m.relid AND NOT tgisinternal)
      OR EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conrelid = m.relid AND k.contype = 'c' AND (pg_get_expr(k.conbin, k.conrelid) ~ '[[:alnum:]_"][(]'
        OR EXISTS (SELECT 1 FROM uses WHERE classid = 'pg_constraint'::regclass AND objid = k.oid)))
      OR EXISTS (SELECT 1 FROM pg_attrdef a JOIN uses ON classid = 'pg_attrdef'::regclass AND objid = a.oid WHERE a.adrelid = m.relid)
      OR EXISTS (SELECT 1 FROM pg_attrdef a JOIN pg_constraint f ON f.conrelid = c.oid AND f.contype = 'f' AND 'd' IN (f.confdeltype, f.confupdtype)
        WHERE a.adrelid = m.relid AND a.adnum = ANY (f.conkey) AND pg_get_expr(a.adbin, a.adrelid) ~ '[[:alnum:]_"][(]')))))) h`

// rightsChange is what an import could not leave as it was on the source.
type rightsChange struct {
	Owner    string   // of the database; empty if it can do everything anyway
	Given    []string // superusers' objects that it can do everything with now
	Schemas  []string // of such objects, which it may use for that reason alone
	Withheld []string // "table (role)": REFERENCES and TRIGGER on superusers' tables
}

// handOver gives everything role owns to its final owners and applies the grants
// of the dump. What could run imported code with the rights of a privileged role goes to
// databaseOwnerRole instead, and change says so. Everything else keeps its owner, because
// whoever owns the database would get rights over it that it did not have.
func (e *engine) handOver(ctx context.Context, conn ConnInfo, database, role, publicOwner string, p *restorePlan, change *rightsChange) error {
	privileged, err := e.privilegedRoles(ctx, conn, database)
	if err != nil {
		return err
	}
	hasCode, err := e.psqlScalar(ctx, conn, database, importedCode+core.QuoteLiteral(role))
	if err != nil {
		return err
	}
	keeps := map[string]bool{}
	if hasCode == "t" {
		out, err := e.psqlScalar(ctx, conn, database, harmless)
		if err != nil {
			return err
		}
		var keep []string
		if out != "" {
			if err := json.Unmarshal([]byte(out), &keep); err != nil {
				return core.InternalError("malformed object list").Wrap(err)
			}
		}
		for _, o := range keep {
			keeps[renderTokens(tokenizeStatement(o))] = true
		}
	}
	dbOwner, err := e.DatabaseOwner(ctx, conn, database)
	if err != nil {
		return err
	}
	var stmts []string
	if publicOwner != "" {
		owner := publicOwner
		if p.publicOwner != "" {
			owner = p.publicOwner
		}
		stmts = append(stmts, "ALTER SCHEMA public OWNER TO "+core.QuoteIdent(owner))
	}
	for _, o := range p.owners {
		owner := o.role
		if hasCode == "t" && privileged[owner] && !lendsNothing.MatchString(o.object) && !keeps[o.object] {
			owner = databaseOwnerRole
			if change != nil && !privileged[dbOwner] {
				change.Owner, change.Given = dbOwner, append(change.Given, o.object)
			}
		}
		stmts = append(stmts, "ALTER "+o.object+" OWNER TO "+core.QuoteIdent(owner))
	}
	rest := core.QuoteIdent(dbOwner)
	if hasCode == "t" && privileged[dbOwner] {
		rest = core.QuoteIdent(databaseOwnerRole)
	}
	after := append([]string{fmt.Sprintf("REASSIGN OWNED BY %s TO %s", role, rest)}, p.grants...)
	after = append(after, p.defaultACLs...)
	extensions := make([]string, len(p.extensions))
	for i, x := range p.extensions {
		extensions[i] = x.name
	}
	if err := e.runScript(ctx, conn, database, []string{handOverSQL(role, rest, change != nil, extensions, stmts, after)}, false); err != nil {
		return carryStderr(core.ExecError("handing the restored objects in %s to their owners failed", core.QuoteIdent(database)), err).Wrap(err)
	}
	return nil
}

// withholdRights takes back two rights that the grants of a whole-server import gave on a
// privileged role's tables, REFERENCES and TRIGGER: foreign keys and cascades run casts and
// triggers with the rights of the table's owner.
func (e *engine) withholdRights(ctx context.Context, conn ConnInfo, database string, change *rightsChange) error {
	privileged, err := e.privilegedRoles(ctx, conn, database)
	if err != nil {
		return err
	}
	owners := make([]string, 0, len(privileged))
	for n := range privileged {
		owners = append(owners, core.QuoteLiteral(n))
	}
	sort.Strings(owners)
	out, err := e.psqlScalar(ctx, conn, database, fmt.Sprintf(`WITH a AS (
  SELECT c.oid::regclass::text AS rel, c.relowner AS owner, x.* FROM pg_class c, aclexplode(c.relacl) x WHERE c.oid >= 16384 AND c.relkind <> 'S'
  UNION SELECT c.oid::regclass::text, c.relowner, x.* FROM pg_class c JOIN pg_attribute t ON t.attrelid = c.oid, aclexplode(t.attacl) x WHERE c.oid >= 16384
  UNION SELECT NULL, d.defaclrole, x.* FROM pg_default_acl d, aclexplode(d.defaclacl) x WHERE d.defaclobjtype = 'r'
), b AS (
  SELECT DISTINCT rel, owner, privilege_type AS priv, CASE WHEN grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(grantee)) END AS who FROM a
  WHERE grantee <> owner AND privilege_type IN ('REFERENCES', 'TRIGGER')
    AND pg_get_userbyid(owner) = ANY (ARRAY[%s]::name[]) AND NOT EXISTS (SELECT 1 FROM pg_roles r WHERE r.oid = grantee AND rolsuper)
) SELECT json_build_object(
  'run', (SELECT json_agg(DISTINCT s) FROM (SELECT format('REVOKE %%s ON %%s FROM %%s CASCADE', priv, rel, who) AS s FROM b WHERE rel IS NOT NULL
    UNION ALL SELECT format('ALTER DEFAULT PRIVILEGES FOR ROLE %%I%%s REVOKE %%s ON TABLES FROM %%s CASCADE', pg_get_userbyid(owner),
      ' IN SCHEMA ' || quote_ident(nspname), priv, who) FROM b JOIN pg_default_acl d ON d.defaclrole = owner AND d.defaclobjtype = 'r'
      LEFT JOIN pg_namespace n ON n.oid = d.defaclnamespace WHERE rel IS NULL) q),
  'withheld', (SELECT json_agg(DISTINCT coalesce(rel, 'new tables of ' || quote_ident(pg_get_userbyid(owner))) || ' (' || who || ')') FROM b),
  'schemas', (SELECT json_agg('schema ' || quote_ident(nspname) ORDER BY nspname) FROM pg_namespace n JOIN pg_database d ON datname = current_database(), aclexplode(nspacl) x
    WHERE x.grantee = '%s'::regrole AND x.privilege_type = 'USAGE' AND nspowner <> x.grantee AND NOT EXISTS (
      SELECT 1 FROM aclexplode(nspacl) y WHERE y.privilege_type = 'USAGE' AND y.grantee <> x.grantee AND (y.grantee = 0 OR pg_has_role(datdba, y.grantee, 'USAGE')))))`,
		strings.Join(owners, ", "), databaseOwnerRole))
	if err != nil {
		return err
	}
	var found struct{ Run, Withheld, Schemas []string }
	if err := json.Unmarshal([]byte(out), &found); err != nil {
		return core.InternalError("malformed rights list").Wrap(err)
	}
	if change != nil {
		change.Withheld, change.Schemas = found.Withheld, found.Schemas
	}
	if len(found.Run) == 0 {
		return nil
	}
	if err := e.runScript(ctx, conn, database, found.Run, true); err != nil {
		return carryStderr(core.ExecError("taking back rights in %s that the source did not give failed", core.QuoteIdent(database)), err).Wrap(err)
	}
	return nil
}

// foreignObjects lists owner and grants of every object outside role's hands, so
// that a dump naming something it did not create is noticed.
const foreignObjects = `SELECT * FROM (
   SELECT 'pg_class'::regclass AS classid, c.oid AS objid, relowner AS owner, concat(relacl::text, (SELECT string_agg(attname || attacl::text, ',' ORDER BY attnum)
     FROM pg_attribute WHERE attrelid = c.oid AND attacl IS NOT NULL)) AS acl FROM pg_class c
   UNION ALL SELECT 'pg_proc'::regclass, oid, proowner, proacl::text FROM pg_proc
   UNION ALL SELECT 'pg_type'::regclass, oid, typowner, typacl::text FROM pg_type
   UNION ALL SELECT 'pg_namespace'::regclass, oid, nspowner, nspacl::text FROM pg_namespace
   UNION ALL SELECT 'pg_largeobject'::regclass, oid, lomowner, lomacl::text FROM pg_largeobject_metadata
   UNION ALL SELECT 'pg_operator'::regclass, oid, oprowner, NULL FROM pg_operator
   UNION ALL SELECT 'pg_collation'::regclass, oid, collowner, NULL FROM pg_collation
   UNION ALL SELECT 'pg_conversion'::regclass, oid, conowner, NULL FROM pg_conversion
   UNION ALL SELECT 'pg_statistic_ext'::regclass, oid, stxowner, NULL FROM pg_statistic_ext
   UNION ALL SELECT 'pg_publication'::regclass, oid, pubowner, NULL FROM pg_publication
   UNION ALL SELECT 'pg_ts_dict'::regclass, oid, dictowner, NULL FROM pg_ts_dict
   UNION ALL SELECT 'pg_ts_config'::regclass, oid, cfgowner, NULL FROM pg_ts_config) o`

// handOverSQL builds the block that hands objects over. The statements reach it
// as strings and run one by one, so psql never interprets them. It commits as it
// goes, because changing thousands of owners at once would need more locks than a
// server has; a failure undoes the import as a whole anyway.
//
// Its last part needs the final owners and grants. Views that went to
// databaseOwnerRole read tables with that role's rights, which are none of its
// own; it gets the rights the owner of the database has already, so nobody can
// do more than before. A view that would still read less than on the source stops
// the import. Foreign keys need a right to use the schemas of their tables, which the
// owner of the database gets too if it didn't have it; named says that the import will tell.
func handOverSQL(role, rest string, named bool, extensions, owners, after []string) string {
	list := func(in []string) string {
		quoted := make([]string, len(in))
		for i, s := range in {
			quoted[i] = core.QuoteLiteral(s)
		}
		return "ARRAY[" + strings.Join(quoted, ",\n") + "]::text[]"
	}
	body := `
DECLARE
  s text; r oid; o oid; n int := 0; later text[] := '{}';
  dbo oid := to_regrole('` + databaseOwnerRole + `')::oid; dbowner oid;
BEGIN
  PERFORM pg_catalog.set_config('search_path', 'pg_catalog, pg_temp', false);
  SELECT oid INTO r FROM pg_roles WHERE rolname = ` + core.QuoteLiteral(role) + `;
  CREATE TEMP TABLE handover_before AS ` + foreignObjects + ` WHERE owner <> r;
  FOREACH s IN ARRAY ` + list(owners) + ` LOOP
    BEGIN
      EXECUTE s;
    EXCEPTION WHEN feature_not_supported THEN
      later := later || s; -- a sequence of a table that has not changed hands yet
    END;
    n := n + 1;
    IF n % 200 = 0 THEN COMMIT; END IF;
  END LOOP;
  FOREACH s IN ARRAY later LOOP
    EXECUTE s;
  END LOOP;
  -- Before PostgreSQL 17 a multirange type doesn't follow its range type.
  FOR s IN SELECT format('ALTER TYPE %s OWNER TO %I', m.oid::regtype, pg_get_userbyid(t.typowner)) FROM pg_range
      JOIN pg_type t ON t.oid = rngtypid JOIN pg_type m ON m.oid = rngmultitypid WHERE m.typowner = r AND t.typowner <> r LOOP
    EXECUTE s;
  END LOOP;
  COMMIT;
  FOR o IN SELECT c.oid FROM pg_class c WHERE c.relowner = r AND c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S')
    AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND c.relkind = 'S'
      AND d.refclassid = 'pg_class'::regclass AND d.deptype IN ('a', 'i')) LOOP
    EXECUTE format('ALTER TABLE %s OWNER TO ` + strings.ReplaceAll(strings.ReplaceAll(rest, "%", "%%"), "'", "''") + `', o::regclass);
    n := n + 1;
    IF n % 200 = 0 THEN COMMIT; END IF;
  END LOOP;
  COMMIT;
  FOREACH s IN ARRAY ` + list(after) + ` LOOP
    EXECUTE s;
    n := n + 1;
    IF n % 200 = 0 THEN COMMIT; END IF;
  END LOOP;
  IF EXISTS (SELECT 1 FROM pg_temp.handover_before b JOIN (` + foreignObjects + `) a ON a.classid = b.classid AND a.objid = b.objid
      WHERE a.owner <> b.owner OR (a.acl IS DISTINCT FROM b.acl AND NOT EXISTS (
        SELECT 1 FROM pg_depend d JOIN pg_extension x ON x.oid = d.refobjid WHERE d.classid = a.classid AND d.objid = a.objid
          AND d.deptype = 'e' AND d.refclassid = 'pg_extension'::regclass AND x.extname = ANY (` + list(extensions) + `)))) THEN
    RAISE EXCEPTION 'the dump names an owner or a grant for an object it did not create';
  END IF;

  SELECT datdba INTO dbowner FROM pg_database WHERE datname = current_database();
  FOR s IN SELECT format('GRANT USAGE ON SCHEMA %I TO ` + databaseOwnerRole + `', nspname) FROM pg_namespace g
      WHERE nspname !~ '^pg_' AND (` + strconv.FormatBool(named) + ` OR has_schema_privilege(dbowner, g.oid, 'USAGE')) AND NOT has_schema_privilege(dbo, g.oid, 'USAGE')
        AND EXISTS (SELECT 1 FROM pg_class c WHERE c.relnamespace = g.oid AND c.relowner = dbo AND ` + newRelation + `) LOOP
    EXECUTE s;
  END LOOP;
  CREATE TEMP TABLE handover_reads AS SELECT DISTINCT c.oid AS view, t.oid AS rel, t.relrowsecurity AND t.relowner <> dbo AS filtered
    FROM pg_class c JOIN pg_rewrite w ON w.ev_class = c.oid
      JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = w.oid AND d.refclassid = 'pg_class'::regclass
      JOIN pg_class t ON t.oid = d.refobjid AND t.oid <> c.oid AND t.relkind IN ('r', 'p', 'v', 'm', 'f')
    WHERE c.relkind IN ('v', 'm') AND c.relowner = dbo AND ` + newRelation + `
      AND NOT EXISTS (SELECT 1 FROM pg_options_to_table(c.reloptions) WHERE option_name = 'security_invoker' AND option_value::boolean);
  FOR s IN SELECT DISTINCT format('GRANT %s ON %s TO ` + databaseOwnerRole + `', priv, rel::regclass)
      FROM pg_temp.handover_reads, unnest(ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE']) priv
      WHERE rel >= 16384 AND has_table_privilege(dbowner, rel, priv) AND NOT has_table_privilege(dbo, rel, priv) LOOP
    EXECUTE s;
    n := n + 1;
    IF n % 200 = 0 THEN COMMIT; END IF;
  END LOOP;
  SELECT string_agg(format('%s (reads %s)', view::regclass, rel::regclass), ', ' ORDER BY view::regclass::text, rel::regclass::text) INTO s
    FROM pg_temp.handover_reads WHERE filtered OR NOT has_table_privilege(dbo, rel, 'SELECT');
  IF s IS NOT NULL THEN
    RAISE EXCEPTION 'views owned by a superuser on the source would show fewer rows or none here: %. Give each to a role that may read its tables, or import again as a trusted source', s;
  END IF;
  COMMIT;
END `
	tag := "$handover$"
	for strings.Contains(body, tag) {
		tag = "$x" + tag[1:]
	}
	return "DO " + tag + body + tag
}

// newRelation is true for a pg_class row c the import created.
const newRelation = `NOT EXISTS (SELECT 1 FROM pg_temp.handover_before b WHERE b.classid = 'pg_class'::regclass AND b.objid = c.oid)`

// databaseFacts is what CREATE DATABASE and ALTER DATABASE need to make a copy
// of a source database's outside.
type databaseSettings struct {
	Role   string // empty: for every role
	Config []string
}

type databaseFacts struct {
	Encoding   string
	Owner      string
	Tablespace string
	Comment    string
	HasACL     bool
	ACL        []struct {
		Grantee, Privilege string
		Grantable          bool
	}
	Granted  []string // roles with rights inside the database, besides the owners
	Owners   []string // roles that own something in it, besides its owner and superusers
	Defaults bool     // there are default privileges in it
	Settings []databaseSettings
	DB       struct {
		Provider  string `json:"datlocprovider"`
		Collate   string `json:"datcollate"`
		Ctype     string `json:"datctype"`
		Locale    string `json:"datlocale"`
		ICULocale string `json:"daticulocale"`
		ICURules  string `json:"daticurules"`
		Limit     int    `json:"datconnlimit"`
		Template  bool   `json:"datistemplate"`
	}
}

// DatabaseInfo names databaseFacts outside this package.
type DatabaseInfo = databaseFacts

// readDatabaseFacts reads them from the live source, so that the database can be
// created by statements of our own instead of those in the dump.
func (e *engine) readDatabaseFacts(ctx context.Context, conn ConnInfo, via, name string) (*databaseFacts, error) {
	out, err := e.psqlScalar(ctx, conn, via, `SELECT json_build_object('db', row_to_json(d),
 'encoding', pg_encoding_to_char(d.encoding), 'owner', pg_get_userbyid(d.datdba),
 'tablespace', (SELECT spcname FROM pg_tablespace t WHERE t.oid = d.dattablespace),
 'comment', shobj_description(d.oid, 'pg_database'), 'hasacl', d.datacl IS NOT NULL,
 'owners', (SELECT json_agg(DISTINCT r.rolname) FROM pg_shdepend a JOIN pg_roles r ON r.oid = a.refobjid WHERE a.dbid = d.oid AND a.deptype = 'o' AND a.refclassid = 'pg_authid'::regclass
   AND r.oid <> d.datdba AND NOT r.rolsuper),
 'granted', (SELECT json_agg(DISTINCT pg_get_userbyid(a.refobjid)) FROM pg_shdepend a WHERE a.dbid = d.oid AND a.deptype = 'a' AND a.refclassid = 'pg_authid'::regclass),
 'defaults', EXISTS (SELECT FROM pg_shdepend a WHERE a.dbid = d.oid AND a.classid = 'pg_default_acl'::regclass),
 'acl', (SELECT json_agg(json_build_object('grantee', CASE WHEN a.grantee = 0 THEN '' ELSE pg_get_userbyid(a.grantee) END,
   'privilege', a.privilege_type, 'grantable', a.is_grantable)) FROM aclexplode(d.datacl) a),
 'settings', (SELECT json_agg(json_build_object('role', CASE WHEN s.setrole = 0 THEN '' ELSE pg_get_userbyid(s.setrole) END,
   'config', s.setconfig) ORDER BY s.setrole) FROM pg_db_role_setting s WHERE s.setdatabase = d.oid))
 FROM pg_database d WHERE datname = `+core.QuoteLiteral(name))
	if err != nil {
		return nil, err
	}
	var f databaseFacts
	if err := json.Unmarshal([]byte(out), &f); err != nil {
		return nil, core.InternalError("malformed description of database %s", core.QuoteIdent(name)).Wrap(err)
	}
	return &f, nil
}

// createLike creates a database with the encoding and locale of a source, or a
// plain one without facts. Scratch databases get no owner and no tablespace.
func (e *engine) createLike(ctx context.Context, f *databaseFacts, conn ConnInfo, name string, scratch bool) error {
	if f == nil {
		return e.CreateDatabase(ctx, conn, name, "")
	}
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return err
	}
	sql := "CREATE DATABASE " + core.QuoteIdent(name) + " TEMPLATE template0"
	add := func(key, value string) {
		if value != "" {
			sql += " " + key + " " + core.QuoteLiteral(value)
		}
	}
	add("ENCODING", f.Encoding)
	add("LC_COLLATE", f.DB.Collate)
	add("LC_CTYPE", f.DB.Ctype)
	switch f.DB.Provider {
	case "i":
		sql += " LOCALE_PROVIDER icu"
		add("ICU_LOCALE", f.DB.Locale+f.DB.ICULocale)
		add("ICU_RULES", f.DB.ICURules)
	case "b":
		sql += " LOCALE_PROVIDER builtin"
		add("BUILTIN_LOCALE", f.DB.Locale)
	default:
		sql += " LOCALE_PROVIDER libc"
	}
	if !scratch {
		if f.Owner != "" {
			sql += " OWNER " + core.QuoteIdent(f.Owner)
		}
		if f.Tablespace != "" && f.Tablespace != "pg_default" {
			sql += " TABLESPACE " + core.QuoteIdent(f.Tablespace)
		}
	}
	sql += shutAtFirst(name)
	_, err := e.psql(ctx, conn, "postgres", sql)
	return err
}

// settingModules names the module that defines the settings with a prefix, where
// that is one indiepg installs. Once it is loaded PostgreSQL knows its settings.
var settingModules = map[string]string{"pg_trgm": "pg_trgm", "hnsw": "vector", "ivfflat": "vector", "plpgsql": "plpgsql"}

// moduleOnlySettings are prefixes of modules that come without an extension of
// that name, so the server does not reveal them as long as they are not loaded.
var moduleOnlySettings = map[string]bool{"auto_explain": true, "auth_delay": true, "basic_archive": true,
	"basebackup_to_shell": true, "sepgsql": true, "plperl": true, "pltcl": true, "cron": true}

// appSetting reports whether name is an application's own setting, which has no
// meaning to PostgreSQL or to any module of this server.
func (e *engine) appSetting(ctx context.Context, conn ConnInfo, name string) (bool, error) {
	prefix, _, dotted := strings.Cut(strings.ToLower(name), ".")
	if !dotted || settingModules[prefix] != "" || moduleOnlySettings[prefix] {
		return false, nil
	}
	out, err := e.psqlScalar(ctx, conn, "postgres", fmt.Sprintf(`SELECT count(*) FROM (SELECT FROM pg_catalog.pg_settings WHERE lower(name) = lower(%s)
 UNION ALL SELECT FROM pg_catalog.pg_available_extensions WHERE name = %s) known`, core.QuoteLiteral(name), core.QuoteLiteral(prefix)))
	return out == "0", err
}

// applyDatabaseFacts copies settings, grants and comment. PostgreSQL
// itself decides which settings are harmless: each one has to be allowed for the
// temporary role as owner of the database.
func (e *engine) applyDatabaseFacts(ctx context.Context, conn ConnInfo, database, role string, f *databaseFacts, opts RestoreOpts) error {
	db, scratch := core.QuoteIdent(database), opts.scratch
	owner, err := e.DatabaseOwner(ctx, conn, database)
	if err != nil {
		return err
	}
	stmts := []string{"ALTER DATABASE " + db + " OWNER TO " + role}
	settings := append([]databaseSettings{}, f.Settings...)
	// The database's own settings last: trying out those of a role overwrites them.
	sort.SliceStable(settings, func(i, j int) bool { return settings[i].Role != "" && settings[j].Role == "" })
	for _, s := range settings {
		for _, c := range s.Config {
			name, value, _ := strings.Cut(c, "=")
			quoted := quoteSetting(name)
			own, err := e.appSetting(ctx, conn, name)
			if err != nil {
				return err
			}
			prefix, _, _ := strings.Cut(strings.ToLower(name), ".")
			if module := settingModules[prefix]; module != "" {
				stmts = append(stmts, "LOAD "+core.QuoteLiteral(module))
			}
			if !own {
				stmts = append(stmts, "SET LOCAL ROLE "+role)
			}
			// Taken over from the session, because some settings are lists whose
			// quoting would be lost in a literal.
			stmts = append(stmts, fmt.Sprintf("DO $r$ BEGIN PERFORM pg_catalog.set_config(%s, %s, true); END $r$", core.QuoteLiteral(name), core.QuoteLiteral(value)),
				"ALTER DATABASE "+db+" SET "+quoted+" FROM CURRENT", "RESET ROLE")
			if s.Role != "" {
				stmts = append(stmts, "ALTER DATABASE "+db+" RESET "+quoted)
				if !scratch {
					stmts = append(stmts, "ALTER ROLE "+core.QuoteIdent(s.Role)+" IN DATABASE "+db+" SET "+quoted+" FROM CURRENT")
				}
			}
			stmts = append(stmts, "SET LOCAL search_path = pg_catalog, pg_temp")
		}
	}
	stmts = append(stmts, "ALTER DATABASE "+db+" OWNER TO "+core.QuoteIdent(owner))
	if !scratch && opts.Opening != nil {
		// Taking the ownership back brought along the right to connect that the temporary
		// role had. The database stays closed until it is verified.
		stmts = append(stmts, "REVOKE CONNECT ON DATABASE "+db+" FROM "+core.QuoteIdent(owner))
		var access []string
		if !f.HasACL {
			access = openToAll(database, owner)
		}
		*opts.Opening = append(access, databaseAccess(database, owner, f)...)
	}
	return e.runScript(ctx, conn, "postgres", stmts, true)
}

// databaseAccess builds who may use the database and its comment. The connection limit
// comes last of all, see LimitConnections: temporary logins still have to get in.
func databaseAccess(database, owner string, f *databaseFacts) []string {
	db := core.QuoteIdent(database)
	var stmts []string
	if f.HasACL {
		stmts = append(stmts, fmt.Sprintf("REVOKE ALL ON DATABASE %s FROM PUBLIC, %s", db, core.QuoteIdent(owner)))
	}
	for _, a := range f.ACL {
		grantee, option := "PUBLIC", ""
		if a.Grantee != "" {
			grantee = core.QuoteIdent(a.Grantee)
		}
		if a.Grantable {
			option = " WITH GRANT OPTION"
		}
		if a.Privilege != "CREATE" && a.Privilege != "TEMPORARY" && a.Privilege != "CONNECT" {
			continue
		}
		stmts = append(stmts, fmt.Sprintf("GRANT %s ON DATABASE %s TO %s%s", a.Privilege, db, grantee, option))
	}
	if f.Comment != "" {
		stmts = append(stmts, "COMMENT ON DATABASE "+db+" IS "+core.QuoteLiteral(f.Comment))
	}
	if f.DB.Template {
		stmts = append(stmts, "ALTER DATABASE "+db+" IS_TEMPLATE true")
	}
	return stmts
}

// quoteSetting quotes a setting name, whose parts are separated by dots.
func quoteSetting(name string) string {
	parts := strings.Split(name, ".")
	for i := range parts {
		parts[i] = core.QuoteIdent(parts[i])
	}
	return strings.Join(parts, ".")
}

// scriptHeader opens every script. A database can come with settings of its
// owner; none of them may change what our statements mean or whether they run.
var scriptHeader = []string{
	pinEncodingSQL,
	"SET standard_conforming_strings = on",
	"SET search_path = pg_catalog, pg_temp",
	"SET default_transaction_read_only = off",
	"SET statement_timeout = 0",
}

// runScript runs statements this file built after scriptHeader, in one
// transaction unless they commit by themselves. They travel on stdin, so their
// number is not limited by argv.
func (e *engine) runScript(ctx context.Context, conn ConnInfo, database string, stmts []string, atomic bool) error {
	connArgs, asUser, env, _ := conn.connArgs()
	args := append(append([]string{}, connArgs...), "-v", "ON_ERROR_STOP=1", "-tAqX", "-d", dbArg(database), "-f", "-")
	if atomic {
		args = append(args, "--single-transaction")
	}
	script := strings.Join(append(append([]string{}, scriptHeader...), stmts...), ";\n") + ";\n"
	if atomic {
		script = "SET TRANSACTION READ WRITE;\n" + script
	}
	res, err := e.runner.Run(ctx, exec.RunSpec{Name: "psql", AsUser: asUser, Args: args, Env: env, Stdin: script, Sensitive: true})
	if err != nil {
		return core.ExecError("psql failed against %s", conn.Redacted()).
			WithDetail("stderr", SanitizeRestoreStderr(e.scrubText(conn, res.Stderr))).Wrap(err)
	}
	return nil
}

// dropRestoreRole removes the temporary role with everything it still owns, in
// every database where it left something. The schema public goes back to the role
// noted in its comment, or to databaseOwnerRole when that one is gone. A role
// without that comment is not ours.
func (e *engine) dropRestoreRole(ctx context.Context, conn ConnInfo, role string) error {
	if !restoreRoleRE.MatchString(role) {
		return core.InternalError("not a temporary restore role: %q", role)
	}
	out, err := e.psqlScalar(ctx, conn, "postgres", `SELECT json_build_object('exists', count(r.oid) > 0, 'comment', min(shobj_description(r.oid, 'pg_authid')), 'dbs', coalesce((
 SELECT json_agg(DISTINCT d.datname) FROM pg_shdepend s JOIN pg_database d ON d.oid = s.dbid OR (s.classid = 'pg_database'::regclass AND d.oid = s.objid)
 WHERE s.refobjid = min(r.oid::text)::oid AND s.refclassid = 'pg_authid'::regclass AND d.datallowconn), '[]'::json))
 FROM pg_roles r WHERE r.rolname = `+core.QuoteLiteral(role))
	if err != nil {
		return err
	}
	var left struct {
		Exists  bool     `json:"exists"`
		Comment string   `json:"comment"`
		DBs     []string `json:"dbs"`
	}
	if err := json.Unmarshal([]byte(out), &left); err != nil {
		return core.InternalError("malformed role state").Wrap(err)
	}
	if !left.Exists {
		return nil
	}
	publicOwner, ours := strings.CutPrefix(left.Comment, tempMark)
	if !ours {
		return core.ValidationError("the role %s has the name of a temporary role but was not made by an import; it was left alone", role)
	}
	if _, err := strconv.ParseUint(publicOwner, 10, 32); err != nil {
		publicOwner = "0" // no role has it
	}
	if err := e.runScript(ctx, conn, "postgres", []string{"ALTER ROLE " + role + " NOLOGIN",
		"DO $r$ BEGIN PERFORM pg_catalog.pg_terminate_backend(pid, 5000) FROM pg_catalog.pg_stat_activity WHERE usename = " + core.QuoteLiteral(role) + "; END $r$"}, true); err != nil {
		return err
	}
	for _, db := range left.DBs {
		if err := e.runScript(ctx, conn, db, []string{
			"DO $r$ BEGIN IF EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'public' AND pg_get_userbyid(nspowner) = " + core.QuoteLiteral(role) +
				") THEN EXECUTE format('ALTER SCHEMA public OWNER TO %I', coalesce((SELECT rolname FROM pg_roles WHERE oid = " + publicOwner +
				" AND rolname !~ " + core.QuoteLiteral(restoreRoleRE.String()) + "), '" + databaseOwnerRole + "')); END IF; END $r$",
			"DROP OWNED BY " + role + " CASCADE"}, true); err != nil {
			return err
		}
	}
	return e.runScript(ctx, conn, "postgres", []string{"DROP OWNED BY " + role, "DROP ROLE IF EXISTS " + role}, true)
}

// CleanupRestores removes the temporary roles and scratch databases an
// interrupted import left behind: those with a name and a comment only indiepg
// gives them. What just looks like one is left alone.
func (e *engine) CleanupRestores(ctx context.Context, conn ConnInfo) error {
	out, err := e.psqlScalar(ctx, conn, "postgres", fmt.Sprintf(`SELECT json_build_object(
 'dbs', coalesce((SELECT json_agg(datname) FROM pg_database
    WHERE starts_with(datname::text, '%s') AND starts_with(shobj_description(oid, 'pg_database'), %s)), '[]'::json),
 'roles', coalesce((SELECT json_agg(rolname) FROM pg_roles
    WHERE starts_with(rolname::text, '%s') AND starts_with(shobj_description(oid, 'pg_authid'), %[2]s)), '[]'::json))`,
		checkDBPrefix, core.QuoteLiteral(tempMark), restoreRolePrefix))
	if err != nil {
		return err
	}
	var left struct{ DBs, Roles []string }
	if err := json.Unmarshal([]byte(out), &left); err != nil {
		return core.InternalError("malformed list of leftovers").Wrap(err)
	}
	for _, db := range left.DBs {
		if _, live := liveRestores.Load(db); !live && checkDBRE.MatchString(db) {
			if err := e.DropDatabase(ctx, conn, db); err != nil {
				return err
			}
		}
	}
	for _, role := range left.Roles {
		if _, live := liveRestores.Load(role); !live && restoreRoleRE.MatchString(role) {
			if err := e.dropRestoreRole(ctx, conn, role); err != nil {
				return err
			}
		}
	}
	return nil
}
