package server

import (
	"net/http"
	"slices"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
)

// poolerStatus is the read-only view the Settings page renders for the opt-in
// PgBouncer pooler: persisted intent, observed runtime state, its client listener
// and explicit role/database allowlists, and — when Postgres is reachable — the
// host-sized pool sizing that enabling or the next save would apply.
//
// This surface NEVER mutates anything (no package install, no service touch);
// it only reads the persisted enable flag and computes the recommended sizing.
// Actually enabling the pooler is a separate, explicitly-confirmed action.
type poolerStatus struct {
	// Enabled is the operator's persisted decision; false (the default-off state)
	// until the pooler is explicitly enabled.
	Enabled bool `json:"enabled"`
	// Host and ListenPort tell apps where the pooler accepts connections.
	Host       string `json:"host"`
	ListenPort int    `json:"listen_port"`
	// Pool is the host-sized sizing for the saved workload profile that enabling
	// or the next save would apply, so the UI can show what each setting does. It is nil
	// when Postgres is unreachable (max_connections unknown): rather than guess,
	// we report no sizing and the UI explains it is computed at enable time.
	Pool        *pgbouncer.PoolRecommendation `json:"pool"`
	PooledRoles []string                      `json:"pooled_roles"`
	Databases   []string                      `json:"databases"`
	ListenAddr  string                        `json:"listen_addr"`
	Profile     string                        `json:"profile"`
	// Running is the observed systemd state. Nil means the service state could
	// not be determined; it is deliberately separate from the persisted Enabled
	// intent so the UI never calls a dead or manually-started process "on/off".
	Running                  *bool    `json:"running"`
	ConfigInSync             *bool    `json:"config_in_sync"`
	AvailableListenAddresses []string `json:"available_listen_addresses"`
	LegacyCatchAll           bool     `json:"legacy_catch_all"`
}

// handleGetPoolerStatus returns the read-only PgBouncer pooler status: the on/off
// state, configured address apps use to reach it, and the host-sized pool
// sizing enabling/Save would apply (best-effort — nil when Postgres is unreachable).
func (s *Server) handleGetPoolerStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	enabled, err := pgbouncer.IsEnabled(ctx, s.store)
	if err != nil {
		writeError(w, err)
		return
	}
	settings, err := pgbouncer.LoadSettings(ctx, s.store)
	if err != nil {
		writeError(w, err)
		return
	}

	status := poolerStatus{
		Enabled:                  enabled,
		Host:                     settings.ListenAddr,
		ListenPort:               settings.ListenPort,
		PooledRoles:              settings.Roles,
		Databases:                settings.Databases,
		ListenAddr:               settings.ListenAddr,
		Profile:                  string(settings.Profile),
		LegacyCatchAll:           enabled && len(settings.Databases) == 0,
		AvailableListenAddresses: []string{},
	}
	observedRunning := false
	if running, rerr := s.pooler.IsRunning(ctx); rerr == nil {
		status.Running = &running
		observedRunning = running
	}
	if addresses, aerr := s.pooler.AvailableListenAddresses(); aerr == nil {
		status.AvailableListenAddresses = addresses
	}

	// Host-sized pool sizing needs Postgres' max_connections. CurrentTuning is
	// best-effort: if Postgres is unreachable it returns Applied == nil (and a nil
	// error), in which case we leave Pool nil rather than size against a guess —
	// the UI then says the sizing is computed when the pooler is enabled. A read
	// of pg_settings can never disrupt the pooler's reported state, so a tuning
	// error is non-fatal here.
	if tuning, terr := s.pg.CurrentTuning(ctx); terr == nil && tuning.Applied != nil {
		databaseCount := len(settings.Databases)
		if databaseCount == 0 {
			// Legacy status only: new enables require an explicit allowlist. Keep a
			// one-database preview so the operator can open the editor and migrate it.
			databaseCount = 1
		}
		if pool, perr := pgbouncer.RecommendPoolForDatabases(tuning.Applied.MaxConnections, settings.Profile, databaseCount); perr == nil {
			status.Pool = &pool
			if enabled && observedRunning {
				matches, merr := s.pooler.ConfigMatches(pgbouncer.ConfigParams{
					Pool: pool, ListenPort: settings.ListenPort, ListenAddr: settings.ListenAddr,
					Databases: settings.Databases, AuthFile: s.pooler.UserlistPath(),
				})
				if merr == nil {
					status.ConfigInSync = &matches
				}
			}
		}
	}

	writeData(w, http.StatusOK, status)
}

// poolerEnableRequest is the operator's opt-in input to turn the pooler on.
// max_connections is deliberately NOT accepted from the client — the pool is
// sized server-side against the live Postgres so a forged value can't widen the
// pool past what the database can serve.
type poolerEnableRequest struct {
	// Roles are the login roles whose traffic is routed through the pooler. At
	// least one is required: an empty auth_file would lock every app out.
	Roles []string `json:"roles"`
	// Profile selects the pool sizing (oltp/olap/mixed); empty = the mixed default.
	Profile    string   `json:"profile"`
	Databases  []string `json:"databases"`
	ListenAddr string   `json:"listen_addr"`
	ListenPort int      `json:"listen_port"`
	// Confirm must equal EXPOSE whenever the listener includes a non-loopback
	// address. This security boundary is enforced server-side, not only by UI.
	Confirm string `json:"confirm"`
	// LoadedRoles and LoadedDatabases are the lists the page showed before the
	// operator edited them. The request replaces both lists, so a page opened
	// before "indiepg db" added a database would silently remove it again.
	LoadedRoles     *[]string `json:"loaded_roles"`
	LoadedDatabases *[]string `json:"loaded_databases"`
}

// checkStillCurrent refuses a request made from outdated lists, or from a page of
// an older release, which does not say what it showed.
func (req poolerEnableRequest) checkStillCurrent(saved pgbouncer.Settings) error {
	same := func(loaded *[]string, now []string) bool {
		if loaded == nil {
			return len(now) == 0
		}
		return slices.Equal(slices.Sorted(slices.Values(*loaded)), slices.Sorted(slices.Values(now)))
	}
	if same(req.LoadedRoles, saved.Roles) && same(req.LoadedDatabases, saved.Databases) {
		return nil
	}
	return core.ConflictError("the pooler's databases or logins have changed since this page was opened").
		WithHint("nothing was changed; reload the page and make your change again")
}

const exposePoolerConfirm = "EXPOSE"

// handlePoolerEnable turns the opt-in PgBouncer pooler on. This is a deliberate,
// system-mutating action (it installs the pgbouncer package and starts the
// service), so it is a CSRF-gated POST behind requireAuth. The pool is sized from
// the live Postgres max_connections, never the request, and the enable flag is
// only persisted once the service is confirmed up (see pgbouncer.Manager.Enable).
func (s *Server) handlePoolerEnable(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, packageTimeout)
	defer cancel()

	var req poolerEnableRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	// Validate input before any IO so a bad request fails fast and clearly, rather
	// than surfacing as a downstream "Postgres unreachable" or install error.
	if len(req.Roles) == 0 {
		writeError(w, core.ValidationError("name at least one login role to route through the pooler").
			WithHint("an empty pooler auth_file would lock every app out"))
		return
	}
	if len(req.Databases) == 0 {
		writeError(w, core.ValidationError("name at least one database to route through the pooler").
			WithHint("an explicit database allowlist prevents accidental access to every database"))
		return
	}
	profile, err := pg.ParseWorkloadProfile(req.Profile)
	if err != nil {
		writeError(w, err)
		return
	}
	settings, err := pgbouncer.NormalizeSettings(pgbouncer.Settings{
		Roles: req.Roles, Databases: req.Databases, ListenAddr: req.ListenAddr,
		ListenPort: req.ListenPort, Profile: profile,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	loopback, err := pgbouncer.ListenIsLoopback(settings.ListenAddr)
	if err != nil {
		writeError(w, err)
		return
	}
	if !loopback && req.Confirm != exposePoolerConfirm {
		writeError(w, core.NewSafetyError(
			"widen PgBouncer listener", []string{"confirm=EXPOSE"},
			"widening the PgBouncer listener requires confirmation",
		))
		return
	}

	result, err := locked(ctx, s, func() (pgbouncer.EnableResult, error) {
		saved, err := pgbouncer.LoadSettings(ctx, s.store)
		if err != nil {
			return pgbouncer.EnableResult{}, err
		}
		if err := req.checkStillCurrent(saved); err != nil {
			return pgbouncer.EnableResult{}, err
		}
		// Size the pool against the live max_connections rather than trusting the
		// client, and only now, since a change that this one waited for may have set
		// another. CurrentTuning is best-effort: if Postgres is unreachable, Applied is
		// nil and we cannot size the pool — refuse with a clear error rather than guess,
		// since enabling installs and starts a service against that sizing.
		tuning, err := s.pg.CurrentTuning(ctx)
		if err != nil {
			return pgbouncer.EnableResult{}, err
		}
		if tuning.Applied == nil {
			return pgbouncer.EnableResult{}, core.ConflictError("cannot enable the pooler while Postgres is unreachable").
				WithHint("the pool is sized from Postgres' max_connections; start Postgres and try again")
		}
		return s.pooler.Enable(ctx, s.pg, s.store, pgbouncer.EnableParams{
			RoleNames:        settings.Roles,
			Databases:        settings.Databases,
			ListenAddr:       settings.ListenAddr,
			ListenPort:       settings.ListenPort,
			PGMaxConnections: tuning.Applied.MaxConnections,
			Profile:          settings.Profile,
		})
	})
	if err != nil {
		s.audit(ctx, "enable_pooler", "pgbouncer", "failure", "enable PgBouncer pooler failed", core.CodeOf(err))
		writeError(w, err)
		return
	}

	s.audit(ctx, "enable_pooler", "pgbouncer", "success", "PgBouncer pooler enabled", "")
	writeData(w, http.StatusOK, result)
}

// handlePoolerDisable turns the opt-in PgBouncer pooler back off: it stops and
// disables the service, then records the off state. Like enable it is a deliberate
// system-mutating action, so it is a CSRF-gated POST behind requireAuth. It takes
// no body — there is nothing to size or choose when turning the pooler off. The
// service is stopped before the flag is cleared (see pgbouncer.Manager.Disable),
// so the panel never reports "off" while the pooler is still actually running.
func (s *Server) handlePoolerDisable(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, changeTimeout)
	defer cancel()

	if _, err := locked(ctx, s, func() (struct{}, error) {
		return struct{}{}, s.pooler.Disable(ctx, s.store)
	}); err != nil {
		s.audit(ctx, "disable_pooler", "pgbouncer", "failure", "disable PgBouncer pooler failed", core.CodeOf(err))
		writeError(w, err)
		return
	}

	s.audit(ctx, "disable_pooler", "pgbouncer", "success", "PgBouncer pooler disabled", "")
	// Report the now-off state in the same shape GET /api/pooler returns. Pool
	// sizing is irrelevant when the pooler is off, so it is left nil; the UI
	// re-fetches the full status after a disable anyway.
	writeData(w, http.StatusOK, poolerStatus{
		Enabled:                  false,
		Host:                     pgbouncer.LoopbackHost,
		ListenPort:               pgbouncer.DefaultListenPort,
		Running:                  boolPtr(false),
		AvailableListenAddresses: []string{},
	})
}

func boolPtr(value bool) *bool { return &value }
