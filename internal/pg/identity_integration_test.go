//go:build integration

package pg

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// What the panel takes for its own is told by the exact name, and for the login
// of a running import by its comment too. An app login whose name merely starts
// like the panel's is listed, and protected, like any other.
func TestAppLoginsNamedLikeThePanel(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)

	fan, lookalike, temporary := "indiepgfan"+uniqueSuffix(), "indiepg_restore_00000000000000aa", "indiepg_restore_00000000000000bb"
	dropAfter(t, []string{s.Database}, []string{fan, lookalike, temporary})
	for _, login := range []string{fan, lookalike, temporary} {
		mustExec(t, super, "CREATE ROLE "+login+" LOGIN", "GRANT CONNECT ON DATABASE "+s.Database+" TO "+login)
	}
	mustExec(t, super, "COMMENT ON ROLE "+temporary+" IS '"+admin.TempRoleComment+"test'")

	d, err := m.DatabaseDetail(ctx, s.Database)
	require.NoError(t, err)
	listed := map[string]dbmodel.Login{}
	for _, l := range d.Logins {
		listed[l.Name] = l
	}
	require.Contains(t, listed, fan)
	require.Contains(t, listed, lookalike)
	for _, own := range []string{temporary, AdminRole, ReadOnlyRole} {
		require.NotContains(t, listed, own)
	}

	app, other := connectAs(t, fan, s.Database), connectAs(t, lookalike, s.Database)
	connectAs(t, AdminRole, s.Database)
	connectAs(t, temporary, s.Database)
	plan := planDeletion(t, m, s.Database)
	require.ElementsMatch(t, []dbmodel.LoginConnections{{Login: fan, Count: 1}, {Login: lookalike, Count: 1}}, plan.Connections)
	require.ElementsMatch(t, []dbmodel.KeptLogin{{Name: fan, Reason: "was not made by indiepg for this database"},
		{Name: lookalike, Reason: "was not made by indiepg for this database"}}, plan.KeepLogins)
	err = m.DropPlanned(ctx, plan, s.Database, []string{lookalike}, nil)
	requireCode(t, core.CodeConflict, err)
	require.ErrorContains(t, err, fan)
	require.NoError(t, app.Ping(ctx))
	require.NoError(t, other.Ping(ctx))

	// Its password can be changed, the panel's own cannot.
	changed, err := m.SetLoginPassword(ctx, fan, "a-new-password-for-it")
	require.NoError(t, err)
	require.True(t, changed)
	for _, own := range []string{AdminRole, ReadOnlyRole, temporary} {
		before := verifierOf(t, super, own)
		_, err := m.SetLoginPassword(ctx, own, "a-new-password-for-it")
		require.Error(t, err, own)
		require.Equal(t, before, verifierOf(t, super, own))
	}

	// It is a member like any other, so the login it belongs to is not removed.
	mustExec(t, super, "GRANT "+s.Readonly+" TO "+fan)
	require.Contains(t, planDeletion(t, m, s.Database).KeepLogins, dbmodel.KeptLogin{Name: s.Readonly, Reason: "has other roles as members"})
}

// A database whose name starts like the panel's own is an app's, too.
func TestAppDatabaseNamedLikeThePanel(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	suffix := uniqueSuffix()
	shop, notes, setAside := "indiepgshop"+suffix, "indiepg_replaced_notes"+suffix, "indiepg_replaced_00000000000000aa"
	dropAfter(t, []string{shop, notes, setAside}, nil)
	for _, name := range []string{shop, notes, setAside} {
		mustExec(t, super, "CREATE DATABASE "+name+" OWNER "+AdminRole)
	}
	all, err := m.ListDatabaseDetails(ctx)
	require.NoError(t, err)
	var listed []string
	for _, d := range all {
		listed = append(listed, d.Name)
	}
	require.Contains(t, listed, shop)
	require.Contains(t, listed, notes)
	require.NotContains(t, listed, setAside)
	for _, name := range []string{shop, notes} {
		require.NoError(t, m.DropPlanned(ctx, planDeletion(t, m, name), name, nil, nil))
		require.False(t, isDatabase(t, super, name))
	}
}

// A plan is for the database that was looked at. One that has its name by the
// time the plan is carried out is not touched, nor are its logins.
func TestDropDatabaseMadeAgain(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	first := planDeletion(t, m, s.Database)
	require.NotZero(t, first.OID)
	login, err := m.InspectLogin(ctx, s.App)
	require.NoError(t, err)

	require.NoError(t, m.DropPlanned(ctx, first, s.Database, nil, first.DeleteLogins))
	gone := planDeletion(t, m, s.Database)
	require.Zero(t, gone.OID)
	require.NoError(t, m.DropLeftLogins(ctx, s.Database, gone.DeleteLogins))
	_, err = m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)

	err = m.DropPlanned(ctx, first, s.Database, nil, first.DeleteLogins)
	requireCode(t, core.CodeConflict, err)
	require.True(t, isDatabase(t, super, s.Database))
	require.Len(t, rolesLeft(t, super, s.App, s.Readonly, s.Owner), 3)
	require.NoError(t, m.DropLeftLogins(ctx, s.Database, gone.DeleteLogins))
	require.Len(t, rolesLeft(t, super, s.App, s.Readonly, s.Owner), 3)
	require.NoError(t, loginWorks(t, s.Database, s.App, pw.App.Reveal()))

	// The logins have their names back, but are others too.
	again, err := m.InspectLogin(ctx, s.App)
	require.NoError(t, err)
	require.NotEmpty(t, login.ID)
	require.NotEqual(t, login.ID, again.ID)
	require.NotEqual(t, first.OID, planDeletion(t, m, s.Database).OID)
}

// A login may connect to a database without being named in its rights.
func TestMayConnect(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	super := connectAs(t, "postgres", defaultConnectDatabase)
	suffix := uniqueSuffix()
	closed, open := "closed"+suffix, "open"+suffix
	direct, member, noInherit, stranger, group := "direct"+suffix, "member"+suffix, "noinherit"+suffix, "stranger"+suffix, "readers"+suffix
	dropAfter(t, []string{closed, open}, []string{direct, member, noInherit, stranger, group})
	mustExec(t, super, "CREATE DATABASE "+closed, "CREATE DATABASE "+open, "REVOKE CONNECT ON DATABASE "+closed+" FROM PUBLIC",
		"CREATE ROLE "+group, "CREATE ROLE "+direct+" LOGIN", "CREATE ROLE "+member+" LOGIN IN ROLE "+group,
		"CREATE ROLE "+noInherit+" LOGIN NOINHERIT IN ROLE "+group, "CREATE ROLE "+stranger+" LOGIN",
		"GRANT CONNECT ON DATABASE "+closed+" TO "+group+", "+direct)
	logins := []string{direct, member, noInherit, stranger}

	may, missing, err := m.MayConnect(ctx, logins, []string{closed})
	require.NoError(t, err)
	require.Empty(t, missing)
	require.ElementsMatch(t, []string{direct, member}, may, "as Postgres decides when they connect")
	may, missing, err = m.MayConnect(ctx, logins, []string{closed, open})
	require.NoError(t, err)
	require.Empty(t, missing)
	require.ElementsMatch(t, logins, may)
	for _, none := range [][2][]string{{nil, {closed}}, {logins, nil}} {
		may, missing, err = m.MayConnect(ctx, none[0], none[1])
		require.NoError(t, err)
		require.Empty(t, may)
		require.Empty(t, missing)
	}

	// While it has another name, nothing is known about who may connect to it.
	mustExec(t, super, "ALTER DATABASE "+closed+" RENAME TO "+closed+"_swapped")
	may, missing, err = m.MayConnect(ctx, logins, []string{closed})
	mustExec(t, super, "ALTER DATABASE "+closed+"_swapped RENAME TO "+closed)
	require.NoError(t, err)
	require.Empty(t, may)
	require.Equal(t, []string{closed}, missing)
}
