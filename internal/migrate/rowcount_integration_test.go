//go:build integration

package migrate

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// plainCounts is what the counts are checked against: SELECT count(*) on every
// base table information_schema lists.
func plainCounts(t *testing.T, conn *pgx.Conn) map[TableKey]int64 {
	t.Helper()
	rows, err := conn.Query(context.Background(), `SELECT table_schema::text, table_name::text FROM information_schema.tables
		WHERE table_type = 'BASE TABLE' AND table_schema NOT IN ('pg_catalog', 'information_schema')`)
	require.NoError(t, err)
	keys, err := pgx.CollectRows(rows, pgx.RowToStructByPos[TableKey])
	require.NoError(t, err)
	counts := map[TableKey]int64{}
	for _, k := range keys {
		counts[k] = scalar[int64](t, conn, "SELECT count(*) FROM "+core.QuoteQualified(k.Schema, k.Name))
	}
	return counts
}

// shopTables creates tables of every shape a count has to deal with, in several
// schemas of a database with its own search_path.
func shopTables(t *testing.T, env liveEnv, c ConnInfo, db string) *pgx.Conn {
	t.Helper()
	admin := env.connect(t, c, "postgres", env.pw, "postgres")
	execAll(t, admin,
		`DO $$ BEGIN CREATE ROLE shop LOGIN PASSWORD 'shoppw'; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
		fmt.Sprintf(`CREATE DATABASE %s OWNER shop`, core.QuoteIdent(db)),
		fmt.Sprintf(`ALTER DATABASE %s SET search_path = shop, public`, core.QuoteIdent(db)),
	)
	super := env.connect(t, c, "postgres", env.pw, db)
	execAll(t, super, `CREATE EXTENSION pgcrypto WITH SCHEMA public`, `CREATE EXTENSION citext WITH SCHEMA public`)
	conn := env.connect(t, c, "shop", "shoppw", db)
	execAll(t, conn,
		`CREATE SCHEMA shop`,
		`CREATE SCHEMA "Odd "" Schema"`,
		`CREATE TABLE items (id int PRIMARY KEY, name citext, note text)`,
		`INSERT INTO items SELECT g, 'n' || g, E'two\nlines\t\\.' FROM generate_series(1, 30) g`,
		`CREATE TABLE "Odd "" Schema"."it's; a \ table" ("a "" b" text, "drop" int)`,
		`INSERT INTO "Odd "" Schema"."it's; a \ table" VALUES (NULL, 1), ('', 2), (E'\\.', 3), (E'\\. 1', 4)`,
		`CREATE TABLE no_columns ()`,
		`INSERT INTO no_columns DEFAULT VALUES`, `INSERT INTO no_columns DEFAULT VALUES`,
		`CREATE TABLE totals (doubled int GENERATED ALWAYS AS (2) STORED)`,
		`INSERT INTO totals DEFAULT VALUES`,
		`CREATE TABLE empty_one (id int)`,
		`CREATE UNLOGGED TABLE scratch (id int)`, `INSERT INTO scratch VALUES (1), (2)`,
		`CREATE TABLE events (at date, n int) PARTITION BY RANGE (at)`,
		`CREATE TABLE events_old PARTITION OF events FOR VALUES FROM (MINVALUE) TO ('2020-01-01')`,
		`CREATE TABLE events_new PARTITION OF events FOR VALUES FROM ('2020-01-01') TO (MAXVALUE) PARTITION BY LIST (n)`,
		`CREATE TABLE events_new_all PARTITION OF events_new DEFAULT`,
		`INSERT INTO events SELECT '2019-12-20'::date + g, g FROM generate_series(1, 40) g`,
		`CREATE TABLE animals (id int)`, `INSERT INTO animals VALUES (1)`,
		`CREATE TABLE cats (lives int) INHERITS (animals)`, `INSERT INTO cats VALUES (2, 9), (3, 9)`,
		`CREATE VIEW all_items AS SELECT * FROM items`,
		`CREATE TEMP TABLE gone (id int)`,
	)
	return conn
}

func TestRowCountsMatchCountStarIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	log := core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)

	for name, c := range map[string]ConnInfo{"source": env.src, "target": env.tgt} {
		t.Run(name, func(t *testing.T) {
			owner := shopTables(t, env, c, "count_shop")
			want := plainCounts(t, owner)
			require.Len(t, want, 12)

			got, err := eng.RowCountsByTable(ctx, c, "count_shop")
			require.NoError(t, err)
			require.Equal(t, want, got)

			// An ordinary login counts what it may read just the same.
			asOwner := c
			asOwner.User, asOwner.Password = "shop", "shoppw"
			got, err = eng.RowCountsByTable(ctx, asOwner, "count_shop")
			require.NoError(t, err)
			require.Equal(t, want, got)

			snap, err := eng.ExportSnapshot(ctx, c, "count_shop")
			require.NoError(t, err)
			defer snap.Close()
			execAll(t, owner, `INSERT INTO items VALUES (1000)`) // not visible to the snapshot
			frozen, err := snap.RowCounts(ctx)
			require.NoError(t, err)
			require.Equal(t, flattenRowCounts(want), frozen)
		})
	}
}

// attachFunctions adds tables whose definitions call a function that only works
// for the tables' owner.
func attachFunctions(t *testing.T, owner *pgx.Conn) {
	t.Helper()
	execAll(t, owner,
		`CREATE FUNCTION shop.step(int) RETURNS int LANGUAGE plpgsql IMMUTABLE AS
		 $$ BEGIN IF current_user <> 'shop' THEN RAISE EXCEPTION 'used by %', current_user; END IF; RETURN $1; END $$`,
		`CREATE TABLE by_index (id int)`, `CREATE INDEX ON by_index ((id + shop.step(1)))`,
		`CREATE TABLE by_filter (id int)`, `CREATE INDEX ON by_filter (id) WHERE id > shop.step(1)`,
		`CREATE TABLE by_stats (id int)`, `CREATE STATISTICS by_stats_x ON (id + shop.step(1)) FROM by_stats`,
		`CREATE TABLE by_key (id int) PARTITION BY RANGE ((id + shop.step(1)))`,
		`CREATE TABLE by_key_all PARTITION OF by_key DEFAULT`,
		`INSERT INTO by_index VALUES (1)`, `INSERT INTO by_filter VALUES (1), (2)`,
		`INSERT INTO by_stats VALUES (1), (2), (3)`, `INSERT INTO by_key VALUES (1), (2), (3), (4)`,
		// The value older rows have in a column added later is kept in the catalog.
		`CREATE TYPE shop.mood AS ENUM ('calm')`,
		`CREATE FUNCTION shop.mood_json(shop.mood) RETURNS json LANGUAGE plpgsql IMMUTABLE AS
		 $$ BEGIN RETURN to_json(shop.step(1)); END $$`,
		`CREATE CAST (shop.mood AS json) WITH FUNCTION shop.mood_json(shop.mood)`,
		`CREATE TABLE by_type (id int)`, `INSERT INTO by_type VALUES (1), (2)`,
		`ALTER TABLE by_type ADD COLUMN mood shop.mood NOT NULL DEFAULT 'calm'`,
	)
}

// A count reads rows and nothing else: what a table's owner attached to the
// table, or put next to it under a familiar name, stays out of it.
func TestRowCountsReadRowsOnlyIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	log := core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)

	for name, c := range map[string]ConnInfo{"source": env.src, "target": env.tgt} {
		t.Run(name, func(t *testing.T) {
			owner := shopTables(t, env, c, "count_attached")
			attachFunctions(t, owner)
			want := plainCounts(t, owner)

			got, err := eng.RowCountsByTable(ctx, c, "count_attached")
			require.NoError(t, err)
			require.Equal(t, want, got)

			snap, err := eng.ExportSnapshot(ctx, c, "count_attached")
			require.NoError(t, err)
			defer snap.Close()
			frozen, err := snap.RowCounts(ctx)
			require.NoError(t, err)
			require.Equal(t, flattenRowCounts(want), frozen)
		})
	}
}

// reuseNames adds functions named like the built-in ones our statements call, with
// other results: a statement that picks them up lists no table at all.
func reuseNames(t *testing.T, owner *pgx.Conn) {
	t.Helper()
	execAll(t, owner, `CREATE AGGREGATE shop.count(*) (SFUNC = int8inc, STYPE = bigint, INITCOND = '100')`)
	for _, name := range []string{"pg_has_role", "has_table_privilege", "has_any_column_privilege"} {
		execAll(t, owner, "CREATE FUNCTION shop."+name+"(oid, text) RETURNS boolean LANGUAGE sql AS 'SELECT false'")
	}
}

// Names in our statements mean PostgreSQL's own functions and operators, whatever
// a database puts next to its tables and wherever its search_path points.
func TestRowCountsUseBuiltInNamesIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	log := core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)
	owner := shopTables(t, env, env.src, "count_names")
	reuseNames(t, owner)
	super := env.connect(t, env.src, "postgres", env.pw, "count_names")
	execAll(t, super, `SET search_path = pg_catalog`)
	want := plainCounts(t, super)
	require.Equal(t, int64(30), want[TableKey{Schema: "shop", Name: "items"}])

	execAll(t, env.connect(t, env.src, "postgres", env.pw, "postgres"),
		`ALTER DATABASE count_names SET search_path = shop, pg_catalog`)
	got, err := eng.RowCountsByTable(ctx, env.src, "count_names")
	require.NoError(t, err)
	require.Equal(t, want, got)
	nonEmpty, err := eng.DatabaseNonEmpty(ctx, env.src, "count_names")
	require.NoError(t, err)
	require.True(t, nonEmpty)
	snap, err := eng.ExportSnapshot(ctx, env.src, "count_names")
	require.NoError(t, err)
	defer snap.Close()
	frozen, err := snap.RowCounts(ctx)
	require.NoError(t, err)
	require.Equal(t, flattenRowCounts(want), frozen)
}

// hideRows turns row level security on for items, whose policy shows three of the
// thirty rows, and gives every other role SELECT on it.
func hideRows(t *testing.T, owner *pgx.Conn, statements ...string) {
	t.Helper()
	execAll(t, owner, append([]string{`CREATE POLICY few ON items USING (id <= 3)`,
		`ALTER TABLE items ENABLE ROW LEVEL SECURITY`}, statements...)...)
}

// moveAll migrates db as c in every way there is and requires all counts of want
// and, in the copy, the row level security of the source.
func moveAll(t *testing.T, env liveEnv, c ConnInfo, db string, want map[TableKey]int64) {
	t.Helper()
	ctx, log := context.Background(), core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)
	got, err := eng.RowCountsByTable(ctx, c, db)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, want, pushScriptCounts(t, c, db))

	c.Database = db
	rec := &notesRecorder{}
	require.NoError(t, env.orch(t).Direct(ctx, Job{Mode: ModeSingleDB, Source: c, Target: env.tgt, TargetDatabase: db}, rec),
		"failed: %v", rec.failed)
	require.True(t, rec.succeeded)
	const state = `SELECT string_agg(concat_ws(' ', c.oid::regclass, c.relrowsecurity, c.relforcerowsecurity,
		(SELECT count(*) FROM pg_policy p WHERE p.polrelid = c.oid)), ', ' ORDER BY c.oid::regclass::text) FROM pg_class c WHERE c.relrowsecurity`
	var before, after string
	require.NoError(t, env.connect(t, env.src, "postgres", env.pw, db).QueryRow(ctx, state).Scan(&before))
	super := env.connect(t, env.tgt, "postgres", env.pw, db)
	execAll(t, super, `SET search_path = shop, public`)
	require.NoError(t, super.QueryRow(ctx, state).Scan(&after))
	require.Equal(t, before, after)
	require.Equal(t, want, plainCounts(t, super))
	counted, err := eng.CountTarget(ctx, env.tgt, db)
	require.NoError(t, err)
	require.Equal(t, want, counted)
}

// requireRefused checks that no way to migrate db as c reports a count, and that
// each says which table is the reason and what helps.
func requireRefused(t *testing.T, env liveEnv, c ConnInfo, db string) {
	t.Helper()
	ctx, log := context.Background(), core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)
	explained := func(message string) {
		t.Helper()
		require.Contains(t, message, "row level security applies to")
		require.Contains(t, message, "shop.items")
		require.Contains(t, message, "BYPASSRLS")
	}
	_, err := eng.RowCountsByTable(ctx, c, db)
	require.Error(t, err)
	explained(strings.ReplaceAll(err.Error(), `"`, ""))

	out, meta, err := pushDatabase(t, c, db)
	require.Error(t, err, "%s", out)
	explained(out)
	require.NotContains(t, out, "dumping database")
	require.NoFileExists(t, meta)

	// Without a snapshot pg_dump runs first and is the one to refuse.
	_, err = eng.Dump(ctx, c, db, filepath.Join(t.TempDir(), "dump"), DumpOpts{})
	require.ErrorContains(t, err, "BYPASSRLS")

	c.Database = db
	rec := &notesRecorder{}
	require.Error(t, env.orch(t).Direct(ctx, Job{Mode: ModeSingleDB, Source: c, Target: env.tgt, TargetDatabase: db}, rec))
	require.False(t, rec.succeeded)
	explained(strings.ReplaceAll(rec.failed.Error(), `"`, ""))
	exists, err := eng.DatabaseExists(ctx, env.tgt, db)
	require.NoError(t, err)
	require.False(t, exists, "a refused migration creates nothing")
}

// login returns env.src with a login of its own on db.
func (e liveEnv) login(t *testing.T, name, attributes, db string, grants ...string) ConnInfo {
	t.Helper()
	execAll(t, e.connect(t, e.src, "postgres", e.pw, db),
		append([]string{fmt.Sprintf(`CREATE ROLE %s LOGIN %s PASSWORD 'loginpw'`, name, attributes)}, grants...)...)
	c := e.src
	c.User, c.Password = name, "loginpw"
	return c
}

// Row level security that is enabled does not apply to the tables' owner, who
// migrates the database in full. It does apply to any other login that may read
// the tables; that one is refused instead of moving the rows it can see.
func TestMigrateEnabledRowSecurityIntegration(t *testing.T) {
	env := newLiveEnv(t)
	owner := shopTables(t, env, env.src, "rows_enabled")
	want := plainCounts(t, owner)
	hideRows(t, owner)
	reader := env.login(t, "rows_reader", "", "rows_enabled", `GRANT pg_read_all_data TO rows_reader`)
	requireRefused(t, env, reader, "rows_enabled")

	c := env.src
	c.User, c.Password = "shop", "shoppw"
	moveAll(t, env, c, "rows_enabled", want)
}

// Forced row level security applies to the owner too. A login with BYPASSRLS that
// can read every table is what the message asks for, and it moves everything.
func TestMigrateForcedRowSecurityIntegration(t *testing.T) {
	env := newLiveEnv(t)
	owner := shopTables(t, env, env.src, "rows_forced")
	want := plainCounts(t, owner)
	hideRows(t, owner, `ALTER TABLE items FORCE ROW LEVEL SECURITY`)
	c := env.src
	c.User, c.Password = "shop", "shoppw"
	requireRefused(t, env, c, "rows_forced")

	mover := env.login(t, "rows_mover", "BYPASSRLS", "rows_forced", `GRANT pg_read_all_data TO rows_mover`)
	moveAll(t, env, mover, "rows_forced", want)
}

// An ordinary database moves in full: its own search_path, extensions and
// several schemas included.
func TestMigrateOrdinaryDatabaseIntegration(t *testing.T) {
	env := newLiveEnv(t)
	owner := shopTables(t, env, env.src, "ordinary_shop")
	want := plainCounts(t, owner)
	tgtAdmin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	execAll(t, tgtAdmin, `CREATE ROLE shop_owner LOGIN PASSWORD 'ownerpw'`, `CREATE DATABASE ordinary_shop OWNER shop_owner`,
		`ALTER DATABASE ordinary_shop SET search_path = shop, public`)

	src := env.src
	src.Database = "ordinary_shop"
	rec := &notesRecorder{}
	job := Job{Mode: ModeSingleDB, Source: src, Target: env.tgt, TargetDatabase: "ordinary_shop"}
	require.NoError(t, env.orch(t).Direct(context.Background(), job, rec), "failed: %v", rec.failed)
	require.True(t, rec.succeeded)

	asOwner := env.connect(t, env.tgt, "shop_owner", "ownerpw", "ordinary_shop")
	require.Equal(t, want, plainCounts(t, asOwner))
}

// pushDatabase runs migrate-push.sh on a database and returns what it printed and
// where its last upload, the metadata, was kept. The first one, the dump, is next to
// it in the file dump.
func pushDatabase(t *testing.T, c ConnInfo, db string) (output, meta string, err error) {
	t.Helper()
	script := os.Getenv("INDIEPG_TEST_PUSH_SCRIPT")
	if script == "" {
		t.Skip("set INDIEPG_TEST_PUSH_SCRIPT to the path of migrate-push.sh")
	}
	// Stands in for the upload: keeps the first and the last file.
	dir := t.TempDir()
	meta = filepath.Join(dir, "meta.json")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "curl"),
		[]byte("#!/bin/sh\nfor f; do :; done\n[ -e "+dir+"/dump ] || cat \"$f\" > "+dir+"/dump\ncat \"$f\" > "+meta+"\n"), 0o755))
	cmd := osexec.Command("sh", script, "--dump-url", "https://example.com/dump", "--meta-url", "https://example.com/meta",
		"--db", db, "--host", c.Host, "--port", c.Port, "--user", c.User)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "PGPASSWORD="+c.Password)
	out, err := cmd.CombinedOutput()
	return string(out), meta, err
}

// pushScriptCounts runs migrate-push.sh on a database and returns the row counts
// it uploads.
func pushScriptCounts(t *testing.T, c ConnInfo, db string) map[TableKey]int64 {
	t.Helper()
	out, meta, err := pushDatabase(t, c, db)
	require.NoError(t, err, "%s", out)

	raw, err := os.ReadFile(meta)
	require.NoError(t, err)
	parsed, err := parseDropMeta(raw)
	require.NoError(t, err)
	return parsed.sourceRowCountsByTable()
}

// The script that prepares a drop-off counts by the same rules.
func TestPushScriptCountsIntegration(t *testing.T) {
	env := newLiveEnv(t)
	owner := shopTables(t, env, env.src, "count_script")
	attachFunctions(t, owner)
	want := plainCounts(t, owner)
	reuseNames(t, owner)
	execAll(t, owner, `ALTER DATABASE count_script SET search_path = shop, pg_catalog`)
	require.Equal(t, want, pushScriptCounts(t, env.src, "count_script"))
}

// The database the operator names is the one that is dumped and counted, also if
// its name could be read as connection settings.
func TestPushScriptTakesTheNameAsItIsIntegration(t *testing.T) {
	env := newLiveEnv(t)
	const name = `a=b \'c' port=1`
	owner := shopTables(t, env, env.src, name)
	require.Equal(t, plainCounts(t, owner), pushScriptCounts(t, env.src, name))
}

// Rows of a foreign partition are not in a dump. They are not counted, and the
// other server is never asked for them: this one does not exist.
func TestRowCountsLeaveForeignRowsAloneIntegration(t *testing.T) {
	env := newLiveEnv(t)
	log := core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)
	owner := shopTables(t, env, env.src, "count_foreign")
	want := plainCounts(t, owner)
	admin := env.connect(t, env.src, env.src.User, env.src.Password, "count_foreign")
	execAll(t, admin,
		`CREATE EXTENSION postgres_fdw`,
		`CREATE SERVER elsewhere FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '1')`,
		`CREATE USER MAPPING FOR PUBLIC SERVER elsewhere OPTIONS (user 'nobody', password 'none')`,
		`CREATE TABLE shop.log (at date) PARTITION BY RANGE (at)`,
		`CREATE TABLE shop.log_new PARTITION OF shop.log FOR VALUES FROM ('2020-01-01') TO (MAXVALUE)`,
		`CREATE FOREIGN TABLE shop.log_old PARTITION OF shop.log FOR VALUES FROM (MINVALUE) TO ('2020-01-01') SERVER elsewhere`,
		`INSERT INTO shop.log VALUES ('2021-01-01'), ('2022-01-01')`)
	want[TableKey{Schema: "shop", Name: "log"}] = 2
	want[TableKey{Schema: "shop", Name: "log_new"}] = 2

	got, err := eng.RowCountsByTable(context.Background(), env.src, "count_foreign")
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, want, pushScriptCounts(t, env.src, "count_foreign"))
}

// A source older than PostgreSQL 12, which has no generated columns, is counted
// like any other.
func TestRowCountsOldSourceIntegration(t *testing.T) {
	env := newLiveEnv(t)
	old := env.src
	if old.Port = os.Getenv("INDIEPG_TEST_MIGRATE_OLD_PORT"); old.Port == "" {
		t.Skip("set INDIEPG_TEST_MIGRATE_OLD_PORT to a disposable PostgreSQL 11 server")
	}
	ctx := context.Background()
	log := core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)
	admin := env.connect(t, old, "postgres", env.pw, "postgres")
	require.Less(t, scalar[int](t, admin, `SELECT current_setting('server_version_num')::int`), 120000)
	execAll(t, admin, `CREATE DATABASE old_shop`)
	conn := env.connect(t, old, "postgres", env.pw, "old_shop")
	execAll(t, conn, `CREATE TABLE items (note text, id int)`, `INSERT INTO items SELECT 'x', g FROM generate_series(1, 30) g`,
		`ALTER TABLE items ADD COLUMN state text NOT NULL DEFAULT 'new'`, `CREATE TABLE empty_one (id int)`,
		`CREATE TABLE no_columns ()`, `INSERT INTO no_columns DEFAULT VALUES`,
		`CREATE TABLE events (n int) PARTITION BY LIST (n)`, `CREATE TABLE events_all PARTITION OF events DEFAULT`,
		`INSERT INTO events VALUES (1), (2)`)
	want := plainCounts(t, conn)
	require.Len(t, want, 5)

	got, err := eng.RowCountsByTable(ctx, old, "old_shop")
	require.NoError(t, err)
	require.Equal(t, want, got)
	snap, err := eng.ExportSnapshot(ctx, old, "old_shop")
	require.NoError(t, err)
	defer snap.Close()
	frozen, err := snap.RowCounts(ctx)
	require.NoError(t, err)
	require.Equal(t, flattenRowCounts(want), frozen)
	require.Equal(t, want, pushScriptCounts(t, old, "old_shop"))
}

// spyRunner shows every command to see before it runs.
type spyRunner struct {
	exec.Runner
	see func(exec.RunSpec)
}

func (r spyRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	r.see(spec)
	return r.Runner.Run(ctx, spec)
}

// Tables on this server are read by a login that is no superuser and is gone
// afterwards, and it counts what a superuser would count.
func TestCountTargetIntegration(t *testing.T) {
	env := newLiveEnv(t)
	admin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	log := core.Discard()
	var superuserReads []string
	var reads int
	eng := NewEngine(spyRunner{Runner: exec.NewOSRunner(log, false), see: func(spec exec.RunSpec) {
		args := strings.Join(spec.Args, " ")
		if !strings.Contains(args, "COPY ") && !strings.Contains(args, "pg_attribute") {
			return
		}
		reads++
		var user string
		for i, a := range spec.Args[:len(spec.Args)-1] {
			if a == "-U" {
				user = spec.Args[i+1]
			}
		}
		if user == "" || scalar[bool](t, admin, `SELECT rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication FROM pg_roles WHERE rolname = $1`, user) {
			superuserReads = append(superuserReads, user)
		}
	}}, log)

	owner := shopTables(t, env, env.tgt, "count_target")
	attachFunctions(t, owner)
	execAll(t, owner, `CREATE SCHEMA closed`, `REVOKE ALL ON SCHEMA closed FROM PUBLIC`,
		`CREATE TABLE closed.few (id int)`, `INSERT INTO closed.few VALUES (1), (2), (3)`)
	want := plainCounts(t, owner)
	execAll(t, owner, `ALTER TABLE closed.few ENABLE ROW LEVEL SECURITY`, `ALTER TABLE closed.few FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY one ON closed.few USING (id < 2)`)
	reuseNames(t, owner)

	const acl = `SELECT coalesce(datacl::text, '') FROM pg_database WHERE datname = 'count_target'`
	for _, connect := range []string{"GRANT CONNECT ON DATABASE count_target TO PUBLIC", "REVOKE CONNECT ON DATABASE count_target FROM PUBLIC"} {
		execAll(t, admin, connect)
		before := scalar[string](t, admin, acl)
		got, err := eng.CountTarget(context.Background(), env.tgt, "count_target")
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, before, scalar[string](t, admin, acl), "the grants on the database stay as they were")
		requireNoLeftovers(t, admin)
	}
	require.NotZero(t, reads)
	require.Empty(t, superuserReads)

	require.NoError(t, eng.CheckTarget(context.Background(), env.tgt))
	requireNoLeftovers(t, admin)

	_, err := eng.CountTarget(context.Background(), env.tgt, "no_such_database")
	require.Error(t, err)
	requireNoLeftovers(t, admin)
}
