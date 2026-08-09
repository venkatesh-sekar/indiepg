package pgbouncer

import (
	"context"
	"encoding/json"
	"slices"
	"sort"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// SettingsConfigKey stores the complete editable pooler configuration as one
// JSON value, so roles/databases/listener/profile cannot be read in a partially
// updated combination.
const SettingsConfigKey = "pooler.settings"

type Settings struct {
	Roles      []string           `json:"roles"`
	Databases  []string           `json:"databases"`
	ListenAddr string             `json:"listen_addr"`
	ListenPort int                `json:"listen_port"`
	Profile    pg.WorkloadProfile `json:"profile"`
}

func DefaultSettings() Settings {
	return Settings{ListenAddr: LoopbackHost, ListenPort: DefaultListenPort, Profile: pg.ProfileMixed}
}

// NormalizeSettings validates, deduplicates, sorts, and fills safe defaults for
// operator-supplied settings before any package/config/service IO occurs.
func NormalizeSettings(s Settings) (Settings, error) {
	addr, err := normalizeListenAddr(s.ListenAddr)
	if err != nil {
		return Settings{}, err
	}
	if s.ListenPort == 0 {
		s.ListenPort = DefaultListenPort
	}
	if err := validatePort("listen_port", s.ListenPort); err != nil {
		return Settings{}, err
	}
	dbs, err := normalizeDatabases(s.Databases)
	if err != nil {
		return Settings{}, err
	}
	seen := make(map[string]bool, len(s.Roles))
	roles := make([]string, 0, len(s.Roles))
	for _, role := range s.Roles {
		if err := core.ValidateCatalogName(role, "role"); err != nil {
			return Settings{}, err
		}
		if err := validateUserlistName(role); err != nil {
			return Settings{}, err
		}
		if !seen[role] {
			seen[role] = true
			roles = append(roles, role)
		}
	}
	sort.Strings(roles)
	if s.Profile == "" {
		s.Profile = pg.ProfileMixed
	}
	if _, err := pg.ParseWorkloadProfile(string(s.Profile)); err != nil {
		return Settings{}, err
	}
	s.Roles, s.Databases, s.ListenAddr = roles, dbs, addr
	return s, nil
}

func LoadSettings(ctx context.Context, state PoolerState) (Settings, error) {
	defaults := DefaultSettings()
	raw, err := state.GetConfig(ctx, SettingsConfigKey)
	if err != nil {
		if core.CodeOf(err) == core.CodeNotFound {
			return defaults, nil
		}
		return Settings{}, err
	}
	var settings Settings
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return Settings{}, core.InternalError("pgbouncer: decode stored settings").Wrap(err)
	}
	// Stored state can predate the route-name rules: earlier builds accepted any
	// catalog name here and wrote a pgbouncer.ini the pooler could not parse.
	// Drop those entries on read instead of failing the load — a settings row
	// that cannot be decoded would take the pooler page down with it, leaving no
	// way to deselect the offending database from the UI. Saving still rejects
	// them, so this only ever narrows already-broken state.
	settings.Databases = slices.DeleteFunc(settings.Databases, func(name string) bool {
		return !isRoutableDatabase(name)
	})
	return NormalizeSettings(settings)
}

func saveSettings(ctx context.Context, state PoolerState, settings Settings) error {
	normalized, err := NormalizeSettings(settings)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return core.InternalError("pgbouncer: encode settings").Wrap(err)
	}
	return state.SetConfig(ctx, SettingsConfigKey, string(raw))
}
