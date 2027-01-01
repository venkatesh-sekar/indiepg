//go:build integration

package migrate

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// The rule of every import: afterwards no login can do anything in any database that it
// could not do on the source, unless the notes of the import name it.

// rightsSQL lists what every login can do in a database, whatever it has that from: itself, a
// role it is in, everybody, or the ownership of the object.
const rightsSQL = `WITH logins AS (SELECT oid, rolname AS login FROM pg_roles WHERE rolname LIKE 'rt\_%' AND rolcanlogin AND NOT rolsuper),
 rel AS (SELECT c.oid, relkind, relowner, format('%I.%I', n.nspname, relname) AS name FROM pg_class c JOIN pg_namespace n ON n.oid = relnamespace WHERE c.oid >= 16384 OR relname = 'pg_user'),
 fn AS (SELECT p.oid, proowner, proacl, format('%I.%I(%s)', n.nspname, proname, replace(pg_get_function_identity_arguments(p.oid), ', OUT b', ',out b')) AS name FROM pg_proc p JOIN pg_namespace n ON n.oid = pronamespace
   WHERE p.oid >= 16384 OR proacl IS NOT NULL OR proname = 'pg_sleep'),
 acl AS (SELECT 'large object ' || oid AS name, a.* FROM pg_largeobject_metadata, aclexplode(lomacl) a
   UNION ALL SELECT format('later %s of %s in %s', defaclobjtype, pg_get_userbyid(defaclrole), coalesce(nspname, 'all')), a.* FROM pg_default_acl d LEFT JOIN pg_namespace n ON n.oid = defaclnamespace, aclexplode(defaclacl) a WHERE grantee <> defaclrole),
 owned AS (SELECT name, relowner AS owner FROM rel WHERE relkind IN ('r', 'p', 'v', 'm', 'f', 'S') UNION ALL SELECT name, proowner FROM fn
   UNION ALL SELECT 'schema ' || nspname, nspowner FROM pg_namespace UNION ALL SELECT 'large object ' || oid, lomowner FROM pg_largeobject_metadata
   UNION ALL SELECT 'type ' || format_type(oid, NULL), typowner FROM pg_type t WHERE oid >= 16384 AND typrelid = 0 AND NOT EXISTS (SELECT 1 FROM pg_type r WHERE r.oid = t.typelem AND r.typrelid > 0) UNION ALL SELECT 'extension ' || extname, extowner FROM pg_extension
   UNION ALL SELECT 'operator ' || oid::regoperator, oprowner FROM pg_operator WHERE oid >= 16384 UNION ALL SELECT 'statistics ' || stxname, stxowner FROM pg_statistic_ext
   UNION ALL SELECT 'publication ' || pubname, pubowner FROM pg_publication)
SELECT login || '|' || name || '|' || can FROM logins, LATERAL (
  SELECT name, 'owns' AS can FROM owned WHERE pg_has_role(logins.oid, owner, 'USAGE')
  UNION ALL SELECT name, p FROM rel, unnest(string_to_array('SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER' || CASE WHEN current_setting('server_version_num')::int >= 170000 THEN ',MAINTAIN' ELSE '' END, ',')) p
    WHERE relkind IN ('r', 'p', 'v', 'm', 'f') AND has_table_privilege(logins.oid, rel.oid, p)
  UNION ALL SELECT name || '.' || attname, p FROM rel JOIN pg_attribute ON attrelid = rel.oid AND attnum > 0 AND NOT attisdropped, unnest(ARRAY['SELECT', 'INSERT', 'UPDATE', 'REFERENCES']) p
    WHERE relkind IN ('r', 'p', 'v', 'm', 'f') AND NOT has_table_privilege(logins.oid, rel.oid, p) AND has_column_privilege(logins.oid, rel.oid, attnum, p)
  UNION ALL SELECT name, p FROM rel, unnest(ARRAY['USAGE', 'SELECT', 'UPDATE']) p WHERE relkind = 'S' AND has_sequence_privilege(logins.oid, rel.oid, p)
  UNION ALL SELECT name, 'EXECUTE' FROM fn WHERE has_function_privilege(logins.oid, fn.oid, 'EXECUTE')
  UNION ALL SELECT 'schema ' || nspname, p FROM pg_namespace, unnest(ARRAY['USAGE', 'CREATE']) p WHERE nspname !~ '^pg_(toast|temp)' AND has_schema_privilege(logins.oid, pg_namespace.oid, p)
  UNION ALL SELECT 'type ' || format_type(t.oid, NULL), 'USAGE' FROM pg_type t WHERE (t.oid >= 16384 OR typname = 'point') AND typrelid = 0 AND has_type_privilege(logins.oid, t.oid, 'USAGE')
  UNION ALL SELECT 'language ' || lanname, 'USAGE' FROM pg_language l WHERE has_language_privilege(logins.oid, l.oid, 'USAGE')
  UNION ALL SELECT 'foreign-data wrapper ' || fdwname, 'USAGE' FROM pg_foreign_data_wrapper f WHERE has_foreign_data_wrapper_privilege(logins.oid, f.oid, 'USAGE')
  UNION ALL SELECT 'database ' || datname, p FROM pg_database d, unnest(ARRAY['CONNECT', 'CREATE', 'TEMP']) p WHERE datallowconn AND has_database_privilege(logins.oid, d.oid, p)
  UNION ALL SELECT name, privilege_type FROM acl WHERE grantee = 0 OR pg_has_role(logins.oid, grantee, 'USAGE')
  UNION ALL SELECT 'role ' || rolname, p FROM pg_roles r, unnest(ARRAY['USAGE', 'MEMBER', 'MEMBER WITH ADMIN OPTION']) p WHERE r.oid <> logins.oid AND rolname <> 'pg_database_owner' AND pg_has_role(logins.oid, r.oid, p)
  UNION ALL SELECT 'the server', a FROM pg_roles r, LATERAL (VALUES (rolcreatedb, 'CREATEDB'), (rolcreaterole, 'CREATEROLE'), (rolreplication, 'REPLICATION'), (rolbypassrls, 'BYPASSRLS')) v(has, a) WHERE r.oid = logins.oid AND has) o`

func rightsIn(t *testing.T, c *pgx.Conn) map[string]bool {
	t.Helper()
	m := map[string]bool{}
	for _, l := range lines(t, c, rightsSQL) {
		m[l] = true
	}
	return m
}

var rightsRoles = []string{"rt_app", "rt_hr", "rt_reader", "rt_outside", "rt_boss", "rt_setter", "rt_ops", "rt_none", "rt_readers"}

const rightsServer = `CREATE ROLE rt_app LOGIN PASSWORD 'pw'; CREATE ROLE rt_hr LOGIN; CREATE ROLE rt_reader LOGIN; CREATE ROLE rt_outside LOGIN;
CREATE ROLE rt_boss LOGIN; CREATE ROLE rt_setter LOGIN NOINHERIT; CREATE ROLE rt_ops LOGIN CREATEROLE; CREATE ROLE rt_none LOGIN; CREATE ROLE rt_readers;
GRANT rt_readers TO rt_reader, rt_setter; GRANT rt_app TO rt_boss`

// rightsCase is one database: what it holds besides tables, and who owns things in it.
type rightsCase struct{ views, functions, extensions, mixed, superowned bool }

func (c rightsCase) name() string {
	n := "rt"
	for _, f := range []struct {
		on   bool
		name string
	}{{c.views, "_views"}, {c.functions, "_functions"}, {c.extensions, "_ext"}, {c.mixed, "_mixed"}, {c.superowned, "_super"}} {
		if f.on {
			n += f.name
		}
	}
	return n
}

func rightsCases() (all []rightsCase) {
	for i := range 32 {
		all = append(all, rightsCase{i&1 > 0, i&2 > 0, i&4 > 0, i&8 > 0, i&16 > 0})
	}
	return all
}

// armed is code that refuses to run as a superuser, once a session asks for that.
const armed = ` BEGIN IF current_setting('rt.armed', true) = 'on' AND (SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user) THEN
 RAISE EXCEPTION 'code of the import ran as a superuser'; END IF; `

// make builds the database of a case. Everything belongs to a superuser unless it says so.
func (c rightsCase) make(t *testing.T, e liveEnv, on ConnInfo) {
	t.Helper()
	admin := e.connect(t, on, "postgres", e.pw, "postgres")
	defer admin.Close(context.Background())
	owner := "rt_app"
	if c.superowned {
		owner = "postgres"
	}
	execAll(t, admin, `CREATE DATABASE `+c.name()+` OWNER `+owner, `REVOKE CONNECT ON DATABASE `+c.name()+` FROM PUBLIC`, `GRANT CONNECT ON DATABASE `+c.name()+` TO rt_app, rt_hr, rt_readers`)
	stmts := []string{
		`CREATE SCHEMA private`, `CREATE SCHEMA app`, `GRANT USAGE, CREATE ON SCHEMA app TO rt_app`, `GRANT USAGE ON SCHEMA app TO rt_hr, rt_readers`,
		`CREATE TABLE public.audit (id int PRIMARY KEY, entry text)`, `INSERT INTO public.audit VALUES (1, 'a')`, `GRANT SELECT ON public.audit TO rt_app, rt_readers`,
		`CREATE TABLE public.hidden (id serial PRIMARY KEY, name text)`, `CREATE INDEX ON public.hidden (lower(name))`,
		`CREATE TABLE private.salaries (id int PRIMARY KEY, amount int)`, `INSERT INTO private.salaries VALUES (1, 100)`, `GRANT SELECT (id) ON private.salaries TO rt_hr`, `GRANT USAGE ON SCHEMA private TO rt_hr`,
		`CREATE TABLE app.shared (id int PRIMARY KEY, n int GENERATED ALWAYS AS IDENTITY)`, `GRANT ALL ON app.shared TO rt_hr`, `GRANT SELECT, INSERT, UPDATE, DELETE ON app.shared TO rt_app`,
		`CREATE TABLE app.parts (id int) PARTITION BY RANGE (id)`, `CREATE TABLE app.parts1 PARTITION OF app.parts FOR VALUES FROM (0) TO (9)`,
		`CREATE SEQUENCE private.counter`, `GRANT USAGE ON SEQUENCE private.counter TO rt_hr`, `CREATE TYPE public.mood AS ENUM ('a', 'b')`, `REVOKE USAGE ON TYPE public.mood FROM PUBLIC`,
		`SELECT lo_create(990101)`, `GRANT SELECT ON LARGE OBJECT 990101 TO rt_hr`, `CREATE STATISTICS private.st ON id, amount FROM private.salaries`, `CREATE PUBLICATION pub FOR TABLE public.hidden`,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA app GRANT SELECT ON TABLES TO rt_hr`,
	}
	if c.mixed {
		stmts = append(stmts, `CREATE TABLE app.orders (id int PRIMARY KEY)`, `ALTER TABLE app.orders OWNER TO rt_app`, `GRANT SELECT ON app.orders TO rt_hr`, `CREATE TABLE app.ops (id int)`, `ALTER TABLE app.ops OWNER TO rt_ops`,
			`CREATE SCHEMA hr AUTHORIZATION rt_hr`, `CREATE TABLE hr.people (id int)`, `ALTER TABLE hr.people OWNER TO rt_hr`)
	}
	if c.extensions { // and a right on PostgreSQL's own object that no dump has
		stmts = append(stmts, `REVOKE USAGE ON LANGUAGE sql FROM PUBLIC`, `GRANT USAGE ON LANGUAGE sql TO rt_app`)
		stmts = append(stmts, `CREATE EXTENSION pg_trgm SCHEMA app`, `CREATE INDEX ON public.hidden USING gin (name app.gin_trgm_ops)`)
	}
	if c.views {
		stmts = append(stmts, `CREATE VIEW public.entries AS SELECT entry FROM public.audit`, `GRANT SELECT ON public.entries TO rt_hr`, `CREATE MATERIALIZED VIEW app.total AS SELECT count(*) AS n FROM public.audit`)
		if c.mixed {
			stmts = append(stmts, `CREATE VIEW app.mine AS SELECT id FROM app.orders`, `ALTER VIEW app.mine OWNER TO rt_app`)
		}
	}
	if c.functions {
		stmts = append(stmts,
			`CREATE FUNCTION public.safe() RETURNS int LANGUAGE sql AS 'SELECT 1'`, `REVOKE EXECUTE ON FUNCTION public.safe() FROM PUBLIC`,
			`CREATE FUNCTION public.definer(a int, OUT b int) LANGUAGE plpgsql SECURITY DEFINER AS $$`+armed+`b := 1; END $$`, `REVOKE EXECUTE ON FUNCTION public.definer(int) FROM PUBLIC`,
			`CREATE FUNCTION public.changed() RETURNS trigger LANGUAGE plpgsql AS $$`+armed+`RETURN coalesce(NEW, OLD); END $$`,
			`CREATE FUNCTION public.short(text) RETURNS text IMMUTABLE LANGUAGE plpgsql AS $$`+armed+`RETURN left($1, 1); END $$`,
			`CREATE FUNCTION public.gap(int, int) RETURNS float8 IMMUTABLE LANGUAGE plpgsql AS $$`+armed+`RETURN $1 - $2; END $$`,
			`CREATE TRIGGER t AFTER INSERT OR UPDATE ON public.audit FOR EACH ROW EXECUTE FUNCTION public.changed()`,
			`CREATE TABLE private.indexed (name text)`, `CREATE INDEX ON private.indexed (public.short(name))`, `INSERT INTO private.indexed SELECT 'x' || i FROM generate_series(1, 50) i`,
			`CREATE TYPE public.span AS RANGE (subtype = int, subtype_diff = public.gap)`, `CREATE TABLE private.spans (s public.span)`, `INSERT INTO private.spans SELECT public.span(i, i + 5) FROM generate_series(1, 50) i`,
			`CREATE TABLE private.parent (id int PRIMARY KEY)`, `INSERT INTO private.parent VALUES (1), (2)`,
			`CREATE TABLE private.child (id int REFERENCES private.parent ON DELETE CASCADE)`, `INSERT INTO private.child VALUES (1), (2)`,
			`CREATE TRIGGER t BEFORE DELETE ON private.child FOR EACH ROW EXECUTE FUNCTION public.changed()`)
		if c.mixed { // a cast moves every table with a foreign key, so only here
			stmts = append(stmts, `CREATE FUNCTION public.number(public.mood) RETURNS int IMMUTABLE LANGUAGE plpgsql AS $$`+armed+`RETURN 2; END $$`,
				`CREATE CAST (public.mood AS int) WITH FUNCTION public.number(public.mood) AS IMPLICIT`, `CREATE TABLE private.feelings (m public.mood REFERENCES private.parent)`)
		}
	}
	db := e.connect(t, on, "postgres", e.pw, c.name())
	defer db.Close(context.Background())
	execAll(t, db, stmts...)
}

// notesOn are the notes that name this database.
func notesOn(notes, database string) []string {
	name := regexp.MustCompile(`\b` + database + `\b`)
	return slices.DeleteFunc(strings.Split(notes, "\n"), func(n string) bool { return !name.MatchString(n) })
}

// requireRights fails for every right a login has here but not on the source, unless a note
// names the object together with the login or with the role whose rights the login has. owner
// is who gets everything in an import of a single database, if the notes say so.
func (e liveEnv) requireRights(t *testing.T, c rightsCase, here, owner string, want map[string]bool, notes string) {
	t.Helper()
	db := e.connect(t, e.tgt, "postgres", e.pw, here)
	defer db.Close(context.Background())
	named := func(login, object string) bool {
		about := notesOn(notes, c.name())
		if db, ok := strings.CutPrefix(object, "database "); ok {
			object, about = db, strings.Split(notes, "\n")
		}
		for _, n := range about {
			for _, r := range append(lines(t, db, `SELECT rolname FROM pg_roles WHERE rolname <> 'pg_database_owner' AND pg_has_role('`+login+`', oid, 'USAGE')`), "everybody") {
				if strings.Contains(n, r) && strings.Contains(n, object) {
					return true
				}
			}
		}
		return false
	}
	all := owner != "" && strings.Contains(notes, "are owned by "+pgx.Identifier{owner}.Sanitize()+", the database owner")
	older := len(lines(t, e.connect(t, e.src, "postgres", e.pw, "postgres"), `SELECT 1 WHERE current_setting('server_version_num')::int < 170000`)) > 0
	var more []string
	for r := range rightsIn(t, db) {
		p := strings.Split(r, "|")
		was := r
		if p[0] == "rt_local" { // not on the source: it may do what everybody may
			was = "rt_none|" + p[1] + "|" + p[2]
		}
		if older && p[2] == "MAINTAIN" && (want[p[0]+"|"+p[1]+"|owns"] || all) {
			continue // an owner has it since PostgreSQL 17
		}
		if all && len(lines(t, db, `SELECT 1 WHERE pg_has_role('`+p[0]+`', '`+owner+`', 'USAGE')`)) > 0 {
			continue
		}
		if !want[was] && !named(p[0], p[1]) {
			more = append(more, r)
		}
	}
	slices.Sort(more)
	require.Empty(t, more, "%d rights that nobody had on the source and no note names", len(more))
	t.Logf("%s: %d rights on the source compared", c.name(), len(want))
}

// requireNoSuperuserCode does what PostgreSQL does by itself or for a login as the owner of a table.
func (e liveEnv) requireNoSuperuserCode(t *testing.T, c rightsCase, here string) {
	t.Helper()
	db := e.connect(t, e.tgt, "postgres", e.pw, here)
	defer db.Close(context.Background())
	execAll(t, db, `SET rt.armed = on`, `ANALYZE`, `REINDEX SCHEMA private`, `VACUUM FULL private.salaries`)
	if c.functions && c.mixed {
		execAll(t, db, `INSERT INTO private.feelings VALUES ('a')`)
	}
	if c.functions {
		execAll(t, db, `DELETE FROM private.parent WHERE id = 1`, `SELECT public.definer(1)`)
	}
}

// requireWithheld checks that only a trusted import lets a login hang foreign keys and triggers
// on a superuser's table, and that the notes say so.
func (e liveEnv) requireWithheld(t *testing.T, here string, trusted bool, notes string) {
	t.Helper()
	db := e.connect(t, e.tgt, "postgres", e.pw, here)
	defer db.Close(context.Background())
	got := lines(t, db, `SELECT p || has_table_privilege('rt_hr', 'app.shared', p) FROM unnest(ARRAY['INSERT', 'REFERENCES', 'TRIGGER']) p`)
	kept := fmt.Sprint(trusted)
	require.Equal(t, []string{"INSERTtrue", "REFERENCES" + kept, "TRIGGER" + kept}, got)
	require.Equal(t, !trusted, strings.Contains(notes, "app.shared (rt_hr)"))
}

// A view that would show less, now that it doesn't run as a superuser, stops the import.
func TestImportNamesViewsThatWouldShowLessIntegration(t *testing.T) {
	env := newLiveEnv(t)
	src, tgt := env.cleared(t, []string{"rt_view"}, rightsRoles)
	execAll(t, src, rightsServer, `CREATE DATABASE rt_view OWNER rt_app`)
	env.as(t, env.src, "postgres", "rt_view", `CREATE TABLE public.closed (id int)`, `CREATE VIEW public.opened AS SELECT id FROM public.closed`, `GRANT SELECT ON public.opened TO rt_app`)
	_, err := env.cluster(t, []string{"rt_view"}, false, rightsRoles...)
	require.Error(t, err)
	require.Contains(t, err.Error()+errorStderr(err), "public.opened (reads public.closed)")
	require.Empty(t, lines(t, tgt, `SELECT datname FROM pg_database WHERE datname = 'rt_view'`))
}

// What the source closed of PostgreSQL and of an extension is open again in a new database.
// A whole-server import has the grants of the dump, which never say so for the language sql.
func TestImportNamesWhatIsOpenAgainIntegration(t *testing.T) {
	env := newLiveEnv(t)
	src, tgt := env.cleared(t, []string{"rt_open"}, rightsRoles)
	execAll(t, src, rightsServer, `CREATE DATABASE rt_open`)
	execAll(t, tgt, rightsServer)
	env.as(t, env.src, "postgres", "rt_open", `CREATE EXTENSION pg_stat_statements`, `CREATE EXTENSION pg_trgm`,
		`REVOKE SELECT ON pg_user, pg_stat_statements FROM PUBLIC`, `REVOKE USAGE ON LANGUAGE sql, plpgsql FROM PUBLIC`, `REVOKE USAGE ON TYPE point FROM PUBLIC`,
		`REVOKE EXECUTE ON FUNCTION pg_sleep(float8), similarity(text, text) FROM PUBLIC`, `REVOKE SELECT (oid) ON pg_subscription FROM PUBLIC`)
	says := func(notes string) string {
		_, list, _ := strings.Cut(notes, "could not do so there: ")
		list, _, _ = strings.Cut(list, `. Close them again`)
		return list
	}
	const all = `function pg_sleep(double precision), language plpgsql, language sql, table pg_subscription, table pg_user, table public.pg_stat_statements, type point in "rt_open"`
	for _, trusted := range []bool{false, true} {
		t.Run(fmt.Sprintf("single, trusted %v", trusted), func(t *testing.T) {
			defer env.dropHere(t, []string{"rt_open"}, nil)
			for _, existing := range []bool{false, true} {
				rec, err := env.single(t, "rt_open", "rt_open", trusted, existing)
				require.NoError(t, err, errorStderr(err))
				require.Equal(t, all, says(rec.notes))
				here := env.connect(t, env.tgt, "postgres", env.pw, "rt_open")
				require.Equal(t, []string{"true false"}, lines(t, here, `SELECT has_function_privilege('rt_none', 'pg_sleep(float8)', 'EXECUTE') || ' ' || has_function_privilege('rt_none', 'similarity(text, text)', 'EXECUTE')`))
				here.Close(context.Background())
			}
		})
		t.Run(fmt.Sprintf("file, trusted %v", trusted), func(t *testing.T) {
			defer env.dropHere(t, []string{"rt_open"}, nil)
			bucket := newFakeDrop()
			out, meta, err := pushDatabase(t, env.src, "rt_open")
			require.NoError(t, err, "%s", out)
			for key, path := range map[string]string{DropMetaKey("OPEN22"): meta, DropDumpKey("OPEN22"): filepath.Join(filepath.Dir(meta), "dump")} {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				bucket.put(key, data)
			}
			o, rec := env.orch(t), &notesText{}
			o.SetTrustedSource(trusted)
			require.NoError(t, o.ImportFromDrop(context.Background(), bucket, DropImportSpec{Code: "OPEN22", DumpKey: DropDumpKey("OPEN22"), MetaKey: DropMetaKey("OPEN22"),
				TargetDatabase: "rt_open", Target: env.tgt}, rec))
			for _, name := range []string{"pg_sleep", "language plpgsql", "pg_stat_statements", "pg_subscription", "pg_user", "point"} {
				require.Contains(t, says(rec.notes), name)
			}
			require.NotContains(t, says(rec.notes), "similarity")
		})
	}
	t.Run("whole server", func(t *testing.T) {
		env.dropHere(t, nil, rightsRoles)
		_, err := env.cluster(t, []string{"rt_open"}, false, rightsRoles...)
		require.ErrorContains(t, err, "a grant on an object that is not part of the database's own schemas")
		require.Empty(t, lines(t, tgt, `SELECT datname FROM pg_database WHERE datname = 'rt_open'`))
		rec, err := env.cluster(t, []string{"rt_open"}, true, rightsRoles...)
		require.NoError(t, err, errorStderr(err))
		require.Equal(t, `language sql in "rt_open"`, says(rec.notes))
		require.Contains(t, rec.notes, "Apart from what is named here, no login can do more")
	})
}

func TestImportGivesNobodyMoreIntegration(t *testing.T) {
	env := newLiveEnv(t)
	cases := rightsCases()
	var names []string
	for _, c := range cases {
		names = append(names, c.name())
	}
	dropAll(t, env.connect(t, env.tgt, "postgres", env.pw, "postgres"), []string{"rt_here"}, []string{"rt_local"})
	src, tgt := env.cleared(t, names, rightsRoles)
	execAll(t, src, rightsServer)
	want := map[string]map[string]bool{}
	for _, c := range cases {
		c.make(t, env, env.src)
	}
	for _, c := range cases {
		db := env.connect(t, env.src, "postgres", env.pw, c.name())
		want[c.name()] = rightsIn(t, db)
		db.Close(context.Background())
	}
	execAll(t, tgt, `CREATE ROLE rt_local LOGIN`, `CREATE DATABASE rt_here`)
	t.Cleanup(func() { dropAll(t, tgt, []string{"rt_here"}, []string{"rt_local"}) })
	for _, existing := range []bool{false, true} {
		for _, trusted := range []bool{false, true} {
			t.Run(fmt.Sprintf("whole server, existing %v, trusted %v", existing, trusted), func(t *testing.T) {
				env.dropHere(t, names, rightsRoles)
				if existing {
					for _, n := range names {
						execAll(t, tgt, `CREATE DATABASE `+n, `GRANT CONNECT ON DATABASE `+n+` TO rt_local`)
						env.as(t, env.tgt, "postgres", n, `CREATE TABLE public.audit (id int)`, `GRANT SELECT ON public.audit TO rt_local`, `ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO rt_local`)
					}
				}
				job := env.clusterJob(t, names)
				job.Overwrite, job.ExistingRoles = existing, env.rolesHere(t, rightsRoles)
				o, rec := env.orch(t), &notesText{}
				o.SetTrustedSource(trusted)
				err := o.Direct(context.Background(), job, rec)
				require.NoError(t, err, errorStderr(err))
				for _, c := range cases {
					t.Run(c.name(), func(t *testing.T) {
						env.requireRights(t, c, c.name(), "", want[c.name()], rec.notes)
						for _, o := range []string{"table public.audit", "table public.hidden", "table private.salaries", "function public.safe", "sequence"} {
							require.NotContains(t, rec.notes, o, "this keeps its owner")
						}
						require.Equal(t, c.functions && c.mixed && !c.superowned && !trusted, strings.Contains(strings.Join(notesOn(rec.notes, c.name()), "\n"), "table private.parent"))
						env.requireWithheld(t, c.name(), trusted, rec.notes)
						if !trusted {
							env.requireNoSuperuserCode(t, c, c.name())
						}
					})
				}
			})
			t.Run(fmt.Sprintf("single, existing %v, trusted %v", existing, trusted), func(t *testing.T) {
				env.dropHere(t, names, rightsRoles)
				execAll(t, tgt, rightsServer)
				for _, c := range cases {
					if c.extensions != c.functions || c.superowned != c.mixed {
						continue // everything goes to one owner, so fewer cases say as much
					}
					t.Run(c.name(), func(t *testing.T) {
						owner := "postgres"
						if existing {
							owner = map[bool]string{true: "postgres", false: "rt_app"}[c.superowned]
							c.make(t, env, env.tgt)
						}
						allowed := maps.Clone(want[c.name()])
						for r := range rightsIn(t, tgt) {
							if strings.Contains(r, "|database ") {
								allowed[r] = true
							}
						}
						before := map[string]bool{}
						if existing {
							db := env.connect(t, env.tgt, "postgres", env.pw, c.name())
							before = rightsIn(t, db)
							db.Close(context.Background())
						}
						rec, err := env.single(t, c.name(), c.name(), trusted, existing)
						require.NoError(t, err, errorStderr(err))
						if strings.Contains(rec.notes, "its logins the rights they had") {
							maps.Copy(allowed, before)
						}
						env.requireRights(t, c, c.name(), owner, allowed, rec.notes)
						if !trusted {
							env.requireNoSuperuserCode(t, c, c.name())
						}
						execAll(t, tgt, `DROP DATABASE `+c.name())
					})
				}
			})
		}
	}
}
