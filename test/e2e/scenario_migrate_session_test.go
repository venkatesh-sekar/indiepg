//go:build e2e

package e2e

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/test/e2e/harness"
)

// TestMigrateS3Session is scenario 11: the ssh-less (shared-S3) migration. The
// dump moves through MinIO. In this single-box test the SAME panel plays both
// roles: it creates a TARGET session, then joins it as the SOURCE and exports the
// source database (a second Postgres container) to S3, after which the target
// worker downloads + restores + verifies locally. The test asserts GROUND TRUTH:
// the imported database verifies with exact row parity (read directly via
// env.PG), and the dump is then deleted from pg-migrations/sessions/<code>/.
//
// This mode REQUIRES S3 to be configured. The panel rebuilds its ssh-less session
// Service (s.migrate) on a live PUT /api/config — the same self-heal the backup
// manager and drop-off transport already do — so configuring S3 makes session
// migration available immediately, with NO restart. (Previously this test had to
// `systemctl restart indiepg` after ConfigureS3 to work around s.migrate only
// being built at startup; that asymmetry is the fixed product bug.)
func TestMigrateS3Session(t *testing.T) {
	t.Parallel()

	env := harness.Up(t, harness.Options{Image: harness.ImagePreinstalled})
	require.NoError(t, env.Panel.Login(harness.AdminPassword))

	// The source database and the session (target) database share one name, so the
	// scenario holds whichever of the two the export dumps from; the target imports
	// into a local database of that name. Seed a fixed, deterministic schema there.
	const sessionDB = "e2e_session_db"
	src := harness.StartSourcePG(t, env)
	require.NoError(t, src.CreateDatabase(sessionDB))
	src.MustExec(sessionDB, "CREATE TABLE accounts(id int PRIMARY KEY, email text)")
	src.MustExec(sessionDB, "INSERT INTO accounts SELECT g, 'u'||g||'@e2e' FROM generate_series(1,77) g")
	src.MustExec(sessionDB, "CREATE TABLE events(id bigint PRIMARY KEY, kind text)")
	src.MustExec(sessionDB, "INSERT INTO events SELECT g, 'k-'||(g%4) FROM generate_series(1,88) g")
	requireSourceCount(t, src, sessionDB, "accounts", 77)
	requireSourceCount(t, src, sessionDB, "events", 88)

	// Configure S3 (MinIO). The PUT rebuilds the ssh-less session Service in place,
	// so no restart is needed before creating a session.
	_, err := env.Panel.ConfigureS3(harness.MinIOS3Config())
	require.NoError(t, err, "PUT /api/config with the S3 target should succeed")

	// The operator prepares the target as an empty database owned by the app's
	// login role, so the import hands every restored object to that role.
	const appRole = "e2e_session_app"
	appPass := createAppOwnedDB(t, env, appRole, sessionDB)

	// TARGET role: create the session. This spawns the import worker, which polls
	// the session over S3 until the source has exported.
	sess, err := env.Panel.CreateMigrationSession(sessionDB)
	require.NoError(t, err, "POST /api/migrate/sessions should create the session")
	require.NotEmpty(t, sess.Code)
	require.Equal(t, "waiting_for_export", sess.Status)

	// SOURCE role: join the session and export the source database to S3. The panel
	// dumps from the source container over TCP and uploads the dump to the shared
	// bucket, then the target worker imports it locally.
	exportID, err := env.Panel.ExportMigrationSession(sess.Code, src.Conn(sessionDB), sessionDB)
	require.NoError(t, err, "POST /api/migrate/sessions/{code}/export should be accepted")
	require.NotZero(t, exportID)

	// Drive the whole handshake to terminal via the cross-panel session document.
	final := env.Panel.AwaitSession(t, sess.Code, 5*time.Minute)
	require.Equalf(t, "completed", final.Status,
		"ssh-less session must complete; error=%q", final.Error)

	// The source-side export job also reaches completed (uploaded + recorded).
	exportRec := env.Panel.AwaitMigration(t, exportID, 1*time.Minute)
	require.Equalf(t, "completed", exportRec.Status, "export job error=%q", exportRec.Error)

	// (a) Ground truth in MinIO: once the import is verified the full plaintext
	// dump is deleted from the shared bucket (it has no further use, and nothing
	// else would ever remove it). Reaching "completed" above proves it was
	// uploaded and imported; its absence now proves the cleanup ran.
	dumpKey := "pg-migrations/sessions/" + sess.Code + "/dump.bin"
	exists, err := env.S3.ObjectExists(dumpKey)
	require.NoError(t, err)
	require.Falsef(t, exists, "the session dump must be deleted from %s after a verified import", dumpKey)

	// (b) Ground truth in Postgres: the imported database verifies with row parity.
	requireTargetCount(t, env, sessionDB, "accounts", 77)
	requireTargetCount(t, env, sessionDB, "events", 88)

	// (c) The panel's Data page reads the imported rows.
	requirePanelReads(t, env, sessionDB, "public", "accounts", 77)
	requirePanelReads(t, env, sessionDB, "public", "events", 88)

	// (d) The target database's owner (the app role) owns the imported tables, so
	// it reads and writes them over a real connection, and a table it creates
	// afterwards is readable by the panel.
	requireAppReadWrite(t, env, appRole, appPass, sessionDB, "public.accounts", 77,
		"INSERT INTO public.accounts VALUES (100000, 'app@e2e')")
	requireAppReadWrite(t, env, appRole, appPass, sessionDB, "public.events", 88,
		"INSERT INTO public.events VALUES (100000, 'app')")
	requireAppCreatesPanelReadable(t, env, appRole, appPass, sessionDB, "app_after_session")
}
