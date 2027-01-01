//go:build integration

package pg

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

func planDeletion(t *testing.T, m *Manager, database string) dbmodel.Deletion {
	t.Helper()
	plan, err := m.PlanDeletion(testContext(t), database)
	require.NoError(t, err)
	return plan
}

func isDatabase(t *testing.T, super *pgx.Conn, name string) bool {
	t.Helper()
	return one[bool](t, super, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name)
}

func rolesLeft(t *testing.T, super *pgx.Conn, names ...string) []string {
	t.Helper()
	return one[[]string](t, super, `SELECT coalesce(array_agg(rolname::text ORDER BY rolname), '{}') FROM pg_roles WHERE rolname = ANY ($1)`, names)
}

func deletionMarks(t *testing.T, super *pgx.Conn, names ...string) int {
	t.Helper()
	return one[int](t, super, `SELECT count(*) FROM pg_roles r WHERE rolname = ANY ($1) AND `+admin.RoleDeletionMark("r.oid")+` IS NOT NULL`, names)
}

// A DROP DATABASE that was interrupted leaves an invalid database
// (datconnlimit -2): nobody can connect to it, and all that is left to do with it
// is to drop it. The panel must list it and be able to do that.
func TestDropDatabaseThatIsHalfGone(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	mustExec(t, super, "UPDATE pg_database SET datconnlimit = -2 WHERE datname = '"+s.Database+"'")
	listed := func() bool {
		databases, err := m.ListDatabases(ctx)
		require.NoError(t, err)
		return slices.ContainsFunc(databases, func(d DatabaseInfo) bool { return d.Name == s.Database })
	}
	require.True(t, listed())

	plan := planDeletion(t, m, s.Database)
	require.ElementsMatch(t, []string{s.App, s.Readonly, s.Owner}, plan.DeleteLogins)
	require.NoError(t, m.DropPlanned(ctx, plan, s.Database, nil, plan.DeleteLogins))
	require.NoError(t, m.DropLeftLogins(ctx, s.Database, plan.DeleteLogins))
	require.False(t, listed())
	require.Empty(t, rolesLeft(t, super, s.App, s.Readonly, s.Owner))
}

// A database that is not indiepg's to delete is refused before anything happens
// to the apps that use it.
func TestDropDatabaseOfAnotherOwner(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	foreign, owner := "foreign_"+uniqueSuffix(), "stranger_"+uniqueSuffix()
	dropAfter(t, []string{foreign}, []string{owner})
	super := connectAs(t, "postgres", defaultConnectDatabase)
	mustExec(t, super, "CREATE ROLE "+owner+" LOGIN", "CREATE DATABASE "+foreign+" OWNER "+owner)
	app := connectAs(t, "postgres", foreign)

	_, err := m.PlanDeletion(ctx, foreign)
	requireCode(t, core.CodeValidation, err)
	require.ErrorContains(t, err, owner)
	require.NoError(t, app.Ping(ctx))
	require.True(t, isDatabase(t, super, foreign))
	for _, reserved := range []string{"postgres", "template1"} {
		_, err = m.PlanDeletion(ctx, reserved)
		requireCode(t, core.CodeValidation, err)
	}
	template, err := m.DescribeDatabase(ctx, "template1")
	require.NoError(t, err)
	require.True(t, template.Template)
}

// Nobody loses a connection without having been named: a database in use stays
// as it is, with its logins, until ending the connections of every connected
// login was agreed to.
func TestDropDatabaseInUse(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	app, second, reader := connectAs(t, s.App, s.Database), connectAs(t, s.App, s.Database), connectAs(t, s.Readonly, s.Database)
	connectAs(t, AdminRole, s.Database) // the panel's own does not count

	plan := planDeletion(t, m, s.Database)
	require.True(t, plan.Exists)
	require.Equal(t, []dbmodel.LoginConnections{{Login: s.App, Count: 2}, {Login: s.Readonly, Count: 1}}, plan.Connections)

	for _, end := range [][]string{nil, {s.App}, {s.Owner}} {
		err = m.DropPlanned(ctx, plan, s.Database, end, plan.DeleteLogins)
		requireCode(t, core.CodeConflict, err)
		require.ErrorContains(t, err, s.Readonly)
		for _, conn := range []*pgx.Conn{app, second, reader} {
			require.NoError(t, conn.Ping(ctx))
		}
		require.NoError(t, loginWorks(t, s.Database, s.App, pw.App.Reveal()))
		require.Zero(t, deletionMarks(t, super, plan.DeleteLogins...))
		require.Equal(t, plan, planDeletion(t, m, s.Database))
	}

	// Another database that took the name in the meantime is not the one that was shown.
	other := plan
	other.OID++
	requireCode(t, core.CodeConflict, m.DropPlanned(ctx, other, s.Database, []string{s.App, s.Readonly}, nil))
	require.Error(t, m.DropPlanned(ctx, plan, "another", []string{s.App, s.Readonly}, nil))
	require.NoError(t, app.Ping(ctx))

	require.NoError(t, m.DropPlanned(ctx, plan, s.Database, []string{s.App, s.Readonly}, plan.DeleteLogins))
	require.False(t, isDatabase(t, super, s.Database))
	for _, conn := range []*pgx.Conn{app, second, reader} {
		require.Error(t, conn.Ping(ctx))
	}
}

// drop runs a deletion next to the test, and returns once the server lets it wait
// for holder.
func drop(t *testing.T, m *Manager, plan dbmodel.Deletion, end []string, holder *pgx.Conn) (done chan error) {
	t.Helper()
	watcher := connectAs(t, "postgres", defaultConnectDatabase)
	done = make(chan error, 1)
	go func() { done <- m.DropPlanned(testContext(t), plan, plan.Database, end, plan.DeleteLogins) }()
	require.Eventually(t, func() bool { return isWaitedFor(watcher, holder) }, 30*time.Second, 10*time.Millisecond)
	return done
}

func databaseName(t *testing.T, super *pgx.Conn, oid uint32) string {
	t.Helper()
	return one[string](t, super, `SELECT coalesce((SELECT datname::text FROM pg_database WHERE oid = $1), '')`, oid)
}

// DROP DATABASE looks its name up again once it has the lock. If the names were
// swapped while it waited, that is another database than the one that was checked.
func TestDropDatabaseWhoseNameIsSwapped(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	other, moved := s.Database+"_live", s.Database+"_old"
	dropAfter(t, []string{other, moved}, nil)
	mustExec(t, super, "CREATE DATABASE "+other)
	otherOID := one[uint32](t, super, "SELECT oid FROM pg_database WHERE datname = $1", other)
	plan := planDeletion(t, m, s.Database)

	swapper := connectAs(t, "postgres", defaultConnectDatabase)
	mustExec(t, swapper, "BEGIN", "ALTER DATABASE "+s.Database+" RENAME TO "+moved, "ALTER DATABASE "+other+" RENAME TO "+s.Database)
	done := drop(t, m, plan, nil, swapper)
	mustExec(t, swapper, "COMMIT")
	err = <-done
	require.Equal(t, s.Database, databaseName(t, super, otherOID), "the database that has the name now was not the one to delete: %v", err)
	require.Equal(t, moved, databaseName(t, super, plan.OID))
	requireCode(t, core.CodeConflict, err)
	require.ErrorContains(t, err, "it is called \""+moved+"\" now")
	require.Zero(t, deletionMarks(t, super, plan.DeleteLogins...))
}

// Whoever connects after the look at the connections, but before the database is
// locked, is treated like everybody who was there before.
func TestDropDatabaseWithALateConnection(t *testing.T) {
	super := connectAs(t, "postgres", defaultConnectDatabase)
	for _, agreed := range []bool{false, true} {
		t.Run(fmt.Sprintf("agreed %v", agreed), func(t *testing.T) {
			m, ctx := integrationManager(t), testContext(t)
			s, pw := testApp(t)
			_, err := m.EnsureApp(ctx, s, pw)
			require.NoError(t, err)
			plan := planDeletion(t, m, s.Database)
			plan.DeleteLogins = nil // their marks come before the look
			var end []string
			if agreed {
				end = []string{s.App}
			}

			holder := connectAs(t, "postgres", defaultConnectDatabase)
			mustExec(t, holder, "BEGIN", "LOCK TABLE pg_catalog.pg_database IN SHARE MODE")
			done := drop(t, m, plan, end, holder)
			app := connectAs(t, s.App, s.Database)
			mustExec(t, holder, "COMMIT")
			err = <-done
			if agreed {
				require.NoError(t, err)
				require.Empty(t, databaseName(t, super, plan.OID))
				require.Error(t, app.Ping(ctx))
				return
			}
			requireCode(t, core.CodeConflict, err)
			require.ErrorContains(t, err, "it is in use")
			require.Equal(t, s.Database, databaseName(t, super, plan.OID))
			require.NoError(t, app.Ping(ctx))
		})
	}
}

// Agreed connections are ended for good, however fast an app comes back.
func TestDropDatabaseOfAnAppThatReconnects(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	plan, dsn := planDeletion(t, m, s.Database), socketDSN(testSocket(t), s.App, s.Database)
	var apps sync.WaitGroup
	appCtx, stop := context.WithCancel(ctx)
	defer apps.Wait()
	defer stop()
	var connected atomic.Int64
	for range 4 {
		apps.Go(func() {
			for appCtx.Err() == nil {
				if conn, err := pgx.Connect(appCtx, dsn); err == nil {
					connected.Add(1)
					_, _ = conn.Exec(appCtx, "SELECT pg_sleep(60)")
					_ = conn.Close(context.Background())
				}
			}
		})
	}
	require.Eventually(t, func() bool { return connected.Load() >= 4 }, 20*time.Second, 10*time.Millisecond)
	require.NoError(t, m.DropPlanned(ctx, plan, s.Database, []string{s.App}, plan.DeleteLogins))
	require.Empty(t, databaseName(t, super, plan.OID))
}

// Only what indiepg made for exactly this database goes with it. Everything else
// that has to do with the database stays and is named, with the reason.
func TestDropDatabaseTakesItsOwnLoginsOnly(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	db := s.Database
	dropAfter(t, []string{db + "_2"}, nil)
	mustExec(t, super, "CREATE DATABASE "+db+"_2")

	reasons := map[string]string{db + "_byhand": "was not made by indiepg for this database"}
	mustExec(t, super, "CREATE ROLE "+db+"_byhand LOGIN", "GRANT CONNECT ON DATABASE "+db+" TO "+db+"_byhand")
	for login, c := range map[string]struct{ in, sql, reason string }{
		"unmarked":  {"postgres", "COMMENT ON ROLE %s IS NULL", "was not made by indiepg for this database"},
		"unbound":   {"postgres", "ALTER ROLE %s IN DATABASE " + db + " RESET ALL", "was not made by indiepg for this database"},
		"owns":      {db + "_2", "CREATE SCHEMA own AUTHORIZATION %s", "owns something outside this database"},
		"reads":     {db + "_2", "GRANT USAGE ON SCHEMA public TO %s", "has rights outside this database"},
		"connects":  {"postgres", "GRANT CONNECT ON DATABASE " + db + "_2 TO %s", "has rights outside this database"},
		"member":    {"postgres", "GRANT pg_monitor TO %s", "is a member of another role"},
		"group":     {"postgres", "GRANT %s TO " + db + "_byhand", "has other roles as members"},
		"createdb":  {"postgres", "ALTER ROLE %s CREATEDB", "has a special role attribute"},
		"elsewhere": {"postgres", "ALTER ROLE %s IN DATABASE " + db + "_2 SET work_mem = '1MB'", "is set up for another database"},
	} {
		login = db + "_" + login
		dropAfter(t, []string{db, db + "_2"}, []string{login})
		_, err := m.EnsureReadonly(ctx, db, login, "reader-password")
		require.NoError(t, err, login)
		mustExec(t, connectAs(t, "postgres", c.in), fmt.Sprintf(c.sql, login))
		reasons[login] = c.reason
	}
	// Adopting a login does not make it indiepg's: it stays, whatever else it has.
	reasons[db+"_adopted"] = "was made by someone else and only adopted for this database"
	mustExec(t, super, "CREATE ROLE "+db+"_adopted LOGIN", "GRANT CONNECT ON DATABASE "+db+" TO "+db+"_adopted")
	_, err = m.AdoptReadonly(ctx, db, db+"_adopted", false)
	require.NoError(t, err)
	dropAfter(t, []string{db, db + "_2"}, []string{db + "_byhand", db + "_busy", db + "_adopted"})
	_, err = m.EnsureReadonly(ctx, db, db+"_busy", "reader-password")
	require.NoError(t, err)
	busy := connectAs(t, db+"_busy", db+"_2")
	reasons[db+"_busy"] = "is connected to another database"

	plan := planDeletion(t, m, db)
	require.ElementsMatch(t, []string{s.App, s.Readonly, s.Owner}, plan.DeleteLogins)
	kept := map[string]string{}
	for _, l := range plan.KeepLogins {
		kept[l.Name] = l.Reason
	}
	require.Equal(t, reasons, kept)

	require.Error(t, m.DropPlanned(ctx, plan, db, nil, []string{db + "_byhand"}), "is not in the plan")
	require.True(t, isDatabase(t, super, db))
	require.NoError(t, m.DropPlanned(ctx, plan, db, nil, plan.DeleteLogins))
	require.NoError(t, m.DropLeftLogins(ctx, db, plan.DeleteLogins))
	require.Empty(t, rolesLeft(t, super, plan.DeleteLogins...))
	for login := range reasons {
		require.Len(t, rolesLeft(t, super, login), 1, login)
	}
	require.NoError(t, busy.Ping(ctx))
}

// A deletion that stopped after the database was gone can only be finished by
// somebody who is told about it. Once another database has the name, deleting
// "that name" would mean the new one.
func TestAnUnfinishedDeletionIsListed(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	dropAfter(t, []string{s.Database}, []string{s.App, s.Readonly, s.Owner})
	unfinished := func() map[string]string {
		roles, err := m.ListRoles(ctx)
		require.NoError(t, err)
		left := map[string]string{}
		for _, r := range roles {
			if r.UnfinishedDeletion != "" {
				left[r.Name] = r.UnfinishedDeletion
			}
		}
		return left
	}
	plan := planDeletion(t, m, s.Database)
	for _, login := range plan.DeleteLogins {
		mark, err := admin.SetDeletionMark(login, admin.DeletionMark(plan.System, plan.OID, s.Database))
		require.NoError(t, err)
		mustExec(t, super, mark)
	}
	require.Empty(t, unfinished(), "the database is still there")
	require.NoError(t, m.DropPlanned(ctx, plan, s.Database, nil, plan.DeleteLogins))
	require.Equal(t, map[string]string{s.App: s.Database, s.Readonly: s.Database, s.Owner: s.Database}, unfinished())

	mustExec(t, super, "CREATE DATABASE "+s.Database)
	require.Empty(t, unfinished(), "another database has the name")
	mustExec(t, super, "DROP DATABASE "+s.Database)
	require.NoError(t, m.DropLeftLogins(ctx, s.Database, plan.DeleteLogins))
	require.Empty(t, unfinished())
}

// The server goes on with a deletion whose panel was killed. The next one waits
// for that and then does what is left.
func TestDropDatabaseKilled(t *testing.T) {
	super := connectAs(t, "postgres", defaultConnectDatabase)
	for _, table := range []string{"pg_db_role_setting", "pg_database", "pg_authid"} {
		t.Run(table, func(t *testing.T) {
			m, ctx := integrationManager(t), testContext(t)
			s, pw := testApp(t)
			_, err := m.EnsureApp(ctx, s, pw)
			require.NoError(t, err)
			c := childRun{Spec: s, Change: "delete"}
			letGo := killChange(t, c, "postgres", table)

			m.leftoverWait = 300 * time.Millisecond
			requireCode(t, codeInProgress, changes["delete"](ctx, m, c))
			m.leftoverWait = defaultLeftoverWait
			letGo()
			require.NoError(t, changes["delete"](ctx, m, c))
			require.False(t, isDatabase(t, super, s.Database))
			require.Empty(t, rolesLeft(t, super, s.App, s.Readonly, s.Owner))
		})
	}
}

// Once the database is gone, only the note that was made before tells which
// logins were its own. A deletion that ended there can be finished, and the note
// means nothing for any other database or server.
func TestDropDatabaseIsFinishedLater(t *testing.T) {
	super := connectAs(t, "postgres", defaultConnectDatabase)
	interrupted := func(t *testing.T) (*Manager, dbmodel.AppSpec, []string) {
		m, ctx := integrationManager(t), testContext(t)
		s, pw := testApp(t)
		_, err := m.EnsureApp(ctx, s, pw)
		require.NoError(t, err)
		plan := planDeletion(t, m, s.Database)
		require.NoError(t, m.DropPlanned(ctx, plan, s.Database, nil, plan.DeleteLogins))
		require.Len(t, rolesLeft(t, super, plan.DeleteLogins...), 3)
		return m, s, plan.DeleteLogins
	}

	t.Run("again", func(t *testing.T) {
		m, s, logins := interrupted(t)
		plan := planDeletion(t, m, s.Database)
		require.False(t, plan.Exists)
		require.ElementsMatch(t, logins, plan.DeleteLogins)
		for range 2 {
			require.NoError(t, m.DropLeftLogins(t.Context(), s.Database, logins))
			require.Empty(t, rolesLeft(t, super, logins...))
		}
		plan = planDeletion(t, m, s.Database)
		require.Empty(t, plan.DeleteLogins)
		require.Empty(t, plan.KeepLogins)
	})

	t.Run("only what was chosen", func(t *testing.T) {
		m, s, _ := interrupted(t)
		require.NoError(t, m.DropLeftLogins(t.Context(), s.Database, []string{s.Readonly}))
		require.Equal(t, []string{s.App, s.Owner}, rolesLeft(t, super, s.App, s.Readonly, s.Owner))
	})

	t.Run("a login found another use", func(t *testing.T) {
		m, s, logins := interrupted(t)
		dropAfter(t, []string{s.Database + "_2"}, nil)
		mustExec(t, super, "CREATE DATABASE "+s.Database+"_2 OWNER "+s.App)
		requireCode(t, core.CodeConflict, m.DropLeftLogins(t.Context(), s.Database, logins))
		require.Len(t, rolesLeft(t, super, logins...), 3, "all or none")
		plan := planDeletion(t, m, s.Database)
		require.ElementsMatch(t, []string{s.Readonly, s.Owner}, plan.DeleteLogins)
		require.Equal(t, []dbmodel.KeptLogin{{Name: s.App, Reason: "owns something outside this database"}}, plan.KeepLogins)
	})

	t.Run("a new database has the name", func(t *testing.T) {
		m, s, logins := interrupted(t)
		mustExec(t, super, "CREATE DATABASE "+s.Database+" OWNER "+AdminRole, "GRANT CONNECT ON DATABASE "+s.Database+" TO "+s.App)
		plan := planDeletion(t, m, s.Database)
		require.True(t, plan.Exists)
		require.ElementsMatch(t, []string{s.Readonly, s.Owner}, plan.DeleteLogins)
		require.Equal(t, []dbmodel.KeptLogin{{Name: s.App, Reason: "was not made by indiepg for this database"}}, plan.KeepLogins)

		// A deletion of the new one that is refused forgets nothing of the first.
		user := connectAs(t, "postgres", s.Database)
		requireCode(t, core.CodeConflict, m.DropPlanned(t.Context(), plan, s.Database, nil, plan.DeleteLogins))
		require.Equal(t, 3, deletionMarks(t, super, logins...))
		require.NoError(t, user.Close(t.Context()))
		require.NoError(t, m.DropPlanned(t.Context(), plan, s.Database, nil, plan.DeleteLogins))
		require.NoError(t, m.DropLeftLogins(t.Context(), s.Database, plan.DeleteLogins))
		require.Equal(t, []string{s.App}, rolesLeft(t, super, logins...))
	})

	t.Run("a note from elsewhere", func(t *testing.T) {
		m, s, logins := interrupted(t)
		system := one[string](t, super, "SELECT system_identifier::text FROM pg_control_system()")
		postgres := one[uint32](t, super, "SELECT oid FROM pg_database WHERE datname = 'postgres'")
		for login, mark := range map[string]string{
			s.App:      admin.DeletionMark("1", 4_000_000, s.Database),   // another server
			s.Readonly: admin.DeletionMark(system, 4_000_000, "another"), // another name
			s.Owner:    admin.DeletionMark(system, postgres, s.Database), // a database that exists
		} {
			set, err := admin.SetDeletionMark(login, mark)
			require.NoError(t, err)
			mustExec(t, super, set)
		}
		plan := planDeletion(t, m, s.Database)
		require.Empty(t, plan.DeleteLogins)
		require.NoError(t, m.DropLeftLogins(t.Context(), s.Database, logins))
		require.Len(t, rolesLeft(t, super, logins...), 3)
	})
}
