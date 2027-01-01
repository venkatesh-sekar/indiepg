//go:build integration

package pg

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/migrate"
)

// An import that replaces a database moves it aside under another name, where it keeps
// its object id, and builds a new one under its name. A deletion planned before that
// touches neither, and the next look for interrupted deletions finds nothing to do.
func TestDeletionMeetsAnImportThatReplaces(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	keepSomething(t, s.Database)
	plan := planDeletion(t, m, s.Database)
	replaced := migrate.ReplacedName(s.Database)
	dropAfter(t, []string{replaced}, nil)
	deleteAsPlanned := func() error { return m.DropPlanned(ctx, plan, plan.Database, nil, plan.DeleteLogins) }

	mustExec(t, super, "ALTER DATABASE "+s.Database+" RENAME TO "+replaced)
	require.Error(t, deleteAsPlanned())
	require.Equal(t, replaced, databaseName(t, super, plan.OID))
	_, err = m.PlanDeletion(ctx, replaced)
	require.ErrorContains(t, err, "belongs to an import, which may still need it")

	mustExec(t, super, "CREATE DATABASE "+s.Database+" OWNER "+s.Owner)
	replacement := one[uint32](t, super, "SELECT oid FROM pg_database WHERE datname = $1", s.Database)
	require.Error(t, deleteAsPlanned())
	require.NoError(t, m.FinishDeletions(ctx, ""))
	requireToFinish(t, m, false)
	require.Equal(t, replaced, databaseName(t, super, plan.OID))
	require.Equal(t, s.Database, databaseName(t, super, replacement))

	// A deletion of the new one leaves the original and its logins for the import to put back.
	again := planDeletion(t, m, s.Database)
	require.Equal(t, replacement, again.OID)
	require.Empty(t, again.DeleteLogins)
	require.NoError(t, m.DropPlanned(ctx, again, again.Database, nil, nil))
	require.Empty(t, databaseName(t, super, replacement))
	mustExec(t, super, "ALTER DATABASE "+replaced+" RENAME TO "+s.Database)
	requireBack(t, super, plan)
}

// The mark of a set-aside database names the server and the database it was made for.
// One that came here with settings from elsewhere is no reason to rename anything.
func TestDeletionMarkOfAnotherDatabaseIsIgnored(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	system := one[string](t, super, "SELECT system_identifier::text FROM pg_control_system()")
	suffix := uniqueSuffix()
	for i, mark := range []func(oid uint32) string{
		func(oid uint32) string { return fmt.Sprintf("1/%d/wanted%s", oid, suffix) },
		func(oid uint32) string { return fmt.Sprintf("%s/%d/wanted%s", system, oid+1, suffix) },
	} {
		name := fmt.Sprintf("indiepg_deleting_%016d", i)
		dropAfter(t, []string{name, "wanted" + suffix}, nil)
		mustExec(t, super, "CREATE DATABASE "+name)
		oid := one[uint32](t, super, "SELECT oid FROM pg_database WHERE datname = $1", name)
		mustExec(t, super, "ALTER DATABASE "+name+" SET indiepg.deleting = '"+mark(oid)+"'")
		for _, limit := range []string{"-1", "-2"} { // as it is, and as if a drop of it had begun
			mustExec(t, super, "UPDATE pg_database SET datconnlimit = "+limit+" WHERE datname = '"+name+"'")
			require.NoError(t, m.FinishDeletions(ctx, ""))
			require.Equal(t, name, databaseName(t, super, oid))
		}
	}
}
