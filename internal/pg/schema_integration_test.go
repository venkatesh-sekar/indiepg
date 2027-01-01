//go:build integration

package pg

import (
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// The list must not fail because one of the databases is being deleted: Postgres looks
// up the sizes later than the names.
func TestListDatabasesDuringDeletions(t *testing.T) {
	m := integrationManager(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	first := "scratch_" + uniqueSuffix()
	second := first + "_renamed"
	dropAfter(t, []string{first, second}, nil)

	// The rename comes after the list was read, for certain: this transaction still
	// sees the old name.
	mustExec(t, super, "CREATE DATABASE "+first)
	reader := connectAs(t, "postgres", defaultConnectDatabase)
	mustExec(t, reader, "BEGIN ISOLATION LEVEL REPEATABLE READ", "SELECT 1 FROM pg_database")
	mustExec(t, super, "ALTER DATABASE "+first+" RENAME TO "+second)
	rows, err := reader.Query(testContext(t), listDatabasesSQL)
	require.NoError(t, err)
	listed, err := pgx.CollectRows(rows, pgx.RowToStructByPos[DatabaseInfo])
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(listed, func(d DatabaseInfo) bool { return d.Name == first && d.SizeBytes > 0 }))
	mustExec(t, super, "DROP DATABASE "+second)

	// A list read again and again meets most of these.
	for range 20 {
		mustExec(t, super, "CREATE DATABASE "+first)
		done := make(chan error, 1)
		go func() {
			_, err := super.Exec(testContext(t), "DROP DATABASE "+first)
			done <- err
		}()
		for dropping := true; dropping; {
			select {
			case err := <-done:
				require.NoError(t, err)
				dropping = false
			default:
			}
			_, err := m.ListDatabases(testContext(t))
			require.NoError(t, err)
		}
	}
}
