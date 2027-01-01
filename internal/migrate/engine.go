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
	// schemaOnly leaves the data out (--schema-only).
	schemaOnly bool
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
	// Create creates the database the archive was dumped from, with its owner,
	// settings and grants, and restores into that.
	Create bool
	// Source is the database the archive was dumped from. A restore with Create
	// reads the database's own properties there.
	Source *ConnInfo
	// CreateAs is the name Create gives the database at first. OnCreated is called then,
	// before anything is restored; it records the database and gives it its real name.
	CreateAs  string
	OnCreated func(context.Context) error
	// Opening receives the statements that give the database the access rules of the
	// source. The caller runs them (OpenDatabase) once it has verified the copy.
	Opening *[]string
	// EventTriggersOff receives the event triggers a trusted restore left switched off.
	EventTriggersOff *[]string
	// Rights receives what could not stay as it was on the source.
	Rights *rightsChange
	// Trusted restores as the superuser, so that whatever the dump contains runs
	// with every right on this server. Without it a temporary role restores the
	// dump and only what needs no superuser rights can be imported.
	Trusted bool
	// As is another name for the database that Create makes.
	As string
	// Replaces is the database this one takes the place of. Functions and types everyone
	// could use there stay open, unless they are closed on the source.
	Replaces string
	// scratch marks the trial run of CheckRestore: schema only, dropped again.
	scratch bool
}

// PgEngine wraps the pg_dump/pg_restore/pg_dumpall/psql command-line tools behind
// the exec.Runner so the migration orchestrator never shells out directly and is
// fully unit-testable with a FakeRunner.
type PgEngine interface {
	// ClusterID names the server and the timeline it is on. Object IDs are unique in that.
	ClusterID(ctx context.Context, conn ConnInfo) (string, error)
	// DatabaseByOID finds a database by its object ID and returns the name it has now.
	DatabaseByOID(ctx context.Context, conn ConnInfo, oid uint32) (string, DBIdentity, error)
	// RenameExact is RenameDatabase for exactly the database with this object ID.
	RenameExact(ctx context.Context, conn ConnInfo, from, to string, oid uint32) error
	// RenameShut is RenameExact for a database that is only waiting to be dropped: nobody
	// can connect to it any more.
	RenameShut(ctx context.Context, conn ConnInfo, from, to string, oid uint32) error
	// DropExact drops the database if it has this object ID and refuses if it has another.
	DropExact(ctx context.Context, conn ConnInfo, name string, oid uint32) error
	// CloseDatabase keeps every login out of a new database, its owner included.
	CloseDatabase(ctx context.Context, conn ConnInfo, name string) error
	// OpenDatabase lets the logins in: with the given statements, or as into any new
	// database if there are none.
	OpenDatabase(ctx context.Context, conn ConnInfo, name string, access []string) error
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
	// OpenTo returns the databases besides except that everybody may connect to, and those
	// of roles that can log in.
	OpenTo(ctx context.Context, conn ConnInfo, roles, except []string) (open, logins []string, err error)
	// RenameDatabase renames from to to, refusing new connections and
	// terminating existing ones for the duration (see the implementation).
	RenameDatabase(ctx context.Context, conn ConnInfo, from, to string) error
	// PrepareReplacement closes the new database name to PUBLIC and gives it the
	// default privileges of the original it replaces, before data goes in. trusted
	// says that the connecting superuser restores it, on behalf of the owner.
	PrepareReplacement(ctx context.Context, conn ConnInfo, original, name string, trusted bool) error
	// OpenReplacement gives name the grants, settings and limits of the original, and
	// the logins of the original the access they had (see access.go). For a database
	// that was restored into in place, original is the database itself, and held has the
	// Relations from before: the import gives nobody rights on those.
	OpenReplacement(ctx context.Context, conn ConnInfo, original, name string, held []string, trusted bool) error
	// Access reads who may use the tables of a database.
	Access(ctx context.Context, conn ConnInfo, database string) (access, error)
	// ObjectsLost lists what original holds and the still empty database name does not.
	ObjectsLost(ctx context.Context, conn ConnInfo, original, name string) ([]string, error)
	// LikeNew tells whether a database is as CREATE DATABASE makes it, with nothing in
	// it. Rights on it and on the schema public don't count: a replacement gets those.
	LikeNew(ctx context.Context, conn ConnInfo, name string) (bool, error)
	// Relations lists the object IDs of the tables, views and sequences in schema public.
	Relations(ctx context.Context, conn ConnInfo, name string) ([]string, error)
	// SetDatabaseOwner makes owner the owner of the database.
	SetDatabaseOwner(ctx context.Context, conn ConnInfo, name, owner string) error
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
	// RestoreGlobals runs a script about roles and tablespaces (see planRoles) and stops
	// at the first error.
	RestoreGlobals(ctx context.Context, conn ConnInfo, path string) error
	// ServerRoles describes the roles and tablespaces of a server.
	ServerRoles(ctx context.Context, conn ConnInfo) (ServerRoles, error)
	// CheckRestore reports, before anything is changed, what in a dump cannot be
	// restored without superuser rights. It accepts everything when opts.Trusted.
	CheckRestore(ctx context.Context, conn ConnInfo, dumpPath string, opts RestoreOpts) error
	// CheckSource is CheckRestore for a live source database: it dumps the schema
	// into workDir and checks that.
	CheckSource(ctx context.Context, src, tgt ConnInfo, workDir, scratch string) error
	// CleanupRestores removes the temporary roles and scratch databases that an
	// interrupted import left behind.
	CleanupRestores(ctx context.Context, conn ConnInfo) error
	// Restore runs pg_restore of dumpPath into targetDatabase, as a temporary role
	// without superuser rights unless opts.Trusted.
	Restore(ctx context.Context, conn ConnInfo, dumpPath, targetDatabase string, opts RestoreOpts) error
	// GrantPanelReadAccess grants indiepg's internal read-only role read access to
	// restored user schemas so the Data explorer can browse imported databases.
	GrantPanelReadAccess(ctx context.Context, conn ConnInfo, database string) error
	// RowCounts returns a "schema.table" -> count map for every user BASE TABLE
	// in the database, the shape counts are stored and shown in. It connects as
	// conn's own user, so it is for a source; the target has CountTarget.
	RowCounts(ctx context.Context, conn ConnInfo, database string) (map[string]int64, error)
	// CountTarget counts a database on this server, keyed by (schema, name), through
	// a temporary login without superuser rights.
	CountTarget(ctx context.Context, conn ConnInfo, database string) (map[TableKey]int64, error)
	// CheckTarget fails when that login would be refused.
	CheckTarget(ctx context.Context, conn ConnInfo) error
	// ViewContent reads what the materialized views of a database hold, by their quoted
	// names. For a database of this server a temporary login reads them.
	ViewContent(ctx context.Context, conn ConnInfo, database string, here bool) (map[string]MatView, error)
	// FillViews fills the materialized views that a single import restored as their owner.
	FillViews(ctx context.Context, conn ConnInfo, database, dumpPath string) error
	// ClosedInDump lists what a dump closes to everybody and a restore without grants leaves
	// open: parts of PostgreSQL, and what extensions open.
	ClosedInDump(ctx context.Context, conn ConnInfo, dumpPath string) ([]string, error)
	// DatabaseFacts reads what belongs to a database itself: locale, settings, limits.
	DatabaseFacts(ctx context.Context, conn ConnInfo, database string) (*DatabaseInfo, error)
	// LimitConnections sets the connection limit of a database; -1 is none.
	LimitConnections(ctx context.Context, conn ConnInfo, database string, limit int) error
	// CreateReplacement creates name with the locale and tablespace of original.
	CreateReplacement(ctx context.Context, conn ConnInfo, original, name, owner string) error
	// CheckLocale fails when tgt can't create a database with the locale that the
	// database has on from. scratch is the name for the database it tries that with.
	CheckLocale(ctx context.Context, from, tgt ConnInfo, database, scratch string) error
	// LeftOut lists what the database postgres of a source holds, what was added to its
	// template1, and the databases it uses as templates: ListDatabases names none of them.
	LeftOut(ctx context.Context, src ConnInfo) (contents, added, templates []string, err error)
	// Details reads what an import can't bring along as it was.
	Details(ctx context.Context, conn ConnInfo, database string) (*Details, error)
	// RowCountsByTable is RowCounts keyed by the (schema, name) pair.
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
	out, err := e.psql(ctx, conn, database, pinned(sql))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// psql runs a single SQL statement via psql against the given database and
// returns raw stdout (-tAqX). Queries are passed through pinned first; the DO
// blocks of the admin package pin their own search_path. It builds the connection args from conn.connArgs()
// and scrubs the password from any error text.
func (e *engine) psql(ctx context.Context, conn ConnInfo, database, sql string, flags ...string) (string, error) {
	if database == "" {
		database = "postgres"
	}
	connArgs, asUser, env, sensitive := conn.connArgs()
	args := append([]string{}, connArgs...)
	args = append(args, "-v", "ON_ERROR_STOP=1", "-tAqX", "-d", dbArg(database))
	args = append(append(args, flags...), "-c", pinEncodingSQL, "-c", sql)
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
	const sql = "SELECT coalesce(json_agg(json_build_object('Name', datname, 'SizeBytes', size, " +
		"'SizePretty', pg_size_pretty(size)) ORDER BY datname), '[]') " +
		"FROM (SELECT datname, pg_database_size(oid) AS size FROM pg_database " +
		"WHERE datistemplate = false AND datname NOT IN ('template0','template1','postgres')) d"
	out, err := e.psqlScalar(ctx, conn, "postgres", sql)
	if err != nil {
		return nil, err
	}
	var dbs []DatabaseSize
	if err := json.Unmarshal([]byte(out), &dbs); err != nil {
		return nil, core.InternalError("malformed database list from %s", conn.Redacted()).Wrap(err)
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
	sql += shutAtFirst(name)
	return admin.CreateFromTemplate(ctx, name, func() error {
		// psql names the SQLSTATE only on request.
		_, err := e.psql(ctx, conn, "postgres", sql, "-v", "VERBOSITY=verbose")
		return err
	}, func(err error) bool {
		return strings.Contains(errorStderr(err), " "+admin.ObjectInUse+": ")
	}, func() (found []admin.TemplateSession, err error) {
		out, err := e.psqlScalar(ctx, conn, "postgres", admin.TemplateSessionsSQL)
		if err != nil {
			return nil, err
		}
		return found, json.Unmarshal([]byte(out), &found)
	})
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

// OpenTo implements Engine.
func (e *engine) OpenTo(ctx context.Context, conn ConnInfo, roles, except []string) (open, logins []string, err error) {
	in := func(names []string) string {
		quoted := make([]string, len(names))
		for i, n := range names {
			quoted[i] = core.QuoteLiteral(n)
		}
		return "= ANY (ARRAY[" + strings.Join(quoted, ", ") + "]::name[])"
	}
	out, err := e.psqlScalar(ctx, conn, "postgres", `SELECT json_build_object(
 'open', (SELECT json_agg(datname ORDER BY datname) FROM pg_database d WHERE datallowconn AND NOT datname `+in(except)+`
   AND EXISTS (SELECT 1 FROM aclexplode(coalesce(datacl, acldefault('d', datdba))) a WHERE a.grantee = 0 AND a.privilege_type = 'CONNECT')),
 'logins', (SELECT json_agg(rolname ORDER BY rolname) FROM pg_roles WHERE rolcanlogin AND NOT rolsuper AND rolname `+in(roles)+`))`)
	if err != nil {
		return nil, nil, err
	}
	var found struct{ Open, Logins []string }
	if err := json.Unmarshal([]byte(out), &found); err != nil {
		return nil, nil, core.InternalError("malformed database list").Wrap(err)
	}
	return found.Open, found.Logins, nil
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
	return e.rename(ctx, conn, from, to, 0, true)
}

// rename renames a database, with an oid only if it is that one. reopen lets connections
// in again if they were allowed before.
func (e *engine) rename(ctx context.Context, conn ConnInfo, from, to string, oid uint32, reopen bool) error {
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
	if oid != 0 {
		if _, id, err := e.databaseWhere(ctx, conn, "datname = "+core.QuoteLiteral(from)); err != nil {
			return err
		} else if id.OID != oid {
			return core.ConflictError("database %s is another one by now; it was left as it is", core.QuoteIdent(from))
		}
	}
	current := from
	if allowed == "t" {
		// Registered before connections are refused: that statement can work
		// although its answer is lost.
		defer func() {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), allowConnectionsTimeout)
			defer cancel()
			if current == to && !reopen {
				return
			}
			if aerr := e.AllowConnections(rctx, conn, current); aerr != nil {
				e.log.Error("could not allow connections to a database again after renaming it",
					"database", current, "error", aerr)
			}
		}()
		if _, err := e.psql(ctx, conn, "postgres", "ALTER DATABASE "+core.QuoteIdent(from)+" ALLOW_CONNECTIONS false"); err != nil {
			return err
		}
	}
	terminate := "SELECT pg_terminate_backend(pid) FROM pg_stat_activity " +
		"WHERE datname = " + core.QuoteLiteral(from) + " AND pid <> pg_backend_pid()"
	if _, err := e.psql(ctx, conn, "postgres", pinned(terminate)); err != nil {
		return err
	}
	if oid != 0 {
		if err := e.runScript(ctx, conn, "postgres", checkedRename(from, to, oid), true); err != nil {
			return err
		}
	} else if _, err := e.psql(ctx, conn, "postgres",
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
	// Closed is true when the database refuses connections (datallowconn off).
	Closed bool
	// Open is true when a login other than the panel's may connect. No copy is open before
	// its import has finished it.
	Open bool
}

// DatabaseIdentity looks a database up in pg_database. The answer is one JSON
// object (or nothing when the database does not exist), so the name never has
// to be parsed back out of psql output.
func (e *engine) DatabaseIdentity(ctx context.Context, conn ConnInfo, name string) (DBIdentity, error) {
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return DBIdentity{}, err
	}
	_, id, err := e.databaseWhere(ctx, conn, "datname = "+core.QuoteLiteral(name))
	return id, err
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
//
// No code stays with a privileged owner (see handOver): databaseOwnerRole gets it, the
// functions behind event triggers included, which is why those are switched off.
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
	privileged, err := e.privilegedRoles(ctx, conn, database)
	if err != nil {
		return err
	}
	if privileged[owner] {
		hasCode, err := e.psqlScalar(ctx, conn, database, importedCode+core.QuoteLiteral(from))
		if err != nil {
			return err
		}
		if hasCode == "t" {
			owner = databaseOwnerRole
		} else if owner == from {
			return nil
		}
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

// disableEventTriggers switches off the event triggers of a trusted import and names them.
// An event trigger runs in the session of whoever changes the schema, often a superuser,
// and what it calls belongs to ordinary logins, who can rewrite it. They stay in place,
// and only a superuser can switch them on.
func (e *engine) disableEventTriggers(ctx context.Context, conn ConnInfo, database string, opts RestoreOpts) error {
	found, err := e.jsonList(ctx, conn, database, `SELECT json_agg(quote_ident(evtname) ORDER BY evtname) FROM pg_event_trigger t
 WHERE evtenabled <> 'D' AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_event_trigger'::regclass AND d.objid = t.oid AND d.deptype = 'e')`)
	if err == nil && len(found) > 0 {
		stmts := make([]string, len(found))
		for i, t := range found {
			stmts[i] = "ALTER EVENT TRIGGER " + t + " DISABLE"
		}
		err = e.runScript(ctx, conn, database, stmts, true)
	}
	if err != nil {
		return carryStderr(core.ExecError("switching off the event triggers in %s failed", core.QuoteIdent(database)), err).Wrap(err)
	}
	if opts.EventTriggersOff != nil {
		*opts.EventTriggersOff = append(*opts.EventTriggersOff, found...)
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
	// The dump is in the encoding of the database, not in one its owner set for
	// its sessions.
	encoding, err := e.psqlScalar(ctx, conn, database, "SHOW server_encoding")
	if err != nil {
		return DumpInfo{}, err
	}
	connArgs, asUser, env, sensitive := conn.connArgs()
	args := append([]string{}, connArgs...)
	args = append(args, "-Fc", "-Z", strconv.Itoa(level), "--encoding="+encoding)
	if opts.schemaOnly {
		args = append(args, "--schema-only")
	}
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
		reason := ""
		if strings.Contains(res.Stderr, "row-level security") {
			reason = ": row level security applies to this login. " + rowSecurityAdvice
		}
		return DumpInfo{}, core.ExecError("pg_dump of %s failed%s", conn.Redacted(), reason).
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
		// The filter reads the script as UTF-8 (see globalsHeader).
		args = append(args, "-g", "--encoding=UTF8")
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

// RestoreGlobals implements Engine. The script can hold password hashes, so it goes
// through stdin, and terse messages keep psql from quoting it.
func (e *engine) RestoreGlobals(ctx context.Context, conn ConnInfo, path string) error {
	sql, err := os.ReadFile(path)
	if err != nil {
		return core.InternalError("cannot read globals file %s", path).Wrap(err)
	}
	connArgs, asUser, env, _ := conn.connArgs()
	res, err := e.runner.Run(ctx, exec.RunSpec{
		Name:      "psql",
		AsUser:    asUser,
		Args:      append(append([]string{}, connArgs...), "-v", "ON_ERROR_STOP=1", "-v", "VERBOSITY=terse", "-tAqX", "-d", "postgres"),
		Env:       env,
		Stdin:     string(sql),
		Sensitive: true,
	})
	if err != nil {
		return core.ExecError("adding the roles of the source to %s failed", conn.Redacted()).
			WithDetail("stderr", e.scrubText(conn, strings.TrimSpace(res.Stderr))).Wrap(err)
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
	if !opts.Trusted {
		return e.restoreRestricted(ctx, conn, dumpPath, targetDatabase, opts)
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
	var facts *databaseFacts
	if opts.Create {
		var err error
		if facts, targetDatabase, err = e.createFrom(ctx, conn, opts); err != nil {
			return err
		}
	}
	connArgs, asUser, env, _ := conn.connArgs()
	args := append([]string{}, connArgs...)
	args = append(args, "-j", strconv.Itoa(jobs), "-d", dbArg(targetDatabase))
	// A materialized view is filled as its owner. Row security that also holds for the
	// owner (FORCE) then applies, as it did on the source; without this it is an error.
	args = append(args, "--enable-row-security")
	if opts.Clean {
		args = append(args, "--clean", "--if-exists")
	}
	if opts.NoOwner {
		args = append(args, "--no-owner")
	}
	if opts.NoACL {
		args = append(args, "--no-acl")
	}
	args = append(args, dumpPath)

	open := func() error { return nil }
	if opts.NoACL {
		var err error
		if open, err = e.closeForRestore(ctx, conn, dumpPath, targetDatabase, opts.Replaces); err != nil {
			return err
		}
	}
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
		// Warnings alone leave the exit code at 0. Without an error line in stderr
		// pg_restore was stopped from outside, or its messages are translated.
		if err := newerRelease(stderr, ""); err != nil {
			return err
		}
		return core.ExecError("pg_restore into %s failed", core.QuoteIdent(targetDatabase)).
			WithDetail("stderr", stderr).Wrap(err)
	}
	if facts != nil {
		super := conn.User
		if super == "" {
			super = "postgres"
		}
		if err := e.applyDatabaseFacts(ctx, conn, targetDatabase, core.QuoteIdent(super), facts, opts); err != nil {
			return carryStderr(core.ExecError("applying the settings of %s failed", core.QuoteIdent(targetDatabase)), err).Wrap(err)
		}
	}
	if err := e.disableEventTriggers(ctx, conn, targetDatabase, opts); err != nil {
		return err
	}
	return open()
}

// closeForRestore keeps everyone out of a new database while the superuser restores a
// dump into it without the grants of the source: a function that was closed there is open
// here until the end. What it returns closes those functions and lets everyone in again,
// if they could get in before. The restore itself may have failed, or been stopped, and
// then the database stays closed.
func (e *engine) closeForRestore(ctx context.Context, conn ConnInfo, dumpPath, database, replaces string) (func() error, error) {
	fail := func(err error) error {
		return carryStderr(core.ExecError("setting who may use %s during the import failed", core.QuoteIdent(database)), err).Wrap(err)
	}
	plan, err := e.readPlan(ctx, conn, dumpPath, false)
	if err != nil {
		return nil, err
	}
	end, err := admin.EndSessionsWithoutAccess(database)
	if err != nil {
		return nil, err
	}
	public, err := e.psqlScalar(ctx, conn, database, `SELECT string_agg(a.privilege_type, ', ') FROM pg_database d, aclexplode(coalesce(d.datacl, acldefault('d', d.datdba))) a
 WHERE d.datname = current_database() AND a.grantee = 0`)
	if err != nil {
		return nil, fail(err)
	}
	db := core.QuoteIdent(database)
	if err := e.runScript(ctx, conn, database, []string{"REVOKE ALL ON DATABASE " + db + " FROM PUBLIC", end}, false); err != nil {
		return nil, fail(err)
	}
	again, err := e.openAgain(ctx, conn, replaces)
	if err != nil {
		return nil, fail(err)
	}
	return func() error {
		stmts := []string{openExtensions, again, closeObjects(plan.closed)}
		if public != "" {
			stmts = append(stmts, "GRANT "+public+" ON DATABASE "+db+" TO PUBLIC")
		}
		if err := e.runScript(ctx, conn, database, stmts, true); err != nil {
			return fail(err)
		}
		return nil
	}, nil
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
	if err := e.runScript(ctx, conn, database, []string{strings.Join(stmts, "\n")}, true); err != nil {
		return carryStderr(core.ExecError("granting panel read access on %s failed", core.QuoteIdent(database)), err).Wrap(err)
	}
	return nil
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
// the database: RowCountsByTable, flattened.
func (e *engine) RowCounts(ctx context.Context, conn ConnInfo, database string) (map[string]int64, error) {
	byTable, err := e.RowCountsByTable(ctx, conn, database)
	if err != nil {
		return nil, err
	}
	return flattenRowCounts(byTable), nil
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
	// flattened text parse here would corrupt those identifiers and break parity.
	out, err := e.psqlScalar(ctx, conn, database, tableListSQL)
	if err != nil {
		return nil, err
	}
	listed, err := parseTableList(out)
	if err != nil {
		return nil, err
	}
	return countTables(listed, func(t listedTable) (int64, error) {
		return e.countRows(ctx, conn, database, t)
	})
}

// countRows returns the number of rows stored in one table. psql's \copy reads
// them into /dev/null and reports how many there were ("COPY 42"), so the rows
// never reach this process.
func (e *engine) countRows(ctx context.Context, conn ConnInfo, database string, t listedTable) (int64, error) {
	connArgs, asUser, env, sensitive := conn.connArgs()
	args := append([]string{}, connArgs...)
	// Without -q: the "COPY 42" line is the answer.
	args = append(args, "-v", "ON_ERROR_STOP=1", "-tAX", "-d", dbArg(database), "-c", pinEncodingSQL,
		"-c", "BEGIN READ ONLY", "-c", pinLocalSQL, "-c", rowSecurityOffSQL,
		"-c", `\copy `+copyTarget(t)+" TO '/dev/null' "+copyAsStored, "-c", "COMMIT")
	res, err := e.runner.Run(ctx, exec.RunSpec{
		Name:      "psql",
		AsUser:    asUser,
		Args:      args,
		Env:       env,
		Sensitive: sensitive,
	})
	if err != nil {
		return 0, e.scrub(conn, core.ExecError("counting the rows of %s failed against %s", core.QuoteQualified(t.Schema, t.Name), conn.Redacted()).
			WithDetail("stderr", e.scrubText(conn, res.Stderr)).Wrap(err))
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if tag, ok := strings.CutPrefix(strings.TrimSpace(line), "COPY "); ok {
			if n, perr := strconv.ParseInt(tag, 10, 64); perr == nil {
				return n, nil
			}
		}
	}
	return 0, core.InternalError("malformed row count for %s.%s", t.Schema, t.Name)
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
