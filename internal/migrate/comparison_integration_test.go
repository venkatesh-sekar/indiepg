//go:build integration

package migrate

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// The comparison doesn't know what an import handles. It reads every catalog PostgreSQL
// has, turns each reference to another object into that object's name, and compares row
// by row, so a kind of object nobody thought of shows up too.

// Catalogs that hold nothing an app made.
var notCompared = map[string]string{
	"pg_statistic":          "planner statistics, gathered again by autovacuum",
	"pg_statistic_ext_data": "planner statistics",
	"pg_init_privs":         "what initdb and extensions set; rights are compared where they are",
	"pg_subscription_rel":   "state of a running replication",
	"pg_largeobject":        "compared as content",
	"pg_replication_origin": "state of a running replication",
	"pg_shdepend":           "follows from owners and rights",
	"pg_depend":             "follows from the definitions, except what is asked for below",
	"pg_partitioned_table":  "in the definition of the table",
	"pg_ts_template":        "needs C code",
	"pg_ts_parser":          "needs C code",
}

// Columns that are numbers of this server or bookkeeping, or that a definition shows.
var skippedColumns = regexp.MustCompile(`^(\w+\.oid|pg_class\.(relfilenode|relpages|reltuples|relallvisible|relallfrozen|relfrozenxid|relminmxid|reltoastrelid|relhas\w+|relnatts|relpartbound)` +
	`|pg_attribute\.(attnum|attcacheoff|attmissingval|atthasmissing|atthasdef)|pg_attrdef\.adnum|pg_index\.(indkey|indcheckxmin|indclass|indcollation|indoption)|pg_enum\.enumsortorder` +
	`|pg_trigger\.(tgattr|tgname|tgargs)|pg_constraint\.(conkey|confkey|conname|confdelsetcols)|pg_statistic_ext\.stxkeys|pg_publication_rel\.prattrs|pg_extension\.extversion|pg_proc\.(prosrc|proargdefaults)|pg_(description|seclabel)\.objs?u?b?o?id)$`)

// How a row without an object of its own is named, and which rows count.
var rowNames = map[string][2]string{
	"pg_attribute":     {`#pg_class:attrelid# || ' column ' || quote_ident(t.attname)`, `t.attnum > 0 AND NOT t.attisdropped AND t.attrelid >= 16384 AND t.attrelid NOT IN (SELECT oid FROM pg_class WHERE relkind = 't' OR relnamespace = 'pg_toast'::regnamespace)`},
	"pg_index":         {`#pg_class:indexrelid#`, `t.indexrelid >= 16384 AND t.indrelid NOT IN (SELECT oid FROM pg_class WHERE relkind = 't')`},
	"pg_aggregate":     {`#pg_proc:aggfnoid::oid#`, `t.aggfnoid::oid >= 16384`},
	"pg_sequence":      {`#pg_class:seqrelid#`, `true`},
	"pg_inherits":      {`#pg_class:inhrelid# || ' from ' || #pg_class:inhparent#`, `true`},
	"pg_range":         {`#pg_type:rngtypid#`, `t.rngtypid >= 16384`},
	"pg_foreign_table": {`#pg_class:ftrelid#`, `true`},
	"pg_ts_config_map": {`#pg_ts_config:mapcfg# || ' ' || t.maptokentype || ' ' || t.mapseqno`, `t.mapcfg >= 16384`},
	"pg_enum":          {`#pg_type:enumtypid# || ' ' || quote_literal(t.enumlabel)`, `true`},
	"pg_description":   {`(SELECT type || ' ' || identity FROM pg_identify_object(t.classoid, t.objoid, t.objsubid))`, `t.objoid >= 16384 OR t.objoid = 2200`},
	"pg_seclabel":      {`(SELECT type || ' ' || identity FROM pg_identify_object(t.classoid, t.objoid, t.objsubid))`, `true`},
	"pg_trigger":       {`#pg_class:tgrelid# || ' ' || CASE WHEN t.tgisinternal THEN 'constraint ' || (SELECT conname FROM pg_constraint WHERE oid = t.tgconstraint) || ' ' || t.tgtype ELSE t.tgname END`, `true`},
	"pg_class":         {`#pg_class:oid#`, `t.oid >= 16384 AND t.relkind <> 't' AND t.relnamespace <> 'pg_toast'::regnamespace`},
	"pg_language":      {`t.lanname`, `t.oid >= 16384`},
	"pg_namespace":     {`#pg_namespace:oid#`, `t.oid >= 16384 AND t.nspname !~ '^pg_'`},
	"pg_default_acl": {objectName("pg_default_acl", "t.oid"), `t.defaclobjtype IN ('f', 'T') OR EXISTS (SELECT 1 FROM unnest(t.defaclacl) a
		WHERE a::text NOT LIKE 'indiepg\_readonly=%' AND NOT a = ANY (acldefault(CASE t.defaclobjtype WHEN 'S' THEN 's' ELSE t.defaclobjtype END::"char", t.defaclrole)))`},
	"pg_largeobject_metadata": {`'large object ' || t.oid`, `true`},
}

// What a definition says that no single column does.
var definitions = map[string]string{
	"pg_proc":            `CASE WHEN t.prokind IN ('f', 'p', 'w') THEN pg_get_functiondef(t.oid) END`,
	"pg_constraint":      `pg_get_constraintdef(t.oid)`,
	"pg_index":           `pg_get_indexdef(t.indexrelid)`,
	"pg_rewrite":         `CASE WHEN t.rulename <> '_RETURN' THEN pg_get_ruledef(t.oid) END`,
	"pg_class":           `CASE WHEN t.relkind IN ('v', 'm') THEN pg_get_viewdef(t.oid) WHEN t.relkind = 'p' THEN pg_get_partkeydef(t.oid) END || coalesce(pg_get_expr(t.relpartbound, t.oid), '')`,
	"pg_trigger":         `CASE WHEN NOT t.tgisinternal THEN pg_get_triggerdef(t.oid) END`,
	"pg_attrdef":         `pg_get_expr(t.adbin, t.adrelid)`,
	"pg_policy":          `concat(pg_get_expr(t.polqual, t.polrelid), ' / ', pg_get_expr(t.polwithcheck, t.polrelid))`,
	"pg_publication_rel": `concat(pg_get_expr(t.prqual, t.prrelid), ' / ', (SELECT string_agg(attname, ',' ORDER BY attname) FROM pg_attribute WHERE attrelid = t.prrelid AND attnum = ANY (t.prattrs::int2[])))`,
	"pg_statistic_ext":   `pg_get_statisticsobjdef(t.oid)`,
	"pg_attribute":       `(SELECT count(*) FROM pg_attribute b WHERE b.attrelid = t.attrelid AND b.attnum BETWEEN 1 AND t.attnum AND NOT b.attisdropped)`,
	"pg_enum":            `(SELECT count(*) FROM pg_enum b WHERE b.enumtypid = t.enumtypid AND b.enumsortorder <= t.enumsortorder)`,
}

func objectName(catalog, column string) string {
	if catalog == "pg_authid" {
		return `pg_get_userbyid(` + column + `)`
	}
	if catalog == "pg_language" { // the identity of a language has its name only
		return `(SELECT lanname::text FROM pg_language WHERE oid = ` + column + `)`
	}
	return `(SELECT type || ' ' || identity FROM pg_identify_object('pg_catalog.` + catalog + `'::regclass, ` + column + `, 0))`
}

// withDefault makes rights nobody has touched look like the same rights given by hand.
func withDefault(catalog, column, rights string) string {
	kinds := map[string][2]string{
		"pg_class.relacl":     {`CASE t.relkind WHEN 'S' THEN 's' ELSE 'r' END::"char"`, "relowner"},
		"pg_proc.proacl":      {`'f'`, "proowner"},
		"pg_type.typacl":      {`'T'`, "typowner"},
		"pg_namespace.nspacl": {`'n'`, "nspowner"},
	}
	k, ok := kinds[catalog+"."+column]
	if !ok {
		return rights
	}
	return `coalesce(` + rights + `, acldefault(` + k[0] + `, t.` + k[1] + `))`
}

// The read right of the panel itself is not something an import brings along.
const rightsOf = `(SELECT string_agg(a::text, ' ' ORDER BY a::text COLLATE "C") FROM unnest(%s) a WHERE a::text NOT LIKE 'indiepg\_readonly=%%')`

// snapshot reads one database. The keys are "catalog: object: column".
func snapshot(t *testing.T, c *pgx.Conn, columns map[string][]string) map[string]string {
	t.Helper()
	ctx := context.Background()
	execAll(t, c, `SET search_path = ''`, `SET extra_float_digits = 1`, `SET row_security = off`)
	refs := map[string][2]string{}
	for _, r := range lines(t, c, `SELECT concat_ws(' ', (SELECT relname FROM pg_class WHERE oid = fktable), fkcols[1], (SELECT relname FROM pg_class WHERE oid = pktable), pkcols[1], is_array, cardinality(fkcols))
		FROM pg_get_catalog_foreign_keys()`) {
		f := strings.Fields(r)
		kind := f[4]
		if f[5] != "1" || f[3] != "oid" {
			continue
		}
		refs[f[0]+"."+f[1]] = [2]string{f[2], kind}
	}
	got := map[string]string{}
	named := regexp.MustCompile(`#(\w+):([\w:]+)#`)
	for _, catalog := range slices.Sorted(maps.Keys(columns)) {
		name, where := objectName(catalog, "t.oid"), "t.oid >= 16384"
		if n, ok := rowNames[catalog]; ok {
			name = named.ReplaceAllStringFunc(n[0], func(m string) string {
				p := named.FindStringSubmatch(m)
				return objectName(p[1], "t."+p[2])
			})
			where = n[1]
		}
		var fields []string
		for _, col := range columns[catalog] {
			column, kind, _ := strings.Cut(col, " ")
			full := catalog + "." + column
			ref, isRef := refs[full]
			if ref[0] == "pg_class" && column == "tgconstrindid" {
				isRef = true
			}
			v := "t." + column + "::text"
			if strings.HasSuffix(column, "stattarget") { // the default is -1 before PostgreSQL 17
				v = "nullif(t." + column + ", -1)"
			}
			switch {
			case skippedColumns.MatchString(full) || kind == "pg_node_tree":
				continue
			case kind == "aclitem[]":
				v = fmt.Sprintf(rightsOf, withDefault(catalog, column, "t."+column))
				if catalog != "pg_attribute" {
					init := `(SELECT p.initprivs FROM pg_init_privs p WHERE p.classoid = t.tableoid AND p.objoid = t.oid AND p.objsubid = 0)`
					where += ` OR (t.oid < 16384 AND ` + v + ` IS DISTINCT FROM ` + fmt.Sprintf(rightsOf, withDefault(catalog, column, init)) + `)`
				}
			case kind == "text[]" && strings.HasSuffix(column, "options"):
				v = `(SELECT string_agg(o, ' ' ORDER BY o) FROM unnest(t.` + column + `) o)`
			case isRef && ref[1] == "t":
				v = `(SELECT string_agg(coalesce(` + objectName(ref[0], "x") + `, '-'), ', ' ORDER BY n) FROM unnest(t.` + column + `::oid[]) WITH ORDINALITY u(x, n))`
			case isRef:
				v = `CASE WHEN t.` + column + ` <> 0 THEN ` + objectName(ref[0], "t."+column+"::oid") + ` END`
			}
			fields = append(fields, `'`+column+`', `+v)
		}
		if d := definitions[catalog]; d != "" {
			if catalog == "pg_class" { // those of the information schema are not the app's
				d = `CASE WHEN t.oid >= 16384 THEN ` + d + ` END`
			}
			fields = append(fields, `'definition', `+d)
		}
		sql := `SELECT ` + name + `, json_strip_nulls(json_build_object(` + strings.Join(fields, ", ") + `))::text FROM pg_catalog.` + catalog + ` t WHERE ` + where
		rows, err := c.Query(ctx, sql)
		require.NoError(t, err, sql)
		for rows.Next() {
			var object *string
			var data string
			require.NoError(t, rows.Scan(&object, &data), sql)
			require.NotNil(t, object, "%s has a row without a name: %s", catalog, data)
			var values map[string]any
			require.NoError(t, json.Unmarshal([]byte(data), &values))
			got[catalog+": "+*object] = "there"
			for k, v := range values {
				got[catalog+": "+*object+": "+k] = fmt.Sprint(v)
			}
		}
		require.NoError(t, rows.Err(), sql)
	}
	// Members of extensions, owned sequences, functions that go with an extension.
	for _, l := range lines(t, c, `SELECT pg_describe_object(classid, objid, 0) || ' ' || deptype::text || ' ' || pg_describe_object(refclassid, refobjid, refobjsubid) FROM pg_depend
		WHERE deptype IN ('e', 'x') AND objid >= 16384 OR deptype IN ('a', 'i') AND classid = 'pg_class'::regclass AND objid IN (SELECT seqrelid FROM pg_sequence)`) {
		got["pg_depend: "+l] = "there"
	}
	// What the objects hold.
	for _, r := range lines(t, c, `SELECT relkind::text || ' ' || oid::regclass FROM pg_class WHERE oid >= 16384 AND relkind IN ('r', 'm', 'S') AND relispopulated AND relnamespace <> 'pg_toast'::regnamespace`) {
		kind, name, _ := strings.Cut(r, " ")
		q := `SELECT concat_ws(' ', count(*), md5(string_agg(x::text, '|' ORDER BY x::text COLLATE "C"))) FROM ` + name + ` x`
		if kind == "S" {
			q = `SELECT concat_ws(' ', last_value, is_called) FROM ` + name
		}
		got["content: "+name] = scalar[string](t, c, q)
	}
	for _, l := range lines(t, c, `SELECT m.oid || ' ' || coalesce((SELECT md5(string_agg(data, '' ORDER BY pageno)) FROM pg_largeobject WHERE loid = m.oid), 'empty') FROM pg_largeobject_metadata m`) {
		oid, sum, _ := strings.Cut(l, " ")
		got["content: large object "+oid] = sum
	}
	// The database itself.
	var db map[string]any
	require.NoError(t, json.Unmarshal([]byte(scalar[string](t, c, `SELECT (to_jsonb(d) - '{oid,datdba,datacl,datfrozenxid,datminmxid,dattablespace,datname}'::text[] || jsonb_build_object('owner', pg_get_userbyid(datdba),
		'rights', `+fmt.Sprintf(rightsOf, "datacl")+`, 'comment', shobj_description(oid, 'pg_database'), 'tablespace', (SELECT spcname FROM pg_tablespace WHERE oid = dattablespace),
		'settings', (SELECT string_agg(coalesce(nullif(setrole, 0)::regrole::text, '') || setconfig::text, ' ' ORDER BY setrole::regrole::text) FROM pg_db_role_setting WHERE setdatabase = d.oid)))::text
		FROM pg_database d WHERE datname = current_database()`)), &db))
	if l, ok := db["daticulocale"]; ok { // its name before PostgreSQL 17
		db["datlocale"] = l
		delete(db, "daticulocale")
	}
	for k, v := range db {
		got["database: "+k] = fmt.Sprint(v)
	}
	return got
}

// serverSnapshot reads the roles.
func serverSnapshot(t *testing.T, c *pgx.Conn) map[string]string {
	got := map[string]string{}
	add := func(kind, sql string) {
		for _, l := range lines(t, c, sql) {
			k, v, _ := strings.Cut(l, "=>")
			got["role: "+k+": "+kind] = v
		}
	}
	add("attributes", `SELECT rolname || '=>' || (to_jsonb(r) - '{oid,rolname}'::text[])::text FROM pg_authid r WHERE rolname LIKE 'cmp\_%'`)
	add("settings", `SELECT setrole::regrole || '=>' || setconfig::text FROM pg_db_role_setting WHERE setdatabase = 0 AND setrole::regrole::text LIKE 'cmp\_%'`)
	add("comment", `SELECT rolname || '=>' || shobj_description(oid, 'pg_authid') FROM pg_roles WHERE rolname LIKE 'cmp\_%' AND shobj_description(oid, 'pg_authid') IS NOT NULL`)
	add("membership", `SELECT member::regrole || ' in ' || roleid::regrole || '=>' || string_agg((to_jsonb(m) - '{oid,roleid,member,grantor}'::text[])::text, ' ') FROM pg_auth_members m WHERE member::regrole::text LIKE 'cmp\_%' GROUP BY member, roleid`)
	return got
}

func lines(t *testing.T, c *pgx.Conn, sql string) []string {
	t.Helper()
	rows, err := c.Query(context.Background(), sql)
	require.NoError(t, err, sql)
	out, err := pgx.CollectRows(rows, pgx.RowTo[*string])
	require.NoError(t, err, sql)
	var found []string
	for _, l := range out {
		if l != nil {
			found = append(found, *l)
		}
	}
	return found
}

// catalogColumns lists the catalogs of a database with "name type" of each column.
func catalogColumns(t *testing.T, c *pgx.Conn) map[string][]string {
	got := map[string][]string{}
	for _, l := range lines(t, c, `SELECT c.relname || ' ' || a.attname || ' ' || format_type(a.atttypid, NULL) FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
		WHERE c.relnamespace = 'pg_catalog'::regnamespace AND c.relkind = 'r' AND NOT c.relisshared AND a.attnum > 0 ORDER BY 1`) {
		catalog, column, _ := strings.Cut(l, " ")
		if _, skip := notCompared[catalog]; !skip {
			got[catalog] = append(got[catalog], column)
		}
	}
	return got
}

// difference explains why something isn't as on the source.
type difference struct {
	key  string                                                        // of the snapshot, as a pattern
	here string                                                        // what it may be here, as a pattern; empty: anything
	same func(object, was, is string, src, tgt map[string]string) bool // or this decides
	note string                                                        // what the import says about it; empty: nothing to say, see why
	why  string
}

func requireExplained(t *testing.T, src, tgt map[string]string, expected []difference, notes string) {
	t.Helper()
	used := make([]bool, len(expected))
	var unexplained []string
	keys := maps.Clone(src)
	maps.Copy(keys, tgt)
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		s, inSrc := src[k]
		h, inTgt := tgt[k]
		if inSrc && inTgt && s == h {
			continue
		}
		explained := false
		for i, d := range expected {
			if regexp.MustCompile(`^(?:`+d.key+`)$`).MatchString(k) && regexp.MustCompile(`^(?:`+cmp.Or(d.here, "(?s).*")+`)$`).MatchString(h) &&
				(d.same == nil || d.same(k[:strings.LastIndex(k, ": ")], s, h, src, tgt)) {
				used[i], explained = true, true
			}
		}
		// The columns of an object that is missing say nothing new.
		if object := k[:max(strings.LastIndex(k, ": "), 0)]; !explained && !(src[object] == "there") == !(tgt[object] == "there") {
			unexplained = append(unexplained, fmt.Sprintf("%s\n    source %q\n    here   %q", k, s, h))
		}
	}
	for i, d := range expected {
		if !used[i] {
			unexplained = append(unexplained, "no longer different, remove it from the list: "+d.key)
		}
		if d.note != "" && !strings.Contains(notes, d.note) {
			unexplained = append(unexplained, "not in the note: "+d.note)
		}
	}
	if len(unexplained) > 0 {
		t.Log(notes)
		t.Errorf("%d differences nobody explained:\n%s", len(unexplained), strings.Join(unexplained, "\n"))
	}
}

func TestImportComparedWithSourceIntegration(t *testing.T) {
	env := newLiveEnv(t)
	dropAll(t, env.connect(t, env.tgt, "postgres", env.pw, "postgres"), nil, []string{"indiepg_readonly"})
	src, tgt := env.cleared(t, []string{"cmp_src", "cmp_tgt"}, comparedRoles)
	version := func(c *pgx.Conn) int {
		return scalar[int](t, c, `SELECT current_setting('server_version_num')::int / 10000`)
	}
	from, to := version(src), version(tgt)
	execAll(t, src, comparedServer)
	for _, s := range statements(comparedDatabase) {
		execAll(t, src, s)
	}
	if from < 15 {
		t.Skip("the fixture needs PostgreSQL 15 on the source")
	}
	env.as(t, env.src, "cmp_owner", "cmp_src", statements(comparedByOwner)...)
	env.as(t, env.src, "cmp_app", "cmp_src", statements(comparedByApp)...)

	columns := catalogColumns(t, src)
	here := catalogColumns(t, tgt)
	for catalog := range columns {
		columns[catalog] = slices.DeleteFunc(columns[catalog], func(c string) bool { return !slices.Contains(here[catalog], c) })
	}
	for _, trusted := range []bool{false, true} {
		if trusted {
			env.as(t, env.src, "postgres", "cmp_src", statements(comparedByAdmin)...)
		}
		c := env.connect(t, env.src, "postgres", env.pw, "cmp_src")
		want, wantRoles := snapshot(t, c, columns), serverSnapshot(t, c)
		c.Close(context.Background())
		compare := func(way, database string, roles bool, notes *notesText, err error) {
			t.Run(fmt.Sprintf("%s, trusted %v", way, trusted), func(t *testing.T) {
				require.NoError(t, err, errorStderr(err))
				c := env.connect(t, env.tgt, "postgres", env.pw, database)
				got := snapshot(t, c, columns)
				s := maps.Clone(want)
				if roles {
					maps.Copy(s, wantRoles)
					maps.Copy(got, serverSnapshot(t, c))
				}
				c.Close(context.Background())
				for _, m := range []map[string]string{s, got} {
					for k, v := range m {
						// A column that one of the versions doesn't have.
						if _, inSrc := s[k]; strings.HasPrefix(k, "database: dat") && (!inSrc || got[k] == "") {
							delete(m, k)
						}
						// PostgreSQL 17 has the right to MAINTAIN. An owner has it from the start, and
						// whoever had all rights in a replaced database here keeps it.
						if from < 17 && to >= 17 && strings.HasSuffix(k, "acl") {
							m[k] = withoutMaintain(v, way == "replace")
						}
						// PostgreSQL 16 and newer name the table before a column only if they must.
						if from < 16 && to >= 16 && regexp.MustCompile(`^pg_class: .*view .*: definition$`).MatchString(k) {
							m[k] = regexp.MustCompile(`\b\w+\.(\w)`).ReplaceAllString(v, "$1")
						}
					}
				}
				requireExplained(t, s, got, explained(way, trusted, from, to), notes.notes)
			})
		}
		env.dropHere(t, []string{"cmp_src", "cmp_tgt"}, comparedRoles)
		execAll(t, tgt, comparedServer, `DO $$ BEGIN CREATE ROLE indiepg_readonly; EXCEPTION WHEN duplicate_object THEN NULL; END $$`)
		rec, err := env.single(t, "cmp_src", "cmp_tgt", trusted, false)
		compare("single", "cmp_tgt", false, rec, err)

		// The same database is here already, as an earlier import with the right owner left it.
		execAll(t, tgt, `DROP DATABASE IF EXISTS cmp_tgt`)
		for _, s := range statements(comparedDatabase) {
			execAll(t, tgt, strings.ReplaceAll(s, "cmp_src", "cmp_tgt"))
		}
		env.as(t, env.tgt, "cmp_owner", "cmp_tgt", statements(comparedByOwner)...)
		env.as(t, env.tgt, "cmp_app", "cmp_tgt", statements(comparedByApp)...)
		if trusted {
			env.as(t, env.tgt, "postgres", "cmp_tgt", statements(comparedByAdmin)...)
		}
		rec, err = env.single(t, "cmp_src", "cmp_tgt", trusted, true)
		compare("replace", "cmp_tgt", false, rec, err)

		env.dropHere(t, []string{"cmp_src", "cmp_tgt"}, comparedRoles)
		rec, err = env.cluster(t, []string{"cmp_src"}, trusted, comparedRoles...)
		compare("whole server", "cmp_src", true, rec, err)
		requireNoLeftovers(t, tgt)
	}
}

// withoutMaintain leaves the right out for everybody, or only where somebody has it from
// himself, which is an owner.
func withoutMaintain(rights string, everybody bool) string {
	list := strings.Split(rights, " ")
	for i, r := range list {
		grantee, rest, ok := strings.Cut(r, "=")
		privs, grantor, _ := strings.Cut(rest, "/")
		if ok && (everybody || grantor == grantee) {
			list[i] = grantee + "=" + strings.Replace(strings.Replace(privs, "m*", "", 1), "m", "", 1) + "/" + grantor
		}
	}
	return strings.Join(list, " ")
}

// statements cuts a script where a line ends one; those of a line share a transaction.
func statements(script string) []string { return strings.Split(strings.TrimSpace(script), ";\n") }

func (e liveEnv) dropHere(t *testing.T, dbs, roles []string) {
	admin := e.connect(t, e.tgt, "postgres", e.pw, "postgres")
	defer admin.Close(context.Background())
	dropAll(t, admin, dbs, roles)
}

// sameForOthers is true if the rights differ only because the object has another owner or
// because the owner gave them. A former owner keeps some of its own.
func sameForOthers(object, was, is string, src, tgt map[string]string) bool {
	parse := func(rights string) map[string]string {
		got := map[string]string{}
		for _, r := range strings.Fields(rights) {
			grantee, privs, _ := strings.Cut(r[:strings.LastIndex(r, "/")], "=")
			got[grantee] += privs
		}
		for grantee, privs := range got { // "r" next to "r*" adds nothing
			all := regexp.MustCompile(`[a-zA-Z]\*?`).FindAllString(privs, -1)
			slices.Sort(all)
			all = slices.DeleteFunc(slices.Compact(all), func(p string) bool { return !strings.HasSuffix(p, "*") && slices.Contains(all, p+"*") })
			got[grantee] = strings.Join(all, "")
		}
		return got
	}
	owner := func(in map[string]string) string {
		for k, v := range in {
			if strings.HasPrefix(k, object+": ") && strings.HasSuffix(k, "owner") {
				return v
			}
		}
		return ""
	}
	before, now := parse(was), parse(is)
	from, to := owner(src), owner(tgt)
	if from != to && strings.Trim(now[from], before[from]) != "" {
		return false
	}
	for _, m := range []map[string]string{before, now} {
		delete(m, from)
		delete(m, to)
	}
	return maps.Equal(before, now)
}

// explained lists what an import changes on purpose or can't bring along.
func explained(way string, trusted bool, from, to int) []difference {
	add := func(when bool, ds ...difference) []difference {
		if when {
			return ds
		}
		return nil
	}
	single, replace, server := way == "single", way == "replace", way == "whole server"
	return slices.Concat(
		add(single,
			difference{key: `database: (comment|datconnlimit|settings)`, note: "A single import copies what is inside a database", why: "these belong to the database, and the one here has its own"},
			difference{key: `database: (datcollate|datctype|datcollversion)`, note: "stores and sorts text by its own rules", why: "as above"},
			difference{key: `database: (owner|rights)`, note: `Only "postgres", the owner`, why: "as above"},
			difference{key: `pg_default_acl: .*`, note: "copies neither rights nor default privileges", why: "a login never gets more here than somebody gave it here"},
			difference{key: `pg_\w+: .*: \w+owner`, here: `postgres|pg_database_owner`, note: `Only "postgres", the owner`, why: "everything belongs to the owner of the database"},
			difference{key: `pg_\w+: .*: \w+acl`, note: "copies neither rights nor default privileges", why: "as for the default privileges"},
			difference{key: `pg_namespace: schema public.*`, note: "copies neither rights nor default privileges", why: "as for the default privileges"},
		),
		add(single && trusted,
			difference{key: `pg_class: table pg_catalog\.pg_authid|pg_language: plpgsql|pg_proc: function pg_catalog\.pg_sleep\(.*`, note: "copies neither rights nor default privileges", why: "as for the default privileges"},
		),
		add(replace,
			difference{key: `pg_\w+: .*: \w+owner`, here: `cmp_owner|postgres`, note: `The imported objects in "cmp_tgt" are owned by "cmp_owner"`, why: "everything belongs to the owner of the database"},
			difference{key: `pg_\w+: .*: \w+acl`, same: sameForOthers, note: `but not change or drop them: "cmp_app"`, why: "the owner is another one, and it gave the rights"},
			difference{key: `pg_largeobject_metadata: large object 990001: lomacl`, here: ``, note: "Rights on large objects and foreign servers have to be given again", why: "a number alone doesn't say that it is the same one"},
		),
		add(replace && trusted,
			difference{key: `pg_foreign_server: server far: srvacl`, here: ``, note: "Rights on large objects and foreign servers have to be given again", why: "only the superuser makes them, and the server behind the name can be another one"},
		),
		add(server && !trusted,
			difference{key: `pg_class: table app\.people: relacl`, same: sameForOthers, note: "Somebody other than the owner had passed on rights on these objects: app.people in \"cmp_src\"", why: "the owner gives every right here, also one that somebody passed on"},
		),
		add(server,
			difference{key: `pg_extension: .*: extowner`, here: `postgres`, note: "These extensions belong to postgres here", why: "the superuser of this server makes the extensions"},
		),
		add(server && from < 16 && to >= 16,
			difference{key: `role: .* in .*: membership`, here: `\{"set_option": true, "admin_option": \w+, "inherit_option": true\}`, same: func(_, was, is string, _, _ map[string]string) bool {
				return strings.Contains(was, `"admin_option": true`) == strings.Contains(is, `"admin_option": true`)
			}, why: "a membership has more options now, and these two say what it was before"},
		),
		add(from < 17 && to >= 17,
			difference{key: `pg_constraint: domain constraint positive_not_null on app\.positive`, here: `there`, why: "NOT NULL of a domain has a row of its own now"},
			difference{key: `pg_depend: type app\.gtrgm\[\] e extension pg_trgm`, here: `there`, why: "the array type belongs to the extension by itself now"},
		),
		add(server && trusted && to < 17,
			difference{key: `pg_type: type app\.spans(\[\])?: typ(owner|acl)`, note: "These types came without their owner", why: "pg_dump writes no owner for a multirange type, and before 17 it doesn't follow the range"},
		),
	)
}
