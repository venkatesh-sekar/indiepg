//go:build integration

// Live-Postgres test for the panel read access grants (admin.PanelReadAccess):
// it executes the real SQL against a throwaway cluster and then connects as the
// panel's read-only role to prove what it can and cannot do. Gated behind the
// "integration" build tag and INDIEPG_TEST_SUPERUSER_DSN, a superuser DSN for a
// disposable cluster whose host connections are trusted, e.g.:
//
//	docker run -d --rm --name indiepg-panelread -p 55437:5432 \
//	  -e POSTGRES_HOST_AUTH_METHOD=trust postgres:17
//	INDIEPG_TEST_SUPERUSER_DSN='host=127.0.0.1 port=55437 user=postgres dbname=postgres sslmode=disable' \
//	  go test -tags integration ./internal/pg/ -run TestPanelReadAccess_Integration -v
//
// The test creates roles and databases; never point it at a real cluster.
package pg

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

func TestPanelReadAccess_Integration(t *testing.T) {
	dsn := os.Getenv("INDIEPG_TEST_SUPERUSER_DSN")
	if dsn == "" {
		t.Skip("set INDIEPG_TEST_SUPERUSER_DSN to a disposable cluster to run the live panel read test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	connect := func(t *testing.T, user, database string) *pgx.Conn {
		t.Helper()
		c := cfg.Copy()
		c.User, c.Database = user, database
		conn, err := pgx.ConnectConfig(ctx, c)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		return conn
	}
	exec := func(t *testing.T, conn *pgx.Conn, stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			_, err := conn.Exec(ctx, s)
			require.NoError(t, err, "statement:\n%s", s)
		}
	}
	// grantPanelRead runs the builder's statements in one transaction as the
	// superuser, exactly like the panel's psql --single-transaction path.
	grantPanelRead := func(t *testing.T, database string, creators ...string) {
		t.Helper()
		stmts, err := admin.PanelReadAccess(database, ReadOnlyRole, creators...)
		require.NoError(t, err)
		su := connect(t, cfg.User, database)
		exec(t, su, "BEGIN")
		exec(t, su, stmts...)
		exec(t, su, "COMMIT")
	}
	// roCanRead reports whether the panel's read-only role can SELECT table.
	roCanRead := func(t *testing.T, database, table string) error {
		t.Helper()
		ro := connect(t, ReadOnlyRole, database)
		var n int
		return ro.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n)
	}

	// Fresh, uniquely-named fixtures so a re-run never collides with leftovers.
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)
	appDB, migDB, adoptDB, emptyDB := "pr_app_"+sfx, "pr_mig_"+sfx, "pr-adopt-"+sfx, "pr_empty_"+sfx
	owner, rw, appUser := "pr_owner_"+sfx, "pr_rw_"+sfx, "pr_user_"+sfx

	su := connect(t, cfg.User, "postgres")
	provision, err := provisionSQL()
	require.NoError(t, err)
	exec(t, su, provision...)
	exec(t, su,
		fmt.Sprintf(`CREATE ROLE %q NOLOGIN`, owner),
		fmt.Sprintf(`CREATE ROLE %q LOGIN`, rw),
		fmt.Sprintf(`CREATE ROLE %q LOGIN`, appUser),
		fmt.Sprintf(`CREATE DATABASE %q OWNER %q`, appDB, owner),
		fmt.Sprintf(`CREATE DATABASE %q`, migDB),
		fmt.Sprintf(`CREATE DATABASE %q OWNER %q`, adoptDB, owner),
		fmt.Sprintf(`CREATE DATABASE %q OWNER %q`, emptyDB, owner),
	)
	t.Cleanup(func() {
		c, err := pgx.ConnectConfig(context.Background(), cfg)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		for _, db := range []string{appDB, migDB, adoptDB, emptyDB} {
			_, _ = c.Exec(context.Background(), fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, db))
		}
		for _, r := range []string{rw, appUser, owner} {
			_, _ = c.Exec(context.Background(), fmt.Sprintf(`DROP ROLE IF EXISTS %q`, r))
		}
	})

	// --- 1. A panel-provisioned database, grants applied while it is EMPTY. This
	// is the headline bug: the catalog then knows no creator except
	// pg_database_owner, so defaults have to come from the named creators and
	// from resolving pg_database_owner to the real owner.
	t.Run("panel-created database stays readable as the app adds objects", func(t *testing.T) {
		appSU := connect(t, cfg.User, appDB)
		exec(t, appSU, fmt.Sprintf(`GRANT CREATE ON SCHEMA public TO %q`, rw))
		grantPanelRead(t, appDB, rw, owner)

		// Later, as the app: the read-write user and the owner create objects,
		// including a brand-new schema whose name starts with "pg" (pgboss).
		exec(t, appSU,
			fmt.Sprintf(`SET ROLE %q`, rw),
			`CREATE TABLE public.orders(id serial PRIMARY KEY, total int)`,
			`INSERT INTO public.orders(total) VALUES (1)`,
			`RESET ROLE`,
			fmt.Sprintf(`SET ROLE %q`, owner),
			`CREATE TABLE public.customers(id int)`,
			`CREATE SCHEMA pgboss`,
			`CREATE TABLE pgboss.job(id int)`,
			`CREATE VIEW public.customer_count AS SELECT count(*) FROM public.customers`,
			`RESET ROLE`,
		)
		for _, table := range []string{"public.orders", "public.customers", "pgboss.job", "public.customer_count"} {
			require.NoError(t, roCanRead(t, appDB, table), "panel must read %s created after the grant", table)
		}
	})

	// --- 1b. The same empty database repaired with NO named creators (the
	// startup self-heal / repair action on a database created before the fix):
	// its only catalog "creator" is pg_database_owner, which must resolve to the
	// real owner or nothing the owner creates later is readable.
	t.Run("empty database repaired without named creators", func(t *testing.T) {
		grantPanelRead(t, emptyDB)
		emptySU := connect(t, cfg.User, emptyDB)
		exec(t, emptySU,
			fmt.Sprintf(`SET ROLE %q`, owner),
			`CREATE TABLE public.later(id int)`,
			`RESET ROLE`,
		)
		require.NoError(t, roCanRead(t, emptyDB, "public.later"))
	})

	// --- 2. Privilege denial. Even with the read-only default switched off in
	// its own session the role cannot write, create, or reach into a writing
	// role directly. (A SECURITY DEFINER function it can call is the exception
	// only the panel's READ ONLY transaction stops; see
	// TestReadPaths_SecurityDefinerWriterFails_Integration.)
	t.Run("read role stays strictly read-only", func(t *testing.T) {
		ro := connect(t, ReadOnlyRole, appDB)
		exec(t, ro, "SET default_transaction_read_only = off")
		for _, stmt := range []string{
			`INSERT INTO public.orders(total) VALUES (2)`,
			`UPDATE public.orders SET total = 3`,
			`DELETE FROM public.orders`,
			`TRUNCATE public.orders`,
			`CREATE TABLE public.ro_owned(id int)`,
			`CREATE TABLE pgboss.ro_owned(id int)`,
			`ALTER TABLE public.orders ADD COLUMN x int`,
			`DROP TABLE public.customers`,
			`CREATE SCHEMA ro_schema`,
			fmt.Sprintf(`SET ROLE %q`, rw),
			`SELECT nextval('public.orders_id_seq')`,
		} {
			_, err := ro.Exec(ctx, stmt)
			require.Error(t, err, "read role must be refused: %s", stmt)
		}
		var grantable bool
		require.NoError(t, ro.QueryRow(ctx,
			`SELECT has_table_privilege(current_user, 'public.orders', 'SELECT WITH GRANT OPTION')`).Scan(&grantable))
		require.False(t, grantable, "no grant option")
	})

	// --- 3. A migrated database: --no-owner restore leaves everything owned by
	// postgres, in app schemas; later the operator hands it to the app role with a
	// create grant (Manager.AdminGrant appends the panel read grants with that
	// role as a creator).
	t.Run("migrated database and the app role it is handed to", func(t *testing.T) {
		migSU := connect(t, cfg.User, migDB)
		exec(t, migSU,
			`CREATE SCHEMA pgboss`,
			`CREATE TABLE pgboss.job(id int)`,
			`CREATE TABLE public.users(id int)`,
			`CREATE SEQUENCE public.counter`,
		)
		grantPanelRead(t, migDB) // what GrantPanelReadAccess runs after the restore
		require.NoError(t, roCanRead(t, migDB, "pgboss.job"), "pgboss must not be skipped as a system schema")
		require.NoError(t, roCanRead(t, migDB, "public.users"))

		// postgres keeps creating objects (operator psql, later imports).
		exec(t, migSU, `CREATE TABLE public.after_import(id int)`)
		require.NoError(t, roCanRead(t, migDB, "public.after_import"))

		grant, err := admin.Grant(admin.AccessCreate, appUser, migDB, "public")
		require.NoError(t, err)
		exec(t, migSU, grant...)
		grantPanelRead(t, migDB, appUser)
		exec(t, migSU,
			fmt.Sprintf(`SET ROLE %q`, appUser),
			`CREATE TABLE public.app_added(id int)`,
			`RESET ROLE`,
		)
		require.NoError(t, roCanRead(t, migDB, "public.app_added"))
	})

	// --- 4. Repair on an adopted database: an existing database with objects
	// and no prior grants, a name that is not a panel-style identifier, and a
	// hostile function that would shadow a builtin used by the grant SQL.
	t.Run("repair on an adopted database", func(t *testing.T) {
		adoptSU := connect(t, cfg.User, adoptDB)
		exec(t, adoptSU,
			fmt.Sprintf(`SET ROLE %q`, owner),
			`CREATE TABLE public.legacy(id int)`,
			`CREATE FUNCTION public.left(name, integer) RETURNS text LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'shadowed builtin called'; END $$`,
			`RESET ROLE`,
		)
		require.Error(t, roCanRead(t, adoptDB, "public.legacy"), "precondition: unreadable before the repair")

		grantPanelRead(t, adoptDB) // no named creators: everything from the catalog
		grantPanelRead(t, adoptDB) // idempotent re-run
		require.NoError(t, roCanRead(t, adoptDB, "public.legacy"))

		exec(t, adoptSU,
			fmt.Sprintf(`SET ROLE %q`, owner),
			`CREATE TABLE public.newer(id int)`,
			`RESET ROLE`,
		)
		require.NoError(t, roCanRead(t, adoptDB, "public.newer"),
			"pg_database_owner must resolve to the real database owner")
	})

	// --- 5. Nothing granted beyond SELECT/USAGE/CONNECT, and no default ACL
	// entries for predefined roles or for the read role itself.
	t.Run("default ACLs are read-only and creator-scoped", func(t *testing.T) {
		appSU := connect(t, cfg.User, appDB)
		rows, err := appSU.Query(ctx, `
SELECT pg_get_userbyid(d.defaclrole), d.defaclobjtype, a.privilege_type, a.is_grantable
  FROM pg_default_acl d, aclexplode(d.defaclacl) a
 WHERE a.grantee = (SELECT oid FROM pg_roles WHERE rolname = $1)`, ReadOnlyRole)
		require.NoError(t, err)
		creators := map[string]bool{}
		for rows.Next() {
			var creator, objtype, priv string
			var grantable bool
			require.NoError(t, rows.Scan(&creator, &objtype, &priv, &grantable))
			require.Contains(t, []string{"SELECT", "USAGE"}, priv)
			require.False(t, grantable)
			require.False(t, strings.HasPrefix(creator, "pg_"), creator)
			require.NotEqual(t, ReadOnlyRole, creator)
			creators[creator] = true
		}
		require.NoError(t, rows.Err())
		for _, want := range []string{"postgres", owner, rw} {
			require.True(t, creators[want], "missing creator defaults for %s (have %v)", want, creators)
		}
	})
}
