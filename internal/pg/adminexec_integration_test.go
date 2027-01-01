//go:build integration

// Integration test for the real AdminNewApp execution path against a live
// Postgres reachable over a unix socket, including the panel read grants it
// applies as the postgres OS user. Gated behind the "integration" build tag;
// skips unless INDIEPG_TEST_SOCKET is set. Run with `make test-integration`
// (a throwaway cluster per supported major; see integration_helpers_test.go).
package pg

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

func socketDSN(sock, user, database string) string {
	// Trust auth on the throwaway cluster: no password needed.
	return fmt.Sprintf("host=%s user=%s dbname=%s sslmode=disable", sock, user, database)
}

func TestAdminNewApp_Integration(t *testing.T) {
	sock := testSocket(t)
	m := integrationManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	plan := admin.NewAppPlan{
		Database:      "storefront",
		OwnerRole:     "storefront_owner",
		ReadwriteUser: "storefront_readwrite",
		ReadwritePass: "rwpass123",
		ReadonlyUser:  "storefront_readonly",
		ReadonlyPass:  "ropass123",
	}
	dropAfter(t, []string{plan.Database}, []string{plan.ReadwriteUser, plan.ReadonlyUser, plan.OwnerRole})

	// The actual reported bug: this used to fail with
	// "must be member of role storefront_owner", orphaning the owner role.
	res, err := m.AdminNewApp(ctx, plan)
	require.NoError(t, err, "provisioning a new app should succeed")
	require.Nil(t, res.Data["warning"], "the panel read grant must succeed: %v", res.Data)
	t.Logf("recorded statements:\n%s", strings.Join(res.Statements, "\n"))

	// As the app user: create a table AFTER provisioning (an app's first
	// migration) and write to it. On PG15+ public grants no CREATE to PUBLIC, so
	// this needs the bundle's explicit CREATE grant.
	rw, err := pgx.Connect(ctx, socketDSN(sock, plan.ReadwriteUser, plan.Database))
	require.NoError(t, err)
	defer rw.Close(ctx)
	_, err = rw.Exec(ctx, "CREATE TABLE orders(id serial primary key, total int)")
	require.NoError(t, err, "the app user must be able to create tables (run its migrations)")
	_, err = rw.Exec(ctx, "INSERT INTO orders(total) VALUES (42)")
	require.NoError(t, err, "the app user must be able to write")
	_, err = rw.Exec(ctx, "CREATE SCHEMA rogue")
	require.Error(t, err, "CREATE on public only: the app user cannot create schemas")

	// As the read-only user: must be able to READ the table rw just created
	// (this is the case that was silently broken — default privileges had been
	// attached to the admin role instead of the read-write creator).
	ro, err := pgx.Connect(ctx, socketDSN(sock, plan.ReadonlyUser, plan.Database))
	require.NoError(t, err)
	defer ro.Close(ctx)
	var n int
	require.NoError(t, ro.QueryRow(ctx, "SELECT count(*) FROM orders").Scan(&n),
		"read-only user must be able to read a table the app created after provisioning")
	require.Equal(t, 1, n)

	// The panel's own read role can browse it too (the Data page).
	require.NoError(t, roCanRead(t, plan.Database, "public.orders"))
	_, err = m.ExploreRows(ctx, plan.Database, RowsRequest{Schema: "public", Table: "orders", Limit: 10})
	require.NoError(t, err)

	// The read-only guarantee: ro must NOT be able to write or create (privilege
	// denial, independent of any session GUC).
	_, werr := ro.Exec(ctx, "INSERT INTO orders(total) VALUES (99)")
	require.Error(t, werr, "read-only user must be refused writes")
	_, werr = ro.Exec(ctx, "CREATE TABLE ro_scratch(id int)")
	require.Error(t, werr, "read-only user must not get CREATE")

	// Re-provisioning the same name now reports a clean conflict rather than a
	// mid-sequence failure, because provisioning no longer orphans objects.
	_, err = m.AdminNewApp(ctx, plan)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already present")
}

// A command that waits for its turn must not take connections from the apps.
func TestReleaseIdle_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	_, err := m.ReadPool().Exec(ctx, "SELECT 1")
	require.NoError(t, err)
	var pids []int
	for _, pool := range []*pgxpool.Pool{m.ReadPool(), m.PrivPool()} {
		var pid int
		require.NoError(t, pool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
		pids = append(pids, pid)
	}
	m.ReleaseIdle()
	require.Eventually(t, func() bool {
		var n int
		require.NoError(t, super.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE pid = ANY($1)", pids).Scan(&n))
		return n == 0
	}, 5*time.Second, 50*time.Millisecond)
	_, err = m.PrivPool().Exec(ctx, "SELECT 1")
	require.NoError(t, err, "the pool still works")
	New(Options{Logger: core.Discard()}).ReleaseIdle()
}
