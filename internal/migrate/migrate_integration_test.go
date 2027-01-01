//go:build integration

// Live end-to-end tests for the migration orchestrator: real pg_dump/pg_restore/
// psql against two throwaway Postgres servers (a PG16 source and a PG17 target),
// both reached over TCP with a password (the engine's REMOTE mode, so no sudo or
// local socket is needed). The client tools must be at least as new as the newest
// server (PG17), so the simplest way to run it is inside the postgres:17 image:
//
//	docker run -d --rm --name mig-src -p 55461:5432 -e POSTGRES_PASSWORD=pw postgres:16
//	docker run -d --rm --name mig-tgt -p 55462:5432 -e POSTGRES_PASSWORD=pw postgres:17
//	CGO_ENABLED=0 go test -c -tags integration -o /tmp/migrate.test ./internal/migrate
//	docker run --rm --network host -v /tmp/migrate.test:/migrate.test:ro \
//	  -e INDIEPG_TEST_MIGRATE_SRC_PORT=55461 -e INDIEPG_TEST_MIGRATE_TGT_PORT=55462 \
//	  -e INDIEPG_TEST_MIGRATE_PASSWORD=pw postgres:17 /migrate.test -test.run Integration -test.v
//
// The tests create roles and databases on both servers; never point them at a
// real cluster.
package migrate

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

type liveEnv struct {
	src, tgt ConnInfo
	pw       string
}

func newLiveEnv(t *testing.T) liveEnv {
	srcPort, tgtPort := os.Getenv("INDIEPG_TEST_MIGRATE_SRC_PORT"), os.Getenv("INDIEPG_TEST_MIGRATE_TGT_PORT")
	pw := os.Getenv("INDIEPG_TEST_MIGRATE_PASSWORD")
	if srcPort == "" || tgtPort == "" || pw == "" {
		t.Skip("set INDIEPG_TEST_MIGRATE_SRC_PORT/_TGT_PORT/_PASSWORD to disposable servers to run the live migration tests")
	}
	mk := func(port string) ConnInfo {
		return ConnInfo{Host: "127.0.0.1", Port: port, User: "postgres", Password: pw, SSLMode: "disable"}
	}
	return liveEnv{src: mk(srcPort), tgt: mk(tgtPort), pw: pw}
}

func (e liveEnv) connect(t *testing.T, c ConnInfo, user, password, db string) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		c.Host, c.Port, user, password, "'"+strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(db)+"'"))
	require.NoError(t, err, "connect %s@%s/%s", user, c.Port, db)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func execAll(t *testing.T, conn *pgx.Conn, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		_, err := conn.Exec(context.Background(), s)
		require.NoError(t, err, "statement: %s", s)
	}
}

func scalar[T any](t *testing.T, conn *pgx.Conn, sql string, args ...any) T {
	t.Helper()
	var v T
	require.NoError(t, conn.QueryRow(context.Background(), sql, args...).Scan(&v), sql)
	return v
}

func (e liveEnv) orch(t *testing.T) *Orchestrator {
	log := core.Discard()
	o := NewOrchestrator(NewEngine(exec.NewOSRunner(log, false), log), nil, nil, t.TempDir(), log)
	o.SetPanelRoleHardener(func(context.Context, []string) error { return nil })
	return o
}

func TestMigrateIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()

	srcAdmin := env.connect(t, env.src, "postgres", env.pw, "postgres")
	tgtAdmin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")

	// --- source fixtures -------------------------------------------------------
	execAll(t, srcAdmin,
		`CREATE ROLE app LOGIN SUPERUSER REPLICATION PASSWORD 'apppw'`,
		`CREATE ROLE app2 LOGIN PASSWORD 'app2pw'`,
		`CREATE DATABASE "my-app" OWNER app`,
		`CREATE DATABASE "order" OWNER app2`,
		`CREATE DATABASE single_src`,
	)
	myApp := env.connect(t, env.src, "app", "apppw", "my-app")
	execAll(t, myApp,
		`SET ROLE app`,
		`CREATE SCHEMA billing`,
		`CREATE TABLE billing.invoices (id serial PRIMARY KEY, n int)`,
		`INSERT INTO billing.invoices (n) SELECT g FROM generate_series(1, 50) g`,
		`CREATE TABLE public.users (id int PRIMARY KEY)`,
		`INSERT INTO public.users SELECT g FROM generate_series(1, 7) g`,
	)
	orderDB := env.connect(t, env.src, "app2", "app2pw", "order")
	execAll(t, orderDB, `CREATE TABLE items (id int)`, `INSERT INTO items VALUES (1), (2)`)
	single := env.connect(t, env.src, "postgres", env.pw, "single_src")
	execAll(t, single,
		`CREATE EXTENSION IF NOT EXISTS pgcrypto`,
		`CREATE SCHEMA reports`,
		`CREATE TYPE reports.mood AS ENUM ('ok', 'meh')`,
		`CREATE DOMAIN reports.posint AS int CHECK (VALUE > 0)`,
		`CREATE TABLE reports.daily (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, m reports.mood, v reports.posint)`,
		`INSERT INTO reports.daily (m, v) VALUES ('ok', 1), ('meh', 2)`,
		`CREATE SEQUENCE reports.standalone_seq`,
		`CREATE VIEW reports.daily_v AS SELECT * FROM reports.daily`,
		`CREATE MATERIALIZED VIEW reports.daily_mv AS SELECT count(*) AS c FROM reports.daily`,
		`CREATE FUNCTION reports.twice(int) RETURNS int LANGUAGE sql AS 'SELECT $1 * 2'`,
		`CREATE TABLE public.events (id bigserial PRIMARY KEY, at timestamptz DEFAULT now())`,
		`INSERT INTO public.events (at) SELECT now() FROM generate_series(1, 100)`,
	)

	// --- target fixtures: the panel's read-only role, a database with a name of the
	// source and an app-owned target (single-db item 2).
	execAll(t, tgtAdmin,
		`CREATE ROLE indiepg_readonly NOLOGIN`,
		`CREATE ROLE owner_role LOGIN PASSWORD 'ownerpw'`,
		`CREATE DATABASE single_tgt OWNER owner_role`,
		`CREATE DATABASE "order"`, // exists, holds no tables
	)

	t.Run("cluster refuses an existing db, keeps ownership, strips SUPERUSER", func(t *testing.T) {
		rec := &notesRecorder{}
		job := Job{Mode: ModeCluster, Source: env.src, Target: env.tgt, ExcludeDatabases: []string{"single_src"}}
		require.ErrorContains(t, env.orch(t).Direct(ctx, job, rec), `already exist on this server, nothing was changed: "order"`)
		require.False(t, scalar[bool](t, tgtAdmin, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app')`))
		execAll(t, tgtAdmin, `DROP DATABASE "order"`)
		rec = &notesRecorder{}
		require.NoError(t, env.orch(t).Direct(ctx, job, rec), "failed: %v", rec.failed)
		require.True(t, rec.succeeded)
		require.True(t, notesContain(rec.notes, `"app": SUPERUSER, REPLICATION`), rec.notes)

		require.False(t, scalar[bool](t, tgtAdmin, `SELECT rolsuper FROM pg_roles WHERE rolname = 'app'`), "app must not stay a superuser")
		require.False(t, scalar[bool](t, tgtAdmin, `SELECT rolreplication FROM pg_roles WHERE rolname = 'app'`))
		require.Equal(t, "app", scalar[string](t, tgtAdmin, `SELECT pg_get_userbyid(datdba)::text FROM pg_database WHERE datname = 'my-app'`))

		// The migrated app role (with its migrated password) can read and alter
		// its own tables in a non-public schema.
		asApp := env.connect(t, env.tgt, "app", "apppw", "my-app")
		require.Equal(t, int64(50), scalar[int64](t, asApp, `SELECT count(*) FROM billing.invoices`))
		require.Equal(t, "app", scalar[string](t, asApp, `SELECT tableowner::text FROM pg_tables WHERE schemaname = 'billing' AND tablename = 'invoices'`))
		execAll(t, asApp, `ALTER TABLE billing.invoices ADD COLUMN note text`)

		asApp2 := env.connect(t, env.tgt, "app2", "app2pw", "order")
		require.Equal(t, int64(2), scalar[int64](t, asApp2, `SELECT count(*) FROM items`))
	})

	t.Run("single-db hands every restored object to the database owner", func(t *testing.T) {
		rec := &notesRecorder{}
		src := env.src
		src.Database = "single_src"
		job := Job{Mode: ModeSingleDB, Source: src, Target: env.tgt, TargetDatabase: "single_tgt"}
		require.NoError(t, env.orch(t).Direct(ctx, job, rec), "failed: %v", rec.failed)
		require.True(t, notesContain(rec.notes, `owned by "owner_role", the database owner`), rec.notes)

		tgt := env.connect(t, env.tgt, "postgres", env.pw, "single_tgt")
		left := scalar[int64](t, tgt, `
			SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			 WHERE n.nspname IN ('public', 'reports') AND c.relkind IN ('r','p','v','m','S','f')
			   AND pg_get_userbyid(c.relowner) = 'postgres'
			   AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e')`)
		require.Zero(t, left, "no user relation may stay owned by postgres")
		require.Equal(t, "owner_role", scalar[string](t, tgt, `SELECT pg_get_userbyid(nspowner)::text FROM pg_namespace WHERE nspname = 'reports'`))
		require.Equal(t, "owner_role", scalar[string](t, tgt, `SELECT pg_get_userbyid(proowner)::text FROM pg_proc WHERE proname = 'twice'`))
		require.Equal(t, "owner_role", scalar[string](t, tgt, `SELECT pg_get_userbyid(typowner)::text FROM pg_type WHERE typname = 'mood'`))
		require.Equal(t, "postgres", scalar[string](t, tgt,
			`SELECT pg_get_userbyid(p.proowner)::text FROM pg_proc p JOIN pg_depend d ON d.objid = p.oid AND d.deptype = 'e' LIMIT 1`),
			"extension members keep their owner")

		asOwner := env.connect(t, env.tgt, "owner_role", "ownerpw", "single_tgt")
		require.Equal(t, int64(2), scalar[int64](t, asOwner, `SELECT count(*) FROM reports.daily`))
		execAll(t, asOwner, `ALTER TABLE reports.daily ADD COLUMN extra int`, `REFRESH MATERIALIZED VIEW reports.daily_mv`)

		// The panel's read-only role can browse it.
		require.True(t, scalar[bool](t, tgt, `SELECT has_table_privilege('indiepg_readonly', 'reports.daily', 'SELECT')`))
	})

	t.Run("overwrite swaps the database and keeps the owner", func(t *testing.T) {
		src := env.src
		src.Database = "single_src"
		job := Job{Mode: ModeSingleDB, Source: src, Target: env.tgt, TargetDatabase: "single_tgt", Overwrite: true}
		require.NoError(t, env.orch(t).Direct(ctx, job, &notesRecorder{}))
		require.Equal(t, "owner_role", scalar[string](t, tgtAdmin, `SELECT pg_get_userbyid(datdba)::text FROM pg_database WHERE datname = 'single_tgt'`))
		require.False(t, scalar[bool](t, tgtAdmin, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, ReplacedName("single_tgt")),
			"the replaced original is dropped after verification")
		tgt := env.connect(t, env.tgt, "postgres", env.pw, "single_tgt")
		_, err := tgt.Exec(ctx, `SELECT extra FROM reports.daily`)
		require.Error(t, err, "the replacement is the source's copy, not the altered original")
	})

	t.Run("a live source verifies thanks to the exported snapshot", func(t *testing.T) {
		writer := env.connect(t, env.src, "postgres", env.pw, "single_src")
		var stop atomic.Bool
		var wg sync.WaitGroup
		var inserted atomic.Int64
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if _, err := writer.Exec(context.Background(), `INSERT INTO public.events (at) SELECT now() FROM generate_series(1, 20)`); err != nil {
					return
				}
				inserted.Add(20)
			}
		}()
		src := env.src
		src.Database = "single_src"
		rec := &notesRecorder{}
		err := env.orch(t).Direct(ctx, Job{Mode: ModeSingleDB, Source: src, Target: env.tgt, TargetDatabase: "live_tgt"}, rec)
		stop.Store(true)
		wg.Wait()
		require.NoError(t, err)
		require.Positive(t, inserted.Load(), "the source must have been written to during the migration")
		require.False(t, notesContain(rec.notes, "could not be frozen"), rec.notes)
	})

	t.Run("a newer source major is refused before anything is dumped", func(t *testing.T) {
		const majorSQL = `SELECT current_setting('server_version_num')::int / 10000`
		newer, older := scalar[int](t, tgtAdmin, majorSQL), scalar[int](t, srcAdmin, majorSQL)
		if newer == older {
			t.Skip("both servers run the same major version")
		}
		src := env.tgt
		src.Database = "postgres"
		rec := &fakeRecorder{}
		err := env.orch(t).Direct(ctx, Job{Mode: ModeSingleDB, Source: src, Target: env.src, TargetDatabase: "never_created"}, rec)
		require.Error(t, err)
		require.Equal(t, core.CodeValidation, core.CodeOf(err))
		require.Contains(t, err.Error(), fmt.Sprintf("PostgreSQL %d but this server runs PostgreSQL %d", newer, older))
		require.False(t, scalar[bool](t, srcAdmin, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'never_created')`))
	})

	t.Run("a non-superuser source migrates globals without passwords", func(t *testing.T) {
		execAll(t, srcAdmin,
			`CREATE ROLE limited LOGIN CREATEDB PASSWORD 'limpw'`,
			`CREATE DATABASE limited_db OWNER limited`,
		)
		lim := env.connect(t, env.src, "limited", "limpw", "limited_db")
		execAll(t, lim, `CREATE TABLE t (id int)`, `INSERT INTO t VALUES (1)`)

		src := env.src
		src.User, src.Password = "limited", "limpw"
		rec := &notesRecorder{}
		job := Job{Mode: ModeCluster, Source: src, Target: env.tgt, Overwrite: true,
			ExcludeDatabases: []string{"my-app", "order", "single_src"}, ExistingRoles: []string{"app", "app2"}}
		require.NoError(t, env.orch(t).Direct(ctx, job, rec), "failed: %v", rec.failed)
		require.True(t, notesContain(rec.notes, "created without one"), rec.notes)
		require.Equal(t, "limited", scalar[string](t, tgtAdmin, `SELECT pg_get_userbyid(datdba)::text FROM pg_database WHERE datname = 'limited_db'`))
	})

	t.Run("a source failure says why", func(t *testing.T) {
		src := env.src
		src.Database = "does_not_exist"
		rec := &fakeRecorder{}
		err := env.orch(t).Direct(ctx, Job{Mode: ModeSingleDB, Source: src, Target: env.tgt, TargetDatabase: "x_tgt"}, rec)
		require.Error(t, err)
		pe, ok := core.AsError(err)
		require.True(t, ok)
		stderr, _ := pe.Details["stderr"].(string)
		require.Contains(t, stderr, "does_not_exist", "the libpq reason reaches the operator")
		require.NotContains(t, stderr, env.pw)
	})
}
