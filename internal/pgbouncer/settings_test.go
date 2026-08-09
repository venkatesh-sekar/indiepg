package pgbouncer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

type settingsState map[string]string

func (s settingsState) GetConfig(_ context.Context, key string) (string, error) {
	value, ok := s[key]
	if !ok {
		return "", core.NotFoundError("missing")
	}
	return value, nil
}
func (s settingsState) SetConfig(_ context.Context, key, value string) error {
	s[key] = value
	return nil
}

func TestSettingsRoundTripIsNormalizedAndAtomicValue(t *testing.T) {
	state := settingsState{}
	err := saveSettings(context.Background(), state, Settings{
		Roles: []string{"worker", "app", "app"}, Databases: []string{"shop", "appdb"},
		ListenAddr: "10.0.0.5, 10.0.0.5", Profile: pg.ProfileOLTP,
	})
	require.NoError(t, err)
	require.Len(t, state, 1)
	got, err := LoadSettings(context.Background(), state)
	require.NoError(t, err)
	require.Equal(t, []string{"app", "worker"}, got.Roles)
	require.Equal(t, []string{"appdb", "shop"}, got.Databases)
	require.Equal(t, "10.0.0.5", got.ListenAddr)
	require.Equal(t, DefaultListenPort, got.ListenPort)
}

func TestSettingsDefaultToLoopback(t *testing.T) {
	got, err := LoadSettings(context.Background(), settingsState{})
	require.NoError(t, err)
	require.Equal(t, LoopbackHost, got.ListenAddr)
	require.Equal(t, pg.ProfileMixed, got.Profile)
}

// Roles land in userlist.txt, which IS quoted, so they keep accepting any
// catalog name that renders safely there. Databases become pgbouncer.ini route
// keys, which cannot be quoted at all — so they are held to PgBouncer's parser
// charset instead.
func TestSettingsAcceptCatalogRolesButOnlyRoutableDatabases(t *testing.T) {
	got, err := NormalizeSettings(Settings{
		Roles:     []string{"app-role", "münchen"},
		Databases: []string{"team.reports", "my-shop"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"app-role", "münchen"}, got.Roles)
	require.Equal(t, []string{"my-shop", "team.reports"}, got.Databases)

	_, err = NormalizeSettings(Settings{Roles: []string{"app role"}, Databases: []string{"appdb"}})
	require.Equal(t, core.CodeValidation, core.CodeOf(err))

	for _, name := range []string{"Sales DB", `quoted"database`, "*", `evil = host=10.0.0.9 port=5432 `} {
		_, err = NormalizeSettings(Settings{Databases: []string{name}})
		require.Equal(t, core.CodeValidation, core.CodeOf(err), "database %q must be refused", name)
	}
}

// A pre-existing install may have saved a database name that PgBouncer cannot
// route. Reading it back must not hard-fail, or the pooler page dies with no
// way to deselect the offending entry; the name is dropped instead.
func TestLoadSettingsDropsStoredUnroutableDatabases(t *testing.T) {
	state := settingsState{
		SettingsConfigKey: `{"roles":["app"],"databases":["appdb","Sales DB","*"],"listen_addr":"127.0.0.1","listen_port":6432,"profile":"mixed"}`,
	}
	got, err := LoadSettings(context.Background(), state)
	require.NoError(t, err)
	require.Equal(t, []string{"appdb"}, got.Databases)
	require.Equal(t, []string{"app"}, got.Roles)
}

// "pgbouncer" is charset-legal but reserved for the admin console, so the read
// path must drop it on the same rule the writer rejects it by. Filtering on the
// charset alone would keep it and then hard-fail NormalizeSettings — taking the
// pooler page down with no way to deselect it. Older releases let an operator
// both create and select a database with this name, so it is reachable.
func TestLoadSettingsDropsStoredReservedConsoleDatabase(t *testing.T) {
	state := settingsState{
		SettingsConfigKey: `{"roles":["app"],"databases":["appdb","pgbouncer"],"listen_addr":"127.0.0.1","listen_port":6432,"profile":"mixed"}`,
	}
	got, err := LoadSettings(context.Background(), state)
	require.NoError(t, err)
	require.Equal(t, []string{"appdb"}, got.Databases)
}

// Shapes that are odd but genuinely parseable by PgBouncer must survive both
// gates — over-restriction here silently un-pools a working database.
func TestRoutableDatabasesAllowParseableShapes(t *testing.T) {
	for _, name := range []string{"a.b.c", "-foo", "_", "1", "UPPER", "my-shop"} {
		require.True(t, isRoutableDatabase(name), "database %q is parseable and must stay routable", name)
	}
	for _, name := range []string{"pgbouncer", "PgBouncer", "*", "Sales DB", `q"x`, "a=b"} {
		require.False(t, isRoutableDatabase(name), "database %q must not be treated as routable", name)
	}
}
