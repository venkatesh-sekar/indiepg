package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/backup"
	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// handEditedConfServer builds a test server whose Postgres and pgBackRest
// managers run on a fake runner (Postgres answers the data-directory/port
// discovery), with an operator's hand-written pgbackrest.conf (no indiepg
// marker) already at the managed path.
func handEditedConfServer(t *testing.T) (*Server, *exec.FakeRunner) {
	t.Helper()
	srv, st := newTestServer(t)
	fake := exec.NewFakeRunner().
		On("SHOW data_directory", exec.FakeResponse{Stdout: "/var/lib/postgresql/16/main\n"}).
		On("SHOW port", exec.FakeResponse{Stdout: "5432\n"})
	srv.pg = pg.New(pg.Options{Runner: fake, Config: config.Default(), Logger: core.Discard()})
	srv.backups = backup.New(backup.Options{Runner: fake, Store: st, Config: config.Default(), Logger: core.Discard(), ConfDir: t.TempDir()})
	require.NoError(t, os.WriteFile(srv.backups.ConfigPath(), []byte("[global]\nrepo1-path=/srv/mine\n"), 0o600))
	return srv, fake
}

// A hand-edited pgbackrest.conf is a real configuration conflict, not an
// overlapping backup: the scheduled job must surface it as a job error instead
// of silently skipping every scheduled backup at Info.
func TestScheduledBackupSurfacesConfigConflict(t *testing.T) {
	srv, _ := handEditedConfServer(t)

	err := srv.scheduledBackup(backup.TypeFull)(context.Background())
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Contains(t, err.Error(), "did not create")
}

// An overlap with a running backup (the single-flight guard is held) stays a
// benign skip: no error, and nothing is run.
func TestScheduledBackupSkipsWhenBackupRunning(t *testing.T) {
	srv, fake := handEditedConfServer(t)

	err := srv.backups.WithBackupGuard(context.Background(), func(ctx context.Context) error {
		return srv.scheduledBackup(backup.TypeFull)(ctx)
	})
	require.NoError(t, err)
	require.Zero(t, fake.CallCount())
}

// The manual trigger returns 409 for both, each with its own message.
func TestRunBackupDistinguishesBusyFromConfigConflict(t *testing.T) {
	srv, _ := handEditedConfServer(t)
	token := login(t, srv, testPassword)
	body := map[string]string{"type": "full"}

	rec := authedRequest(t, srv, http.MethodPost, "/api/backups/run", token, body)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Contains(t, rec.Body.String(), "did not create")

	_ = srv.backups.WithBackupGuard(context.Background(), func(context.Context) error {
		rec = authedRequest(t, srv, http.MethodPost, "/api/backups/run", token, body)
		return nil
	})
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Contains(t, rec.Body.String(), "already running")
}

// shrinkGateWaits makes the scheduled backup's gate wait/poll test-sized.
func shrinkGateWaits(t *testing.T, wait time.Duration) {
	t.Helper()
	oldWait, oldPoll := scheduledBackupGateWait, backupConfigGatePoll
	scheduledBackupGateWait, backupConfigGatePoll = wait, 5*time.Millisecond
	t.Cleanup(func() { scheduledBackupGateWait, backupConfigGatePoll = oldWait, oldPoll })
}

// The scheduled backup's self-heal may restart Postgres, so it must not run
// while a migration import (or swap) holds the admission gate: it waits a
// bounded time, then skips the run without touching Postgres or the repo.
func TestScheduledBackupSkipsWhileImportHoldsGate(t *testing.T) {
	shrinkGateWaits(t, 50*time.Millisecond)
	srv, fake := handEditedConfServer(t)
	srv.describeDatabase = noDatabase
	require.NoError(t, srv.claimImport(context.Background(), "appdb", "appdb"))

	start := time.Now()
	require.NoError(t, srv.scheduledBackup(backup.TypeFull)(context.Background()), "a skip is not a job failure")
	require.Less(t, time.Since(start), 5*time.Second, "the wait is bounded")
	require.Zero(t, fake.CallCount(), "nothing may run under a running import")
}

// Same for a backup restore and a running version upgrade (upgradeMu held).
func TestScheduledBackupSkipsDuringRestoreOrUpgrade(t *testing.T) {
	shrinkGateWaits(t, 50*time.Millisecond)

	srv, fake := handEditedConfServer(t)
	release, ok := srv.claimRestoreExclusive()
	require.True(t, ok)
	require.NoError(t, srv.scheduledBackup(backup.TypeFull)(context.Background()))
	require.Zero(t, fake.CallCount())
	release()

	srv.upgradeMu.Lock()
	require.NoError(t, srv.scheduledBackup(backup.TypeFull)(context.Background()))
	srv.upgradeMu.Unlock()
	require.Zero(t, fake.CallCount())
}

// A scheduled backup that finds the gate busy waits for it rather than skipping
// at once: once the import finishes inside the window, the self-heal runs.
func TestScheduledBackupWaitsForGate(t *testing.T) {
	shrinkGateWaits(t, 10*time.Second)
	srv, fake := handEditedConfServer(t)
	srv.describeDatabase = noDatabase
	require.NoError(t, srv.claimImport(context.Background(), "appdb", "appdb"))

	done := make(chan error, 1)
	go func() { done <- srv.scheduledBackup(backup.TypeFull)(context.Background()) }()
	select {
	case <-done:
		t.Fatal("the scheduled backup must wait for the running import")
	case <-time.After(50 * time.Millisecond):
	}
	srv.releaseImportTarget("appdb")
	err := <-done
	// The self-heal ran (and hit the hand-edited config conflict).
	require.Error(t, err)
	require.Contains(t, err.Error(), "did not create")
	require.NotZero(t, fake.CallCount())
	require.False(t, srv.backupConfigInFlight(), "the gate is released after the run")
}

// While the scheduled self-heal runs it holds the gate exclusively, so no import
// (or upgrade) can start under a possible restart; the gate is released as soon
// as the self-heal ends.
func TestScheduledBackupSelfHealHoldsGate(t *testing.T) {
	srv, st := newTestServer(t)
	cfg := srv.cfg
	cfg.PGSocketDir = t.TempDir()
	srv.cfg = cfg
	runner := &blockingRunner{FakeRunner: exec.NewFakeRunner(), block: "SHOW data_directory", started: make(chan struct{})}
	srv.pg = pg.New(pg.Options{Runner: runner, Config: cfg, Logger: core.Discard()})
	srv.backups = backup.New(backup.Options{
		Runner: runner, Store: st, Config: cfg, Logger: core.Discard(),
		ConfDir: t.TempDir(), LocalRepoPath: t.TempDir(),
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.scheduledBackup(backup.TypeFull)(ctx) }()
	select {
	case <-runner.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the scheduled self-heal never started")
	}
	require.True(t, srv.backupConfigInFlight())
	err := srv.claimImport(context.Background(), "appdb", "appdb")
	require.Error(t, err)
	require.Contains(t, err.Error(), "re-applying the stored backup settings")
	require.True(t, srv.migrationImportInFlight(), "a version upgrade must not start under it either")

	cancel()
	<-done
	require.False(t, srv.backupConfigInFlight(), "the gate is released when the self-heal ends")
	require.NoError(t, srv.claimImport(context.Background(), "appdb", "appdb"))
}

// When another backup holds the single-flight guard, BackupPrepared never runs
// the self-heal — the gate taken for it must still be released.
func TestScheduledBackupReleasesGateWhenBackupBusy(t *testing.T) {
	srv, _ := handEditedConfServer(t)
	require.NoError(t, srv.backups.WithBackupGuard(context.Background(), func(ctx context.Context) error {
		return srv.scheduledBackup(backup.TypeFull)(ctx)
	}))
	require.False(t, srv.backupConfigInFlight())
}

// putRetention saves a harmless setting, which still re-applies the backup
// config (and so may restart Postgres), returning the decoded response data.
func putRetention(t *testing.T, srv *Server, token string) map[string]any {
	t.Helper()
	rec := authedRequest(t, srv, http.MethodPut, "/api/config", token, map[string]any{"retention_days": 9})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var env struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	return env.Data
}

// A settings save that arrives while the startup (or scheduled) backup
// self-heal holds the gate waits for it, then applies — instead of failing with
// a misleading "a backup or restore is running".
func TestConfigSaveWaitsForBackupSelfHeal(t *testing.T) {
	shrinkGateWaits(t, time.Minute)
	srv, fake := handEditedConfServer(t)
	token := login(t, srv, testPassword)

	release, ok := srv.tryBackupConfigGate() // the startup self-heal is running
	require.True(t, ok)
	go func() {
		time.Sleep(100 * time.Millisecond)
		release()
	}()
	data := putRetention(t, srv, token)
	require.Equal(t, false, data["backup_configured"])
	// It ran the self-heal (which then hit the hand-edited config conflict).
	require.Contains(t, data["backup_warning"], "did not create")
	require.NotZero(t, fake.CallCount())
	require.False(t, srv.backupConfigInFlight(), "the save releases the gate")
}

// A settings save must not restart Postgres under a migration import, restore
// or version upgrade: the settings are saved, applying them is deferred with a
// clear warning, and the request does not wait out the long-running work.
func TestConfigSaveDoesNotApplyUnderImportRestoreOrUpgrade(t *testing.T) {
	shrinkGateWaits(t, time.Minute)
	oldWait := configSaveGateWait
	configSaveGateWait = time.Minute
	t.Cleanup(func() { configSaveGateWait = oldWait })

	srv, fake := handEditedConfServer(t)
	token := login(t, srv, testPassword)
	check := func(what string) {
		start := time.Now()
		data := putRetention(t, srv, token)
		require.Less(t, time.Since(start), 10*time.Second, "%s: must not wait for it", what)
		require.Equal(t, false, data["backup_configured"], what)
		require.Contains(t, data["backup_warning"], "saved but not applied yet", what)
		require.Zero(t, fake.CallCount(), "%s: nothing may run", what)
	}

	srv.describeDatabase = noDatabase
	require.NoError(t, srv.claimImport(context.Background(), "appdb", "appdb"))
	check("import")
	srv.releaseImportTarget("appdb")

	release, ok := srv.claimRestoreExclusive()
	require.True(t, ok)
	check("restore")
	release()

	srv.upgradeMu.Lock()
	check("upgrade")
	srv.upgradeMu.Unlock()

	cfg, err := config.Load(context.Background(), srv.store)
	require.NoError(t, err)
	require.Equal(t, 9, cfg.RetentionDays, "the settings themselves are saved")
}

// A backup that had to wait applies the settings as they are when it starts, not as
// they were when it began to wait.
func TestWaitingBackupUsesTheSettingsSavedMeanwhile(t *testing.T) {
	shrinkGateWaits(t, 10*time.Second)
	srv, _ := handEditedConfServer(t)
	require.NoError(t, os.Remove(srv.backups.ConfigPath()))
	release, ok := srv.claimRestoreExclusive()
	require.True(t, ok)
	defer release()

	done := make(chan struct{})
	go func() { defer close(done); _ = srv.scheduledBackup(backup.TypeFull)(context.Background()) }()
	time.Sleep(50 * time.Millisecond) // it is waiting now
	cfg, err := config.Load(t.Context(), srv.store)
	require.NoError(t, err)
	cfg.RetentionDays = 9
	require.NoError(t, config.Save(t.Context(), srv.store, cfg))
	release()
	<-done
	written, err := os.ReadFile(srv.backups.ConfigPath())
	require.NoError(t, err)
	require.Contains(t, string(written), "repo1-retention-full=9\n")
}
