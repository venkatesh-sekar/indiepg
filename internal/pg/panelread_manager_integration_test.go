//go:build integration

// Live-Postgres tests for the panel read access as the Manager applies it
// (through the psql superuser path): the self-heal is a true no-op on re-run,
// it gives up on lock contention instead of waiting behind app DDL, DROP ROLE
// still works for a role it set defaults up for, a database created with no
// owner stays browseable, and a write-capable SECURITY DEFINER function cannot
// write through the panel's read paths. Run with `make test-integration`.
package pg

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// catalogXmins snapshots the row version (xmin) of every catalog row the panel
// read grants could rewrite in database: its pg_database row, its non-system
// schemas, relations, and default ACLs. Equal snapshots mean nothing was written.
func catalogXmins(t *testing.T, conn *pgx.Conn, database string) map[string]string {
	t.Helper()
	rows, err := conn.Query(context.Background(), `
SELECT 'db:' || datname, xmin::text FROM pg_database WHERE datname = $1
UNION ALL
SELECT 'nsp:' || nspname, xmin::text FROM pg_namespace
 WHERE nspname <> 'information_schema' AND left(nspname, 3) <> 'pg_'
UNION ALL
SELECT 'rel:' || n.nspname || '.' || c.relname, c.xmin::text
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_'
UNION ALL
SELECT 'defacl:' || pg_get_userbyid(defaclrole) || ':' || defaclnamespace || ':' || defaclobjtype::text, xmin::text
  FROM pg_default_acl`, database)
	require.NoError(t, err)
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		require.NoError(t, rows.Scan(&k, &v))
		out[k] = v
	}
	require.NoError(t, rows.Err())
	return out
}

// roCanRead reports whether the panel's read role can SELECT from table.
func roCanRead(t *testing.T, database, table string) error {
	t.Helper()
	ro := connectAs(t, ReadOnlyRole, database)
	var n int64
	return ro.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n)
}

// A second heal must write nothing: no new row version for any table, schema,
// database, or default ACL. Otherwise every serve start rewrites every table's
// pg_class row (relcache invalidations for every backend, and a wait behind any
// app DDL touching the same rows).
func TestEnsurePanelRead_SecondRunWritesNothing_Integration(t *testing.T) {
	m := integrationManager(t)
	ctx := context.Background()
	sfx := uniqueSuffix()
	db, owner, app, late := "pr_noop_"+sfx, "pr_noop_owner_"+sfx, "pr_noop_app_"+sfx, "pr_noop_late_"+sfx
	dropAfter(t, []string{db}, []string{late, app, owner})

	su := connectAs(t, "postgres", defaultConnectDatabase)
	mustExec(t, su,
		fmt.Sprintf(`CREATE ROLE %q NOLOGIN`, owner),
		fmt.Sprintf(`CREATE ROLE %q LOGIN`, app),
		fmt.Sprintf(`CREATE DATABASE %q OWNER %q`, db, owner),
	)
	dbsu := connectAs(t, "postgres", db)
	mustExec(t, dbsu,
		fmt.Sprintf(`GRANT CREATE ON SCHEMA public TO %q`, app),
		fmt.Sprintf(`SET ROLE %q`, owner),
		`CREATE SCHEMA pgboss`,
		`CREATE TABLE pgboss.job(id serial PRIMARY KEY)`,
		`CREATE TABLE public.orders(id bigserial PRIMARY KEY, total int)`,
		`CREATE VIEW public.order_totals AS SELECT sum(total) FROM public.orders`,
		`CREATE MATERIALIZED VIEW public.order_mv AS SELECT * FROM public.orders`,
		`CREATE TABLE public.events(at date) PARTITION BY RANGE (at)`,
		`CREATE TABLE public.events_2026 PARTITION OF public.events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`,
		`RESET ROLE`,
		fmt.Sprintf(`SET ROLE %q`, app),
		`CREATE TABLE public.app_table(id int)`,
		`RESET ROLE`,
	)

	_, err := m.EnsurePanelRead(ctx, db)
	require.NoError(t, err)
	for _, table := range []string{"pgboss.job", "public.orders", "public.order_totals", "public.order_mv", "public.events", "public.events_2026", "public.app_table"} {
		require.NoError(t, roCanRead(t, db, table), table)
	}
	first := catalogXmins(t, dbsu, db)

	_, err = m.EnsurePanelRead(ctx, db)
	require.NoError(t, err)
	second := catalogXmins(t, dbsu, db)
	require.Equal(t, first, second, "a re-run must not rewrite any catalog row")

	// Still a no-op through the startup self-heal entry point.
	_, failed, err := m.EnsurePanelReadAll(ctx)
	require.NoError(t, err)
	require.Empty(t, failed)
	require.Equal(t, first, catalogXmins(t, dbsu, db))

	// A role that becomes a creator after the heal (so no defaults cover it yet)
	// adds a table: the next run grants exactly that table and touches nothing
	// else that already had its grant.
	mustExec(t, su, fmt.Sprintf(`CREATE ROLE %q LOGIN`, late))
	mustExec(t, dbsu,
		fmt.Sprintf(`GRANT CREATE ON SCHEMA public TO %q`, late),
		fmt.Sprintf(`SET ROLE %q`, late),
		`CREATE TABLE public.later(id int)`,
		`RESET ROLE`,
	)
	require.Error(t, roCanRead(t, db, "public.later"), "precondition: not yet granted")
	before := catalogXmins(t, dbsu, db)
	_, err = m.EnsurePanelRead(ctx, db)
	require.NoError(t, err)
	after := catalogXmins(t, dbsu, db)
	require.NoError(t, roCanRead(t, db, "public.later"))
	for k, v := range before {
		if k == "rel:public.later" {
			require.NotEqual(t, v, after[k])
			continue
		}
		require.Equal(t, v, after[k], "%s must not be rewritten when only public.later was missing", k)
	}
}

// An app holding an open DDL transaction on a table the heal still has to grant
// must not stall the heal: it gives up after the lock timeout, the other
// databases are still repaired, and the next run (after the app commits)
// finishes the job.
func TestEnsurePanelRead_LockContention_Integration(t *testing.T) {
	m := integrationManager(t)
	ctx := context.Background()
	sfx := uniqueSuffix()
	busy, calm, owner := "pr_busy_"+sfx, "pr_calm_"+sfx, "pr_lock_owner_"+sfx
	dropAfter(t, []string{busy, calm}, []string{owner})

	su := connectAs(t, "postgres", defaultConnectDatabase)
	mustExec(t, su,
		fmt.Sprintf(`CREATE ROLE %q LOGIN`, owner),
		fmt.Sprintf(`CREATE DATABASE %q OWNER %q`, busy, owner),
		fmt.Sprintf(`CREATE DATABASE %q OWNER %q`, calm, owner),
	)
	app := connectAs(t, owner, busy)
	mustExec(t, app, `CREATE TABLE public.t(id int)`)
	mustExec(t, connectAs(t, owner, calm), `CREATE TABLE public.t(id int)`)

	// The app's migration: an open transaction altering t.
	mustExec(t, app, `BEGIN`, `ALTER TABLE public.t ADD COLUMN x int`)

	start := time.Now()
	_, err := m.EnsurePanelRead(ctx, busy)
	require.Error(t, err)
	require.Contains(t, err.Error(), "lock timeout")
	require.Less(t, time.Since(start), 15*time.Second, "bounded by lock_timeout, not by the app's transaction")

	// The startup heal walks on: the busy database fails, the calm one is fixed.
	start = time.Now()
	healCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, failed, err := m.EnsurePanelReadAll(healCtx)
	require.NoError(t, err)
	require.Less(t, time.Since(start), 30*time.Second)
	require.Contains(t, failed, busy)
	require.NotContains(t, failed, calm)
	require.NoError(t, roCanRead(t, calm, "public.t"))

	mustExec(t, app, `COMMIT`)
	_, err = m.EnsurePanelRead(ctx, busy)
	require.NoError(t, err)
	require.NoError(t, roCanRead(t, busy, "public.t"))
}

// The heal installs default privileges FOR every role that can create objects.
// Those entries reference the role, so without clean-up DROP ROLE of a former
// creator fails with "N objects in database ...". AdminDropRole removes the
// panel's own entries first; anything else still blocking is reported with
// the fix.
func TestAdminDropRole_AfterHeal_Integration(t *testing.T) {
	m := integrationManager(t)
	ctx := context.Background()
	sfx := uniqueSuffix()
	db, creator, keeper := "pr_drop_"+sfx, "pr_creator_"+sfx, "pr_keeper_"+sfx
	dropAfter(t, []string{db}, []string{creator, keeper})

	// Roles the panel creates (on PG16+ that also gives the admin role the ADMIN
	// OPTION it needs to drop them).
	_, err := m.AdminCreateRole(ctx, creator, "pw-"+sfx+"-long-enough", true)
	require.NoError(t, err)
	_, err = m.AdminCreateRole(ctx, keeper, "pw-"+sfx+"-long-enough", true)
	require.NoError(t, err)
	_, err = m.AdminCreateDatabase(ctx, db, "")
	require.NoError(t, err)

	dbsu := connectAs(t, "postgres", db)
	mustExec(t, dbsu,
		fmt.Sprintf(`GRANT CREATE ON SCHEMA public TO %q, %q`, creator, keeper),
		// A schema-scoped entry for the panel role (an older build's shape, or a
		// hand repair) is the panel's too and is cleared as well.
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %q IN SCHEMA public GRANT SELECT ON TABLES TO %q`, creator, ReadOnlyRole),
		fmt.Sprintf(`SET ROLE %q`, keeper),
		`CREATE TABLE public.kept(id int)`,
		`RESET ROLE`,
	)
	_, failed, err := m.EnsurePanelReadAll(ctx)
	require.NoError(t, err)
	require.Empty(t, failed)

	var entries int
	require.NoError(t, dbsu.QueryRow(ctx,
		`SELECT count(*) FROM pg_default_acl WHERE defaclrole = (SELECT oid FROM pg_roles WHERE rolname = $1)`, creator).Scan(&entries))
	require.Positive(t, entries, "precondition: the heal set up defaults for the creator")

	// The app stops using the role: the operator takes CREATE back and drops it.
	mustExec(t, dbsu, fmt.Sprintf(`REVOKE CREATE ON SCHEMA public FROM %q`, creator))
	_, err = m.AdminDropRole(ctx, creator, creator)
	require.NoError(t, err, "the panel's own default-privilege entries must not block DROP ROLE")
	var exists bool
	require.NoError(t, dbsu.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, creator).Scan(&exists))
	require.False(t, exists)

	// A role that still owns a table: the drop fails, naming what is left and
	// how to clear it.
	mustExec(t, dbsu, fmt.Sprintf(`REVOKE CREATE ON SCHEMA public FROM %q`, keeper))
	_, err = m.AdminDropRole(ctx, keeper, keeper)
	require.Error(t, err)
	require.Contains(t, err.Error(), "in database "+db)
	pe, ok := core.AsError(err)
	require.True(t, ok)
	require.Contains(t, pe.Hint, "DROP OWNED BY")
	// The panel can still read what the kept role owns.
	require.NoError(t, roCanRead(t, db, "public.kept"))
	// The failed drop put the panel's creator defaults back, so what the kept
	// role creates from now on stays readable too.
	require.NoError(t, dbsu.QueryRow(ctx,
		`SELECT count(*) FROM pg_default_acl WHERE defaclrole = (SELECT oid FROM pg_roles WHERE rolname = $1)`, keeper).Scan(&entries))
	require.Positive(t, entries, "the panel's defaults for a role that could not be dropped are restored")
	mustExec(t, dbsu,
		fmt.Sprintf(`GRANT CREATE ON SCHEMA public TO %q`, keeper),
		fmt.Sprintf(`SET ROLE %q`, keeper),
		`CREATE TABLE public.after_failed_drop(id int)`,
		`RESET ROLE`,
	)
	require.NoError(t, roCanRead(t, db, "public.after_failed_drop"))
}

// The per-database loops (the startup heal, AdminDropRole's clean-up) must not
// break on databases they cannot or need not open: one marked invalid by an
// interrupted DROP DATABASE (datconnlimit -2), one closed to connections, and
// an overwrite migration's moved-aside original. A legal name containing "="
// must reach psql as a database name, not be parsed as a connection string.
// A database that disappears between listing and granting (a migration swap
// renaming it) is skipped, not reported as a failure.
func TestEnsurePanelReadAll_SkipsUnconnectableAndQuotesNames_Integration(t *testing.T) {
	m := integrationManager(t)
	ctx := context.Background()
	sfx := uniqueSuffix()
	invalid, closed, replaced, eq := "pr_inv_"+sfx, "pr_closed_"+sfx, "indiepg_replaced_0123456789abcdef", "pr_a=b_"+sfx
	role := "pr_eq_owner_" + sfx
	dropAfter(t, []string{invalid, closed, replaced, eq}, []string{role})

	su := connectAs(t, "postgres", defaultConnectDatabase)
	mustExec(t, su,
		fmt.Sprintf(`CREATE ROLE %q LOGIN`, role),
		fmt.Sprintf(`CREATE DATABASE %q`, invalid),
		fmt.Sprintf(`CREATE DATABASE %q`, closed),
		fmt.Sprintf(`CREATE DATABASE %q`, replaced),
		fmt.Sprintf(`CREATE DATABASE %q OWNER %q`, eq, role),
		fmt.Sprintf(`UPDATE pg_database SET datconnlimit = -2 WHERE datname = '%s'`, invalid),
		fmt.Sprintf(`ALTER DATABASE %q ALLOW_CONNECTIONS false`, closed),
	)
	eqsu := connectAs(t, "postgres", eq)
	mustExec(t, eqsu, fmt.Sprintf(`SET ROLE %q`, role), `CREATE TABLE public.t(id int)`, `RESET ROLE`)

	repaired, failed, err := m.EnsurePanelReadAll(ctx)
	require.NoError(t, err)
	require.Empty(t, failed)
	require.Contains(t, repaired, eq)
	require.NotContains(t, repaired, invalid)
	require.NotContains(t, repaired, closed)
	require.NotContains(t, repaired, replaced, "a moved-aside original is mid-swap state")
	require.NoError(t, roCanRead(t, eq, "public.t"))

	// Listed, then gone before the grant ran.
	repaired, failedEach := m.ensurePanelReadEach(ctx, []string{"pr_gone_" + sfx, closed, eq})
	require.Empty(t, failedEach)
	require.Equal(t, []string{eq}, repaired)

	// The role drop's clean-up walks the same list; the drop itself then
	// reports what still depends on the role (its database).
	_, err = m.AdminDropRole(ctx, role, role)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "invalid database")
	require.NotContains(t, err.Error(), "removing the panel's default privileges")
}

// CREATE DATABASE with no owner leaves the panel's admin role as the owner (and
// the role that creates its objects through the panel). The database must be
// browseable straight away, and stay so as objects are added.
func TestAdminCreateDatabase_NoOwner_Integration(t *testing.T) {
	m := integrationManager(t)
	ctx := context.Background()
	db := "pr_noowner_" + uniqueSuffix()
	dropAfter(t, []string{db}, nil)

	res, err := m.AdminCreateDatabase(ctx, db, "")
	require.NoError(t, err)
	require.Nil(t, res.Data["warning"], "the panel read grant must succeed: %v", res.Data)

	var owner string
	su := connectAs(t, "postgres", db)
	require.NoError(t, su.QueryRow(ctx, `SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = current_database()`).Scan(&owner))
	require.Equal(t, AdminRole, owner)

	admin := connectAs(t, AdminRole, db)
	mustExec(t, admin,
		`CREATE TABLE public.notes(id serial PRIMARY KEY, body text)`,
		`INSERT INTO public.notes(body) VALUES ('hello')`,
		`CREATE SCHEMA reports`,
		`CREATE TABLE reports.daily(day date)`,
	)
	for _, table := range []string{"public.notes", "reports.daily"} {
		require.NoError(t, roCanRead(t, db, table), "%s created after CREATE DATABASE must be readable", table)
	}
}

// USAGE on an app schema lets the panel's read role call that schema's
// functions, and a SECURITY DEFINER function writes with its owner's
// privileges. So privilege denial alone is not the write barrier; the READ ONLY
// transaction every panel read path runs in is. This proves both halves.
func TestReadPaths_SecurityDefinerWriterFails_Integration(t *testing.T) {
	m := integrationManager(t)
	ctx := context.Background()
	sfx := uniqueSuffix()
	db, owner := "pr_secdef_"+sfx, "pr_secdef_owner_"+sfx
	dropAfter(t, []string{db}, []string{owner})

	su := connectAs(t, "postgres", defaultConnectDatabase)
	mustExec(t, su,
		fmt.Sprintf(`CREATE ROLE %q NOLOGIN`, owner),
		fmt.Sprintf(`CREATE DATABASE %q OWNER %q`, db, owner),
	)
	dbsu := connectAs(t, "postgres", db)
	mustExec(t, dbsu,
		fmt.Sprintf(`SET ROLE %q`, owner),
		`CREATE SCHEMA app`,
		`CREATE TABLE app.ledger(id serial PRIMARY KEY, note text)`,
		`CREATE FUNCTION app.add(note text DEFAULT 'x') RETURNS int LANGUAGE sql SECURITY DEFINER
		   SET search_path = app, pg_catalog
		   AS $$ INSERT INTO app.ledger(note) VALUES (note) RETURNING id $$`,
		`CREATE VIEW app.adder AS SELECT app.add('view') AS id`,
		`RESET ROLE`,
	)
	_, err := m.EnsurePanelRead(ctx, db)
	require.NoError(t, err)
	ledger := func() int {
		var n int
		require.NoError(t, dbsu.QueryRow(ctx, `SELECT count(*) FROM app.ledger`).Scan(&n))
		return n
	}

	// Outside a read-only transaction the role CAN write through the function:
	// it holds no write privilege, yet the insert succeeds.
	raw := connectAs(t, ReadOnlyRole, db)
	mustExec(t, raw, `SET default_transaction_read_only = off`)
	_, err = raw.Exec(ctx, `SELECT app.add('raw')`)
	require.NoError(t, err, "precondition: privilege denial alone does not stop a SECURITY DEFINER writer")
	require.Equal(t, 1, ledger())

	// The query box (ExecuteRead) on that database, as the panel runs it.
	q := New(Options{Config: m.cfg})
	pool, err := q.openPool(ctx, connConfig{
		SocketDir: m.socketDir(), Database: db, User: ReadOnlyRole, StatementTimeout: 5 * time.Second,
	}, 1)
	require.NoError(t, err)
	defer pool.Close()
	q.readPool = pool
	for _, sql := range []string{
		`SELECT app.add('query box')`,
		`SELECT set_config('default_transaction_read_only', 'off', false), app.add('flip')`,
		`SELECT * FROM app.adder`,
	} {
		_, err = q.ExecuteRead(ctx, sql)
		require.Error(t, err, sql)
		require.Contains(t, err.Error(), "read-only transaction", sql)
	}

	// The Data page (ExploreRows) browsing a view that calls the writer.
	_, err = m.ExploreRows(ctx, db, RowsRequest{Schema: "app", Table: "adder", Limit: 10})
	require.Error(t, err)
	require.Contains(t, err.Error(), "read-only transaction")

	require.Equal(t, 1, ledger(), "nothing written through the panel's read paths")
}
