//go:build integration

package migrate

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// cleared connects to both servers and removes what the test is about to make.
func (e liveEnv) cleared(t *testing.T, dbs, roles []string) (src, tgt *pgx.Conn) {
	t.Helper()
	src, tgt = e.connect(t, e.src, "postgres", e.pw, "postgres"), e.connect(t, e.tgt, "postgres", e.pw, "postgres")
	dropAll(t, src, dbs, roles)
	dropAll(t, tgt, dbs, roles)
	return src, tgt
}

// as runs statements in a session of its own, because an open one stops a database from
// being moved aside.
func (e liveEnv) as(t *testing.T, c ConnInfo, user, db string, stmts ...string) {
	t.Helper()
	pw := "apppw"
	if user == "postgres" {
		pw = e.pw
	}
	conn := e.connect(t, c, user, pw, db)
	defer conn.Close(context.Background())
	execAll(t, conn, stmts...)
}

// What a materialized view holds can depend on who fills it.
func TestImportedMaterializedViewsIntegration(t *testing.T) {
	env := newLiveEnv(t)
	for _, trusted := range []bool{false, true} {
		src, tgt := env.cleared(t, []string{"filled", "filled_here", "filled_there"}, []string{"filler", "other_filler"})
		execAll(t, src, `CREATE ROLE filler LOGIN PASSWORD 'apppw'`, `CREATE DATABASE filled OWNER filler`)
		env.as(t, env.src, "filler", "filled",
			`CREATE TABLE public.orders (id int, who text)`, `INSERT INTO public.orders SELECT g, 'filler' FROM generate_series(1, 20) g`,
			`CREATE MATERIALIZED VIEW public.a_mine AS SELECT * FROM public.orders WHERE who = current_user`,
			`CREATE VIEW public.b_mine AS SELECT id FROM public.a_mine`,
			`CREATE MATERIALIZED VIEW public."A first" AS SELECT count(*) FROM public.b_mine`,
			`CREATE MATERIALIZED VIEW public.stale AS SELECT count(*) FROM public.orders`,
			`CREATE MATERIALIZED VIEW public.never AS SELECT 1 AS one WITH NO DATA`,
			`CREATE MATERIALIZED VIEW public.same AS SELECT max(id) FROM public.orders`,
			`INSERT INTO public.orders VALUES (3, 'someone')`)
		execAll(t, tgt, `CREATE ROLE filler LOGIN PASSWORD 'apppw'`, `CREATE ROLE other_filler LOGIN PASSWORD 'apppw'`,
			`CREATE DATABASE filled_here OWNER filler`, `CREATE DATABASE filled_there OWNER other_filler`)

		rec, err := env.single(t, "filled", "filled_here", trusted, false)
		require.NoError(t, err, errorStderr(err))
		here := env.connect(t, env.tgt, "postgres", env.pw, "filled_here")
		require.Equal(t, int64(20), scalar[int64](t, here, `SELECT count(*) FROM public.a_mine`))
		require.Equal(t, int64(20), scalar[int64](t, here, `SELECT count FROM public."A first"`), "filled after what it reads")
		require.False(t, scalar[bool](t, here, `SELECT relispopulated FROM pg_class WHERE relname = 'never'`))
		require.Contains(t, rec.notes, `public.stale (1 row on the source, 1 here)`, "other content than on the source")
		require.NotContains(t, rec.notes, "a_mine")
		require.NotContains(t, rec.notes, "public.same")

		rec, err = env.single(t, "filled", "filled_there", trusted, false)
		require.NoError(t, err, errorStderr(err))
		require.Contains(t, rec.notes, `public.a_mine (20 rows on the source, 0 here)`, "another owner sees other rows")
		requireNoLeftovers(t, tgt)

		dropAll(t, tgt, []string{"filled"}, nil)
		rec, err = env.cluster(t, []string{"filled"}, trusted)
		require.NoError(t, err)
		require.Contains(t, rec.notes, `public.stale (1 row on the source, 1 here)`)
		require.NotContains(t, rec.notes, "a_mine")
	}
}

// Replace gives the logins what they had on the objects of the same name.
func TestReplacementKeepsEveryRightIntegration(t *testing.T) {
	env := newLiveEnv(t)
	for _, trusted := range []bool{false, true} {
		src, tgt := env.cleared(t, []string{"kept_src", "kept"}, []string{"kept_owner", "caller", "other_owner"})
		objects := []string{
			`CREATE FUNCTION public.api(a int) RETURNS int LANGUAGE sql AS 'SELECT 1'`, `CREATE PROCEDURE public.job() LANGUAGE sql AS 'SELECT 1'`,
			`CREATE TYPE public.mood AS ENUM ('ok')`, `CREATE DOMAIN public.pos AS int CHECK (VALUE > 0)`, `CREATE TYPE public.pair AS (a int, b int)`,
			`CREATE TYPE public.open_type AS ENUM ('ok')`, `CREATE SCHEMA sales`, `CREATE TABLE sales.t (id int, secret text)`,
		}
		execAll(t, src, `CREATE DATABASE kept_src`)
		env.as(t, env.src, "postgres", "kept_src", append(objects, `REVOKE ALL ON FUNCTION public.api(int) FROM PUBLIC`, `REVOKE ALL ON PROCEDURE public.job() FROM PUBLIC`)...)
		execAll(t, tgt, `CREATE ROLE kept_owner LOGIN PASSWORD 'apppw'`, `CREATE ROLE caller`, `CREATE ROLE other_owner`, `CREATE DATABASE kept OWNER kept_owner`)
		env.as(t, env.tgt, "kept_owner", "kept", append(objects,
			// Everybody can call it. The import closes it, and then this right is all the caller has.
			`GRANT EXECUTE ON FUNCTION public.api(int) TO caller WITH GRANT OPTION`,
			`REVOKE ALL ON PROCEDURE public.job() FROM PUBLIC`, `GRANT EXECUTE ON PROCEDURE public.job() TO caller`,
			`REVOKE ALL ON TYPE public.mood FROM PUBLIC`, `GRANT USAGE ON TYPE public.mood TO caller`,
			`REVOKE ALL ON DOMAIN public.pos FROM PUBLIC`, `GRANT USAGE ON DOMAIN public.pos TO caller`,
			`REVOKE ALL ON TYPE public.pair FROM PUBLIC`,
			`GRANT SELECT (id), UPDATE (id) ON sales.t TO caller`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA sales GRANT SELECT ON TABLES TO caller`)...)
		env.as(t, env.tgt, "postgres", "kept", `ALTER TYPE public.pair OWNER TO other_owner`)

		rec, err := env.single(t, "kept_src", "kept", trusted, true)
		require.NoError(t, err, errorStderr(err))
		c := env.connect(t, env.tgt, "postgres", env.pw, "kept")
		for _, r := range []struct {
			has  bool
			what string
		}{
			{true, `has_function_privilege('caller', 'public.api(int)', 'EXECUTE WITH GRANT OPTION')`},
			{true, `has_function_privilege('caller', 'public.job()', 'EXECUTE')`},
			{true, `has_type_privilege('caller', 'public.mood', 'USAGE')`}, {false, `has_type_privilege('other_owner', 'public.mood', 'USAGE')`},
			{true, `has_type_privilege('caller', 'public.pos', 'USAGE')`}, {false, `has_type_privilege('other_owner', 'public.pos', 'USAGE')`},
			{true, `has_type_privilege('other_owner', 'public.pair', 'USAGE')`}, {false, `has_type_privilege('caller', 'public.pair', 'USAGE')`},
			{true, `has_type_privilege('caller', 'public.open_type', 'USAGE')`},
			{true, `has_column_privilege('caller', 'sales.t', 'id', 'SELECT')`}, {true, `has_column_privilege('caller', 'sales.t', 'id', 'UPDATE')`},
			{false, `has_column_privilege('caller', 'sales.t', 'secret', 'SELECT')`},
			{false, `has_function_privilege('other_owner', 'public.api(int)', 'EXECUTE')`},
		} {
			require.Equal(t, r.has, scalar[bool](t, c, `SELECT `+r.what), r.what)
		}
		env.as(t, env.tgt, "kept_owner", "kept", `CREATE TABLE sales.later (id int)`)
		require.True(t, scalar[bool](t, c, `SELECT has_table_privilege('caller', 'sales.later', 'SELECT')`), "default privileges of another schema")
		require.NotContains(t, rec.notes, "single columns")
	}
}

// What the owner gives by default is for new objects. Rights somebody took back from an
// object before the replacement stay taken back.
func TestReplacementOpensNothingAgainIntegration(t *testing.T) {
	env := newLiveEnv(t)
	for _, trusted := range []bool{false, true} {
		src, tgt := env.cleared(t, []string{"closed_src", "closed"}, []string{"closed_owner", "closed_reader", "closed_app"})
		objects := []string{
			`CREATE TABLE public.salaries (id int)`, `CREATE TABLE public.prices (id int)`, `CREATE SEQUENCE public.numbers`, `CREATE VIEW public.seen AS SELECT 1 AS id`,
			`CREATE FUNCTION public.pay() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
			// Everyone may use these, although new ones here are for the owner only.
			`CREATE FUNCTION public.open() RETURNS int LANGUAGE sql AS 'SELECT 1'`, `CREATE TYPE public.color AS ENUM ('red')`, `CREATE EXTENSION pg_trgm SCHEMA public`,
			`CREATE FUNCTION public.shut() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		}
		execAll(t, src, `CREATE DATABASE closed_src`)
		env.as(t, env.src, "postgres", "closed_src", append(objects, `CREATE TABLE public.added (id int)`, `CREATE FUNCTION public.fresh() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
			`REVOKE ALL ON FUNCTION public.shut() FROM PUBLIC`)...)
		execAll(t, tgt, `CREATE ROLE closed_owner LOGIN PASSWORD 'apppw'`, `CREATE ROLE closed_reader`, `CREATE ROLE closed_app LOGIN`, `CREATE DATABASE closed OWNER closed_owner`,
			`COMMENT ON ROLE closed_app IS `+core.QuoteLiteral(admin.LoginMarker("closed", admin.LoginApp)), `GRANT CONNECT ON DATABASE closed TO closed_app`)
		env.as(t, env.tgt, "closed_owner", "closed", slices.Concat([]string{
			`ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO closed_reader, PUBLIC`, `ALTER DEFAULT PRIVILEGES GRANT USAGE ON SEQUENCES TO closed_reader`,
			`ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC`, `ALTER DEFAULT PRIVILEGES REVOKE USAGE ON TYPES FROM PUBLIC`, `ALTER DEFAULT PRIVILEGES GRANT EXECUTE ON FUNCTIONS TO closed_reader`,
			`ALTER DEFAULT PRIVILEGES GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO closed_app`,
		}, objects, []string{
			`REVOKE ALL ON public.salaries, public.seen FROM closed_reader, PUBLIC`, `REVOKE ALL ON SEQUENCE public.numbers FROM closed_reader`,
			`REVOKE ALL ON FUNCTION public.pay() FROM closed_reader`, `REVOKE INSERT, UPDATE, DELETE ON public.prices FROM closed_app`,
			`GRANT EXECUTE ON FUNCTION public.open(), public.shut() TO PUBLIC`, `GRANT USAGE ON TYPE public.color TO PUBLIC`,
		})...)
		env.as(t, env.tgt, "postgres", "closed", `REVOKE USAGE ON LANGUAGE plpgsql FROM PUBLIC`, `REVOKE EXECUTE ON FUNCTION pg_catalog.pg_sleep(float8) FROM PUBLIC`,
			`GRANT EXECUTE ON FUNCTION pg_catalog.pg_sleep(float8) TO closed_app`)

		_, err := env.single(t, "closed_src", "closed", trusted, true)
		require.NoError(t, err, errorStderr(err))
		c := env.connect(t, env.tgt, "postgres", env.pw, "closed")
		for _, r := range []struct {
			has  bool
			what string
		}{
			{false, `has_table_privilege('closed_reader', 'public.salaries', 'SELECT')`}, {false, `has_table_privilege('closed_reader', 'public.seen', 'SELECT')`},
			{false, `has_sequence_privilege('closed_reader', 'public.numbers', 'USAGE')`}, {false, `has_function_privilege('closed_reader', 'public.pay()', 'EXECUTE')`},
			{false, `has_table_privilege('closed_app', 'public.prices', 'INSERT, UPDATE, DELETE')`}, {true, `has_table_privilege('closed_app', 'public.prices', 'SELECT')`},
			{true, `has_table_privilege('closed_app', 'public.salaries', 'INSERT')`},
			{true, `has_table_privilege('closed_reader', 'public.prices', 'SELECT')`}, {true, `has_table_privilege('closed_reader', 'public.added', 'SELECT')`},
			{true, `has_table_privilege('closed_app', 'public.added', 'INSERT')`},
			{false, `has_language_privilege('closed_app', 'plpgsql', 'USAGE')`}, {false, `has_function_privilege('closed_owner', 'pg_catalog.pg_sleep(float8)', 'EXECUTE')`},
			{true, `has_function_privilege('closed_app', 'pg_catalog.pg_sleep(float8)', 'EXECUTE')`},
			{true, `has_function_privilege('closed_app', 'public.open()', 'EXECUTE')`}, {true, `has_type_privilege('closed_app', 'public.color', 'USAGE')`},
			{true, `has_function_privilege('closed_app', 'public.similarity(text, text)', 'EXECUTE')`},
			{false, `has_function_privilege('closed_app', 'public.shut()', 'EXECUTE')`}, {false, `has_function_privilege('closed_app', 'public.fresh()', 'EXECUTE')`},
		} {
			require.Equal(t, r.has, scalar[bool](t, c, `SELECT `+r.what), "%s, trusted %v", r.what, trusted)
		}
	}
}

// PostgreSQL 16 has a membership once per role that granted it, each with its options.
func TestImportKeepsMembershipsIntegration(t *testing.T) {
	env := newLiveEnv(t)
	roles := []string{"m_app", "m_admin", "m_none", "m_one", "m_two", "m_group"}
	src, _ := env.cleared(t, []string{"members"}, roles)
	if scalar[int](t, src, `SELECT current_setting('server_version_num')::int`) < 160000 {
		t.Skip("one row per membership before PostgreSQL 16")
	}
	execAll(t, src, `CREATE DATABASE members`, `CREATE ROLE m_group`, `CREATE ROLE m_one`, `CREATE ROLE m_two`, `CREATE ROLE m_app`, `CREATE ROLE m_admin`, `CREATE ROLE m_none`,
		`GRANT m_group TO m_one, m_two WITH ADMIN OPTION`,
		`GRANT m_group TO m_app WITH INHERIT TRUE, SET FALSE GRANTED BY m_one`, `GRANT m_group TO m_app WITH INHERIT FALSE, SET TRUE GRANTED BY m_two`,
		`GRANT m_group TO m_admin WITH ADMIN TRUE, INHERIT FALSE, SET FALSE GRANTED BY m_one`, `GRANT m_group TO m_admin WITH INHERIT FALSE, SET FALSE GRANTED BY m_two`,
		`GRANT m_group TO m_none WITH INHERIT FALSE, SET FALSE`)
	const held = `SELECT string_agg(format('%s admin=%s inherit=%s set=%s', m, a, i, s), E'\n' ORDER BY m) FROM (SELECT member::regrole::text AS m, bool_or(admin_option) AS a,
		bool_or(inherit_option) AS i, bool_or(set_option) AS s FROM pg_auth_members WHERE roleid = 'm_group'::regrole AND member <> 'postgres'::regrole GROUP BY 1) x`
	_, err := env.cluster(t, []string{"members"}, false, roles...)
	require.NoError(t, err)
	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	require.Equal(t, scalar[string](t, src, held), scalar[string](t, tgt, held))
}

func TestImportKeepsConnectionLimitsIntegration(t *testing.T) {
	env := newLiveEnv(t)
	limit := func(c *pgx.Conn, db string) int {
		return scalar[int](t, c, `SELECT datconnlimit FROM pg_database WHERE datname = $1`, db)
	}
	for _, trusted := range []bool{false, true} {
		src, tgt := env.cleared(t, []string{"parked", "parked_here", "parked_full"}, []string{"parker"})
		execAll(t, src, `CREATE ROLE parker LOGIN PASSWORD 'apppw'`, `CREATE DATABASE parked OWNER parker CONNECTION LIMIT 0`)
		env.as(t, env.src, "postgres", "parked", `CREATE TABLE public.x (id int)`, `INSERT INTO public.x VALUES (1)`, `ALTER TABLE public.x OWNER TO parker`,
			`CREATE MATERIALIZED VIEW public.m AS SELECT * FROM public.x`, `ALTER MATERIALIZED VIEW public.m OWNER TO parker`)
		for range 2 { // new, and replaced
			_, err := env.cluster(t, []string{"parked"}, trusted)
			require.NoError(t, err)
			require.Zero(t, limit(tgt, "parked"))
		}
		execAll(t, tgt, `CREATE DATABASE parked_here OWNER parker CONNECTION LIMIT 0`)
		for _, overwrite := range []bool{false, true} { // empty, and replaced
			_, err := env.single(t, "parked", "parked_here", trusted, overwrite)
			require.NoError(t, err, errorStderr(err))
			require.Zero(t, limit(tgt, "parked_here"))
		}
		// Its contents stay, so the temporary role has to log in here.
		execAll(t, tgt, `CREATE DATABASE parked_full CONNECTION LIMIT 0`)
		env.as(t, env.tgt, "postgres", "parked_full", `CREATE FUNCTION public.mine() RETURNS int LANGUAGE sql AS 'SELECT 1'`)
		before := serverState(t, tgt)
		_, err := env.single(t, "parked", "parked_full", trusted, false)
		require.ErrorContains(t, err, "function public.mine()")
		require.Equal(t, before, serverState(t, tgt))
	}
}

// Everybody may change these objects, and still the import must not.
func TestFailedImportLeavesDataAloneIntegration(t *testing.T) {
	env := newLiveEnv(t)
	for _, trusted := range []bool{false, true} {
		src, tgt := env.cleared(t, []string{"numbers", "numbers_here"}, []string{"counter"})
		execAll(t, src, `CREATE DATABASE numbers`)
		env.as(t, env.src, "postgres", "numbers", `CREATE EXTENSION hstore`, `CREATE SEQUENCE public.invoice`, `SELECT setval('public.invoice', 5)`,
			`CREATE TABLE public.a (id int)`, `INSERT INTO public.a VALUES (1)`, `CREATE TABLE public.remote (id int)`, `INSERT INTO public.remote VALUES (1)`)
		execAll(t, tgt, `CREATE ROLE counter LOGIN PASSWORD 'apppw'`, `CREATE DATABASE numbers_here OWNER counter`)
		env.as(t, env.tgt, "counter", "numbers_here", `CREATE SEQUENCE public.invoice`, `SELECT setval('public.invoice', 9000)`,
			`GRANT ALL ON SEQUENCE public.invoice TO PUBLIC`)
		state := func() string {
			c := env.connect(t, env.tgt, "postgres", env.pw, "numbers_here")
			defer c.Close(context.Background())
			return scalar[string](t, c, `SELECT (SELECT last_value::text FROM public.invoice) || (SELECT string_agg(extname, ',') FROM pg_extension) ||
				(SELECT string_agg(relname, ',' ORDER BY relname) FROM pg_class WHERE relnamespace = 'public'::regnamespace) ||
				(SELECT nspowner::regrole::text || coalesce(nspacl::text, '') FROM pg_namespace WHERE nspname = 'public')`)
		}
		before, server := state(), serverState(t, tgt)
		_, err := env.single(t, "numbers", "numbers_here", trusted, false)
		require.Error(t, err)
		require.Equal(t, before, state())
		require.Equal(t, server, serverState(t, tgt))
	}
}

// What template1 puts into every new database is nothing to lose, until somebody changes it.
func TestImportKeepsWhatChangedSinceTemplate1Integration(t *testing.T) {
	env := newLiveEnv(t)
	src, tgt := env.cleared(t, []string{"templated", "templated_here"}, nil)
	execAll(t, src, `CREATE DATABASE templated`)
	drop := []string{`DROP FUNCTION IF EXISTS public.tpl_f()`, `DROP VIEW IF EXISTS public.tpl_v`, `DROP SEQUENCE IF EXISTS public.tpl_s`, `DROP TYPE IF EXISTS public.tpl_e`,
		`SELECT lo_unlink(oid) FROM pg_largeobject_metadata WHERE oid = 880001`}
	t.Cleanup(func() { env.as(t, env.tgt, "postgres", "template1", drop...) })
	env.as(t, env.tgt, "postgres", "template1", append(drop, `CREATE FUNCTION public.tpl_f() RETURNS int LANGUAGE sql AS 'SELECT 1'`, `CREATE VIEW public.tpl_v AS SELECT 1 AS a`,
		`CREATE SEQUENCE public.tpl_s`, `CREATE TYPE public.tpl_e AS ENUM ('a')`, `SELECT lo_from_bytea(880001, 'template')`)...)
	for change, what := range map[string]string{
		`SELECT 1`: "",
		`CREATE OR REPLACE FUNCTION public.tpl_f() RETURNS int LANGUAGE sql AS 'SELECT 2'`: "function public.tpl_f()",
		`CREATE OR REPLACE VIEW public.tpl_v AS SELECT 2 AS a`:                             "view public.tpl_v",
		`SELECT nextval('public.tpl_s')`:                                                   "sequence public.tpl_s",
		`SELECT setval('public.tpl_s', 7, false)`:                                          "sequence public.tpl_s",
		`ALTER SEQUENCE public.tpl_s INCREMENT 5`:                                          "sequence public.tpl_s",
		`ALTER TYPE public.tpl_e ADD VALUE 'b'`:                                            "type public.tpl_e",
		`SELECT lo_put(880001, 0, 'mine')`:                                                 "large object 880001",
	} {
		execAll(t, tgt, `DROP DATABASE IF EXISTS templated_here`, `CREATE DATABASE templated_here`)
		env.as(t, env.tgt, "postgres", "templated_here", change)
		before := serverState(t, tgt)
		_, err := env.single(t, "templated", "templated_here", true, false)
		if what == "" {
			require.NoError(t, err, errorStderr(err))
			continue
		}
		require.ErrorContains(t, err, what)
		require.Equal(t, before, serverState(t, tgt))
	}
}

func TestReplacementKeepsLocaleIntegration(t *testing.T) {
	env := newLiveEnv(t)
	version := scalar[int](t, env.connect(t, env.tgt, "postgres", env.pw, "postgres"), `SELECT current_setting('server_version_num')::int`)
	locales := []string{`ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C'`, `ENCODING 'SQL_ASCII' LC_COLLATE 'C' LC_CTYPE 'C'`,
		`ENCODING 'UTF8' LOCALE_PROVIDER icu ICU_LOCALE 'de-AT' LC_COLLATE 'C.UTF-8' LC_CTYPE 'C.UTF-8'`}
	if version >= 170000 {
		locales = append(locales, `LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8'`)
	}
	const facts = `SELECT (to_jsonb(d) - '{oid,datdba,datacl,datfrozenxid,datminmxid,dattablespace,datcollversion}'::text[])::text FROM pg_database d WHERE datname = 'spoken'`
	for _, trusted := range []bool{false, true} {
		for _, locale := range locales {
			src, tgt := env.cleared(t, []string{"spoken_src", "spoken"}, []string{"speaker"})
			execAll(t, src, `CREATE DATABASE spoken_src`)
			env.as(t, env.src, "postgres", "spoken_src", `CREATE TABLE public.t (n text)`, `INSERT INTO public.t VALUES ('a')`)
			execAll(t, tgt, `CREATE ROLE speaker LOGIN PASSWORD 'apppw'`, `CREATE DATABASE spoken OWNER speaker TEMPLATE template0 `+locale)
			before := scalar[string](t, tgt, facts)
			_, err := env.single(t, "spoken_src", "spoken", trusted, true)
			require.NoError(t, err, errorStderr(err))
			require.Equal(t, before, scalar[string](t, tgt, facts))
		}
		// A combination this server doesn't create any more: stop before anything is written.
		src, tgt := env.cleared(t, []string{"spoken_src", "spoken"}, nil)
		const odd = `UPDATE pg_database SET encoding = pg_char_to_encoding('LATIN1') WHERE datname = `
		execAll(t, src, `CREATE DATABASE spoken_src TEMPLATE template0 ENCODING 'UTF8' LC_COLLATE 'C.UTF-8' LC_CTYPE 'C.UTF-8'`)
		env.as(t, env.src, "postgres", "spoken_src", `CREATE TABLE public.t (n text)`)
		execAll(t, tgt, `CREATE DATABASE spoken TEMPLATE template0 ENCODING 'UTF8' LC_COLLATE 'C.UTF-8' LC_CTYPE 'C.UTF-8'`, odd+`'spoken'`)
		before := serverState(t, tgt)
		_, err := env.single(t, "spoken_src", "spoken", trusted, true)
		require.ErrorContains(t, err, "can't create a database like")
		require.Equal(t, before, serverState(t, tgt))
		if trusted {
			execAll(t, src, odd+`'spoken_src'`)
			_, err = env.cluster(t, []string{"spoken_src"}, true)
			require.ErrorContains(t, err, "can't create a database like")
			require.Equal(t, before, serverState(t, tgt))
		}
	}
}

func TestImportNamesWhatThePostgresDatabaseHoldsIntegration(t *testing.T) {
	env := newLiveEnv(t)
	src, tgt := env.cleared(t, []string{"plain", "from_postgres"}, nil)
	clean := []string{`DROP TABLE IF EXISTS public.in_postgres`}
	execAll(t, src, append(clean, `CREATE DATABASE plain`, `CREATE TABLE public.in_postgres AS SELECT 1 AS id`)...)
	defer execAll(t, src, clean...)
	before := serverState(t, tgt)
	_, err := env.cluster(t, []string{"plain", "postgres"}, false)
	require.ErrorContains(t, err, "table public.in_postgres")
	require.Equal(t, before, serverState(t, tgt), "the person is told before anything is written")
	rec, err := env.cluster(t, []string{"plain"}, false)
	require.NoError(t, err, errorStderr(err))
	require.Contains(t, rec.notes, "table public.in_postgres")

	for _, trusted := range []bool{false, true} {
		execAll(t, tgt, `DROP DATABASE IF EXISTS from_postgres`, `DROP DATABASE IF EXISTS plain`)
		run := func(name string, replace bool) error {
			job := env.clusterJob(t, []string{"plain", "postgres"})
			job.ExistingRoles, job.PostgresAs, job.Overwrite = env.rolesHere(t, nil), name, replace
			o := env.orch(t)
			o.SetTrustedSource(trusted)
			return o.Direct(context.Background(), job, &notesText{})
		}
		before = serverState(t, tgt)
		for _, taken := range []string{"plain", "template1"} {
			require.ErrorContains(t, run(taken, false), "another database has that name")
		}
		require.Equal(t, before, serverState(t, tgt))
		for _, replace := range []bool{false, true} {
			err = run("from_postgres", replace)
			require.NoError(t, err, errorStderr(err))
			c := env.connect(t, env.tgt, "postgres", env.pw, "from_postgres")
			require.Equal(t, 1, scalar[int](t, c, `SELECT id FROM public.in_postgres`))
			require.False(t, scalar[bool](t, tgt, `SELECT to_regclass('public.in_postgres') IS NOT NULL`), "this server's own database postgres stays as it is")
			c.Close(context.Background())
		}
	}
}
