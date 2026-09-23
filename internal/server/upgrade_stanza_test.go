package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/backup"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// stanzaUpgradeServer builds a test server whose backup Manager uses the fake
// runner and keeps its managed config in a temp dir. With installOld it also
// writes a managed config for the pre-upgrade (PG16) cluster, as the mandatory
// pre-upgrade backup would have.
func stanzaUpgradeServer(t *testing.T, runner *exec.FakeRunner, installOld bool) (*Server, string) {
	t.Helper()
	srv, st := newTestServer(t)
	srv.backups = backup.New(backup.Options{Runner: runner, Store: st, Logger: core.Discard(), ConfDir: t.TempDir()})
	repo := filepath.Join(t.TempDir(), "repo")
	if installOld {
		_, err := srv.backups.EnsureConfig(context.Background(), localParams(repo, "/var/lib/postgresql/16/main"))
		require.NoError(t, err)
	}
	return srv, repo
}

func localParams(repo, dataDir string) backup.ConfigParams {
	return backup.ConfigParams{Stanza: "main", PGDataDir: dataDir, PGPort: "5432", LocalRepoPath: repo}
}

func fixedParams(p backup.ConfigParams) func(context.Context) (backup.ConfigParams, error) {
	return func(context.Context) (backup.ConfigParams, error) { return p, nil }
}

// commandsRun returns the pgBackRest subcommand (last argv element) of each call.
func commandsRun(calls []exec.RunSpec) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.Args[len(c.Args)-1])
	}
	return out
}

// After a major upgrade the repo still describes the OLD cluster (version and
// system id), so archive-push fails on every segment until stanza-upgrade runs.
// The config must first be re-pointed at the new data directory.
func TestUpgradeBackupStanzaRunsStanzaUpgradeThenCheck(t *testing.T) {
	runner := exec.NewFakeRunner()
	srv, repo := stanzaUpgradeServer(t, runner, true)

	steps, err := srv.upgradeBackupStanza(context.Background(), "main",
		fixedParams(localParams(repo, "/var/lib/postgresql/17/main")))
	require.NoError(t, err)
	require.NotEmpty(t, steps)
	require.Equal(t, []string{"stanza-upgrade", "check"}, commandsRun(runner.Calls()))

	data, err := os.ReadFile(srv.backups.ConfigPath())
	require.NoError(t, err)
	require.Contains(t, string(data), "pg1-path=/var/lib/postgresql/17/main",
		"the managed config must point at the upgraded cluster before stanza-upgrade")
}

func TestUpgradeBackupStanzaFailureSurfacesAndSkipsCheck(t *testing.T) {
	runner := exec.NewFakeRunner().On("stanza-upgrade", exec.FakeResponse{
		ExitCode: 1, Err: core.ExecError("exit 1").WithDetail("stderr", "ERROR: [028]: backup info mismatch"),
	})
	srv, repo := stanzaUpgradeServer(t, runner, true)

	_, err := srv.upgradeBackupStanza(context.Background(), "main",
		fixedParams(localParams(repo, "/var/lib/postgresql/17/main")))
	require.Error(t, err)
	ce, ok := core.AsError(err)
	require.True(t, ok)
	require.Contains(t, ce.Message, "stanza-upgrade")
	// The same step re-points the repo during a rollback, so the hint must not
	// suggest rolling back; the major-upgrade worker adds that context itself.
	require.NotContains(t, ce.Hint, "roll the upgrade back")
	require.Contains(t, ce.Hint, "stanza-upgrade")
	require.Equal(t, []string{"stanza-upgrade"}, commandsRun(runner.Calls()),
		"check must not run after a failed stanza-upgrade")
}

func TestUpgradeBackupStanzaCheckFailureSurfaces(t *testing.T) {
	runner := exec.NewFakeRunner().On(" check", exec.FakeResponse{
		ExitCode: 1, Err: core.ExecError("exit 1").WithDetail("stderr", "ERROR: [082]: WAL segment was not archived"),
	})
	srv, repo := stanzaUpgradeServer(t, runner, true)

	_, err := srv.upgradeBackupStanza(context.Background(), "main",
		fixedParams(localParams(repo, "/var/lib/postgresql/17/main")))
	require.Error(t, err)
	require.Contains(t, err.Error(), "check")
	require.Equal(t, []string{"stanza-upgrade", "check"}, commandsRun(runner.Calls()))
}

func TestUpgradeBackupStanzaSkipsWhenBackupsNotConfigured(t *testing.T) {
	runner := exec.NewFakeRunner()
	srv, _ := stanzaUpgradeServer(t, runner, false)

	called := false
	steps, err := srv.upgradeBackupStanza(context.Background(), "main", func(context.Context) (backup.ConfigParams, error) {
		called = true
		return backup.ConfigParams{}, nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, steps)
	require.False(t, called, "no live-Postgres discovery when backups are not configured")
	require.Zero(t, runner.CallCount())
}

// The post-upgrade stanza-upgrade runs under the backup guard: while a backup
// (or restore) holds it, nothing touches the repo, and once the bounded wait
// expires the phase fails with the conflict rather than blocking forever.
func TestUpgradeBackupStanzaWaitsForBackupGuard(t *testing.T) {
	wait, poll := upgradeStanzaGuardWait, upgradeStanzaGuardPoll
	upgradeStanzaGuardWait, upgradeStanzaGuardPoll = 50*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { upgradeStanzaGuardWait, upgradeStanzaGuardPoll = wait, poll })

	runner := exec.NewFakeRunner()
	srv, repo := stanzaUpgradeServer(t, runner, true)
	params := fixedParams(localParams(repo, "/var/lib/postgresql/17/main"))

	// Guard held for the whole wait: conflict, and pgBackRest never runs.
	err := srv.backups.WithBackupGuard(context.Background(), func(ctx context.Context) error {
		_, uerr := srv.upgradeBackupStanza(ctx, "main", params)
		return uerr
	})
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Empty(t, runner.Calls())

	// Guard released mid-wait: the phase proceeds.
	upgradeStanzaGuardWait = 5 * time.Second
	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = srv.backups.WithBackupGuard(context.Background(), func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	time.AfterFunc(30*time.Millisecond, func() { close(release) })
	_, err = srv.upgradeBackupStanza(context.Background(), "main", params)
	require.NoError(t, err)
	require.Equal(t, []string{"stanza-upgrade", "check"}, commandsRun(runner.Calls()))
}

// rollbackOpServer is stanzaUpgradeServer with the repo already moved to the
// upgraded (PG17) cluster, as a successful stanza-upgrade leaves it, and a
// running rollback operation recorded.
func rollbackOpServer(t *testing.T, runner *exec.FakeRunner) (*Server, string) {
	t.Helper()
	srv, repo := stanzaUpgradeServer(t, runner, false)
	_, err := srv.backups.EnsureConfig(context.Background(), localParams(repo, "/var/lib/postgresql/17/main"))
	require.NoError(t, err)
	require.NoError(t, srv.beginUpgradeOp(pg.OpRollback, 16, 17, "rolling back"))
	return srv, repo
}

func upgradeOp(t *testing.T, srv *Server) *pg.OperationState {
	t.Helper()
	st, err := srv.upgrades.Load(context.Background())
	require.NoError(t, err)
	require.NotNil(t, st.Operation)
	return st.Operation
}

// After stanza-upgrade the repo's current db is the NEW cluster, so a rollback
// must re-point the config and stanza at the old cluster; otherwise its
// archive-push is rejected and WAL piles up while the rollback reports success.
func TestFinishRollbackRepointsBackupStanzaAtOldCluster(t *testing.T) {
	runner := exec.NewFakeRunner()
	srv, repo := rollbackOpServer(t, runner)

	srv.finishRollback(context.Background(), 16, "main", fixedParams(localParams(repo, "/var/lib/postgresql/16/main")))

	require.Equal(t, []string{"stanza-upgrade", "check"}, commandsRun(runner.Calls()))
	data, err := os.ReadFile(srv.backups.ConfigPath())
	require.NoError(t, err)
	require.Contains(t, string(data), "pg1-path=/var/lib/postgresql/16/main")
	op := upgradeOp(t, srv)
	require.Equal(t, pg.OpStatusSuccess, op.Status)
	require.Contains(t, op.Message, "rolled back to PostgreSQL 16")
}

// A failed re-point must not be reported as a clean rollback.
func TestFinishRollbackStanzaFailureIsLoud(t *testing.T) {
	runner := exec.NewFakeRunner().On("stanza-upgrade", exec.FakeResponse{
		ExitCode: 1, Err: core.ExecError("exit 1").WithDetail("stderr", "ERROR: [028]: mismatch"),
	})
	srv, repo := rollbackOpServer(t, runner)

	srv.finishRollback(context.Background(), 16, "main", fixedParams(localParams(repo, "/var/lib/postgresql/16/main")))

	op := upgradeOp(t, srv)
	require.Equal(t, pg.OpStatusFailed, op.Status)
	require.Contains(t, op.Error, "rolled back to PostgreSQL 16")
	require.Contains(t, op.Error, "WAL archiving and backups are failing")
	require.Contains(t, op.Error, "pgbackrest --stanza=main stanza-upgrade")
}

// With backups never configured there is nothing to re-point.
func TestFinishRollbackWithoutBackupsSucceeds(t *testing.T) {
	runner := exec.NewFakeRunner()
	srv, _ := stanzaUpgradeServer(t, runner, false)
	require.NoError(t, srv.beginUpgradeOp(pg.OpRollback, 16, 17, "rolling back"))

	srv.finishRollback(context.Background(), 16, "main", func(context.Context) (backup.ConfigParams, error) {
		t.Fatal("no live-Postgres discovery when backups are not configured")
		return backup.ConfigParams{}, nil
	})

	require.Zero(t, runner.CallCount())
	require.Equal(t, pg.OpStatusSuccess, upgradeOp(t, srv).Status)
}
