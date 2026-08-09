package pgbouncer

import (
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// ConfigMarker is the first line of every pgbouncer.ini indiepg owns. It is the
// proof-of-ownership the (future) installer checks before overwriting: a file
// that lacks it was written by the operator or the distro package and is NEVER
// clobbered, so a hand-rolled /etc/pgbouncer/pgbouncer.ini is respected. This
// mirrors how the pgBackRest config is guarded.
const ConfigMarker = "# managed by indiepg — regenerated from panel config; do not edit by hand"

// loopbackHost always binds the pooler's upstream Postgres connection to
// localhost and is the default client listener. The client side may be widened
// only through validated, explicitly-confirmed panel settings; upstream never is.
const loopbackHost = "127.0.0.1"

// DefaultListenPort and LoopbackHost are the secure listener defaults exported
// for the status/API surface.
const (
	DefaultListenPort = defaultListenPort
	LoopbackHost      = loopbackHost
)

// Conventional defaults filled in when a ConfigParams field is left zero/empty.
const (
	defaultPGPort     = 5432                          // local Postgres
	defaultListenPort = 6432                          // the standard PgBouncer port
	defaultAuthFile   = "/etc/pgbouncer/userlist.txt" // SCRAM userlist
	defaultPidFile    = "/var/run/pgbouncer/pgbouncer.pid"
	defaultAdminUser  = "postgres" // admin/stats console user
)

// ConfigParams is the host-specific input to RenderConfig, paired with the pure
// host-sized Pool sizing from RecommendPool. Every field has a safe default, so
// a zero-valued ConfigParams (with only Pool set) renders a valid config. The
// string fields are treated as untrusted and validated against config injection
// before they are interpolated, because pgbouncer.ini takes a value literally to
// the end of its line — a newline in any value would otherwise inject an
// arbitrary option.
type ConfigParams struct {
	// Pool is the host-sized pool sizing (from RecommendPool). Its numeric
	// fields are rendered into the [pgbouncer] section.
	Pool PoolRecommendation

	PGPort     int      // upstream Postgres port; default defaultPGPort
	ListenPort int      // port the pooler listens on; default defaultListenPort
	ListenAddr string   // comma-separated IP literals, or * for every interface; default loopback
	Databases  []string // explicit routed databases; empty retains the legacy catch-all route

	AuthFile  string // SCRAM userlist path; default defaultAuthFile
	PidFile   string // pid file path; default defaultPidFile
	AdminUser string // pgbouncer admin/stats console role; default defaultAdminUser
}

// RenderConfig builds the full pgbouncer.ini text from p. It fills safe defaults
// for any unset field, validates every interpolated value against config
// injection, and returns a *core.Error (CodeValidation) on a bad value. The
// result always begins with ConfigMarker so the installer can recognize a file
// it owns, and is deterministic for a given input (fixed line order) so an
// unchanged config renders byte-identical and a needless rewrite/reload can be
// skipped.
//
// The upstream host is pinned to loopback. The client listener is validated
// separately; SCRAM auth, transaction pooling, and DISCARD ALL remain fixed.
func RenderConfig(p ConfigParams) (string, error) {
	pgPort := p.PGPort
	if pgPort == 0 {
		pgPort = defaultPGPort
	}
	listenPort := p.ListenPort
	if listenPort == 0 {
		listenPort = defaultListenPort
	}
	authFile := strings.TrimSpace(p.AuthFile)
	if authFile == "" {
		authFile = defaultAuthFile
	}
	pidFile := strings.TrimSpace(p.PidFile)
	if pidFile == "" {
		pidFile = defaultPidFile
	}
	adminUser := strings.TrimSpace(p.AdminUser)
	if adminUser == "" {
		adminUser = defaultAdminUser
	}
	listenAddr, err := normalizeListenAddr(p.ListenAddr)
	if err != nil {
		return "", err
	}
	databases, err := normalizeDatabases(p.Databases)
	if err != nil {
		return "", err
	}

	if err := validatePort("pg_port", pgPort); err != nil {
		return "", err
	}
	if err := validatePort("listen_port", listenPort); err != nil {
		return "", err
	}
	// Both sit on loopback; identical ports would make the pooler collide with
	// Postgres and never bind. Catch the misconfiguration at render time.
	if listenPort == pgPort {
		return "", core.ValidationError(
			"listen_port (%d) must differ from the Postgres port (%d): the pooler and Postgres cannot share a port on loopback",
			listenPort, pgPort,
		)
	}
	// The Pool numbers are normally produced by RecommendPoolForDatabases, but
	// ConfigParams.Pool is a plain struct any caller can fill directly. Reject
	// inconsistent topology or disabled core limits rather than emit a config
	// that can quietly exceed PostgreSQL's connection budget. A zero kept-warm
	// or reserve pool is valid for small hosts; a zero default/cap/idle timeout is
	// not.
	if err := validatePool(p.Pool); err != nil {
		return "", err
	}
	expectedDatabases := len(databases)
	if expectedDatabases == 0 {
		expectedDatabases = 1 // legacy wildcard preview represents one active database
	}
	if p.Pool.DatabaseCount != expectedDatabases {
		return "", core.ValidationError(
			"pool sizing was computed for %d databases but the config routes %d; refusing an unbounded topology mismatch",
			p.Pool.DatabaseCount, expectedDatabases,
		).WithHint("compute the pool with RecommendPoolForDatabases using the normalized route count")
	}
	if err := validateConfToken("auth_file", authFile); err != nil {
		return "", err
	}
	if err := validateConfToken("pidfile", pidFile); err != nil {
		return "", err
	}
	if err := validateConfToken("admin_users", adminUser); err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString(ConfigMarker)
	b.WriteByte('\n')
	b.WriteString("# Edit pool settings and the workload profile in the indiepg panel, not here.\n\n")

	// [databases]: route only the databases selected in the panel. Empty keeps the
	// legacy catch-all for backward compatibility with pre-settings installs.
	// The upstream Postgres connection always stays on loopback even when the
	// client-facing listener is deliberately widened.
	b.WriteString("[databases]\n")
	if len(databases) == 0 {
		b.WriteString("* = host=" + loopbackHost + " port=" + strconv.Itoa(pgPort) + "\n")
	} else {
		for _, database := range databases {
			// PgBouncer takes the route key BARE. It is not SQL: quoting a key
			// (`"shop" = ...`) is a syntax error that aborts parsing of the whole
			// file, so there is no escaping surface to hide behind here — safety
			// comes from normalizeDatabases having already constrained the name to
			// the parser's own charset. The destination defaults to the client-side
			// database name, so omitting redundant dbname= avoids a second
			// config-string escaping surface.
			b.WriteString(database + " = host=" + loopbackHost + " port=" + strconv.Itoa(pgPort) + "\n")
		}
	}
	b.WriteByte('\n')

	// [pgbouncer]: listener + auth + pool sizing. Lines are emitted in a fixed
	// order so the output is byte-stable for a given input.
	b.WriteString("[pgbouncer]\n")
	writeKV(&b, "listen_addr", listenAddr)
	writeKV(&b, "listen_port", strconv.Itoa(listenPort))
	writeKV(&b, "auth_type", AuthType)
	writeKV(&b, "auth_file", authFile)
	writeKV(&b, "pidfile", pidFile)
	writeKV(&b, "admin_users", adminUser)
	writeKV(&b, "stats_users", adminUser)
	writeKV(&b, "pool_mode", PoolMode)
	writeKV(&b, "server_reset_query", ServerResetQuery)
	writeKV(&b, "max_client_conn", strconv.Itoa(p.Pool.MaxClientConn))
	writeKV(&b, "default_pool_size", strconv.Itoa(p.Pool.DefaultPoolSize))
	writeKV(&b, "max_db_connections", strconv.Itoa(p.Pool.MaxDatabaseConnections))
	writeKV(&b, "min_pool_size", strconv.Itoa(p.Pool.MinPoolSize))
	writeKV(&b, "reserve_pool_size", strconv.Itoa(p.Pool.ReservePoolSize))
	writeKV(&b, "server_idle_timeout", strconv.Itoa(p.Pool.ServerIdleTimeout))

	return b.String(), nil
}

// normalizeListenAddr accepts only IP literals (optionally comma-separated) or
// PgBouncer's explicit all-interface token. Hostnames are intentionally refused:
// DNS changes could silently widen the listener after the operator confirmed it.
func normalizeListenAddr(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return loopbackHost, nil
	}
	if raw == "*" {
		return raw, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		addr, err := netip.ParseAddr(part)
		if err != nil || addr.IsUnspecified() || addr.IsMulticast() || addr.Zone() != "" {
			return "", core.ValidationError("invalid PgBouncer listen address %q", part).
				WithHint("use one or more unicast IP addresses separated by commas, or * for every interface")
		}
		canonical := addr.Unmap().String()
		if !seen[canonical] {
			seen[canonical] = true
			out = append(out, canonical)
		}
	}
	if len(out) == 0 {
		return "", core.ValidationError("at least one PgBouncer listen address is required")
	}
	sort.Strings(out)
	return strings.Join(out, ","), nil
}

// ListenIsLoopback reports whether every configured listener is a loopback IP.
// It shares normalization with RenderConfig so the API confirmation gate cannot
// disagree with what PgBouncer will actually bind.
func ListenIsLoopback(raw string) (bool, error) {
	normalized, err := normalizeListenAddr(raw)
	if err != nil {
		return false, err
	}
	if normalized == "*" {
		return false, nil
	}
	for _, part := range strings.Split(normalized, ",") {
		addr, _ := netip.ParseAddr(part)
		if !addr.IsLoopback() {
			return false, nil
		}
	}
	return true, nil
}

// validateRouteName gates a database name that will become a key in
// pgbouncer.ini's [databases] section.
//
// This is deliberately NOT core.ValidateCatalogName. That gate is permissive by
// design because SQL callers quote what they interpolate — but PgBouncer's ini
// parser rejects quoted keys outright, so quoting is not available to us here
// and the charset itself has to carry the safety.
//
// PgBouncer's loader scans a key with `isalnum(*p) || strchr("_.-*", *p)`, so
// the key charset is letters, digits, '_', '-', '.' and '*' — anything else
// (space, '"', '#', ';', non-ASCII) ends the key early and fails the line.
// Confirmed empirically against PgBouncer 1.25.2. A rejected line is not a
// skipped line: PgBouncer stops loading the entire file, so one unroutable name
// strands the pooler on its last good in-memory config and turns every later
// reload into a silent no-op.
//
// We allow a strict subset of that charset. '*' is PgBouncer's catch-all route,
// so a database actually named "*" would widen the pooler to every database.
// And '=' — which terminates the key rather than belonging to it — lets a name
// graft a route onto its own line: `evil = host=10.0.0.9 port=5432 ` parses as
// key "evil" pointed at an attacker's host, with our own ` = host=127.0.0.1...`
// trailing harmlessly as part of the value. Neither may reach the file.
//
// The whitelist also keeps out every other pgbouncer.ini metacharacter, and one
// in particular must stay out if this is ever relaxed: '%', which begins the
// `%include <file>` directive and is honoured at the start of a line — exactly
// where a route key sits. '#' and ';' (comments) and '[' / ']' (section
// headers, which could forge a second [pgbouncer] block) are excluded likewise.
//
// Degenerate-but-legal shapes — ".", "..", "-", "-foo", "_", "a.b.c", "1" —
// were probed against PgBouncer 1.25.2 and all parse, so they are allowed
// through rather than special-cased. They cannot alias another route: no
// dbname= is emitted, so the destination is always the key itself, and lookup
// is an exact case-sensitive match.
func validateRouteName(value string) error {
	if value == "" {
		return core.ValidationError("database name cannot be empty").
			WithHint("provide a name")
	}
	if len(value) > core.MaxIdentifierLength {
		return core.ValidationError("database name exceeds maximum length (%d > %d bytes)", len(value), core.MaxIdentifierLength).
			WithHint("PgBouncer route names are limited to " + strconv.Itoa(core.MaxIdentifierLength) + " bytes")
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '_', r == '-', r == '.':
		default:
			return core.ValidationError("database %q cannot be pooled: PgBouncer route names accept only letters, digits, underscore, hyphen, and dot", value).
				WithHint("leave it unselected to keep reaching it on the direct Postgres port, or rename the database")
		}
	}
	return nil
}

// isRoutableDatabase reports whether value survives the exact gate the config
// writer applies. It deliberately mirrors normalizeDatabases rather than calling
// validateRouteName directly: the reserved "pgbouncer" admin-console name is a
// perfectly legal route charset-wise, so a reader that checked only the charset
// would keep a value the writer then refuses — reintroducing the very load
// failure the read path is trying to survive.
func isRoutableDatabase(value string) bool {
	_, err := normalizeDatabases([]string{value})
	return err == nil
}

func normalizeDatabases(values []string) ([]string, error) {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if err := validateRouteName(value); err != nil {
			return nil, err
		}
		if strings.EqualFold(value, "pgbouncer") {
			return nil, core.ValidationError("database name %q is reserved for the PgBouncer admin console", value)
		}
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out, nil
}

// writeKV emits one `key = value` line in pgbouncer.ini's style.
func writeKV(b *strings.Builder, key, value string) {
	b.WriteString(key)
	b.WriteString(" = ")
	b.WriteString(value)
	b.WriteByte('\n')
}

// HasManagedMarker reports whether existing config content was written by
// indiepg. The marker must be the FIRST line (matching what RenderConfig emits),
// not merely present somewhere — so an operator file that quotes the marker in a
// mid-file comment is still treated as foreign and never clobbered.
func HasManagedMarker(existing string) bool {
	return strings.HasPrefix(existing, ConfigMarker+"\n") || existing == ConfigMarker
}

// validatePool rejects inconsistent PoolRecommendation values. The core limit
// and timeout fields must be positive; PgBouncer deliberately permits zero for
// min/reserve pools (disabled), which topology-aware sizing needs when there is
// no safe headroom. A hand-built struct must also fit beneath the database cap.
func validatePool(p PoolRecommendation) error {
	if p.DatabaseCount < 1 {
		return core.ValidationError("invalid pool database_count=%d: must be positive", p.DatabaseCount)
	}
	if p.PgMaxConnections <= reservedForAdmin {
		return core.ValidationError(
			"invalid pool pg_max_connections=%d: must preserve %d administration connections",
			p.PgMaxConnections, reservedForAdmin,
		)
	}
	for _, f := range []struct {
		name string
		v    int
	}{
		{"default_pool_size", p.DefaultPoolSize},
		{"max_db_connections", p.MaxDatabaseConnections},
		{"max_client_conn", p.MaxClientConn},
		{"server_idle_timeout", p.ServerIdleTimeout},
	} {
		if f.v < 1 {
			return core.ValidationError(
				"invalid pool setting %s=%d: must be positive (build the pool via RecommendPool)",
				f.name, f.v,
			)
		}
	}
	for _, f := range []struct {
		name string
		v    int
	}{
		{"min_pool_size", p.MinPoolSize},
		{"reserve_pool_size", p.ReservePoolSize},
	} {
		if f.v < 0 {
			return core.ValidationError("invalid pool setting %s=%d: must not be negative", f.name, f.v)
		}
	}
	if p.MinPoolSize > p.DefaultPoolSize {
		return core.ValidationError("min_pool_size (%d) must not exceed default_pool_size (%d)", p.MinPoolSize, p.DefaultPoolSize)
	}
	if p.DefaultPoolSize+p.ReservePoolSize > p.MaxDatabaseConnections {
		return core.ValidationError(
			"default_pool_size + reserve_pool_size (%d) must not exceed max_db_connections (%d)",
			p.DefaultPoolSize+p.ReservePoolSize, p.MaxDatabaseConnections,
		)
	}
	available := p.PgMaxConnections - reservedForAdmin
	// Division avoids an integer overflow from multiplying two untrusted struct
	// fields while enforcing the same aggregate bound.
	if p.MaxDatabaseConnections > available/p.DatabaseCount {
		return core.ValidationError(
			"max_db_connections=%d across %d databases can exceed the %d connections available after the admin reserve",
			p.MaxDatabaseConnections, p.DatabaseCount, available,
		)
	}
	return nil
}

// validatePort rejects a port outside the usable 1–65535 range.
func validatePort(field string, port int) error {
	if port < 1 || port > 65535 {
		return core.ValidationError("invalid %s %d: must be between 1 and 65535", field, port)
	}
	return nil
}

// validateConfToken rejects characters that could break an interpolated value
// out of its line: control characters (newlines, carriage returns, NUL, tabs),
// Unicode line separators, and the pgbouncer.ini comment starters '#' and ';'
// (an embedded ';' would silently truncate a value to a comment, e.g.
// `postgres ; admin = attacker`). None are legitimate in the paths/usernames we
// interpolate. Mirrors the pgBackRest config validator.
func validateConfToken(field, v string) error {
	for i, r := range v {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || r == '#' || r == ';' {
			return core.ValidationError(
				"invalid character in pgbouncer setting %q at offset %d: control/line-break characters are not allowed",
				field, i,
			).WithHint("control and line-break characters are rejected to prevent config injection")
		}
	}
	return nil
}
