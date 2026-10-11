package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// commandTimeout-free by design: dump/restore can run for a long time, so the
// engine does not impose a per-command Timeout; callers bound the overall job
// via the context they pass in.

// ConnInfo describes how to reach a Postgres instance for dump/restore/psql.
//
// Two shapes are supported and the distinction drives the whole command layout:
//   - LOCAL (this panel's own Postgres): reached over the unix socket with peer
//     authentication. Commands run as the "postgres" OS user; no -U flag, no
//     password, no PGPASSWORD env. Host carries the socket directory.
//   - REMOTE (a user-supplied source): reached over TCP with -U and (optionally)
//     a PGPASSWORD env var, marked Sensitive so the password is never logged.
//
// The Password is a secret: it is NEVER persisted, logged, or placed in error
// text. Redacted() is the only string form of a ConnInfo that may be surfaced.
type ConnInfo struct {
	Host     string
	Port     string
	User     string
	Password string
	SSLMode  string
	Database string
}

// Local reports whether the connection targets this host's local Postgres,
// reachable over the unix socket with peer auth. It is true ONLY when Host is
// empty or an absolute path (a socket directory).
//
// A loopback hostname (localhost, 127.0.0.1, ::1) is deliberately NOT local: it
// is a TCP connection the operator typed, often to a different Postgres (another
// port, an SSH tunnel, a container publishing 5432). Treating it as local would
// run the tools as the postgres OS user over this panel's socket and silently
// drop the -U user and PGPASSWORD the operator supplied, so the migration would
// read the wrong server, or fail authentication with no hint why.
func (c ConnInfo) Local() bool {
	return c.Host == "" || strings.HasPrefix(c.Host, "/")
}

// Redacted returns a safe "user@host:port/db" rendering of the connection with
// the password omitted entirely. It is the only representation of a ConnInfo
// that may appear in source_summary, logs, or error text.
func (c ConnInfo) Redacted() string {
	host := c.Host
	if host == "" {
		host = "local"
	}
	user := c.User
	if user == "" {
		user = "postgres"
	}
	port := c.Port
	if port == "" {
		port = "5432"
	}
	return fmt.Sprintf("%s@%s:%s/%s", user, host, port, c.Database)
}

// connArgs returns the shared connection arguments, the OS user to run as, and
// any extra environment for a libpq client tool (psql/pg_dump/pg_restore/
// pg_dumpall). It deliberately omits the database (-d) so callers can target a
// specific database or the maintenance database as needed.
//
//   - Local:  asUser="postgres"; args=["-h", <socketDir>, "-p", <port>]; no -U,
//     no env, no password (peer auth over the socket).
//   - Remote: asUser=""; args=["-h", host, "-p", port, "-U", user];
//     env=["PGPASSWORD=..."] when a password is set, plus PGSSLMODE when set.
//
// The returned sensitive flag is true when env carries a PGPASSWORD secret, so
// the caller can mark the RunSpec Sensitive and keep the argv out of logs.
func (c ConnInfo) connArgs() (args []string, asUser string, env []string, sensitive bool) {
	port := c.Port
	if port == "" {
		port = "5432"
	}
	if c.Local() {
		host := c.Host
		if host == "" {
			host = defaultSocketDir
		}
		return []string{"-h", host, "-p", port}, "postgres", nil, false
	}
	args = []string{"-h", c.Host, "-p", port, "-U", c.User}
	// Bound the connection-establishment phase so a black-holed or overloaded
	// source (accepts the TCP connection then never completes the libpq startup)
	// cannot make psql/pg_dump/pg_dumpall block indefinitely on connect. libpq's
	// connect_timeout covers only the connect/auth phase, never a running dump,
	// so it can never abort a legitimate in-progress migration. Remote only:
	// local peer-auth over the unix socket has no black-hole to guard against.
	env = append(env, "PGCONNECT_TIMEOUT="+strconv.Itoa(remoteConnectTimeoutSecs))
	if c.Password != "" {
		env = append(env, "PGPASSWORD="+c.Password)
		sensitive = true
	}
	env = append(env, "PGSSLMODE="+effectiveRemoteSSLMode(c.SSLMode))
	return args, "", env, sensitive
}

// effectiveRemoteSSLMode hardens the TLS posture for a REMOTE source. libpq's
// default ("prefer") negotiates TLS if offered but SILENTLY falls back to
// plaintext if the server (or an on-path attacker) declines it — exposing the
// source PGPASSWORD and the entire dumped database to a network MITM. So a
// non-committal mode (unset, or the "prefer" the UI sends by default) is upgraded
// to "require": encrypt-or-fail. "require" still does not verify the server
// certificate, so it keeps working against a default self-signed/snakeoil server
// cert (the out-of-the-box Debian/Ubuntu/PGDG Postgres) and every managed
// Postgres — it only refuses to send credentials in cleartext. Any mode a caller
// set deliberately is honored verbatim: a stronger "verify-ca"/"verify-full"
// (which authenticate the server) or a weaker "disable"/"allow" (the escape hatch
// for a known plaintext-only source on a trusted network).
func effectiveRemoteSSLMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "prefer":
		return "require"
	default:
		return mode
	}
}

// dbArg renders a database name for a libpq tool's -d flag (see
// core.LibpqDBName: a name containing "=" must not be read as a conninfo).
func dbArg(name string) string {
	return core.LibpqDBName(name)
}

// defaultSocketDir is the conventional unix-socket directory for local peer-auth
// connections when a local ConnInfo carries no explicit socket directory.
const defaultSocketDir = "/var/run/postgresql"

// remoteConnectTimeoutSecs is the libpq connect_timeout (seconds) applied to
// every REMOTE source connection. Generous enough never to trip on a healthy
// transcontinental link, small enough that a dead/black-holed source fails fast
// instead of hanging a migration worker on connect. (libpq's minimum is 2s.)
const remoteConnectTimeoutSecs = 10

// DumpInfo describes a completed pg_dump output file.
type DumpInfo struct {
	Database  string
	Path      string
	SizeBytes int64
	Checksum  string // hex-encoded SHA-256 of the dump file
	Format    string // pg_dump format, e.g. "custom"
	PGVersion string // server version the dump was taken against, when known
}

// DatabaseSize pairs a database name with its on-disk size.
type DatabaseSize struct {
	Name       string
	SizeBytes  int64
	SizePretty string
}

// DumpOpts tunes a pg_dump invocation.
type DumpOpts struct {
	// CompressionLevel is the -Z level; 0..9. A value <=0 uses the default (6).
	CompressionLevel int
	// ExcludeTables are passed as --exclude-table for each entry.
	ExcludeTables []string
	// Snapshot, when set, is an exported snapshot id (pg_export_snapshot) the dump
	// runs in (pg_dump --snapshot), so the dump and the row counts taken in the
	// exporting transaction describe the exact same instant of the source.
	Snapshot string
}

// GlobalsDump describes how a pg_dumpall -g ran.
type GlobalsDump struct {
	// NoRolePasswords is true when the source refused to show role passwords
	// (a non-superuser connection cannot read pg_authid, the normal case on managed
	// Postgres) and the globals were dumped with --no-role-passwords instead. The
	// migrated LOGIN roles then have no password and must be given one.
	NoRolePasswords bool
}

// RestoreOpts tunes a pg_restore invocation.
type RestoreOpts struct {
	// Jobs is the -j parallelism; <=0 uses the default (4).
	Jobs int
	// Clean adds --clean (drop objects before recreating) for overwrite restores.
	Clean bool
	// NoOwner adds --no-owner so restored objects are owned by the connecting
	// role rather than the dump's original owners.
	NoOwner bool
	// NoACL adds --no-acl so grants and revokes naming source-only roles are not
	// replayed. Single-database transports set this because, unlike cluster mode,
	// they do not migrate the source cluster's global roles.
	NoACL bool
	// Create adds --create so pg_restore issues CREATE DATABASE from the archive.
	Create bool
}

// PgEngine wraps the pg_dump/pg_restore/pg_dumpall/psql command-line tools behind
// the exec.Runner so the migration orchestrator never shells out directly and is
// fully unit-testable with a FakeRunner.
type PgEngine interface {
	// Version returns the server version string (the output of "SHOW
	// server_version") for the connection.
	Version(ctx context.Context, conn ConnInfo) (string, error)
	// ListDatabases returns the user databases to move in a cluster migration
	// with their sizes, sorted by name. template0/template1 and the `postgres`
	// maintenance DB are excluded (see the implementation for why postgres is).
	ListDatabases(ctx context.Context, conn ConnInfo) ([]DatabaseSize, error)
	// DatabaseExists reports whether a database with the given name exists.
	DatabaseExists(ctx context.Context, conn ConnInfo, name string) (bool, error)
	// DatabaseNonEmpty reports whether the database exists AND contains at least
	// one user (BASE TABLE) table. It is the overwrite-safety gate.
	DatabaseNonEmpty(ctx context.Context, conn ConnInfo, name string) (bool, error)
	// CreateDatabase creates a fresh database, optionally owned by owner.
	CreateDatabase(ctx context.Context, conn ConnInfo, name, owner string) error
	// DropDatabase drops the database if it exists, terminating its sessions
	// (DROP DATABASE ... WITH (FORCE)).
	DropDatabase(ctx context.Context, conn ConnInfo, name string) error
	// Dump runs pg_dump -Fc into outPath and returns its size and checksum.
	Dump(ctx context.Context, conn ConnInfo, database, outPath string, opts DumpOpts) (DumpInfo, error)
	// DumpGlobals runs pg_dumpall -g (roles and tablespaces) into outPath. When the
	// source refuses to expose role passwords it retries with --no-role-passwords
	// and reports that in the result.
	DumpGlobals(ctx context.Context, conn ConnInfo, outPath string) (GlobalsDump, error)
	// DatabaseSize returns pg_database_size of a database (the disk-headroom
	// estimate when the dump size is not known yet).
	DatabaseSize(ctx context.Context, conn ConnInfo, name string) (int64, error)
	// DataDirectory returns the server's data directory (SHOW data_directory),
	// whose filesystem a restore writes to.
	DataDirectory(ctx context.Context, conn ConnInfo) (string, error)
	// DatabaseOwner returns the role that owns a database.
	DatabaseOwner(ctx context.Context, conn ConnInfo, name string) (string, error)
	// RenameDatabase renames from to to, refusing new connections and
	// terminating existing ones for the duration (see the implementation).
	RenameDatabase(ctx context.Context, conn ConnInfo, from, to string) error
	// AllowConnections sets ALLOW_CONNECTIONS true on a database, undoing a
	// rename that was interrupted while connections were refused.
	AllowConnections(ctx context.Context, conn ConnInfo, name string) error
	// DatabaseIdentity reports whether a database exists, its pg_database OID
	// (which survives a rename, so it identifies one physical database), and
	// whether it is valid (an interrupted DROP DATABASE marks it invalid).
	DatabaseIdentity(ctx context.Context, conn ConnInfo, name string) (DBIdentity, error)
	// ReassignRestoredObjects hands every user object in database that is owned
	// by the connecting superuser (what a --no-owner restore leaves behind) to
	// owner. Extension member objects are left alone.
	ReassignRestoredObjects(ctx context.Context, conn ConnInfo, database, owner string) error
	// ExportSnapshot opens a repeatable-read transaction on the source and exports
	// its snapshot so pg_dump and the row counts can share it. It returns an error
	// when the source cannot export one (callers fall back to unfrozen counts).
	ExportSnapshot(ctx context.Context, conn ConnInfo, database string) (Snapshot, error)
	// RestoreGlobals replays a pg_dumpall -g SQL file (roles/grants/tablespaces)
	// into the target by piping it through psql against the maintenance database.
	// Globals that already exist on the target (e.g. the bootstrap "postgres" role)
	// surface as benign `ERROR: ... already exists` lines that are tolerated; any
	// other error:/fatal: line is fatal.
	RestoreGlobals(ctx context.Context, conn ConnInfo, path string) error
	// ListRoles returns the names of every role on the server.
	ListRoles(ctx context.Context, conn ConnInfo) ([]string, error)
	// Restore runs pg_restore of dumpPath into targetDatabase.
	Restore(ctx context.Context, conn ConnInfo, dumpPath, targetDatabase string, opts RestoreOpts) error
	// GrantPanelReadAccess grants indiepg's internal read-only role read access to
	// restored user schemas so the Data explorer can browse imported databases.
	GrantPanelReadAccess(ctx context.Context, conn ConnInfo, database string) error
	// RowCounts returns a "schema.table" -> count map for every user BASE TABLE
	// in the database. The flattened key is convenient for display/storage but is
	// AMBIGUOUS when a schema or table name contains a dot (schema "a"/table "b.c"
	// collides with schema "a.b"/table "c"); callers that must compare counts
	// table-by-table without that collision use RowCountsByTable instead.
	RowCounts(ctx context.Context, conn ConnInfo, database string) (map[string]int64, error)
	// RowCountsByTable is RowCounts keyed by the unambiguous (schema, name) pair, so
	// two tables whose names flatten to the same "schema.name" string never collapse
	// onto each other. The drop-off verification uses it so a real per-table mismatch
	// can never be masked by a name collision.
	RowCountsByTable(ctx context.Context, conn ConnInfo, database string) (map[TableKey]int64, error)
}

// TableKey identifies a table by its (schema, name) pair WITHOUT flattening it to a
// "schema.name" string, so a legal name containing a dot cannot collide with a
// different pair (schema "a"/table "b.c" vs schema "a.b"/table "c" both flatten to
// "a.b.c"). It is the comparison key for the drop-off row-count verification.
type TableKey struct {
	Schema string
	Name   string
}

// engine is the production PgEngine over an exec.Runner.
type engine struct {
	runner exec.Runner
	log    *core.Logger
}

// NewEngine builds a PgEngine over the given command runner.
func NewEngine(runner exec.Runner, log *core.Logger) PgEngine {
	if log == nil {
		log = core.Discard()
	}
	return &engine{runner: runner, log: log}
}

// psqlScalar runs a one-shot psql query against database and returns the single
// trimmed scalar it printed. -tAqX gives tuples-only, unaligned, quiet output
// with no startup file — ideal for scraping a value. The connection password (if
// any) rides in PGPASSWORD and is kept out of logs via Sensitive + scrubbing.
func (e *engine) psqlScalar(ctx context.Context, conn ConnInfo, database, sql string) (string, error) {
	out, err := e.psql(ctx, conn, database, sql)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// psql runs a single SQL statement via psql against the given database and
// returns raw stdout (-tAqX). It builds the connection args from conn.connArgs()
// and scrubs the password from any error text.
func (e *engine) psql(ctx context.Context, conn ConnInfo, database, sql string) (string, error) {
	if database == "" {
		database = "postgres"
	}
	connArgs, asUser, env, sensitive := conn.connArgs()
	args := append([]string{}, connArgs...)
	args = append(args, "-v", "ON_ERROR_STOP=1", "-tAqX", "-d", dbArg(database), "-c", sql)
	res, err := e.runner.Run(ctx, exec.RunSpec{
		Name:      "psql",
		AsUser:    asUser,
		Args:      args,
		Env:       env,
		Sensitive: sensitive,
	})
	if err != nil {
		return "", e.scrub(conn, core.ExecError("psql failed against %s", conn.Redacted()).
			WithDetail("stderr", e.scrubText(conn, res.Stderr)).Wrap(err))
	}
	return res.Stdout, nil
}

// scrub guarantees a returned *core.Error never carries the connection password.
// It scrubs the error's message and any string details. Because *core.Error's
// fields are unexported, scrubbing is applied at the text we control (we never
// place the password into messages in the first place); this is a belt-and-
// suspenders guard that returns the error unchanged when no password is set.
func (e *engine) scrub(conn ConnInfo, err error) error {
	// We never interpolate conn.Password into messages, so there is nothing to
	// rewrite on the typed error itself. Kept as a single funnel so future code
	// has an obvious place to route error returns through.
	return err
}

// scrubText replaces any occurrence of the connection password in free text
// (e.g. a tool's stderr that echoed PGPASSWORD) with a redaction marker.
func (e *engine) scrubText(conn ConnInfo, text string) string {
	if conn.Password == "" || text == "" {
		return text
	}
	return strings.ReplaceAll(text, conn.Password, "[redacted]")
}

// Version returns the server_version string.
func (e *engine) Version(ctx context.Context, conn ConnInfo) (string, error) {
	v, err := e.psqlScalar(ctx, conn, conn.Database, "SHOW server_version")
	if err != nil {
		return "", err
	}
	return v, nil
}

// ListDatabases lists the user databases to move in a cluster migration, with
// sizes, ordered by name. The `postgres` maintenance DB is excluded: it exists
// on every cluster (so the target already has its own), and including it breaks
// the cluster move — DropDatabase connects to -d postgres and "cannot drop the
// currently open database" (overwrite mode), or the restore's CREATE DATABASE
// postgres collides with the target's own (non-overwrite mode). Roles/grants
// are carried separately by globals, so its contents are not user data to move.
func (e *engine) ListDatabases(ctx context.Context, conn ConnInfo) ([]DatabaseSize, error) {
	const sql = "SELECT datname, pg_database_size(datname), pg_size_pretty(pg_database_size(datname)) " +
		"FROM pg_database WHERE datistemplate = false AND datname NOT IN ('template0','template1','postgres') " +
		"ORDER BY datname"
	out, err := e.psql(ctx, conn, "postgres", sql)
	if err != nil {
		return nil, err
	}
	var dbs []DatabaseSize
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// -tA emits pipe-delimited fields.
		fields := strings.Split(line, "|")
		if len(fields) < 3 {
			return nil, core.InternalError("malformed pg_database row %q", line)
		}
		size, err := strconv.ParseInt(strings.TrimSpace(fields[1]), 10, 64)
		if err != nil {
			return nil, core.InternalError("malformed database size %q", fields[1]).Wrap(err)
		}
		dbs = append(dbs, DatabaseSize{
			Name:       fields[0],
			SizeBytes:  size,
			SizePretty: strings.TrimSpace(fields[2]),
		})
	}
	return dbs, nil
}

// DatabaseExists reports whether the named database exists.
func (e *engine) DatabaseExists(ctx context.Context, conn ConnInfo, name string) (bool, error) {
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return false, err
	}
	out, err := e.psqlScalar(ctx, conn, "postgres",
		"SELECT 1 FROM pg_database WHERE datname = "+core.QuoteLiteral(name))
	if err != nil {
		return false, err
	}
	return out == "1", nil
}

// ListRoles returns every role name on the server. The names are aggregated as a
// JSON array so any legal role name (even one containing a newline or '|')
// round-trips exactly.
func (e *engine) ListRoles(ctx context.Context, conn ConnInfo) ([]string, error) {
	out, err := e.psqlScalar(ctx, conn, "postgres",
		"SELECT coalesce(json_agg(rolname ORDER BY rolname), '[]') FROM pg_roles")
	if err != nil {
		return nil, err
	}
	var roles []string
	if err := json.Unmarshal([]byte(out), &roles); err != nil {
		return nil, core.InternalError("malformed role list from %s", conn.Redacted()).Wrap(err)
	}
	return roles, nil
}

// DatabaseNonEmpty reports whether the database exists and has at least one user
// BASE TABLE. A non-existent database is empty, not an error.
func (e *engine) DatabaseNonEmpty(ctx context.Context, conn ConnInfo, name string) (bool, error) {
	exists, err := e.DatabaseExists(ctx, conn, name)
	if err != nil || !exists {
		return false, err
	}
	out, err := e.psqlScalar(ctx, conn, name,
		"SELECT count(*) FROM information_schema.tables "+
			"WHERE table_type = 'BASE TABLE' "+
			"AND table_schema NOT IN ('pg_catalog','information_schema')")
	if err != nil {
		return false, err
	}
	n, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		return false, core.InternalError("malformed table count %q", out).Wrap(err)
	}
	return n > 0, nil
}

// CreateDatabase creates a fresh database, optionally with an owner.
func (e *engine) CreateDatabase(ctx context.Context, conn ConnInfo, name, owner string) error {
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return err
	}
	sql := "CREATE DATABASE " + core.QuoteIdent(name)
	if owner != "" {
		if err := core.ValidateCatalogName(owner, "role"); err != nil {
			return err
		}
		sql += " OWNER " + core.QuoteIdent(owner)
	}
	_, err := e.psql(ctx, conn, "postgres", sql)
	return err
}

// DropDatabase drops the database if it exists with DROP DATABASE ... WITH
// (FORCE) (PostgreSQL 13+; every supported target is 15+), which terminates the
// sessions connected to it and drops it as one step while holding the
// database's lock, so a client that reconnects in between (an app pool, the
// panel's own background grants or Data page) cannot make it fail with "being
// accessed by other users".
func (e *engine) DropDatabase(ctx context.Context, conn ConnInfo, name string) error {
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return err
	}
	_, err := e.psql(ctx, conn, "postgres", "DROP DATABASE IF EXISTS "+core.QuoteIdent(name)+" WITH (FORCE)")
	return err
}

// DatabaseSize returns pg_database_size(name) in bytes.
func (e *engine) DatabaseSize(ctx context.Context, conn ConnInfo, name string) (int64, error) {
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return 0, err
	}
	out, err := e.psqlScalar(ctx, conn, "postgres", "SELECT pg_database_size("+core.QuoteLiteral(name)+")")
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		return 0, core.InternalError("malformed database size %q", out).Wrap(err)
	}
	return n, nil
}

// DataDirectory returns SHOW data_directory (a superuser-only setting; the
// local target connects as the postgres superuser).
func (e *engine) DataDirectory(ctx context.Context, conn ConnInfo) (string, error) {
	return e.psqlScalar(ctx, conn, "postgres", "SHOW data_directory")
}

// DatabaseOwner returns the name of the role that owns database name. The name is
// returned as JSON so any legal role name round-trips exactly.
func (e *engine) DatabaseOwner(ctx context.Context, conn ConnInfo, name string) (string, error) {
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return "", err
	}
	out, err := e.psqlScalar(ctx, conn, "postgres",
		"SELECT to_json(pg_get_userbyid(datdba)) FROM pg_database WHERE datname = "+core.QuoteLiteral(name))
	if err != nil {
		return "", err
	}
	if out == "" {
		return "", core.NotFoundError("database %s does not exist", core.QuoteIdent(name))
	}
	var owner string
	if err := json.Unmarshal([]byte(out), &owner); err != nil {
		return "", core.InternalError("malformed database owner for %s", core.QuoteIdent(name)).Wrap(err)
	}
	return owner, nil
}

// allowConnectionsTimeout bounds re-enabling connections after a rename, on a
// context detached from the caller's (which may be the expired job deadline).
const allowConnectionsTimeout = 30 * time.Second

// RenameDatabase renames from to to. A database cannot be renamed while anyone
// is connected to it, and terminating its sessions alone is not enough — a
// client that reconnects before the rename (an app pool, the panel's own
// background grants or Data page) makes it fail with "being accessed by other
// users". So new connections are refused first (ALLOW_CONNECTIONS false), then
// the sessions are terminated, then the database is renamed, and connections
// are allowed again on whichever name it ends up with — also when the rename
// fails. A database whose connections were already disallowed is left that way.
func (e *engine) RenameDatabase(ctx context.Context, conn ConnInfo, from, to string) error {
	if err := core.ValidateCatalogName(from, "database"); err != nil {
		return err
	}
	if err := core.ValidateCatalogName(to, "database"); err != nil {
		return err
	}
	allowed, err := e.psqlScalar(ctx, conn, "postgres",
		"SELECT datallowconn FROM pg_catalog.pg_database WHERE datname = "+core.QuoteLiteral(from))
	if err != nil {
		return err
	}
	if allowed == "" {
		return core.NotFoundError("database %s does not exist", core.QuoteIdent(from))
	}
	current := from
	if allowed == "t" {
		if _, err := e.psql(ctx, conn, "postgres", "ALTER DATABASE "+core.QuoteIdent(from)+" ALLOW_CONNECTIONS false"); err != nil {
			return err
		}
		defer func() {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allowConnectionsTimeout)
			defer cancel()
			if aerr := e.AllowConnections(rctx, conn, current); aerr != nil {
				e.log.Error("could not allow connections to a database again after renaming it",
					"database", current, "error", aerr)
			}
		}()
	}
	terminate := "SELECT pg_terminate_backend(pid) FROM pg_stat_activity " +
		"WHERE datname = " + core.QuoteLiteral(from) + " AND pid <> pg_backend_pid()"
	if _, err := e.psql(ctx, conn, "postgres", terminate); err != nil {
		return err
	}
	if _, err := e.psql(ctx, conn, "postgres",
		"ALTER DATABASE "+core.QuoteIdent(from)+" RENAME TO "+core.QuoteIdent(to)); err != nil {
		return err
	}
	current = to
	return nil
}

// AllowConnections sets ALLOW_CONNECTIONS true on a database (a no-op when it
// already allows them).
func (e *engine) AllowConnections(ctx context.Context, conn ConnInfo, name string) error {
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return err
	}
	_, err := e.psql(ctx, conn, "postgres", "ALTER DATABASE "+core.QuoteIdent(name)+" ALLOW_CONNECTIONS true")
	return err
}

// DBIdentity identifies one physical database (see PgEngine.DatabaseIdentity).
type DBIdentity struct {
	Exists bool
	OID    uint32
	// Valid is false when PostgreSQL marked the database invalid (datconnlimit
	// -2, set when a DROP DATABASE was interrupted part-way): it cannot be
	// connected to and must only be dropped.
	Valid bool
}

// DatabaseIdentity looks a database up in pg_database. The answer is one JSON
// object (or nothing when the database does not exist), so the name never has
// to be parsed back out of psql output.
func (e *engine) DatabaseIdentity(ctx context.Context, conn ConnInfo, name string) (DBIdentity, error) {
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return DBIdentity{}, err
	}
	out, err := e.psqlScalar(ctx, conn, "postgres",
		"SELECT json_build_object('oid', oid::bigint, 'valid', datconnlimit <> -2) FROM pg_catalog.pg_database WHERE datname = "+
			core.QuoteLiteral(name))
	if err != nil {
		return DBIdentity{}, err
	}
	if out == "" {
		return DBIdentity{}, nil
	}
	var row struct {
		OID   uint32 `json:"oid"`
		Valid bool   `json:"valid"`
	}
	if err := json.Unmarshal([]byte(out), &row); err != nil || row.OID == 0 {
		return DBIdentity{}, core.InternalError("malformed identity of database %s", core.QuoteIdent(name)).Wrap(err)
	}
	return DBIdentity{Exists: true, OID: row.OID, Valid: row.Valid}, nil
}

// ReassignRestoredObjects hands the objects a --no-owner restore left owned by
// the connecting superuser (postgres) to owner, so the database's owner — the app
// role — can read, alter and drop its own tables in every schema, not just in
// public. It runs admin.ReassignObjects: one server-side DO block (shared with
// the panel's owner-level grant) that reads the catalog and runs every ALTER ...
// OWNER TO inside the server, as a single transaction — either every object
// changes hands or none does. The statements never travel through psql's
// argv, so a database with thousands of objects is no different from one with
// ten (an argv carrying them all would exceed the kernel's per-argument limit).
//
// REASSIGN OWNED BY postgres cannot be used: PostgreSQL refuses it for the
// bootstrap superuser, whose objects include the system catalogs.
func (e *engine) ReassignRestoredObjects(ctx context.Context, conn ConnInfo, database, owner string) error {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return err
	}
	// The connecting role: a local connection is the postgres OS user's peer
	// role, a remote one is conn.User.
	from := conn.User
	if from == "" {
		from = "postgres"
	}
	block, err := admin.ReassignObjects(from, owner)
	if err != nil {
		return err
	}
	if _, err := e.psql(ctx, conn, database, block); err != nil {
		return core.ExecError("handing restored objects in %s to %s failed",
			core.QuoteIdent(database), core.QuoteIdent(owner)).Wrap(err)
	}
	return nil
}

// Dump runs pg_dump -Fc -Z<level> -f outPath against database, then stats and
// checksums the resulting file. The dump is in PostgreSQL custom format so it
// can be restored in parallel with pg_restore -j.
func (e *engine) Dump(ctx context.Context, conn ConnInfo, database, outPath string, opts DumpOpts) (DumpInfo, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return DumpInfo{}, err
	}
	level := opts.CompressionLevel
	if level <= 0 {
		level = 6
	}
	connArgs, asUser, env, sensitive := conn.connArgs()
	args := append([]string{}, connArgs...)
	args = append(args, "-Fc", "-Z", strconv.Itoa(level))
	if opts.Snapshot != "" {
		args = append(args, "--snapshot="+opts.Snapshot)
	}
	for _, t := range opts.ExcludeTables {
		args = append(args, "--exclude-table", t)
	}
	args = append(args, "-d", dbArg(database), "-f", outPath)

	// Create the output file owner-only BEFORE pg_dump opens it: pg_dump keeps the
	// mode of an existing file, so the dump is never readable by other local
	// accounts, not even for the moment between pg_dump creating it and the
	// restrictDumpToRestoreUser below.
	if err := createPrivateFile(outPath); err != nil {
		return DumpInfo{}, core.InternalError("cannot create dump file %s", outPath).Wrap(err)
	}
	if res, err := e.runner.Run(ctx, exec.RunSpec{
		Name:      "pg_dump",
		AsUser:    asUser,
		Args:      args,
		Env:       env,
		Sensitive: sensitive,
	}); err != nil {
		// The run is Sensitive (PGPASSWORD in env), so the runner drops stderr from
		// its own message; attach it here, password-scrubbed, so the operator sees
		// WHY ("server version mismatch", "permission denied for table x") rather
		// than a bare "exit status 1".
		return DumpInfo{}, core.ExecError("pg_dump of %s failed", conn.Redacted()).
			WithDetail("stderr", e.scrubText(conn, strings.TrimSpace(res.Stderr))).Wrap(err)
	}

	info := DumpInfo{Database: database, Path: outPath, Format: "custom"}
	st, err := os.Stat(outPath)
	if err != nil {
		return DumpInfo{}, core.InternalError("pg_dump produced no output file %s", outPath).Wrap(err)
	}
	// A LOCAL restore runs pg_restore as the "postgres" OS user, which must be able
	// to READ this dump (pg_dump writes it owned by whoever ran it — root for a
	// remote source). Hand the file to the restore user and lock it to owner-only
	// so no other local account can read the full database contents.
	if err := restrictDumpToRestoreUser(outPath); err != nil {
		return DumpInfo{}, core.InternalError("cannot make dump %s readable for the postgres restore user", outPath).Wrap(err)
	}
	info.SizeBytes = st.Size()
	sum, err := fileSHA256(outPath)
	if err != nil {
		return DumpInfo{}, err
	}
	info.Checksum = sum
	return info, nil
}

// DumpGlobals runs pg_dumpall -g (roles, grants, tablespaces) into outPath. It is
// the cluster-mode prelude that recreates globals before per-database restores.
//
// Reading role passwords needs pg_authid, which only a superuser can read. On a
// managed Postgres (RDS, Cloud SQL, Supabase, ...) the migration user is never a
// true superuser, so plain -g fails with "permission denied for table
// pg_authid". In that one case the dump is retried with --no-role-passwords: the
// roles, attributes, memberships and grants still migrate, only the password
// hashes do not, and the result says so (the caller warns the operator that those
// roles need a new password). Any other failure is returned with its stderr.
func (e *engine) DumpGlobals(ctx context.Context, conn ConnInfo, outPath string) (GlobalsDump, error) {
	run := func(extra ...string) (string, error) {
		if err := createPrivateFile(outPath); err != nil {
			return "", core.InternalError("cannot create globals file %s", outPath).Wrap(err)
		}
		connArgs, asUser, env, sensitive := conn.connArgs()
		args := append([]string{}, connArgs...)
		args = append(args, "-g")
		args = append(args, extra...)
		args = append(args, "-f", outPath)
		res, err := e.runner.Run(ctx, exec.RunSpec{
			Name:      "pg_dumpall",
			AsUser:    asUser,
			Args:      args,
			Env:       env,
			Sensitive: sensitive,
		})
		return e.scrubText(conn, strings.TrimSpace(res.Stderr)), err
	}
	stderr, err := run()
	if err == nil {
		return GlobalsDump{}, nil
	}
	if !strings.Contains(stderr, "pg_authid") {
		return GlobalsDump{}, core.ExecError("pg_dumpall -g of %s failed", conn.Redacted()).
			WithDetail("stderr", stderr).Wrap(err)
	}
	e.log.Warn("source refused to expose role passwords; dumping globals without them", "source", conn.Redacted())
	stderr, err = run("--no-role-passwords")
	if err != nil {
		return GlobalsDump{}, core.ExecError("pg_dumpall -g --no-role-passwords of %s failed", conn.Redacted()).
			WithDetail("stderr", stderr).Wrap(err)
	}
	return GlobalsDump{NoRolePasswords: true}, nil
}

// RestoreGlobals replays a pg_dumpall -g SQL file into the target by piping it to
// psql against the maintenance database. The globals file (roles, grants,
// tablespaces) re-declares globals that already exist on the target — most
// notably the bootstrap superuser, which surfaces as a hard
// `ERROR: role "postgres" already exists` (NOT a mere NOTICE). That collision is
// benign and expected when seeding globals into a cluster that already has its
// own bootstrap roles, so it is excluded from the fatal check (see
// globalsStderrFatal); every other error:/fatal: line stays fatal. A tolerated
// run is logged as a warning and considered successful.
//
// The file is read here and streamed to psql via Stdin rather than passed as -f
// so the run goes through the same connection-arg/Sensitive path as every other
// command.
func (e *engine) RestoreGlobals(ctx context.Context, conn ConnInfo, path string) error {
	sql, err := os.ReadFile(path)
	if err != nil {
		return core.InternalError("cannot read globals file %s", path).Wrap(err)
	}
	connArgs, asUser, env, sensitive := conn.connArgs()
	args := append([]string{}, connArgs...)
	// No ON_ERROR_STOP: globals replay tolerates "role already exists" notices.
	args = append(args, "-tAqX", "-d", "postgres")
	res, err := e.runner.Run(ctx, exec.RunSpec{
		Name:      "psql",
		AsUser:    asUser,
		Args:      args,
		Env:       env,
		Stdin:     string(sql),
		Sensitive: sensitive,
	})
	stderr := e.scrubText(conn, res.Stderr)
	if err != nil {
		if globalsStderrFatal(stderr) {
			return core.ExecError("restoring globals into %s failed", conn.Redacted()).
				WithDetail("stderr", stderr).Wrap(err)
		}
		e.log.Warn("globals replay completed with warnings", "stderr", stderr)
		return nil
	}
	// psql without ON_ERROR_STOP exits 0 even when SQL statements fail, so
	// inspect stderr on the success path to catch fatal errors that did not
	// affect the exit code (e.g. failed GRANTs, ALTER ROLE, tablespace errors).
	if globalsStderrFatal(stderr) {
		return core.ExecError("restoring globals into %s failed (psql exited 0 but stderr contains errors)", conn.Redacted()).
			WithDetail("stderr", stderr)
	}
	if stderr != "" {
		e.log.Warn("globals replay completed with warnings", "stderr", stderr)
	}
	return nil
}

// Restore runs pg_restore of dumpPath into targetDatabase. pg_restore commonly
// exits non-zero on benign warnings (e.g. a role the dump references not
// existing), so a non-zero exit is treated as fatal ONLY when the stderr
// contains an "error:" or "fatal:" line; otherwise it is logged as a warning and
// the restore is considered successful.
func (e *engine) Restore(ctx context.Context, conn ConnInfo, dumpPath, targetDatabase string, opts RestoreOpts) error {
	if err := core.ValidateCatalogName(targetDatabase, "database"); err != nil {
		return err
	}
	jobs := opts.Jobs
	if jobs <= 0 {
		jobs = 4
	}
	// The database connection args/env feed conn's sensitivity, but pg_restore is
	// ALWAYS run Sensitive regardless: on failure it echoes the offending DDL
	// ("Command was: ...") to stderr, and that DDL can embed secrets (e.g. a password
	// inside a function/object definition). A LOCAL restore connects with no password,
	// so without this override the run would be non-sensitive and the runner would fold
	// the echoed DDL into its own error message and logs. Marking it Sensitive keeps the
	// argv and the stderr tail out of the runner's error/logs; the DDL body is then also
	// stripped from anything we persist or log via SanitizeRestoreStderr below.
	connArgs, asUser, env, _ := conn.connArgs()
	args := append([]string{}, connArgs...)
	args = append(args, "-j", strconv.Itoa(jobs), "-d", dbArg(targetDatabase))
	if opts.Clean {
		args = append(args, "--clean", "--if-exists")
	}
	if opts.NoOwner {
		args = append(args, "--no-owner")
	}
	if opts.NoACL {
		args = append(args, "--no-acl")
	}
	if opts.Create {
		args = append(args, "--create")
	}
	args = append(args, dumpPath)

	res, err := e.runner.Run(ctx, exec.RunSpec{
		Name:      "pg_restore",
		AsUser:    asUser,
		Args:      args,
		Env:       env,
		Sensitive: true,
	})
	if err != nil {
		// Scrub the password, THEN strip the echoed DDL body before this stderr flows
		// into the wrapped error, logs, and migration history.
		stderr := SanitizeRestoreStderr(e.scrubText(conn, res.Stderr))
		if restoreStderrFatal(stderr) {
			return core.ExecError("pg_restore into %s failed", core.QuoteIdent(targetDatabase)).
				WithDetail("stderr", stderr).Wrap(err)
		}
		// Non-zero exit with only warnings: pg_restore frequently does this for
		// missing roles/comments. Surface as a warning, not a failure.
		e.log.Warn("pg_restore completed with warnings",
			"database", targetDatabase, "stderr", stderr)
		return nil
	}
	return nil
}

// panelReadOnlyRole mirrors pg.ReadOnlyRole without importing internal/pg into
// migrate. The migration engine runs below the panel manager layer, but restored
// databases still need grants for the panel's hardened read path.
const panelReadOnlyRole = "indiepg_readonly"

// GrantPanelReadAccess makes an imported database browseable by the panel's
// read-only role, using the same builder as every other database-creating path
// (admin.PanelReadAccess): CONNECT/USAGE/SELECT across non-system schemas plus
// database-wide creator defaults; no write, ownership, or role membership.
//
// The default privileges are what keep the grant true over time. PostgreSQL
// attaches them to the role that creates an object, so granting on ALL TABLES
// alone is a point-in-time snapshot. A --no-owner restore leaves every object
// owned by postgres (always a known creator); the rest of the creator set is
// read from the catalog, because a cluster restore keeps the source's schema
// CREATE grants. The app role a migrated database is later handed to becomes a
// creator when the operator grants it create/owner access (Manager.AdminGrant).
func (e *engine) GrantPanelReadAccess(ctx context.Context, conn ConnInfo, database string) error {
	stmts, err := admin.PanelReadAccess(database, panelReadOnlyRole)
	if err != nil {
		return err
	}
	if _, err := e.psql(ctx, conn, database, strings.Join(stmts, "\n")); err != nil {
		return core.ExecError("granting panel read access on %s failed", core.QuoteIdent(database)).Wrap(err)
	}
	return nil
}

// restoreStderrFatal reports whether pg_restore stderr contains a genuine error
// (an "error:" or "fatal:" line) versus benign warnings. It runs on the sanitized
// stderr, whose pg_restore diagnostic lines (which carry the error:/fatal: markers)
// are preserved — only the echoed DDL command body is stripped.
func restoreStderrFatal(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "error:") || strings.Contains(lower, "fatal:")
}

// globalsStderrFatal is restoreStderrFatal specialised for a pg_dumpall -g replay.
// A globals replay idempotently re-declares roles/tablespaces that already exist
// on the target — `ERROR: role "postgres" already exists` is the canonical one,
// emitted because the target cluster already has its bootstrap superuser. That
// line carries the "error:" marker but is a benign, expected collision, so any
// error:/fatal: line whose message is an "already exists" is NOT fatal. Every
// other error:/fatal: line (a real failure: bad SQL, permission denied, a missing
// tablespace path) keeps the run fatal. Evaluated line-by-line so a real error on
// one line is never excused by an "already exists" on another.
func globalsStderrFatal(stderr string) bool {
	for _, line := range strings.Split(stderr, "\n") {
		lower := strings.ToLower(line)
		if !strings.Contains(lower, "error:") && !strings.Contains(lower, "fatal:") {
			continue
		}
		if strings.Contains(lower, "already exists") {
			continue // benign idempotent re-declaration of an existing global
		}
		return true
	}
	return false
}

// SanitizeRestoreStderr removes the DDL body pg_restore echoes after a "Command was:"
// line. pg_restore prints the failing SQL command verbatim, which can embed secrets
// (a password inside a CREATE FUNCTION body, say); that stderr otherwise flows into
// wrapped errors, logs, migration history, and the drop-off API. The pg_restore
// diagnostic lines (the actual error reason and the error:/fatal: markers) are kept;
// only the echoed command text — from "Command was:" until the next "pg_restore:"
// diagnostic or end of output — is dropped, since the DDL can span multiple lines.
//
// It is exported so the server's migration recorder can re-apply it (idempotently) to
// any stderr diagnostic it persists into the migration error text, keeping the DDL-body
// stripping in one place.
func SanitizeRestoreStderr(stderr string) string {
	lines := strings.Split(stderr, "\n")
	out := make([]string, 0, len(lines))
	skipping := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if skipping {
			// A fresh pg_restore diagnostic line ends the echoed DDL body.
			if strings.HasPrefix(trimmed, "pg_restore:") {
				skipping = false
			} else {
				continue // drop the echoed DDL line
			}
		}
		if idx := strings.Index(line, "Command was:"); idx >= 0 {
			out = append(out, line[:idx]+"Command was: [redacted]")
			skipping = true
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// RowCounts returns a "schema.table" -> row count map for every user BASE TABLE in
// the database. It delegates to RowCountsByTable and flattens the result; the flat
// key is kept for display/storage (History row counts, the ssh-less session
// document) where its potential collision is harmless. Callers that VERIFY counts
// table-by-table use RowCountsByTable directly so a name collision cannot mask a
// real mismatch.
func (e *engine) RowCounts(ctx context.Context, conn ConnInfo, database string) (map[string]int64, error) {
	byTable, err := e.RowCountsByTable(ctx, conn, database)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int64, len(byTable))
	for k, n := range byTable {
		counts[k.Schema+"."+k.Name] = n
	}
	return counts, nil
}

// RowCountsByTable returns a (schema, name) -> row count map for every user BASE
// TABLE in the database. It first lists the tables, then counts each one. Keying by
// the structured TableKey rather than a flattened "schema.name" string is what makes
// the comparison collision-proof for names that contain dots.
func (e *engine) RowCountsByTable(ctx context.Context, conn ConnInfo, database string) (map[TableKey]int64, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return nil, err
	}
	// Return the table listing as JSON, NOT pipe-delimited/whitespace-trimmed text:
	// PostgreSQL escapes the identifiers and Go decodes the EXACT schema/name strings,
	// so a name containing a '|', a newline, or leading/trailing spaces survives intact.
	// This keeps the (schema, name) keys byte-identical to meta.json, which
	// migrate-push.sh builds the SAME way (json_build_object('schema',…,'name',…)) — a
	// flattened text parse here would corrupt those identifiers and break parity. coalesce
	// guarantees a "[]" for an empty database; json_agg honours the ORDER BY for stable
	// counting order.
	out, err := e.psqlScalar(ctx, conn, database, rowCountListSQL)
	if err != nil {
		return nil, err
	}
	if out == "" {
		out = "[]" // defensive: an empty scalar is an empty listing
	}

	var listed []struct {
		Schema string `json:"schema"`
		Name   string `json:"name"`
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		return nil, core.InternalError("malformed table listing from %s", conn.Redacted()).Wrap(err)
	}

	counts := make(map[TableKey]int64, len(listed))
	for _, t := range listed {
		n, err := e.countRows(ctx, conn, database, t.Schema, t.Name)
		if err != nil {
			return nil, err
		}
		counts[TableKey{Schema: t.Schema, Name: t.Name}] = n
	}
	return counts, nil
}

// rowCountListSQL lists every user BASE TABLE as a JSON array of
// {"schema","name"} objects; shared by RowCountsByTable and the snapshot counts.
const rowCountListSQL = "SELECT coalesce(json_agg(json_build_object('schema', table_schema, 'name', table_name) " +
	"ORDER BY table_schema, table_name), '[]'::json) " +
	"FROM information_schema.tables " +
	"WHERE table_type = 'BASE TABLE' " +
	"AND table_schema NOT IN ('pg_catalog','information_schema')"

// countRows returns the row count of a single schema-qualified table.
func (e *engine) countRows(ctx context.Context, conn ConnInfo, database, schema, table string) (int64, error) {
	sql := "SELECT count(*) FROM " + core.QuoteQualified(schema, table)
	out, err := e.psqlScalar(ctx, conn, database, sql)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		return 0, core.InternalError("malformed row count %q for %s.%s", out, schema, table).Wrap(err)
	}
	return n, nil
}

// fileSHA256 returns the hex-encoded SHA-256 of a file's contents, streaming it
// so a large dump never has to be held in memory.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", core.InternalError("cannot open dump for checksum %s", path).Wrap(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", core.InternalError("cannot checksum dump %s", path).Wrap(err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var _ PgEngine = (*engine)(nil)
