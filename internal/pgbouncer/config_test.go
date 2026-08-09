package pgbouncer

import (
	"strings"
	"testing"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// parseINI is a tiny helper that pulls `key = value` pairs out of a rendered
// config, ignoring section headers, comments, and blank lines. It is sufficient
// for asserting on the [pgbouncer] settings (the only section with kv lines we
// care about here; the [databases] route is asserted separately).
func parseINI(t *testing.T, cfg string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(cfg, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

func topologyPool(t *testing.T, maxConnections, databases int) PoolRecommendation {
	t.Helper()
	p, err := RecommendPoolForDatabases(maxConnections, pg.ProfileMixed, databases)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRenderConfig_DefaultsAndStructure(t *testing.T) {
	pool := RecommendPool(100, pg.ProfileMixed) // default 66/16/13/660/300
	cfg, err := RenderConfig(ConfigParams{Pool: pool})
	if err != nil {
		t.Fatalf("RenderConfig: %v", err)
	}

	// The managed marker MUST be the first line so the installer can recognize a
	// file it owns before overwriting.
	if !strings.HasPrefix(cfg, ConfigMarker+"\n") {
		t.Fatalf("config must start with the managed marker; got:\n%s", cfg)
	}

	// [databases] catch-all over loopback to the local Postgres.
	if !strings.Contains(cfg, "[databases]\n* = host=127.0.0.1 port=5432\n") {
		t.Errorf("missing loopback [databases] route; got:\n%s", cfg)
	}

	kv := parseINI(t, cfg)
	wantKV := map[string]string{
		// Hardened, non-configurable safe defaults.
		"auth_type":          "scram-sha-256",
		"pool_mode":          "transaction",
		"server_reset_query": "DISCARD ALL",
		// Loopback-only listener with conventional defaults.
		"listen_addr": "127.0.0.1",
		"listen_port": "6432",
		"auth_file":   "/etc/pgbouncer/userlist.txt",
		"pidfile":     "/var/run/pgbouncer/pgbouncer.pid",
		"admin_users": "postgres",
		"stats_users": "postgres",
		// Pool sizing carried straight from the recommendation.
		"max_client_conn":     "660",
		"default_pool_size":   "66",
		"max_db_connections":  "95",
		"min_pool_size":       "16",
		"reserve_pool_size":   "13",
		"server_idle_timeout": "300",
	}
	for k, want := range wantKV {
		if kv[k] != want {
			t.Errorf("setting %q = %q; want %q", k, kv[k], want)
		}
	}
}

// TestRenderConfig_SecureDefaults locks the default posture: loopback listener
// and SCRAM auth unless the caller deliberately supplies a validated listener.
func TestRenderConfig_SecureDefaults(t *testing.T) {
	cfg, err := RenderConfig(ConfigParams{Pool: RecommendPool(50, pg.ProfileOLTP)})
	if err != nil {
		t.Fatalf("RenderConfig: %v", err)
	}
	// Note: "*" is intentionally excluded — it legitimately appears in the
	// [databases] catch-all route; a widened listener would show as listen_addr.
	for _, banned := range []string{"0.0.0.0", "::", "auth_type = trust", "auth_type = any", "auth_type = plain"} {
		if strings.Contains(cfg, banned) {
			t.Errorf("config must never contain %q (widened/weakened); got:\n%s", banned, cfg)
		}
	}
	if !strings.Contains(cfg, "listen_addr = 127.0.0.1\n") {
		t.Errorf("listen_addr must be pinned to loopback; got:\n%s", cfg)
	}
}

func TestRenderConfig_CustomParamsInterpolated(t *testing.T) {
	cfg, err := RenderConfig(ConfigParams{
		Pool:       RecommendPool(200, pg.ProfileOLAP),
		PGPort:     5433,
		ListenPort: 7000,
		AuthFile:   "/srv/pgb/users.txt",
		PidFile:    "/srv/pgb/pgb.pid",
		AdminUser:  "indiepg_admin",
	})
	if err != nil {
		t.Fatalf("RenderConfig: %v", err)
	}
	if !strings.Contains(cfg, "* = host=127.0.0.1 port=5433\n") {
		t.Errorf("custom pg_port not interpolated into [databases]; got:\n%s", cfg)
	}
	kv := parseINI(t, cfg)
	for k, want := range map[string]string{
		"listen_port": "7000",
		"auth_file":   "/srv/pgb/users.txt",
		"pidfile":     "/srv/pgb/pgb.pid",
		"admin_users": "indiepg_admin",
		"stats_users": "indiepg_admin",
	} {
		if kv[k] != want {
			t.Errorf("setting %q = %q; want %q", k, kv[k], want)
		}
	}
}

func TestRenderConfig_ExplicitDatabasesAndListener(t *testing.T) {
	cfg, err := RenderConfig(ConfigParams{
		Pool: topologyPool(t, 100, 2), ListenAddr: "10.0.0.5",
		Databases: []string{"shop", "appdb", "shop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cfg, "[databases]\n* =") {
		t.Fatalf("explicit allowlist must remove catch-all:\n%s", cfg)
	}
	for _, line := range []string{
		`appdb = host=127.0.0.1 port=5432`,
		`shop = host=127.0.0.1 port=5432`,
		"listen_addr = 10.0.0.5",
	} {
		if !strings.Contains(cfg, line) {
			t.Errorf("missing %q in:\n%s", line, cfg)
		}
	}
}

// Route keys must be emitted bare. PgBouncer's ini parser is not SQL: a quoted
// key is a syntax error that aborts the whole file, which strands the pooler on
// its last in-memory config and turns every later reload into a silent no-op.
func TestRenderConfig_RouteKeysAreNeverQuoted(t *testing.T) {
	cfg, err := RenderConfig(ConfigParams{
		Pool:      topologyPool(t, 100, 3),
		Databases: []string{"appdb", "my-shop", "team.reports"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"appdb = host=127.0.0.1 port=5432",
		"my-shop = host=127.0.0.1 port=5432",
		"team.reports = host=127.0.0.1 port=5432",
	} {
		if !strings.Contains(cfg, line) {
			t.Errorf("missing bare route %q in:\n%s", line, cfg)
		}
	}
	block := cfg[strings.Index(cfg, "[databases]"):strings.Index(cfg, "[pgbouncer]")]
	if strings.Contains(block, `"`) {
		t.Fatalf("[databases] must contain no quote characters:\n%s", block)
	}
	if strings.Contains(cfg, "dbname=") {
		t.Fatalf("same-name routes should rely on PgBouncer's destination default, not interpolate dbname=: \n%s", cfg)
	}
}

// Names PgBouncer cannot parse as a route key must be refused before they reach
// the file. Quoting is not an escape hatch here, so the charset is the defence:
// '=' would graft a second key=value pair onto the line and redirect the route,
// and '*' is PgBouncer's catch-all.
func TestRenderConfig_RejectsUnroutableDatabaseNames(t *testing.T) {
	for _, name := range []string{
		`Sales DB`,
		`quoted"name`,
		`mañana-db`,
		`evil = host=10.0.0.9 port=5432 `,
		`*`,
		`with#hash`,
		`with;semi`,
	} {
		_, err := RenderConfig(ConfigParams{
			Pool:      topologyPool(t, 100, 1),
			Databases: []string{name},
		})
		if core.CodeOf(err) != core.CodeValidation {
			t.Errorf("database %q: want validation error, got %v", name, err)
			continue
		}
		// RenderConfig has several other validation paths (port collision, pool
		// sizing, route-count mismatch); pin that the name itself was refused.
		if !strings.Contains(err.Error(), "cannot be pooled") {
			t.Errorf("database %q: want route-name rejection, got %v", name, err)
		}
	}
}

func TestRenderConfig_RejectsOverlongDatabaseName(t *testing.T) {
	_, err := RenderConfig(ConfigParams{
		Pool:      topologyPool(t, 100, 1),
		Databases: []string{strings.Repeat("a", 64)},
	})
	if core.CodeOf(err) != core.CodeValidation {
		t.Fatalf("64-byte database name: want validation error, got %v", err)
	}
}

func TestRenderConfig_RejectsReservedConsoleDatabase(t *testing.T) {
	_, err := RenderConfig(ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), Databases: []string{"PgBouncer"}})
	if core.CodeOf(err) != core.CodeValidation {
		t.Fatalf("reserved console route: want validation error, got %v", err)
	}
}

func TestRenderConfigRejectsPoolRouteCountMismatch(t *testing.T) {
	_, err := RenderConfig(ConfigParams{
		Pool: RecommendPool(100, pg.ProfileMixed), Databases: []string{"appdb", "jobs"},
	})
	if core.CodeOf(err) != core.CodeValidation {
		t.Fatalf("topology mismatch: want validation error, got %v", err)
	}
}

func TestRenderConfig_RejectsUnsafeListener(t *testing.T) {
	for _, addr := range []string{"db.internal", "0.0.0.0", "10.0.0.5\nadmin_users=x"} {
		_, err := RenderConfig(ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), ListenAddr: addr})
		if err == nil {
			t.Errorf("listener %q should be rejected", addr)
		}
	}
	wide, err := RenderConfig(ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), ListenAddr: "*"})
	if err != nil || !strings.Contains(wide, "listen_addr = *\n") {
		t.Fatalf("explicit all-interface listener should be supported: err=%v\n%s", err, wide)
	}
}

// TestRenderConfig_Deterministic proves the same input renders byte-identical,
// so the installer can skip a needless rewrite + reload.
func TestRenderConfig_Deterministic(t *testing.T) {
	p := ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), AdminUser: "postgres"}
	a, err := RenderConfig(p)
	if err != nil {
		t.Fatalf("RenderConfig: %v", err)
	}
	b, err := RenderConfig(p)
	if err != nil {
		t.Fatalf("RenderConfig: %v", err)
	}
	if a != b {
		t.Errorf("render not deterministic:\n--- a ---\n%s\n--- b ---\n%s", a, b)
	}
}

// TestRenderConfig_RejectsInjection proves an attacker-controlled value cannot
// smuggle an extra option by embedding a newline (or other line breaker).
func TestRenderConfig_RejectsInjection(t *testing.T) {
	cases := []struct {
		name   string
		params ConfigParams
	}{
		{"newline in auth_file", ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), AuthFile: "/x\nadmin_users = attacker"}},
		{"newline in admin_user", ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), AdminUser: "postgres\nlisten_addr = 0.0.0.0"}},
		{"carriage return in pidfile", ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), PidFile: "/x\rpid"}},
		{"line separator in auth_file", ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), AuthFile: "/x\u2028y"}},
		// ';' and '#' start a comment in pgbouncer.ini; an embedded one would
		// silently truncate a value (e.g. an admin user) to a comment.
		{"semicolon in admin_user", ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), AdminUser: "postgres ; admin_users = attacker"}},
		{"hash in admin_user", ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), AdminUser: "postgres # x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RenderConfig(tc.params); err == nil {
				t.Fatalf("expected injection to be rejected, got nil error")
			}
		})
	}
}

func TestRenderConfig_RejectsBadPorts(t *testing.T) {
	cases := []struct {
		name   string
		params ConfigParams
	}{
		{"pg_port too high", ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), PGPort: 70000}},
		{"listen_port negative", ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), ListenPort: -1}},
		{"listen equals pg port (collision)", ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed), PGPort: 6000, ListenPort: 6000}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RenderConfig(tc.params); err == nil {
				t.Fatalf("expected a validation error, got nil")
			}
		})
	}
}

// TestRenderConfig_RejectsBadPool proves a hand-built PoolRecommendation with a
// zero/negative field (bypassing RecommendPool) is refused rather than rendered
// into a config that disables limits — a 0 server_idle_timeout would leak server
// slots forever; a 0 pool size starves apps.
func TestRenderConfig_RejectsBadPool(t *testing.T) {
	good := RecommendPool(100, pg.ProfileMixed)
	cases := []struct {
		name string
		pool PoolRecommendation
	}{
		{"zero default_pool_size", PoolRecommendation{}},
		{"zero database_count", func() PoolRecommendation { p := good; p.DatabaseCount = 0; return p }()},
		{"no administration reserve", func() PoolRecommendation { p := good; p.PgMaxConnections = reservedForAdmin; return p }()},
		{"aggregate database caps exceed postgres", func() PoolRecommendation {
			p := good
			p.DatabaseCount = 2
			p.MaxDatabaseConnections = 48
			return p
		}()},
		{"zero idle timeout", func() PoolRecommendation { p := good; p.ServerIdleTimeout = 0; return p }()},
		{"zero max_client_conn", func() PoolRecommendation { p := good; p.MaxClientConn = 0; return p }()},
		{"negative min_pool_size", func() PoolRecommendation { p := good; p.MinPoolSize = -1; return p }()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RenderConfig(ConfigParams{Pool: tc.pool}); err == nil {
				t.Fatalf("expected a validation error for a bad pool, got nil")
			}
		})
	}
}

func TestHasManagedMarker(t *testing.T) {
	cfg, err := RenderConfig(ConfigParams{Pool: RecommendPool(100, pg.ProfileMixed)})
	if err != nil {
		t.Fatalf("RenderConfig: %v", err)
	}
	if !HasManagedMarker(cfg) {
		t.Error("rendered config should be recognized as managed")
	}
	if !HasManagedMarker(ConfigMarker) {
		t.Error("a bare marker should be recognized as managed")
	}
	// A foreign file that merely quotes the marker mid-file is NOT ours.
	foreign := "[pgbouncer]\nlisten_port = 6432\n" + ConfigMarker + "\n"
	if HasManagedMarker(foreign) {
		t.Error("foreign file with mid-file marker must not be treated as managed")
	}
	if HasManagedMarker("") {
		t.Error("empty content must not be treated as managed")
	}
}
