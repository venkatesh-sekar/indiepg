package backup

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// restoreGateRunner holds the pgBackRest `restore` command at a barrier until
// release is closed (signalling started first), so a test can act while a
// destructive restore is in flight. Everything else passes straight through.
type restoreGateRunner struct {
	inner   exec.Runner
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (g *restoreGateRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	for _, a := range spec.Args {
		if a == "restore" {
			g.once.Do(func() { close(g.started) })
			<-g.release
			break
		}
	}
	return g.inner.Run(ctx, spec)
}

func (g *restoreGateRunner) DryRun() bool { return g.inner.DryRun() }

// startGatedRestore launches a Restore that blocks inside pgBackRest restore and
// returns once it is in flight, plus a func that releases it and waits for it.
func startGatedRestore(t *testing.T) (*Manager, *exec.FakeRunner, func() error) {
	t.Helper()
	fake := exec.NewFakeRunner()
	fake.On("backup", exec.FakeResponse{Stdout: "ok"})
	fake.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	fake.On("restore", exec.FakeResponse{Stdout: "ok"})
	gate := &restoreGateRunner{inner: fake, started: make(chan struct{}), release: make(chan struct{})}
	m := New(Options{Runner: gate, Store: newTestStore(t), Config: testConfig(), Logger: core.Discard()})

	done := make(chan error, 1)
	go func() {
		_, err := m.Restore(context.Background(), nil, true, "main")
		done <- err
	}()
	select {
	case <-gate.started:
	case <-time.After(5 * time.Second):
		t.Fatal("restore never reached pgBackRest restore")
	}
	finish := func() error {
		close(gate.release)
		return <-done
	}
	return m, fake, finish
}

// TestRestore_ConcurrentRestoreIsConflict proves a second restore while one is in
// flight is refused with a clean conflict (409), never a second destructive
// overwrite of the live cluster (P2-6 / retry after a timed-out request).
func TestRestore_ConcurrentRestoreIsConflict(t *testing.T) {
	m, _, finish := startGatedRestore(t)

	_, err := m.Restore(context.Background(), nil, true, "main")
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Contains(t, err.Error(), "restore is already running")

	require.NoError(t, finish())

	// Once the first restore finishes, the guard is released.
	_, err = m.Restore(context.Background(), nil, true, "main")
	require.NoError(t, err)
}

// TestRestore_HoldsBackupGuard proves a backup started mid-restore is a benign
// conflict skip, not a pgBackRest run that fails against the stopped cluster and
// raises a false backup-failed alert (P3-11).
func TestRestore_HoldsBackupGuard(t *testing.T) {
	m, fake, finish := startGatedRestore(t)
	before := len(fake.Calls())

	_, err := m.Backup(context.Background(), TypeIncr)
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Len(t, fake.Calls(), before, "no pgBackRest command may run for the skipped backup")

	require.NoError(t, finish())
}

// TestRestore_RefusedWhileBackupRunning proves a restore does not start (no safety
// backup, no stop, no overwrite) while a backup holds the guard.
func TestRestore_RefusedWhileBackupRunning(t *testing.T) {
	fake := exec.NewFakeRunner()
	m := New(Options{Runner: fake, Store: newTestStore(t), Config: testConfig(), Logger: core.Discard()})
	m.backupMu.Lock()
	defer m.backupMu.Unlock()

	_, err := m.Restore(context.Background(), nil, true, "main")
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Zero(t, fake.CallCount())
}

// TestRestoreTestDeep_ConflictsWithRunningRestore proves the deep restore-test
// shares the restore single-flight guard.
func TestRestoreTestDeep_ConflictsWithRunningRestore(t *testing.T) {
	m, _, finish := startGatedRestore(t)

	_, err := m.RestoreTestDeep(context.Background())
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))

	require.NoError(t, finish())
}
