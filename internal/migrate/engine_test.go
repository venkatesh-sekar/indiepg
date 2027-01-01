package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// localConn is a peer-auth local connection over the default socket dir.
func localConn() ConnInfo {
	return ConnInfo{Host: "/var/run/postgresql", Port: "5432", Database: "appdb"}
}

// remoteConn is a TCP connection with a password (the secret that must never
// appear in argv or error text).
func remoteConn() ConnInfo {
	return ConnInfo{
		Host:     "db.example.com",
		Port:     "5433",
		User:     "migrator",
		Password: "s3cr3t-pass",
		SSLMode:  "require",
		Database: "appdb",
	}
}

func newEngine() (*engine, *exec.FakeRunner) {
	r := exec.NewFakeRunner()
	return NewEngine(r, core.Discard()).(*engine), r
}

// writingRunner wraps the FakeRunner and runs onRun before each command, so a
// test can play pg_dump's part of writing the output file.
type writingRunner struct {
	*exec.FakeRunner
	onRun func(exec.RunSpec)
}

func (w writingRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if w.onRun != nil {
		w.onRun(spec)
	}
	return w.FakeRunner.Run(ctx, spec)
}

// newDumpingEngine is newEngine whose pg_dump "writes" payload to its -f path.
func newDumpingEngine(t *testing.T, payload []byte) (*engine, *exec.FakeRunner) {
	r := exec.NewFakeRunner()
	r.On("SHOW server_encoding", exec.FakeResponse{Stdout: "UTF8\n"})
	w := writingRunner{FakeRunner: r, onRun: func(spec exec.RunSpec) {
		if spec.Name != "pg_dump" {
			return
		}
		for i, a := range spec.Args {
			if a == "-f" {
				// Like pg_dump: open the existing file and write into it.
				f, err := os.OpenFile(spec.Args[i+1], os.O_WRONLY|os.O_TRUNC, 0)
				require.NoError(t, err)
				_, err = f.Write(payload)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
		}
	}}
	return NewEngine(w, core.Discard()).(*engine), r
}

// ---- ConnInfo unit tests -------------------------------------------------

func TestConnInfo_Local(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"", true},
		{"/var/run/postgresql", true},
		// Loopback is a TCP connection the operator typed (another port, a tunnel,
		// a container): it must keep its -U and PGPASSWORD, so it is NOT local.
		{"127.0.0.1", false},
		{"localhost", false},
		{"::1", false},
		{"db.example.com", false},
		{"10.0.0.9", false},
	}
	for _, c := range cases {
		require.Equalf(t, c.want, ConnInfo{Host: c.host}.Local(), "host=%q", c.host)
	}
}

func TestConnInfo_Redacted_hidesPassword(t *testing.T) {
	r := remoteConn().Redacted()
	require.Equal(t, "migrator@db.example.com:5433/appdb", r)
	require.NotContains(t, r, "s3cr3t-pass")
}

func TestConnInfo_Redacted_localDefaults(t *testing.T) {
	require.Equal(t, "postgres@local:5432/", ConnInfo{}.Redacted())
}

func TestConnInfo_connArgs_local(t *testing.T) {
	args, asUser, env, sensitive := localConn().connArgs()
	require.Equal(t, []string{"-h", "/var/run/postgresql", "-p", "5432"}, args)
	require.Equal(t, "postgres", asUser)
	require.Empty(t, env)
	require.False(t, sensitive)
}

func TestConnInfo_connArgs_localDefaultSocket(t *testing.T) {
	args, asUser, _, _ := ConnInfo{}.connArgs()
	require.Equal(t, []string{"-h", "/var/run/postgresql", "-p", "5432"}, args)
	require.Equal(t, "postgres", asUser)
}

func TestConnInfo_connArgs_remote(t *testing.T) {
	args, asUser, env, sensitive := remoteConn().connArgs()
	require.Equal(t, []string{"-h", "db.example.com", "-p", "5433", "-U", "migrator"}, args)
	require.Equal(t, "", asUser)
	require.Contains(t, env, "PGPASSWORD=s3cr3t-pass")
	require.Contains(t, env, "PGSSLMODE=require")
	require.True(t, sensitive, "remote with password must mark RunSpec Sensitive")
}

func TestConnInfo_connArgs_remoteNoPassword(t *testing.T) {
	c := remoteConn()
	c.Password = ""
	_, _, env, sensitive := c.connArgs()
	require.NotContains(t, strings.Join(env, " "), "PGPASSWORD")
	require.False(t, sensitive)
}

// A remote connection must carry a libpq connect_timeout so a black-holed source
// fails fast on connect instead of wedging a migration worker forever.
func TestConnInfo_connArgs_remoteHasConnectTimeout(t *testing.T) {
	_, _, env, _ := remoteConn().connArgs()
	require.Contains(t, env, "PGCONNECT_TIMEOUT="+strconv.Itoa(remoteConnectTimeoutSecs))
	// Even a passwordless remote (no PGPASSWORD) must still get the timeout.
	c := remoteConn()
	c.Password = ""
	_, _, env, _ = c.connArgs()
	require.Contains(t, env, "PGCONNECT_TIMEOUT="+strconv.Itoa(remoteConnectTimeoutSecs))
}

// Local peer-auth connections have no remote black-hole to guard against and
// must NOT carry a connect_timeout (keeps the socket env clean).
func TestConnInfo_connArgs_localHasNoConnectTimeout(t *testing.T) {
	_, _, env, _ := localConn().connArgs()
	require.NotContains(t, strings.Join(env, " "), "PGCONNECT_TIMEOUT")
}

// A remote source with no explicit sslmode (or the non-committal "prefer" the UI
// sends by default) must be upgraded to "require" so libpq cannot silently
// downgrade to plaintext and leak the source password + dump to a MITM. An
// explicit stronger/weaker mode the caller sets is honored verbatim.
func TestEffectiveRemoteSSLMode(t *testing.T) {
	require.Equal(t, "require", effectiveRemoteSSLMode(""))
	require.Equal(t, "require", effectiveRemoteSSLMode("prefer"))
	require.Equal(t, "require", effectiveRemoteSSLMode("  PREFER "))
	require.Equal(t, "verify-full", effectiveRemoteSSLMode("verify-full"))
	require.Equal(t, "disable", effectiveRemoteSSLMode("disable"), "explicit opt-out is honored")
}

// A remote connection that leaves sslmode blank must still send PGSSLMODE=require
// (encrypt-or-fail), never fall through to libpq's downgradable default.
func TestConnInfo_connArgs_remoteBlankSSLModeRequiresTLS(t *testing.T) {
	c := remoteConn()
	c.SSLMode = ""
	_, _, env, _ := c.connArgs()
	require.Contains(t, env, "PGSSLMODE=require")
}

// ---- Version / psql plumbing --------------------------------------------

func TestVersion_localArgv(t *testing.T) {
	e, r := newEngine()
	r.On("SHOW server_version", exec.FakeResponse{Stdout: "16.2 (Debian)\n"})

	v, err := e.Version(context.Background(), localConn())
	require.NoError(t, err)
	require.Equal(t, "16.2 (Debian)", v)

	call := r.Calls()[0]
	require.Equal(t, "psql", call.Name)
	require.Equal(t, "postgres", call.AsUser, "local psql runs as the postgres OS user")
	require.Empty(t, call.Env)
	require.False(t, call.Sensitive)
	require.Equal(t, []string{
		"-h", "/var/run/postgresql", "-p", "5432",
		"-v", "ON_ERROR_STOP=1", "-tAqX", "-d", "appdb", "-c", pinEncodingSQL, "-c", pinned("SHOW server_version"),
	}, call.Args)
}

func TestVersion_remoteArgvSensitive(t *testing.T) {
	e, r := newEngine()
	r.On("SHOW server_version", exec.FakeResponse{Stdout: "15.6\n"})

	_, err := e.Version(context.Background(), remoteConn())
	require.NoError(t, err)

	call := r.Calls()[0]
	require.Equal(t, "", call.AsUser, "remote runs as the panel user, not postgres")
	require.True(t, call.Sensitive, "PGPASSWORD-bearing spec must be Sensitive")
	require.Contains(t, call.Env, "PGPASSWORD=s3cr3t-pass")
	require.Equal(t, []string{
		"-h", "db.example.com", "-p", "5433", "-U", "migrator",
		"-v", "ON_ERROR_STOP=1", "-tAqX", "-d", "appdb", "-c", pinEncodingSQL, "-c", pinned("SHOW server_version"),
	}, call.Args)
}

func TestPsql_errorScrubsPasswordInStderr(t *testing.T) {
	e, r := newEngine()
	// Simulate a tool echoing the password back in its stderr.
	r.On("SHOW server_version", exec.FakeResponse{
		Stderr:   "FATAL: auth failed for password s3cr3t-pass",
		ExitCode: 1,
		Err:      core.ExecError("boom"),
	})
	_, err := e.Version(context.Background(), remoteConn())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "s3cr3t-pass", "password must be scrubbed from error text")
	ce, ok := core.AsError(err)
	require.True(t, ok)
	require.Equal(t, core.CodeExec, ce.Code)
}

// ---- ListDatabases parsing ----------------------------------------------

func TestListDatabases_parses(t *testing.T) {
	e, r := newEngine()
	r.On("pg_database_size", exec.FakeResponse{
		Stdout: `[{"Name":" sales|2025\ntwo ","SizeBytes":10485760,"SizePretty":"10 MB"},` +
			`{"Name":"shop","SizeBytes":2048,"SizePretty":"2048 bytes"}]` + "\n",
	})
	dbs, err := e.ListDatabases(context.Background(), localConn())
	require.NoError(t, err)
	require.Equal(t, []DatabaseSize{
		{Name: " sales|2025\ntwo ", SizeBytes: 10485760, SizePretty: "10 MB"},
		{Name: "shop", SizeBytes: 2048, SizePretty: "2048 bytes"},
	}, dbs)
	// Verify it queries the maintenance database, not conn.Database.
	require.Contains(t, strings.Join(r.Calls()[0].Args, " "), "-d postgres")
}

func TestServerRoles_parsesJSON(t *testing.T) {
	e, r := newEngine()
	r.On("pg_roles", exec.FakeResponse{Stdout: `{"tablespaces": ["pg_default"], "roles": {"odd|name\nx": {"admin": true, "owns": null, "uses": ["a"], "comment": null}}}` + "\n"})
	s, err := e.ServerRoles(context.Background(), localConn())
	require.NoError(t, err)
	require.Equal(t, ServerRoles{Tablespaces: []string{"pg_default"}, Roles: map[string]roleUse{"odd|name\nx": {Admin: true, Databases: []string{"a"}}}}, s)

	r.On("pg_roles", exec.FakeResponse{Stdout: "not json"})
	_, err = e.ServerRoles(context.Background(), localConn())
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

func TestListDatabases_empty(t *testing.T) {
	e, r := newEngine()
	r.On("pg_database_size", exec.FakeResponse{Stdout: "[]\n"})
	dbs, err := e.ListDatabases(context.Background(), localConn())
	require.NoError(t, err)
	require.Empty(t, dbs)
}

func TestListDatabases_malformed(t *testing.T) {
	e, r := newEngine()
	r.On("pg_database_size", exec.FakeResponse{Stdout: `[{"Name":"appdb","SizeBytes":"x"}]` + "\n"})
	_, err := e.ListDatabases(context.Background(), localConn())
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

// The cluster-migration loop is the sole consumer of ListDatabases, and the
// `postgres` maintenance DB must never enter it: in overwrite mode DropDatabase
// connects to -d postgres and "cannot drop the currently open database", and in
// non-overwrite mode the restore's CREATE DATABASE postgres collides with the
// target's own maintenance DB — either way the cluster move aborts partway.
// Roles/grants are carried by globals, so the maintenance DB holds no user data
// worth moving. Filtering is SQL-side, so assert the query excludes it (the
// quoted literal is unambiguous — the -d postgres connection arg is unquoted).
func TestListDatabases_excludesPostgresMaintenanceDB(t *testing.T) {
	e, r := newEngine()
	r.On("pg_database_size", exec.FakeResponse{Stdout: "[]\n"})
	_, err := e.ListDatabases(context.Background(), localConn())
	require.NoError(t, err)
	query := strings.Join(r.Calls()[0].Args, " ")
	require.Contains(t, query, "NOT IN", "postgres must be excluded via a NOT IN list")
	require.Contains(t, query, "'postgres'", "the postgres maintenance DB must be excluded from a cluster move")
}

// ---- DatabaseExists / DatabaseNonEmpty ----------------------------------

func TestDatabaseExists(t *testing.T) {
	e, r := newEngine()
	r.On("FROM pg_database WHERE datname", exec.FakeResponse{Stdout: "1\n"})
	ok, err := e.DatabaseExists(context.Background(), localConn(), "appdb")
	require.NoError(t, err)
	require.True(t, ok)

	r.Reset()
	r.On("FROM pg_database WHERE datname", exec.FakeResponse{Stdout: "\n"})
	ok, err = e.DatabaseExists(context.Background(), localConn(), "appdb")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestDatabaseExists_invalidName(t *testing.T) {
	e, _ := newEngine()
	_, err := e.DatabaseExists(context.Background(), localConn(), "bad\nname")
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

// Existing source names are catalog names: "my-app", "user", "order" are legal
// and must work (quoted), not be rejected by the create-name identifier rule.
func TestEngine_acceptsCatalogNames(t *testing.T) {
	for _, name := range []string{"my-app", "user", "order", "Mixed Case"} {
		e, r := newEngine()
		r.On("FROM pg_database WHERE datname", exec.FakeResponse{Stdout: "1\n"})
		ok, err := e.DatabaseExists(context.Background(), localConn(), name)
		require.NoError(t, err, name)
		require.True(t, ok)
		require.NoError(t, e.DropDatabase(context.Background(), localConn(), name), name)
		require.Contains(t, cArg(r.Calls()[1]), core.QuoteIdent(name))
	}
}

// libpq parses a -d value containing "=" as a connection string; such a name
// must be passed as dbname='...' so it names the database instead.
func TestDbArg_connStringLookalikes(t *testing.T) {
	require.Equal(t, "appdb", dbArg("appdb"))
	require.Equal(t, "my-app", dbArg("my-app"))
	require.Equal(t, `dbname='host=evil sslmode=disable'`, dbArg("host=evil sslmode=disable"))
	require.Equal(t, `dbname='postgres://x'`, dbArg("postgres://x"))
	require.Equal(t, `dbname='a=\'b\\'`, dbArg(`a='b\`))
}

func TestDatabaseNonEmpty_true(t *testing.T) {
	e, r := newEngine()
	r.On("FROM pg_database WHERE datname", exec.FakeResponse{Stdout: "1\n"})
	r.On("information_schema.tables", exec.FakeResponse{Stdout: "3\n"})
	ne, err := e.DatabaseNonEmpty(context.Background(), localConn(), "appdb")
	require.NoError(t, err)
	require.True(t, ne)
}

func TestDatabaseNonEmpty_existsButEmpty(t *testing.T) {
	e, r := newEngine()
	r.On("FROM pg_database WHERE datname", exec.FakeResponse{Stdout: "1\n"})
	r.On("information_schema.tables", exec.FakeResponse{Stdout: "0\n"})
	ne, err := e.DatabaseNonEmpty(context.Background(), localConn(), "appdb")
	require.NoError(t, err)
	require.False(t, ne)
}

func TestDatabaseNonEmpty_absentIsEmpty(t *testing.T) {
	e, r := newEngine()
	r.On("FROM pg_database WHERE datname", exec.FakeResponse{Stdout: "\n"})
	ne, err := e.DatabaseNonEmpty(context.Background(), localConn(), "appdb")
	require.NoError(t, err)
	require.False(t, ne)
	require.Equal(t, 1, r.CallCount(), "must not query tables when the database is absent")
}

// ---- CreateDatabase / DropDatabase --------------------------------------

func TestCreateDatabase_withOwner(t *testing.T) {
	e, r := newEngine()
	require.NoError(t, e.CreateDatabase(context.Background(), localConn(), "appdb", "appowner"))
	sql := lastCArg(t, r)
	require.Equal(t, `CREATE DATABASE "appdb" OWNER "appowner"`, sql)
}

func TestCreateDatabase_noOwner(t *testing.T) {
	e, r := newEngine()
	require.NoError(t, e.CreateDatabase(context.Background(), localConn(), "appdb", ""))
	require.Equal(t, `CREATE DATABASE "appdb"`, lastCArg(t, r))
}

func TestCreateDatabase_invalidName(t *testing.T) {
	e, _ := newEngine()
	err := e.CreateDatabase(context.Background(), localConn(), "bad\x00name", "")
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

func TestDropDatabase_forceDropsInOneStatement(t *testing.T) {
	e, r := newEngine()
	require.NoError(t, e.DropDatabase(context.Background(), localConn(), "appdb"))
	require.Equal(t, 1, r.CallCount(), "terminate and drop are one step, so a reconnecting client cannot slip in")
	require.Equal(t, `DROP DATABASE IF EXISTS "appdb" WITH (FORCE)`, cArg(r.Calls()[0]))
}

// ---- Dump ---------------------------------------------------------------

func TestDump_argvAndChecksum(t *testing.T) {
	payload := []byte("PGDMP fake custom dump bytes")
	e, r := newDumpingEngine(t, payload)
	dir := t.TempDir()
	out := filepath.Join(dir, "dump.bin")

	info, err := e.Dump(context.Background(), remoteConn(), "appdb", out, DumpOpts{CompressionLevel: 9, ExcludeTables: []string{"audit_log"}})
	require.NoError(t, err)
	require.Equal(t, out, info.Path)
	require.Equal(t, "appdb", info.Database)
	require.Equal(t, "custom", info.Format)
	require.Equal(t, int64(len(payload)), info.SizeBytes)

	want := sha256.Sum256(payload)
	require.Equal(t, hex.EncodeToString(want[:]), info.Checksum)

	call := r.Calls()[1]
	require.Equal(t, "pg_dump", call.Name)
	require.True(t, call.Sensitive)
	require.Equal(t, []string{
		"-h", "db.example.com", "-p", "5433", "-U", "migrator",
		"-Fc", "-Z", "9", "--encoding=UTF8",
		"--exclude-table", "audit_log",
		"-d", "appdb", "-f", out,
	}, call.Args)
}

func TestDump_defaultCompression(t *testing.T) {
	e, r := newDumpingEngine(t, []byte("x"))
	out := filepath.Join(t.TempDir(), "dump.bin")

	_, err := e.Dump(context.Background(), localConn(), "appdb", out, DumpOpts{})
	require.NoError(t, err)
	require.Contains(t, strings.Join(r.Calls()[1].Args, " "), "-Z 6")
}

// The dump file exists, owner-only, BEFORE pg_dump runs: pg_dump keeps an
// existing file's mode, so the plaintext dump is never world-readable.
func TestDump_outputFileIsPrivateBeforeDumpRuns(t *testing.T) {
	out := filepath.Join(t.TempDir(), "dump.bin")
	r := exec.NewFakeRunner()
	var modeAtRun os.FileMode
	w := writingRunner{FakeRunner: r, onRun: func(spec exec.RunSpec) {
		if spec.Name != "pg_dump" {
			return
		}
		st, err := os.Stat(out)
		require.NoError(t, err, "the output file must exist before pg_dump starts")
		modeAtRun = st.Mode().Perm()
	}}
	e := NewEngine(w, core.Discard()).(*engine)
	_, err := e.Dump(context.Background(), remoteConn(), "appdb", out, DumpOpts{})
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), modeAtRun)
}

func TestDump_snapshotArg(t *testing.T) {
	e, r := newDumpingEngine(t, []byte("x"))
	out := filepath.Join(t.TempDir(), "dump.bin")
	_, err := e.Dump(context.Background(), remoteConn(), "appdb", out, DumpOpts{Snapshot: "00000003-0000001B-1"})
	require.NoError(t, err)
	require.Contains(t, r.Calls()[1].Args, "--snapshot=00000003-0000001B-1")
}

// pg_dump runs Sensitive (PGPASSWORD), so the runner drops its stderr; the
// engine must attach it, password-scrubbed, so a failure says WHY.
func TestDump_failureCarriesScrubbedStderr(t *testing.T) {
	e, r := newEngine()
	r.On("pg_dump", exec.FakeResponse{
		Stderr:   "pg_dump: error: server version: 17.2; pg_dump version: 16.4\npg_dump: detail: password s3cr3t-pass",
		ExitCode: 1, Err: core.ExecError("exit status 1"),
	})
	_, err := e.Dump(context.Background(), remoteConn(), "appdb", filepath.Join(t.TempDir(), "d.bin"), DumpOpts{})
	require.Error(t, err)
	pe, ok := core.AsError(err)
	require.True(t, ok)
	stderr, _ := pe.Details["stderr"].(string)
	require.Contains(t, stderr, "server version: 17.2")
	require.NotContains(t, stderr, "s3cr3t-pass")
	require.Contains(t, stderr, "[redacted]")
}

func TestDump_runnerFailureScrubs(t *testing.T) {
	e, r := newEngine()
	r.On("pg_dump", exec.FakeResponse{Stderr: "auth failed s3cr3t-pass", ExitCode: 1, Err: core.ExecError("boom")})
	_, err := e.Dump(context.Background(), remoteConn(), "appdb", filepath.Join(t.TempDir(), "d.bin"), DumpOpts{})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "s3cr3t-pass")
	require.Contains(t, err.Error(), "migrator@db.example.com:5433/appdb")
}

// ---- DumpGlobals --------------------------------------------------------

func TestDumpGlobals_argv(t *testing.T) {
	e, r := newEngine()
	out := filepath.Join(t.TempDir(), "globals.sql")
	_, err := e.DumpGlobals(context.Background(), localConn(), out)
	require.NoError(t, err)
	call := r.Calls()[0]
	require.Equal(t, "pg_dumpall", call.Name)
	require.Equal(t, "postgres", call.AsUser)
	require.Equal(t, []string{"-h", "/var/run/postgresql", "-p", "5432", "-g", "--encoding=UTF8", "-f", out}, call.Args)
}

// A non-superuser source (managed Postgres) cannot read pg_authid: the dump is
// retried with --no-role-passwords and the result says so.
func TestDumpGlobals_fallsBackWithoutRolePasswords(t *testing.T) {
	e, r := newEngine()
	r.On("pg_dumpall -h db.example.com -p 5433 -U migrator -g --encoding=UTF8 -f", exec.FakeResponse{
		Stderr:   "pg_dumpall: error: query failed: ERROR:  permission denied for table pg_authid",
		ExitCode: 1, Err: core.ExecError("exit status 1"),
	})
	out := filepath.Join(t.TempDir(), "globals.sql")
	gd, err := e.DumpGlobals(context.Background(), remoteConn(), out)
	require.NoError(t, err)
	require.True(t, gd.NoRolePasswords)
	require.Equal(t, 2, r.CallCount())
	require.Contains(t, r.Calls()[1].Args, "--no-role-passwords")
	st, err := os.Stat(out)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), st.Mode().Perm(), "role password hashes stay owner-only")
}

func TestDumpGlobals_otherFailureCarriesStderr(t *testing.T) {
	e, r := newEngine()
	r.On("pg_dumpall", exec.FakeResponse{
		Stderr: "pg_dumpall: error: connection refused", ExitCode: 1, Err: core.ExecError("exit status 1"),
	})
	_, err := e.DumpGlobals(context.Background(), remoteConn(), filepath.Join(t.TempDir(), "g.sql"))
	require.Error(t, err)
	require.Equal(t, 1, r.CallCount(), "only the pg_authid refusal is retried")
	pe, _ := core.AsError(err)
	require.Contains(t, pe.Details["stderr"], "connection refused")
}

// ---- ownership / rename ---------------------------------------------------

func TestReassignRestoredObjects_runsOneServerSideBlock(t *testing.T) {
	e, r := newEngine()
	r.On(privilegedRoleList, exec.FakeResponse{Stdout: `["boss"]`})
	require.NoError(t, e.ReassignRestoredObjects(context.Background(), localConn(), "my-app", "o'wner"))
	require.Equal(t, 2, r.CallCount(), "after the lookup every ALTER runs inside one call")
	block := cArg(r.Calls()[1])
	require.True(t, strings.HasPrefix(block, "DO $indiepg_reassign$"))
	require.Contains(t, block, "'pg_catalog', true", "search_path is pinned inside the block")
	require.Contains(t, block, "'o''wner'", "the owner reaches SQL only as an escaped literal fed to format(%I)")
	require.Contains(t, block, "'postgres'", "a local connection's objects belong to the postgres peer role")
	require.Contains(t, block, "deptype = 'e'", "extension members keep their owner")
	require.Contains(t, r.Calls()[1].Args, "my-app")
}

// What a superuser owns runs with a superuser's rights for whoever calls it.
func TestReassignRestoredObjects_noCodeForAPrivilegedOwner(t *testing.T) {
	for _, owner := range []string{"boss", "postgres"} {
		for _, code := range []string{"t", "f"} {
			e, r := newEngine()
			r.On(privilegedRoleList, exec.FakeResponse{Stdout: `["boss"]`})
			r.On(importedCode, exec.FakeResponse{Stdout: code})
			require.NoError(t, e.ReassignRestoredObjects(context.Background(), localConn(), "appdb", owner))
			last := cArg(r.Calls()[r.CallCount()-1])
			switch {
			case code == "t":
				require.Contains(t, last, "'pg_database_owner'")
				require.NotContains(t, last, "'boss'")
			case owner == "postgres":
				require.NotContains(t, last, "$indiepg_reassign$", "it owns everything already")
			default:
				require.Contains(t, last, "'boss'")
			}
		}
	}
}

func TestReassignRestoredObjects_remoteUsesTheConnectingRole(t *testing.T) {
	e, r := newEngine()
	conn := remoteConn()
	conn.User = "migrator"
	r.On(privilegedRoleList, exec.FakeResponse{Stdout: "[]"})
	require.NoError(t, e.ReassignRestoredObjects(context.Background(), conn, "appdb", "app"))
	require.Contains(t, cArg(r.Calls()[1]), "'migrator'")
}

func TestReassignRestoredObjects_failureIsReported(t *testing.T) {
	e, r := newEngine()
	r.On(privilegedRoleList, exec.FakeResponse{Stdout: "[]"})
	r.On("$indiepg_reassign$", exec.FakeResponse{ExitCode: 1, Err: core.ExecError("exit status 1"), Stderr: "ERROR: boom"})
	err := e.ReassignRestoredObjects(context.Background(), localConn(), "appdb", "app")
	require.Error(t, err)
	require.Contains(t, err.Error(), "handing restored objects")
}

func TestDatabaseIdentity(t *testing.T) {
	e, r := newEngine()
	r.On("datconnlimit <> -2", exec.FakeResponse{Stdout: `{"oid" : 16402, "valid" : false}` + "\n"})
	id, err := e.DatabaseIdentity(context.Background(), localConn(), "my-app")
	require.NoError(t, err)
	require.Equal(t, DBIdentity{Exists: true, OID: 16402, Valid: false}, id)
	require.Contains(t, cArg(r.Calls()[0]), "datname = 'my-app'")
	require.Contains(t, cArg(r.Calls()[0]), "oid::bigint", "json renders a bare oid as a string")

	e, r = newEngine()
	r.On("datconnlimit <> -2", exec.FakeResponse{Stdout: "\n"})
	id, err = e.DatabaseIdentity(context.Background(), localConn(), "gone")
	require.NoError(t, err)
	require.False(t, id.Exists)

	e, r = newEngine()
	r.On("datconnlimit <> -2", exec.FakeResponse{Stdout: "garbage\n"})
	_, err = e.DatabaseIdentity(context.Background(), localConn(), "x")
	require.Error(t, err)

	_, err = e.DatabaseIdentity(context.Background(), localConn(), "bad\x00name")
	require.Error(t, err)
}

func TestRenameDatabase_refusesConnectionsForTheRename(t *testing.T) {
	e, r := newEngine()
	r.On("SELECT datallowconn", exec.FakeResponse{Stdout: "t\n"})
	require.NoError(t, e.RenameDatabase(context.Background(), localConn(), "my-app", "indiepg_replaced_x"))
	var got []string
	for _, c := range r.Calls() {
		got = append(got, cArg(c))
	}
	require.Equal(t, []string{
		pinned(`SELECT datallowconn FROM pg_catalog.pg_database WHERE datname = 'my-app'`),
		`ALTER DATABASE "my-app" ALLOW_CONNECTIONS false`,
		pinned(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'my-app' AND pid <> pg_backend_pid()`),
		`ALTER DATABASE "my-app" RENAME TO "indiepg_replaced_x"`,
		`ALTER DATABASE "indiepg_replaced_x" ALLOW_CONNECTIONS true`,
	}, got)
}

func TestRenameDatabase_failedRenameAllowsConnectionsAgain(t *testing.T) {
	e, r := newEngine()
	r.On("SELECT datallowconn", exec.FakeResponse{Stdout: "t\n"})
	r.On("RENAME TO", exec.FakeResponse{ExitCode: 1, Err: core.ExecError("exit status 1"), Stderr: "ERROR: being accessed by other users"})
	require.Error(t, e.RenameDatabase(context.Background(), localConn(), "my-app", "indiepg_replaced_x"))
	last := r.Calls()[r.CallCount()-1]
	require.Equal(t, `ALTER DATABASE "my-app" ALLOW_CONNECTIONS true`, cArg(last), "the original accepts connections again")
}

// Closing the database can work although its answer is lost.
func TestRenameDatabase_lostAnswerAllowsConnectionsAgain(t *testing.T) {
	e, r := newEngine()
	r.On("SELECT datallowconn", exec.FakeResponse{Stdout: "t\n"})
	r.On("ALLOW_CONNECTIONS false", exec.FakeResponse{ExitCode: 2, Err: core.ExecError("exit status 2"), Stderr: "server closed the connection unexpectedly"})
	require.Error(t, e.RenameDatabase(context.Background(), localConn(), "my-app", "indiepg_replaced_x"))
	last := r.Calls()[r.CallCount()-1]
	require.Equal(t, `ALTER DATABASE "my-app" ALLOW_CONNECTIONS true`, cArg(last))
}

func TestRenameDatabase_keepsDisallowedConnectionsDisallowed(t *testing.T) {
	e, r := newEngine()
	r.On("SELECT datallowconn", exec.FakeResponse{Stdout: "f\n"})
	require.NoError(t, e.RenameDatabase(context.Background(), localConn(), "a", "b"))
	for _, c := range r.Calls() {
		require.NotContains(t, cArg(c), "ALLOW_CONNECTIONS")
	}
}

func TestRenameDatabase_missingDatabase(t *testing.T) {
	e, r := newEngine()
	r.On("SELECT datallowconn", exec.FakeResponse{Stdout: "\n"})
	err := e.RenameDatabase(context.Background(), localConn(), "gone", "b")
	require.Equal(t, core.CodeNotFound, core.CodeOf(err))
	require.Equal(t, 1, r.CallCount())
}

func TestDatabaseOwner_decodesJSON(t *testing.T) {
	e, r := newEngine()
	r.On("pg_get_userbyid(datdba)", exec.FakeResponse{Stdout: `"App Role"` + "\n"})
	owner, err := e.DatabaseOwner(context.Background(), localConn(), "appdb")
	require.NoError(t, err)
	require.Equal(t, "App Role", owner)
}

// ---- RestoreGlobals -----------------------------------------------------

func TestRestoreGlobals_localArgvAndStdin(t *testing.T) {
	e, r := newEngine()
	path := filepath.Join(t.TempDir(), "globals.sql")
	require.NoError(t, os.WriteFile(path, []byte("CREATE ROLE app;"), 0o600))

	require.NoError(t, e.RestoreGlobals(context.Background(), localConn(), path))
	call := r.Calls()[0]
	require.Equal(t, "psql", call.Name)
	require.Equal(t, "postgres", call.AsUser, "local globals replay runs as the postgres OS user (peer auth)")
	require.Equal(t, []string{"-h", "/var/run/postgresql", "-p", "5432", "-v", "ON_ERROR_STOP=1", "-v", "VERBOSITY=terse", "-tAqX", "-d", "postgres"}, call.Args)
	require.Equal(t, "CREATE ROLE app;", call.Stdin, "the globals SQL is piped via stdin")
	require.True(t, call.Sensitive, "the script can hold password hashes")
}

func TestRestoreGlobals_remoteIsSensitive(t *testing.T) {
	e, r := newEngine()
	path := filepath.Join(t.TempDir(), "globals.sql")
	require.NoError(t, os.WriteFile(path, []byte("CREATE ROLE app;"), 0o600))

	require.NoError(t, e.RestoreGlobals(context.Background(), remoteConn(), path))
	call := r.Calls()[0]
	require.True(t, call.Sensitive, "a remote command carrying PGPASSWORD must be Sensitive")
	require.Contains(t, call.Env, "PGPASSWORD=s3cr3t-pass")
}

func TestRestoreGlobals_realErrorIsFatal(t *testing.T) {
	e, r := newEngine()
	path := filepath.Join(t.TempDir(), "globals.sql")
	require.NoError(t, os.WriteFile(path, []byte("CREATE ROLE app;"), 0o600))
	r.On("psql", exec.FakeResponse{
		Stderr:   "psql:globals.sql:1: error: syntax error at or near \"CRATE\"",
		ExitCode: 1,
		Err:      core.ExecError("exit status 1"),
	})
	err := e.RestoreGlobals(context.Background(), localConn(), path)
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
}

func TestRestoreGlobals_missingFile(t *testing.T) {
	e, _ := newEngine()
	err := e.RestoreGlobals(context.Background(), localConn(), filepath.Join(t.TempDir(), "nope.sql"))
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

// ---- Restore: warning vs fatal classification ---------------------------

func TestRestore_argvWithClean(t *testing.T) {
	e, r := newEngine()
	dump := filepath.Join(t.TempDir(), "d.bin")
	require.NoError(t, e.Restore(context.Background(), localConn(), dump, "appdb",
		RestoreOpts{Trusted: true, Jobs: 8, Clean: true, NoOwner: true, NoACL: true}))
	var call exec.RunSpec
	for _, c := range r.Calls() {
		if c.Name == "pg_restore" && slices.Contains(c.Args, "-d") {
			call = c
		}
	}
	require.Equal(t, []string{
		"-h", "/var/run/postgresql", "-p", "5432",
		"-j", "8", "-d", "appdb", "--enable-row-security",
		"--clean", "--if-exists", "--no-owner", "--no-acl",
		dump,
	}, call.Args)
}

func TestRestore_defaultJobs(t *testing.T) {
	e, r := newEngine()
	dump := filepath.Join(t.TempDir(), "d.bin")
	require.NoError(t, e.Restore(context.Background(), localConn(), dump, "appdb", RestoreOpts{Trusted: true}))
	require.Contains(t, strings.Join(r.Calls()[0].Args, " "), "-j 4")
	require.NotContains(t, r.Calls()[0].Args, "--no-acl", "cluster-style restores keep archived ACLs unless explicitly disabled")
}

func TestRestore_warningsAreNotFatal(t *testing.T) {
	e, r := newEngine()
	r.On("pg_restore", exec.FakeResponse{Stderr: "WARNING: no privileges could be revoked"})
	require.NoError(t, e.Restore(context.Background(), localConn(), "/tmp/d.bin", "appdb", RestoreOpts{Trusted: true}))
}

// An incomplete restore is a failure whatever pg_restore could still say about it.
func TestRestore_everyNonZeroExitIsFatal(t *testing.T) {
	for name, stderr := range map[string]string{
		"stopped from outside": "",
		"only a warning":       "WARNING: no privileges could be revoked",
		"translated messages":  "pg_restore: Fehler: Fehler in Phase PROCESSING TOC",
	} {
		t.Run(name, func(t *testing.T) {
			e, r := newEngine()
			r.On("pg_restore", exec.FakeResponse{Stderr: stderr, ExitCode: 1, Err: core.ExecError("exit status 1")})
			require.Error(t, e.Restore(context.Background(), localConn(), "/tmp/d.bin", "appdb", RestoreOpts{Trusted: true}))
		})
	}
}

func TestRestore_realErrorIsFatal(t *testing.T) {
	e, r := newEngine()
	r.On("pg_restore", exec.FakeResponse{
		Stderr:   "pg_restore: error: could not execute query: relation already exists",
		ExitCode: 1,
		Err:      core.ExecError("exit status 1"),
	})
	err := e.Restore(context.Background(), localConn(), "/tmp/d.bin", "appdb", RestoreOpts{Trusted: true})
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
}

func TestRestore_fatalLineIsFatal(t *testing.T) {
	e, r := newEngine()
	r.On("pg_restore", exec.FakeResponse{
		Stderr:   "pg_restore: [archiver] fatal: corrupt archive",
		ExitCode: 1,
		Err:      core.ExecError("exit status 1"),
	})
	err := e.Restore(context.Background(), localConn(), "/tmp/d.bin", "appdb", RestoreOpts{Trusted: true})
	require.Error(t, err)
}

func TestRestore_passwordScrubbedFromFatal(t *testing.T) {
	e, r := newEngine()
	r.On("pg_restore", exec.FakeResponse{
		Stderr:   "pg_restore: error: connection failed: password=s3cr3t-pass rejected",
		ExitCode: 1,
		Err:      core.ExecError("exit status 1"),
	})
	err := e.Restore(context.Background(), remoteConn(), "/tmp/d.bin", "appdb", RestoreOpts{Trusted: true})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "s3cr3t-pass")
}

func TestGrantPanelReadAccess_grantsOnlyReadPrivileges(t *testing.T) {
	e, r := newEngine()
	require.NoError(t, e.GrantPanelReadAccess(context.Background(), localConn(), "appdb"))

	call := r.Calls()[0]
	require.Equal(t, "psql", call.Name)
	require.Equal(t, "postgres", call.AsUser)
	require.Contains(t, call.Args, "-d")
	require.Contains(t, call.Args, "appdb")

	sql := call.Stdin
	require.Contains(t, sql, "GRANT CONNECT ON DATABASE")
	require.Contains(t, sql, "GRANT USAGE ON SCHEMA")
	require.Contains(t, sql, "GRANT SELECT ON")
	require.NotContains(t, sql, "INSERT")
	require.NotContains(t, sql, "UPDATE")
	require.NotContains(t, sql, "DELETE")
	require.NotContains(t, sql, "OWNER")
}

// A restored database keeps creating tables after the import. Granting on the
// existing tables only covers the objects that exist at that instant, so the
// engine must run the panel's one shared builder (admin.PanelReadAccess), which
// also sets creator default privileges.
func TestGrantPanelReadAccess_coversFutureObjects(t *testing.T) {
	e, r := newEngine()
	require.NoError(t, e.GrantPanelReadAccess(context.Background(), localConn(), "appdb"))

	sql := r.Calls()[0].Stdin
	// Same builder as the panel's own database-creating paths: one definition.
	want, err := admin.PanelReadAccess("appdb", "indiepg_readonly")
	require.NoError(t, err)
	require.Contains(t, sql, strings.Join(want, "\n"))
	require.Contains(t, sql, "SET default_transaction_read_only = off", "a read-only database gets the grants as well")
	require.Contains(t, sql, "ALTER DEFAULT PRIVILEGES FOR ROLE")
	// A --no-owner restore leaves everything owned by postgres: always a creator.
	require.Contains(t, sql, "ARRAY['postgres']")
}

func TestGrantPanelReadAccess_rejectsBadDatabaseName(t *testing.T) {
	e, r := newEngine()
	err := e.GrantPanelReadAccess(context.Background(), localConn(), "bad\nname")
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Empty(t, r.Calls())
}

// ---- RowCounts ----------------------------------------------------------

func TestRowCounts_parses(t *testing.T) {
	e, r := newEngine()
	// The table listing now comes back as JSON (not pipe-delimited text) so
	// identifiers are decoded exactly; see RowCountsByTable.
	r.On("pg_catalog.pg_inherits", exec.FakeResponse{
		Stdout: `[{"oid":1,"schema":"public","name":"users","column":"id"},{"oid":2,"schema":"public","name":"orders","column":"id"},{"oid":3,"schema":"shop","name":"items","column":""}]` + "\n",
	})
	r.On(`\copy "public"."users" ("id") TO`, exec.FakeResponse{Stdout: "BEGIN\nSET\nCOPY 42\nCOMMIT\n"})
	r.On(`\copy "public"."orders" ("id") TO`, exec.FakeResponse{Stdout: "BEGIN\nSET\nCOPY 7\nCOMMIT\n"})
	r.On(`\copy "shop"."items" TO`, exec.FakeResponse{Stdout: "BEGIN\nSET\nCOPY 0\nCOMMIT\n"})

	counts, err := e.RowCounts(context.Background(), localConn(), "appdb")
	require.NoError(t, err)
	require.Equal(t, map[string]int64{
		"public.users":  42,
		"public.orders": 7,
		"shop.items":    0,
	}, counts)
}

func TestRowCounts_emptyDatabase(t *testing.T) {
	e, r := newEngine()
	r.On("pg_catalog.pg_inherits", exec.FakeResponse{Stdout: "[]\n"})
	counts, err := e.RowCounts(context.Background(), localConn(), "appdb")
	require.NoError(t, err)
	require.Empty(t, counts)
}

func TestRowCounts_malformedCount(t *testing.T) {
	e, r := newEngine()
	r.On("pg_catalog.pg_inherits", exec.FakeResponse{Stdout: `[{"oid":1,"schema":"public","name":"users"}]` + "\n"})
	r.On(`\copy "public"."users" TO`, exec.FakeResponse{Stdout: "BEGIN\nSET\nCOMMIT\n"})
	_, err := e.RowCounts(context.Background(), localConn(), "appdb")
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

// ---- helpers ------------------------------------------------------------

// cArg returns the first statement of a psql RunSpec after the encoding pin.
func cArg(spec exec.RunSpec) string {
	for i, a := range spec.Args {
		if a == "-c" && i+1 < len(spec.Args) && spec.Args[i+1] != pinEncodingSQL {
			return spec.Args[i+1]
		}
	}
	return ""
}

// lastCArg returns the -c SQL from the most recent call.
func lastCArg(t *testing.T, r *exec.FakeRunner) string {
	t.Helper()
	calls := r.Calls()
	require.NotEmpty(t, calls)
	return cArg(calls[len(calls)-1])
}

// TestRestore_sanitizesEchoedCommandDDL pins finding #3: on a failed restore,
// pg_restore echoes the offending DDL after a "Command was:" line, and that DDL can
// embed secrets (here a password inside a function body). The stripped detail must
// drop the DDL body while preserving the actionable diagnostic, and the run must be
// marked Sensitive so even a LOCAL (passwordless) restore keeps the argv/stderr tail
// out of the runner's own error and logs.
func TestRestore_sanitizesEchoedCommandDDL(t *testing.T) {
	e, r := newEngine()
	r.On("pg_restore", exec.FakeResponse{
		Stderr: "pg_restore: error: could not execute query: ERROR:  syntax error at or near \"x\"\n" +
			"Command was: CREATE FUNCTION secret() RETURNS void AS $$\n" +
			"  PERFORM dblink('host=db password=SUPERSECRET');\n" +
			"$$ LANGUAGE plpgsql;",
		ExitCode: 1,
		Err:      core.ExecError("exit status 1"),
	})
	err := e.Restore(context.Background(), localConn(), "/tmp/d.bin", "appdb", RestoreOpts{Trusted: true})
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))

	var ce *core.Error
	require.ErrorAs(t, err, &ce)
	stderr, _ := ce.Details["stderr"].(string)
	// The echoed DDL body — and any secret embedded in it — is stripped from the detail
	// that flows into logs / migration history / the API.
	require.NotContains(t, stderr, "SUPERSECRET")
	require.NotContains(t, stderr, "CREATE FUNCTION secret")
	require.NotContains(t, stderr, "dblink")
	require.Contains(t, stderr, "Command was: [redacted]")
	// The diagnostic reason survives so the failure is still actionable.
	require.Contains(t, stderr, "syntax error")

	// pg_restore is ALWAYS Sensitive, even for a local, passwordless restore.
	require.True(t, r.Calls()[0].Sensitive, "pg_restore must run Sensitive so its echoed DDL never leaks")
}

// TestSanitizeRestoreStderr covers the helper directly: a multi-line DDL body after
// "Command was:" is dropped up to the next pg_restore diagnostic, and ordinary
// diagnostics pass through unchanged.
func TestSanitizeRestoreStderr(t *testing.T) {
	in := "pg_restore: error: could not execute query: ERROR:  boom\n" +
		"Command was: CREATE FUNCTION f() AS $$ secret-body\nmore-secret $$;\n" +
		"pg_restore: warning: errors ignored on restore: 1"
	out := SanitizeRestoreStderr(in)
	require.NotContains(t, out, "secret-body")
	require.NotContains(t, out, "more-secret")
	require.Contains(t, out, "Command was: [redacted]")
	require.Contains(t, out, "ERROR:  boom")
	require.Contains(t, out, "errors ignored on restore: 1", "later diagnostics survive the strip")

	// No "Command was:" line: returned unchanged (trimmed).
	plain := "pg_restore: error: connection refused"
	require.Equal(t, plain, SanitizeRestoreStderr(plain))
}

// TestRowCountsByTable_preservesTrickyIdentifiers pins finding #6: the table listing
// is decoded from JSON, so identifiers containing a '|' or leading/trailing spaces —
// which a pipe-split/whitespace-trim text parse would corrupt — round-trip exactly,
// keeping the (schema, name) keys byte-identical to the source's meta.json.
func TestRowCountsByTable_preservesTrickyIdentifiers(t *testing.T) {
	e, r := newEngine()
	r.On("pg_catalog.pg_inherits", exec.FakeResponse{
		Stdout: `[{"oid":1,"schema":"public","name":"weird|name"},{"oid":2,"schema":"my schema","name":" spaced ","column":"a\"b"}]` + "\n",
	})
	r.On(`\copy "public"."weird|name" TO`, exec.FakeResponse{Stdout: "COPY 3\n"})
	r.On(`\copy "my schema"." spaced " ("a""b") TO`, exec.FakeResponse{Stdout: "COPY 5\n"})

	counts, err := e.RowCountsByTable(context.Background(), localConn(), "appdb")
	require.NoError(t, err)
	require.Equal(t, map[TableKey]int64{
		{Schema: "public", Name: "weird|name"}:  3,
		{Schema: "my schema", Name: " spaced "}: 5,
	}, counts)
}
