package server

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/backup"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// slowRestartRunner behaves like the real runner with respect to contexts: a
// command started on a done context fails, and `systemctl restart` takes
// restartDelay, failing if its context ends first (the restart killed midway,
// which is what left Postgres "shutting down" on the e2e box).
type slowRestartRunner struct {
	*exec.FakeRunner
	restartDelay time.Duration

	mu         sync.Mutex
	restarts   int
	ctxFailure []string // commands refused or killed because their ctx ended
}

func (r *slowRestartRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if err := ctx.Err(); err != nil {
		r.note(spec.Name)
		return exec.RunResult{ExitCode: -1}, core.ExecError("command cancelled by the caller: %s", spec.Name).Wrap(err)
	}
	if spec.Name == "systemctl" && len(spec.Args) > 0 && spec.Args[0] == "restart" {
		r.mu.Lock()
		r.restarts++
		r.mu.Unlock()
		select {
		case <-time.After(r.restartDelay):
		case <-ctx.Done():
			r.note("systemctl restart")
			return exec.RunResult{ExitCode: -1}, core.ExecError("systemctl restart killed midway").Wrap(ctx.Err())
		}
	}
	return r.FakeRunner.Run(ctx, spec)
}

func (r *slowRestartRunner) note(cmd string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ctxFailure = append(r.ctxFailure, cmd)
}

// Startup used to run every step on one 10s context. The pgBackRest self-heal
// enables WAL archiving, which restarts Postgres; under load that restart
// outlived the shared budget, was killed midway, and its rollback failed on the
// same expired context. Each step now has its own budget: a restart slower than
// the whole connect window still completes, with no rollback.
func TestStartupBackupSelfHealOutlivesConnectBudget(t *testing.T) {
	oldConnect := startupConnectTimeout
	startupConnectTimeout = 20 * time.Millisecond
	t.Cleanup(func() { startupConnectTimeout = oldConnect })

	srv, st := newTestServer(t)
	cfg := srv.cfg
	cfg.PGSocketDir = t.TempDir() // no Postgres here: Connect fails fast
	srv.cfg = cfg

	base := exec.NewFakeRunner()
	base.On("SHOW hba_file", exec.FakeResponse{ExitCode: 2, Err: core.ExecError("not reachable over psql")})
	base.On("SHOW data_directory", exec.FakeResponse{Stdout: "/var/lib/postgresql/17/main\n"})
	base.On("SHOW port", exec.FakeResponse{Stdout: "5432\n"})
	// WAL archiving off: enabling it needs a restart.
	base.On("current_setting('archive_mode')", exec.FakeResponse{Stdout: "off||replica|on\n"})
	base.On("postgresql.auto.conf", exec.FakeResponse{Stdout: "# last known good\n"})
	runner := &slowRestartRunner{FakeRunner: base, restartDelay: 10 * startupConnectTimeout}

	srv.pg = pg.New(pg.Options{Runner: runner, Config: cfg, Logger: core.Discard()})
	srv.backups = backup.New(backup.Options{
		Runner: runner, Store: st, Config: cfg, Logger: core.Discard(),
		ConfDir: t.TempDir(), LocalRepoPath: t.TempDir(),
	})

	srv.startupConnect()
	srv.startupConfigureBackups(context.Background())

	require.Empty(t, runner.ctxFailure, "no startup command may be killed by an exhausted budget")
	require.Equal(t, 1, runner.restarts, "the archiving restart must complete once, with no rollback restart")
	var altered, rolledBack, stanzaCreated bool
	for _, c := range base.Calls() {
		joined := strings.Join(append([]string{c.Name}, c.Args...), " ")
		altered = altered || strings.Contains(joined, "ALTER SYSTEM SET archive_mode")
		rolledBack = rolledBack || c.Name == "tee"
		stanzaCreated = stanzaCreated || strings.Contains(joined, "stanza-create")
	}
	require.True(t, altered, "archiving must be enabled")
	require.False(t, rolledBack, "a restart that merely outlived the connect window must not be rolled back")
	require.True(t, stanzaCreated, "the step after the restart must run on a live context too")
}

// Each startup step gets a fresh context: a step that exhausts its own budget
// leaves the next step's budget intact.
func TestStartupStepBudgetsAreIndependent(t *testing.T) {
	startupStep(5*time.Millisecond, func(ctx context.Context) {
		<-ctx.Done() // spend the whole budget
	})
	var next error
	var deadline time.Duration
	startupStep(time.Minute, func(ctx context.Context) {
		next = ctx.Err()
		d, ok := ctx.Deadline()
		require.True(t, ok)
		deadline = time.Until(d)
	})
	require.NoError(t, next, "a later step must not inherit a spent budget")
	require.Greater(t, deadline, 50*time.Second)
}

// blockingRunner hangs every command whose argv mentions block until its
// context ends — an unresponsive S3 endpoint or Postgres.
type blockingRunner struct {
	*exec.FakeRunner
	block   string
	started chan struct{}
	once    sync.Once
}

func (r *blockingRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if strings.Contains(strings.Join(spec.Args, " "), r.block) {
		r.once.Do(func() { close(r.started) })
		<-ctx.Done()
		return exec.RunResult{ExitCode: -1}, core.ExecError("killed").Wrap(ctx.Err())
	}
	return r.FakeRunner.Run(ctx, spec)
}

// The pgBackRest self-heal can wait minutes on S3 or a Postgres restart, so it
// no longer runs before the panel serves: startup (what New runs) never starts
// it, and the background run holds the import gate exclusively until it ends,
// then stops with the server.
func TestBackupSelfHealRunsInTheBackgroundUnderTheImportGate(t *testing.T) {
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

	start := time.Now()
	srv.startup()
	require.Less(t, time.Since(start), 5*time.Second)
	select {
	case <-runner.started:
		t.Fatal("startup must not run the backup self-heal")
	default:
	}

	srv.goConfigureBackups()
	select {
	case <-runner.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the background self-heal never started")
	}
	require.True(t, srv.backupConfigInFlight())
	err := srv.claimImport(context.Background(), "appdb", "appdb")
	require.Error(t, err)
	require.Contains(t, err.Error(), "re-applying the stored backup settings")
	require.True(t, srv.migrationImportInFlight(), "a version upgrade must not start under it either")

	srv.bgCancel()
	done := make(chan struct{})
	go func() { srv.healWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the self-heal must stop with the server")
	}
	require.False(t, srv.backupConfigInFlight(), "the gate is released")
	require.NoError(t, srv.claimImport(context.Background(), "appdb", "appdb"))
}

// The background self-heal waits for an import that already holds the gate,
// and gives up when the server stops.
func TestAwaitBackupConfigGate_waitsForImports(t *testing.T) {
	old := backupConfigGatePoll
	backupConfigGatePoll = 5 * time.Millisecond
	t.Cleanup(func() { backupConfigGatePoll = old })
	srv, _ := newTestServer(t)
	ctx := context.Background()

	require.NoError(t, srv.claimImport(ctx, "appdb", "appdb"))
	got := make(chan bool, 1)
	var release func()
	go func() {
		r, ok := srv.awaitBackupConfigGate(ctx)
		release = r
		got <- ok
	}()
	select {
	case <-got:
		t.Fatal("the self-heal must wait for the running import")
	case <-time.After(50 * time.Millisecond):
	}
	srv.releaseImportTarget("appdb")
	require.True(t, <-got)
	_, ok := srv.claimRestoreExclusive()
	require.False(t, ok)
	require.Contains(t, srv.gateBusyError().Error(), "re-applying the stored backup settings")
	release()

	require.NoError(t, srv.claimImport(ctx, "appdb", "appdb"))
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, ok = srv.awaitBackupConfigGate(cctx)
	require.False(t, ok)
}
