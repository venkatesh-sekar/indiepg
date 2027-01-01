//go:build integration

package pg

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestIntegrationProvision_onAFreshServer runs the provisioning statements the
// way `indiepg install` does, one psql call each, on a server that does not have
// pg_stat_statements yet, and then a second time as a repeated install does.
func TestIntegrationProvision_onAFreshServer(t *testing.T) {
	m := integrationManager(t)
	ctx := testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	mustExec(t, super, `DROP EXTENSION IF EXISTS pg_stat_statements`)
	t.Cleanup(func() {
		_, err := super.Exec(context.Background(), `CREATE EXTENSION IF NOT EXISTS pg_stat_statements SCHEMA public`)
		require.NoError(t, err)
	})

	stmts, err := provisionSQL()
	require.NoError(t, err)
	for range 2 {
		for _, stmt := range stmts {
			_, err := m.runPsql(ctx, defaultConnectDatabase, stmt)
			require.NoError(t, err, "statement:\n%s", stmt)
		}
		// The panel reads the view by its bare name, so it has to be in public.
		require.Equal(t, "public", one[string](t, super,
			`SELECT extnamespace::regnamespace::text FROM pg_extension WHERE extname = 'pg_stat_statements'`))
	}
}
