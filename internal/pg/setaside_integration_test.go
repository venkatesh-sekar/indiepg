//go:build integration

package pg

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// interruptedDeletion returns a database that is left as a deletion leaves it that
// ends between its two steps, the new name and the drop.
func interruptedDeletion(t *testing.T, m *Manager, super *pgx.Conn) (plan dbmodel.Deletion, aside string) {
	t.Helper()
	ctx := testContext(t)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	keepSomething(t, s.Database)
	plan = planDeletion(t, m, s.Database)

	// The drop, unlike the new name, needs this table.
	holder := holding(t, defaultConnectDatabase, "pg_shdescription")
	done := drop(t, m, plan, nil, holder)
	aside = databaseName(t, super, plan.OID)
	require.Regexp(t, admin.AsidePattern, aside)
	dropAfter(t, []string{aside}, nil)

	// As long as something may still drop it, it keeps that name.
	require.NoError(t, m.FinishDeletions(ctx, ""))
	require.Equal(t, aside, databaseName(t, super, plan.OID))

	mustExec(t, super, "CREATE DATABASE "+plan.Database, // nobody can give the name back now
		"SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE application_name = "+core.QuoteLiteral(runSessionName(plan.Database)))
	err = <-done
	require.ErrorContains(t, err, fmt.Sprintf("database %q was not deleted, and is called %q now", plan.Database, aside))
	mustExec(t, holder, "ROLLBACK")
	require.Equal(t, aside, databaseName(t, super, plan.OID))
	return plan, aside
}

// keepSomething puts a table into the database, to be found by requireBack.
func keepSomething(t *testing.T, database string, more ...string) {
	t.Helper()
	conn := connectAs(t, "postgres", database)
	mustExec(t, conn, append([]string{"CREATE TABLE public.kept AS SELECT 42 AS n"}, more...)...)
	require.NoError(t, conn.Close(testContext(t)))
}

func requireToFinish(t *testing.T, m *Manager, want bool) {
	t.Helper()
	found, err := m.HasDeletionToFinish(testContext(t))
	require.NoError(t, err)
	require.Equal(t, want, found)
}

func requireBack(t *testing.T, super *pgx.Conn, plan dbmodel.Deletion) {
	t.Helper()
	require.Equal(t, plan.Database, databaseName(t, super, plan.OID))
	require.Empty(t, one[string](t, super, `SELECT coalesce(`+admin.AsideMark("$1::oid")+`, '')`, plan.OID))
	conn := connectAs(t, "postgres", plan.Database)
	require.Equal(t, 42, one[int](t, conn, "SELECT n FROM public.kept"))
	require.NoError(t, conn.Close(testContext(t)))
}

func TestInterruptedDeletionGivesTheNameBack(t *testing.T) {
	super := connectAs(t, "postgres", defaultConnectDatabase)

	t.Run("once it is free", func(t *testing.T) {
		m, ctx := integrationManager(t), testContext(t)
		plan, aside := interruptedDeletion(t, m, super)
		for _, only := range []string{"", plan.Database} {
			require.ErrorContains(t, m.FinishDeletions(ctx, only), "is called "+core.QuoteIdent(aside)+" until")
			require.Equal(t, aside, databaseName(t, super, plan.OID))
		}
		requireToFinish(t, m, false)
		mustExec(t, super, "DROP DATABASE "+plan.Database)
		requireToFinish(t, m, true)
		require.NoError(t, m.FinishDeletions(ctx, "another"))
		require.Equal(t, aside, databaseName(t, super, plan.OID))
		require.NoError(t, m.FinishDeletions(ctx, ""))
		requireBack(t, super, plan)
		requireToFinish(t, m, false)
	})

	t.Run("before the next command looks", func(t *testing.T) {
		m, ctx := integrationManager(t), testContext(t)
		plan, _ := interruptedDeletion(t, m, super)
		mustExec(t, super, "DROP DATABASE "+plan.Database)
		_, err := m.Settle(ctx, plan.Database)
		require.NoError(t, err)
		requireBack(t, super, plan)
		again := planDeletion(t, m, plan.Database)
		require.Equal(t, plan.OID, again.OID)
		require.NoError(t, m.DropPlanned(ctx, again, plan.Database, nil, again.DeleteLogins))
		require.Empty(t, databaseName(t, super, plan.OID))
	})

	t.Run("not if Postgres had begun to drop it", func(t *testing.T) {
		m, ctx := integrationManager(t), testContext(t)
		plan, aside := interruptedDeletion(t, m, super)
		mustExec(t, super, "UPDATE pg_database SET datconnlimit = -2 WHERE datname = '"+aside+"'")
		requireToFinish(t, m, true)
		require.NoError(t, m.FinishDeletions(ctx, ""))
		require.Empty(t, databaseName(t, super, plan.OID))
		require.True(t, isDatabase(t, super, plan.Database), "this one is new")
	})

	t.Run("only to a database that indiepg renamed", func(t *testing.T) {
		m, ctx := integrationManager(t), testContext(t)
		plan, aside := interruptedDeletion(t, m, super)
		mustExec(t, super, "DROP DATABASE "+plan.Database)
		system := one[string](t, super, "SELECT system_identifier::text FROM pg_control_system()")
		for _, mark := range []string{"", "x", admin.DeletionMark("1", plan.OID, plan.Database), admin.DeletionMark(system, plan.OID+1, plan.Database)} {
			mustExec(t, super, "ALTER DATABASE "+aside+" SET indiepg.deleting = '"+mark+"'")
			require.NoError(t, m.FinishDeletions(ctx, ""))
			require.Equal(t, aside, databaseName(t, super, plan.OID), mark)
		}
	})
}

// While a deletion that was interrupted still drops, the database is there under
// another name. A look at that moment must not say that nothing but the pooler
// entry is left.
func TestPlanWaitsForAnInterruptedDeletion(t *testing.T) {
	super := connectAs(t, "postgres", defaultConnectDatabase)

	t.Run("that is still dropping", func(t *testing.T) {
		m, ctx := integrationManager(t), testContext(t)
		s, pw := testApp(t)
		_, err := m.EnsureApp(ctx, s, pw)
		require.NoError(t, err)
		before := planDeletion(t, m, s.Database)
		require.NotEmpty(t, before.DeleteLogins)

		holder := holding(t, defaultConnectDatabase, "pg_shdescription")
		done := drop(t, m, before, before.DeleteLogins, holder)
		require.Regexp(t, admin.AsidePattern, databaseName(t, super, before.OID))

		type answer struct {
			plan dbmodel.Deletion
			err  error
		}
		looked := make(chan answer, 1)
		go func() { plan, err := m.PlanDeletion(ctx, s.Database); looked <- answer{plan, err} }()
		select {
		case a := <-looked:
			require.Fail(t, "the plan did not wait", "%+v %v", a.plan, a.err)
		case <-time.After(2 * time.Second):
		}
		mustExec(t, holder, "ROLLBACK")
		require.NoError(t, <-done)
		a := <-looked
		require.NoError(t, a.err)
		require.False(t, a.plan.Exists)
		require.Equal(t, before.DeleteLogins, a.plan.DeleteLogins, "they are left, and still go with it")
		require.NoError(t, m.DropLeftLogins(ctx, s.Database, a.plan.DeleteLogins))
	})

	t.Run("that has not given the name back yet", func(t *testing.T) {
		m, ctx := integrationManager(t), testContext(t)
		plan, aside := interruptedDeletion(t, m, super)
		mustExec(t, super, "DROP DATABASE "+plan.Database)
		_, err := m.PlanDeletion(ctx, plan.Database)
		require.Equal(t, codeInProgress, core.CodeOf(err))
		require.ErrorContains(t, err, plan.Database)
		require.Equal(t, aside, databaseName(t, super, plan.OID), "a look changes nothing")
		require.NoError(t, m.FinishDeletions(ctx, ""))
		require.Equal(t, plan.OID, planDeletion(t, m, plan.Database).OID)
	})
}

// killChange kills the panel; the server goes on, and may then crash too.
func TestDeletionInterruptedByACrash(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	keepSomething(t, s.Database)
	plan := planDeletion(t, m, s.Database)
	letGo := killChange(t, childRun{Spec: s, Change: "delete"}, "postgres", "pg_shdescription")
	aside := databaseName(t, super, plan.OID)
	require.Regexp(t, admin.AsidePattern, aside)
	dropAfter(t, []string{aside}, nil)
	mustExec(t, super, "SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE application_name = "+core.QuoteLiteral(runSessionName(s.Database)))
	letGo()
	require.NoError(t, m.FinishDeletions(ctx, ""))
	requireBack(t, super, plan)
	require.NoError(t, loginWorks(t, s.Database, s.App, pw.App.Reveal()))
}

// A drop that Postgres refuses leaves everything as it was, under the same name.
func TestDropDatabaseThatPostgresRefuses(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	keepSomething(t, s.Database, "CREATE SUBSCRIPTION sub CONNECTION 'dbname=none' PUBLICATION none WITH (connect = false)")
	t.Cleanup(func() {
		conn := connectAs(t, "postgres", s.Database)
		mustExec(t, conn, "ALTER SUBSCRIPTION sub SET (slot_name = NONE)", "DROP SUBSCRIPTION sub")
		require.NoError(t, conn.Close(testContext(t)))
	})
	plan := planDeletion(t, m, s.Database)

	start := time.Now()
	err = m.DropPlanned(ctx, plan, s.Database, nil, plan.DeleteLogins)
	var said *core.Error
	require.ErrorAs(t, err, &said)
	require.Contains(t, said.Message, `database "`+s.Database+`" is being used by logical replication subscription`)
	require.Less(t, time.Since(start), 10*time.Second)
	requireBack(t, super, plan)
	require.Zero(t, deletionMarks(t, super, plan.DeleteLogins...))
	require.NoError(t, loginWorks(t, s.Database, s.App, pw.App.Reveal()))
}
