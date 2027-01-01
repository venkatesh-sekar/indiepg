//go:build integration

package migrate

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGlobalsEscalationIntegration replays a real pg_dumpall -g of an app role
// that holds every cluster-wide power a source can carry (CREATEROLE, the
// predefined server-file/program and all-data roles, pg_signal_backend, and
// parameter privileges) on PostgreSQL 15 — where CREATEROLE alone lets a role
// grant itself pg_execute_server_program and reset the panel admin's password —
// and proves the sanitized replay leaves it unable to escalate. It needs a
// dedicated disposable PostgreSQL 15 server (INDIEPG_TEST_MIGRATE_PG15_PORT; the
// integration script starts one), because the replay rewrites that server's
// roles.
func TestGlobalsEscalationIntegration(t *testing.T) {
	env := newLiveEnv(t)
	port := os.Getenv("INDIEPG_TEST_MIGRATE_PG15_PORT")
	if port == "" {
		t.Skip("set INDIEPG_TEST_MIGRATE_PG15_PORT to a disposable PostgreSQL 15 server")
	}
	ctx := context.Background()
	pg15 := ConnInfo{Host: "127.0.0.1", Port: port, User: "postgres", Password: env.pw, SSLMode: "disable"}
	admin := env.connect(t, pg15, "postgres", env.pw, "postgres")
	require.Equal(t, int64(15), scalar[int64](t, admin, `SELECT current_setting('server_version_num')::int / 10000`))

	powers := []string{"pg_execute_server_program", "pg_read_server_files", "pg_write_server_files",
		"pg_read_all_data", "pg_write_all_data", "pg_signal_backend", "pg_monitor"}
	execAll(t, admin,
		`CREATE ROLE indiepg_admin LOGIN NOSUPERUSER CREATEDB CREATEROLE PASSWORD 'adminpw'`,
		`CREATE ROLE esc_app LOGIN CREATEROLE PASSWORD 'escpw'`,
		`GRANT pg_read_server_files, pg_write_server_files, pg_read_all_data, pg_write_all_data, pg_signal_backend, pg_monitor TO esc_app`,
		`GRANT ALTER SYSTEM ON PARAMETER archive_command TO esc_app`,
		`GRANT SET ON PARAMETER log_statement TO esc_app`,
	)

	// The threat is real on PG15: CREATEROLE alone reaches program execution and
	// the panel admin's password.
	asEsc := env.connect(t, pg15, "esc_app", "escpw", "postgres")
	execAll(t, asEsc,
		`GRANT pg_execute_server_program TO esc_app`,
		`ALTER ROLE indiepg_admin PASSWORD 'stolen'`,
	)
	_ = asEsc.Close(ctx)

	eng := env.orch(t).engine
	path := filepath.Join(t.TempDir(), "globals.sql")
	_, err := eng.DumpGlobals(ctx, pg15, path)
	require.NoError(t, err)
	execAll(t, admin, `DROP OWNED BY esc_app`, `DROP ROLE esc_app`)

	o := env.orch(t)
	_, err = o.prepareRoles(ctx, Job{Source: ConnInfo{Host: "src"}, Target: pg15}, path, nil)
	require.NoError(t, err)
	require.NoError(t, eng.RestoreGlobals(ctx, pg15, path))
	require.True(t, notesContain(o.Notes(), `"esc_app": CREATEROLE, membership in "pg_execute_server_program"`), o.Notes())
	require.True(t, notesContain(o.Notes(), "privileges on parameter archive_command"), o.Notes())

	require.False(t, scalar[bool](t, admin, `SELECT rolcreaterole FROM pg_roles WHERE rolname = 'esc_app'`))
	require.True(t, scalar[bool](t, admin, `SELECT rolcanlogin FROM pg_roles WHERE rolname = 'esc_app'`),
		"the role itself (and its password) still migrates")
	for _, p := range powers {
		require.False(t, scalar[bool](t, admin, `SELECT pg_has_role('esc_app', $1, 'MEMBER')`, p), p)
	}
	require.Zero(t, scalar[int64](t, admin,
		`SELECT count(*) FROM pg_parameter_acl a, aclexplode(a.paracl) e WHERE e.grantee = 'esc_app'::regrole`))

	asEsc = env.connect(t, pg15, "esc_app", "escpw", "postgres")
	for _, attempt := range []string{
		`GRANT pg_execute_server_program TO esc_app`,
		`ALTER ROLE indiepg_admin PASSWORD 'stolen-again'`,
		`CREATE ROLE esc_helper SUPERUSER`,
		`COPY (SELECT 1) TO PROGRAM 'true'`,
		`SELECT pg_read_file('/etc/passwd')`,
		`ALTER SYSTEM SET archive_command = 'true'`,
		`SET log_statement = 'none'`,
	} {
		_, err := asEsc.Exec(ctx, attempt)
		require.Error(t, err, "a migrated role must not be able to run: %s", attempt)
	}
}
