//go:build integration

package pg

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// A name is only ever data, whatever client encoding the database is set to.
func TestNamesAreDataInAnyEncoding_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", "postgres")
	db := "myapp" + uniqueSuffix()
	owner := db + "_app"
	dropAfter(t, []string{db}, []string{owner})
	mustExec(t, super, "CREATE ROLE "+owner+" LOGIN", "CREATE DATABASE "+db+" OWNER "+owner)
	app := connectAs(t, owner, db)
	const quoted, escaped = `中" \echo told`, `中\' || 'told`
	for _, name := range []string{quoted, escaped} {
		mustExec(t, app, "CREATE SCHEMA "+core.QuoteIdent(name), "CREATE TABLE "+core.QuoteQualified(name, name)+" (id int)")
	}
	mustExec(t, app, "ALTER DATABASE "+db+" SET client_encoding = 'GBK'")

	comment := func(text string) []string {
		return []string{
			"COMMENT ON SCHEMA " + core.QuoteIdent(quoted) + " IS " + core.QuoteLiteral(text) + ";",
			"COMMENT ON SCHEMA " + core.QuoteIdent(escaped) + " IS " + core.QuoteLiteral(text) + ";",
		}
	}
	count := "SELECT count(*)::int FROM pg_catalog.pg_namespace n WHERE pg_catalog.obj_description(n.oid, 'pg_namespace') = $1"
	_, err := m.runPsqlStmtsTx(ctx, db, comment(escaped))
	require.NoError(t, err)
	require.Equal(t, 2, one[int](t, app, count, escaped))
	_, err = m.runPsqlTx(ctx, db, comment(quoted))
	require.NoError(t, err)
	require.Equal(t, 2, one[int](t, app, count, quoted))
	for _, name := range []string{quoted, escaped} {
		out, err := m.runPsql(ctx, db, "SELECT nspname FROM pg_namespace WHERE nspname = "+core.QuoteLiteral(name))
		require.NoError(t, err)
		require.Equal(t, name+"\n", out)
	}
}
