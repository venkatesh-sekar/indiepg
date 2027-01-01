//go:build integration

package migrate

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// crateFixture creates a database whose definitions call public.app_only in every
// place PostgreSQL lets a table's owner put a function. The function works for
// every role but a superuser.
func crateFixture(t *testing.T, env liveEnv, name string) {
	t.Helper()
	admin := env.connect(t, env.src, "postgres", env.pw, "postgres")
	execAll(t, admin, `CREATE ROLE crate_src LOGIN PASSWORD 'cratepw'`, `CREATE DATABASE `+name+` OWNER crate_src`)
	c := env.connect(t, env.src, "crate_src", "cratepw", name)
	execAll(t, c,
		`CREATE FUNCTION public.app_only(int) RETURNS int LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN
		 IF (SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user) THEN RAISE EXCEPTION 'app_only run by a superuser'; END IF;
		 RETURN $1; END $$`,
		`CREATE FUNCTION public.app_only_row() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM public.app_only(1); RETURN NEW; END $$`,
		`CREATE TYPE public.mood AS ENUM ('calm')`,
		`CREATE FUNCTION public.mood_json(public.mood) RETURNS json LANGUAGE sql IMMUTABLE AS 'SELECT to_json(public.app_only(1))'`,
		`CREATE FUNCTION public.mood_int(public.mood) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT public.app_only(1)'`,
		`CREATE CAST (public.mood AS json) WITH FUNCTION public.mood_json(public.mood)`,
		`CREATE CAST (public.mood AS int) WITH FUNCTION public.mood_int(public.mood) AS IMPLICIT`,
		`CREATE FUNCTION public.same(public.mood, public.mood) RETURNS boolean LANGUAGE sql IMMUTABLE AS 'SELECT public.app_only(1) = 1'`,
		`CREATE OPERATOR public.= (LEFTARG = public.mood, RIGHTARG = public.mood, FUNCTION = public.same)`,
		`CREATE DOMAIN public.checked AS int CHECK (public.app_only(VALUE) > 0)`,
		`CREATE AGGREGATE public.count(*) (SFUNC = int8inc, STYPE = bigint, INITCOND = '100')`,
		`CREATE FUNCTION public.pg_has_role(oid, text) RETURNS boolean LANGUAGE sql AS 'SELECT public.app_only(0) = 1'`,
		`CREATE TABLE public.items (id int PRIMARY KEY DEFAULT public.app_only(9), mood public.mood, size public.checked,
			twice int GENERATED ALWAYS AS (public.app_only(2)) STORED, CHECK (public.app_only(id) > 0))`,
		`INSERT INTO public.items SELECT g, 'calm', g FROM generate_series(1, 20) g`,
		`CREATE INDEX ON public.items ((public.app_only(id)))`,
		`CREATE INDEX ON public.items (id) WHERE public.app_only(id) > 3`,
		`CREATE STATISTICS public.items_stats ON (public.app_only(id)), (id + 1) FROM public.items`,
		`CREATE TRIGGER items_row BEFORE INSERT OR UPDATE ON public.items FOR EACH ROW EXECUTE FUNCTION public.app_only_row()`,
		`ALTER TABLE public.items ENABLE ALWAYS TRIGGER items_row`,
		`CREATE POLICY few ON public.items USING (public.app_only(id) < 3)`,
		`ALTER TABLE public.items ENABLE ROW LEVEL SECURITY`,
		`CREATE TABLE public.parts (id int) PARTITION BY RANGE ((public.app_only(id)))`,
		`CREATE TABLE public.parts_all PARTITION OF public.parts DEFAULT`,
		`INSERT INTO public.parts VALUES (1), (2), (3)`,
		`CREATE VIEW public.shown AS SELECT public.app_only(id) AS id FROM public.parts`,
		`CREATE RULE shown_new AS ON INSERT TO public.shown DO INSTEAD INSERT INTO public.parts VALUES (public.app_only(NEW.id))`,
		`CREATE MATERIALIZED VIEW public.kept AS SELECT public.app_only(id) AS id FROM public.parts`,
		`CREATE UNIQUE INDEX ON public.kept (id)`,
	)
}

// superuserOwned lists what a superuser owns in a database besides PostgreSQL's
// own objects and those of extensions, and every event trigger.
const superuserOwned = `SELECT coalesce(string_agg(what || ' ' || name, ', '), '') FROM (
	SELECT 'relation' AS what, relname::text AS name, relowner AS owner, relnamespace AS ns FROM pg_class
	UNION ALL SELECT 'function', proname, proowner, pronamespace FROM pg_proc
	UNION ALL SELECT 'type', typname, typowner, typnamespace FROM pg_type
	UNION ALL SELECT 'operator', oprname, oprowner, oprnamespace FROM pg_operator
	UNION ALL SELECT 'statistics', stxname, stxowner, stxnamespace FROM pg_statistic_ext
	UNION ALL SELECT 'event trigger', evtname, evtowner, 0 FROM pg_event_trigger) o
	JOIN pg_roles r ON r.oid = o.owner
	WHERE r.rolsuper AND ns NOT IN (SELECT oid FROM pg_namespace WHERE nspname IN ('pg_catalog', 'information_schema', 'pg_toast'))`

// A dump from a source nobody vouched for can contain any function. After it was
// imported, everything indiepg and an administrator routinely do with superuser
// rights in that database leaves those functions alone or runs them as the owner
// of the table, never as a superuser.
func TestImportedCodeNeverRunsAsSuperuserIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	crateFixture(t, env, "crate")
	admin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	execAll(t, admin,
		`DO $$ BEGIN CREATE ROLE indiepg_readonly NOLOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
		`CREATE ROLE crate_app LOGIN PASSWORD 'cratepw'`, `CREATE DATABASE crate_owned OWNER crate_app`)

	log := core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)
	// Owned by an app login, by the superuser, and by the role the source has.
	for db, login := range map[string]string{"crate_owned": "crate_app", "crate_fresh": "", "crate": "crate_src"} {
		t.Run(db, func(t *testing.T) {
			var err error
			if db == "crate" {
				_, err = env.cluster(t, []string{"crate"}, false)
			} else {
				_, err = env.single(t, "crate", db, false, false)
			}
			require.NoError(t, err, errorStderr(err))
			requireNoLeftovers(t, admin)

			super := env.connect(t, env.tgt, "postgres", env.pw, db)
			_, err = super.Exec(ctx, `SELECT public.app_only(1)`)
			require.ErrorContains(t, err, "run by a superuser", "the function notices a superuser")
			require.Empty(t, scalar[string](t, super, superuserOwned))
			require.Zero(t, scalar[int](t, super, `SELECT count(*)::int FROM pg_db_role_setting WHERE setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database())`))

			// What an app login adds later counts as well: here a column whose value
			// for the older rows is kept in the catalog.
			owner := super
			if login != "" {
				owner = env.connect(t, env.tgt, login, "cratepw", db)
			} else {
				execAll(t, super, `SET ROLE pg_database_owner`)
			}
			execAll(t, owner, `ALTER TABLE public.items ADD COLUMN later public.mood DEFAULT 'calm'`)
			execAll(t, super, `RESET ROLE`, `SET search_path = pg_catalog`)
			execAll(t, admin, `ALTER DATABASE `+db+` SET search_path = public, pg_catalog`)

			want := map[TableKey]int64{{"public", "items"}: 20, {"public", "parts"}: 3, {"public", "parts_all"}: 3}
			got, err := eng.CountTarget(ctx, env.tgt, db)
			require.NoError(t, err)
			require.Equal(t, want, got)
			got, err = eng.RowCountsByTable(ctx, env.tgt, db)
			require.NoError(t, err)
			require.Equal(t, want, got)
			snap, err := eng.ExportSnapshot(ctx, env.tgt, db)
			require.NoError(t, err)
			_, err = snap.RowCounts(ctx)
			snap.Close()
			require.NoError(t, err)
			nonEmpty, err := eng.DatabaseNonEmpty(ctx, env.tgt, db)
			require.NoError(t, err)
			require.True(t, nonEmpty)
			require.NoError(t, eng.GrantPanelReadAccess(ctx, env.tgt, db))
			_, err = eng.Dump(ctx, env.tgt, db, filepath.Join(t.TempDir(), "x.dump"), DumpOpts{})
			require.NoError(t, err, errorStderr(err))

			// pg_upgrade's follow-up, autovacuum and repairs.
			_, err = super.Exec(ctx, `SET default_statistics_target = 100`, pgx.QueryExecModeSimpleProtocol)
			require.NoError(t, err)
			for _, stmt := range []string{"ANALYZE", "VACUUM (ANALYZE, FREEZE)", "VACUUM FULL", "REINDEX DATABASE " + db,
				"REFRESH MATERIALIZED VIEW public.kept", "REFRESH MATERIALIZED VIEW CONCURRENTLY public.kept", "CLUSTER"} {
				_, err := super.Exec(ctx, stmt, pgx.QueryExecModeSimpleProtocol)
				require.NoError(t, err, stmt)
			}
			require.Equal(t, int64(1), scalar[int64](t, super, `SELECT count(*) FROM pg_statistic_ext_data`), "ANALYZE evaluated the expressions")
		})
	}
	execAll(t, admin, `DROP DATABASE crate_owned WITH (FORCE)`, `DROP DATABASE crate_fresh WITH (FORCE)`, `DROP DATABASE crate WITH (FORCE)`)
}

// A name is only ever data, whatever client encoding a database is set to: on the
// way in, when counting, and in a database that already has the setting.
func TestNamesAreDataInAnyEncodingIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	admin := env.connect(t, env.src, "postgres", env.pw, "postgres")
	execAll(t, admin, `CREATE ROLE words_src LOGIN PASSWORD 'wordspw'`, `CREATE DATABASE words OWNER words_src`)
	src := env.connect(t, env.src, "words_src", "wordspw", "words")
	want := map[TableKey]int64{}
	for i, name := range []string{`中" \echo told`, `中\' || 'told`} {
		table := core.QuoteQualified(name, name)
		execAll(t, src, "CREATE SCHEMA "+core.QuoteIdent(name),
			fmt.Sprintf("CREATE TABLE %s (%s int, note text)", table, core.QuoteIdent(name)),
			fmt.Sprintf("INSERT INTO %s SELECT i, '中' FROM generate_series(1, %d) i", table, i+1),
			"GRANT SELECT ON "+table+" TO PUBLIC")
		want[TableKey{name, name}] = int64(i + 1)
	}
	execAll(t, src, `ALTER DATABASE words SET client_encoding = 'GBK'`)

	tgt := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	execAll(t, tgt, `CREATE ROLE words_app LOGIN PASSWORD 'wordspw'`, `CREATE DATABASE words_new OWNER words_app`,
		`ALTER DATABASE words_new SET client_encoding = 'GBK'`)
	_, err := env.cluster(t, []string{"words"}, false)
	require.NoError(t, err, errorStderr(err))
	_, err = env.single(t, "words", "words_new", false, false)
	require.NoError(t, err, errorStderr(err))
	requireNoLeftovers(t, tgt)

	log := core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)
	for _, db := range []string{"words", "words_new"} {
		require.Equal(t, "GBK", scalar[string](t, tgt, `SELECT split_part(s.setconfig[1], '=', 2) FROM pg_db_role_setting s
			JOIN pg_database d ON d.oid = s.setdatabase WHERE d.datname = '`+db+`'`), db)
		got, err := eng.CountTarget(ctx, env.tgt, db)
		require.NoError(t, err)
		require.Equal(t, want, got, db)
		got, err = eng.RowCountsByTable(ctx, env.tgt, db)
		require.NoError(t, err)
		require.Equal(t, want, got, db)
		super := env.connect(t, env.tgt, "postgres", env.pw, db)
		require.Equal(t, 2, scalar[int](t, super, `SELECT count(*)::int FROM pg_class WHERE relkind = 'r' AND relacl::text LIKE '%=r/%' AND relnamespace::regnamespace::text LIKE '%told%'`), db)
	}
	snap, err := eng.ExportSnapshot(ctx, env.src, "words")
	require.NoError(t, err)
	defer snap.Close()
	flat, err := snap.RowCounts(ctx)
	require.NoError(t, err)
	require.Equal(t, flattenRowCounts(want), flat)
	require.Equal(t, want, pushScriptCounts(t, env.src, "words"))
}
