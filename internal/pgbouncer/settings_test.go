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

func TestSettingsAcceptExistingCatalogNamesThatRenderSafely(t *testing.T) {
	got, err := NormalizeSettings(Settings{
		Roles:     []string{"app-role", "münchen"},
		Databases: []string{"Sales DB", `quoted"database`},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"app-role", "münchen"}, got.Roles)
	require.Equal(t, []string{"Sales DB", `quoted"database`}, got.Databases)

	_, err = NormalizeSettings(Settings{Roles: []string{"app role"}, Databases: []string{"appdb"}})
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}
