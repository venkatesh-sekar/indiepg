package backup

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/identity"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// fakeObjectStore is an in-memory identity.ObjectStore. To stay decoupled from
// identity's exact prefix/key join, marker reads/writes are matched by the
// MarkerObjectName suffix.
type fakeObjectStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newFakeObjectStore() *fakeObjectStore {
	return &fakeObjectStore{objects: map[string][]byte{}}
}

// seedForeignMarker installs a marker owned by another instance that was last
// seen `age` ago (a small age => non-stale => HARD STOP; a large age => stale =>
// adoptable).
func (f *fakeObjectStore) seedForeignMarker(t *testing.T, age time.Duration) {
	t.Helper()
	m := identity.OwnershipMarker{
		InstanceID: "foreign-instance",
		Hostname:   "10.0.0.5",
		PGSystemID: "7300000000000000000",
		ClaimedAt:  time.Now().UTC().Add(-2 * time.Hour),
		LastSeen:   time.Now().UTC().Add(-age),
	}
	data, err := json.Marshal(m)
	require.NoError(t, err)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[identity.MarkerObjectName] = data
}

func (f *fakeObjectStore) key(k string) string {
	if strings.HasSuffix(k, identity.MarkerObjectName) {
		return identity.MarkerObjectName
	}
	return k
}

func (f *fakeObjectStore) GetObject(_ context.Context, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[f.key(key)]
	if !ok {
		return nil, core.NotFoundError("object %q not found", key)
	}
	return append([]byte(nil), data...), nil
}

func (f *fakeObjectStore) PutObject(_ context.Context, key string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[f.key(key)] = append([]byte(nil), data...)
	return nil
}

func (f *fakeObjectStore) PutObjectIfAbsent(_ context.Context, key string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := f.key(key)
	if _, exists := f.objects[k]; exists {
		return identity.ErrPreconditionFailed
	}
	f.objects[k] = append([]byte(nil), data...)
	return nil
}

func (f *fakeObjectStore) DeleteObject(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, f.key(key))
	return nil
}

func testIdentity() *identity.Identity {
	return &identity.Identity{
		InstanceID: "me-instance",
		Label:      "web-db-01",
		Hostname:   "host-a",
		PGSystemID: "7300000000000000000",
	}
}

func testConfig() config.Config {
	cfg := config.Default()
	cfg.Stanza = "main"
	cfg.Backup.Prefix = "panel/me-instance"
	return cfg
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestManagerInfo(t *testing.T) {
	runner := exec.NewFakeRunner()
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})

	m := New(Options{Runner: runner, Config: testConfig(), Logger: core.Discard()})
	got, err := m.Info(context.Background())
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, TypeIncr, got[0].Type)
}

func TestManagerInfo_RunnerError(t *testing.T) {
	runner := exec.NewFakeRunner()
	runner.On("info", exec.FakeResponse{ExitCode: 1, Err: core.ExecError("boom")})

	m := New(Options{Runner: runner, Config: testConfig(), Logger: core.Discard()})
	_, err := m.Info(context.Background())
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
}

func TestManagerBackup_SuccessRecordsHistory(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "completed"})
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})

	st := newTestStore(t)
	os := newFakeObjectStore()
	owner := identity.NewOwner(testIdentity(), os, core.Discard())

	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})
	res, err := m.Backup(ctx, TypeFull)
	require.NoError(t, err)
	require.True(t, res.OK)

	recs, err := st.ListBackups(ctx, 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "success", recs[0].Result)
	require.Equal(t, "full", recs[0].BackupType)
	// Stats enriched from the info refresh (newest first = the incr backup).
	require.Equal(t, "20260102-030000F_20260102-040000I", recs[0].Label)
	require.Equal(t, int64(65536), recs[0].RepoBytes)

	// The marker must now exist and be claimed by me.
	mk, err := owner.Verify(ctx, testConfig().Backup.Prefix)
	require.NoError(t, err)
	require.Equal(t, "me-instance", mk.InstanceID)
}

func TestManagerBackup_RunFailureRecordsFailRow(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{ExitCode: 50, Err: core.ExecError("pgbackrest failed")})

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())

	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})
	_, err := m.Backup(ctx, TypeIncr)
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))

	recs, err := st.ListBackups(ctx, 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "fail", recs[0].Result)
	require.NotEmpty(t, recs[0].Error)
}

func TestManagerBackup_ForeignOwnerHardStop(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "should not run"})

	os := newFakeObjectStore()
	os.seedForeignMarker(t, 1*time.Minute) // recent => non-stale => HARD STOP
	owner := identity.NewOwner(testIdentity(), os, core.Discard())

	st := newTestStore(t)
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	_, err := m.Backup(ctx, TypeFull)
	require.Error(t, err)
	require.Equal(t, core.CodeOwnership, core.CodeOf(err))

	var oe *core.OwnershipError
	require.ErrorAs(t, err, &oe)
	require.Equal(t, "foreign-instance", oe.OwnerID)

	// pgBackRest must never have been invoked, and no history row written.
	for _, c := range runner.Calls() {
		require.NotContains(t, c.Args, "backup")
	}
	recs, err := st.ListBackups(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, recs)
}

// TestManagerBackup_ConcurrentSkipsWithoutFailRow proves the process-local
// single-flight guard: a backup attempted while another is in flight is a clean,
// typed skip (CodeConflict) — pgBackRest is never invoked and NO failure row is
// recorded, so an overlap (e.g. a manual backup during a scheduled one) can never
// raise a false backup-failed alert.
func TestManagerBackup_ConcurrentSkipsWithoutFailRow(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "should not run"})

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	// Simulate a backup already in flight by holding the single-flight guard.
	m.backupMu.Lock()
	defer m.backupMu.Unlock()

	_, err := m.Backup(ctx, TypeIncr)
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))

	// No pgBackRest invocation and no history row — the overlap left no trace.
	for _, c := range runner.Calls() {
		require.NotContains(t, c.Args, "backup")
	}
	recs, lerr := st.ListBackups(ctx, 10)
	require.NoError(t, lerr)
	require.Empty(t, recs)
}

// gateRunner wraps an inner Runner but holds the pgBackRest `backup` command at a
// barrier until release is closed (signalling started first), so a test can
// observe the intermediate "running" history row before the async run completes.
// Only the backup command is gated; info and everything else pass straight
// through.
type gateRunner struct {
	inner   exec.Runner
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func newGateRunner(inner exec.Runner) *gateRunner {
	return &gateRunner{inner: inner, started: make(chan struct{}), release: make(chan struct{})}
}

func isBackupCmd(spec exec.RunSpec) bool {
	for _, a := range spec.Args {
		if a == "backup" {
			return true
		}
	}
	return false
}

func (g *gateRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if isBackupCmd(spec) {
		g.once.Do(func() { close(g.started) })
		<-g.release
	}
	return g.inner.Run(ctx, spec)
}

func (g *gateRunner) DryRun() bool { return g.inner.DryRun() }

// TestManagerStartBackup_RunningRowThenSuccess proves the async lifecycle: a
// "running" row is visible immediately while pgBackRest runs, and the SAME row is
// updated in place to "success" (enriched from info) when it finishes — never a
// second row.
func TestManagerStartBackup_RunningRowThenSuccess(t *testing.T) {
	ctx := context.Background()
	fake := exec.NewFakeRunner()
	fake.On("backup", exec.FakeResponse{Stdout: "completed"})
	fake.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	gate := newGateRunner(fake)

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: gate, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	id, err := m.StartBackup(ctx, TypeFull)
	require.NoError(t, err)
	require.Positive(t, id)

	// Backup is gated mid-run: history shows exactly one row, marked running, with
	// no stop time yet.
	<-gate.started
	recs, err := st.ListBackups(ctx, 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "running", recs[0].Result)
	require.Equal(t, id, recs[0].ID)
	require.Nil(t, recs[0].StoppedAt)

	// Release the run; the same row resolves to success, enriched from info.
	close(gate.release)
	require.Eventually(t, func() bool {
		got, lerr := st.ListBackups(ctx, 10)
		return lerr == nil && len(got) == 1 && got[0].Result == "success"
	}, 2*time.Second, 5*time.Millisecond)

	recs, err = st.ListBackups(ctx, 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "success", recs[0].Result)
	require.Equal(t, "20260102-030000F_20260102-040000I", recs[0].Label)
	require.NotNil(t, recs[0].StoppedAt)

	// The single-flight guard is released once the run completes, so a follow-up
	// backup can start.
	require.True(t, m.backupMu.TryLock())
	m.backupMu.Unlock()
}

// TestManagerStartBackup_RunFailureUpdatesRowToFail proves a failed async run
// updates its running row to "fail" with the error, still a single row.
func TestManagerStartBackup_RunFailureUpdatesRowToFail(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{ExitCode: 50, Err: core.ExecError("pgbackrest failed")})

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	id, err := m.StartBackup(ctx, TypeIncr)
	require.NoError(t, err)
	require.Positive(t, id)

	require.Eventually(t, func() bool {
		got, lerr := st.ListBackups(ctx, 10)
		return lerr == nil && len(got) == 1 && got[0].Result == "fail"
	}, 2*time.Second, 5*time.Millisecond)

	recs, err := st.ListBackups(ctx, 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "fail", recs[0].Result)
	require.NotEmpty(t, recs[0].Error)
}

// TestManagerStartBackup_ConcurrentReturnsConflictNoRow proves an overlap is a
// clean inline conflict with NO history row (so it can never raise a false
// backup-failed alert), mirroring the synchronous Backup's single-flight skip.
func TestManagerStartBackup_ConcurrentReturnsConflictNoRow(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "should not run"})

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	// Simulate a backup already in flight by holding the single-flight guard.
	m.backupMu.Lock()
	defer m.backupMu.Unlock()

	id, err := m.StartBackup(ctx, TypeIncr)
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Zero(t, id)

	recs, lerr := st.ListBackups(ctx, 10)
	require.NoError(t, lerr)
	require.Empty(t, recs)
}

// TestManagerBackupPrepared_ConcurrentTriggerIsConflictNotPrepareFailure proves
// the config self-heal (stanza-create, which collides with a running backup's
// lock) runs under the single-flight guard: a second trigger while a backup is
// in flight gets the clean conflict and never runs prepare (P2-5).
func TestManagerBackupPrepared_ConcurrentTriggerIsConflictNotPrepareFailure(t *testing.T) {
	ctx := context.Background()
	fake := exec.NewFakeRunner()
	fake.On("backup", exec.FakeResponse{Stdout: "completed"})
	fake.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	gate := newGateRunner(fake)
	st := newTestStore(t)
	m := New(Options{Runner: gate, Store: st, Config: testConfig(), Logger: core.Discard()})

	var prepared int
	prepare := func(context.Context) error {
		prepared++
		return nil
	}
	id, err := m.StartBackupPrepared(ctx, TypeFull, prepare)
	require.NoError(t, err)
	require.NotZero(t, id)
	<-gate.started
	require.Equal(t, 1, prepared)

	lockClash := func(context.Context) error {
		return core.ExecError("backup: stanza-create for %q failed", "main")
	}
	_, err = m.StartBackupPrepared(ctx, TypeIncr, lockClash)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	_, err = m.BackupPrepared(ctx, TypeIncr, lockClash)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))

	close(gate.release)
	require.Eventually(t, func() bool {
		recs, _ := st.ListBackups(ctx, 10)
		return len(recs) == 1 && recs[0].Result == "success"
	}, 5*time.Second, 10*time.Millisecond)
}

// TestManagerBackupPrepared_PrepareFailureStopsBeforeBackup proves a failed
// prepare is returned as-is, pgBackRest backup never runs, no row is written, and
// the guard is released.
func TestManagerBackupPrepared_PrepareFailureStopsBeforeBackup(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "completed"})
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	st := newTestStore(t)
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Logger: core.Discard()})

	boom := func(context.Context) error { return core.ExecError("configure failed") }
	_, err := m.StartBackupPrepared(ctx, TypeFull, boom)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	_, err = m.BackupPrepared(ctx, TypeFull, boom)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	require.Zero(t, runner.CallCount())
	recs, _ := st.ListBackups(ctx, 10)
	require.Empty(t, recs)

	_, err = m.BackupPrepared(ctx, TypeFull, nil)
	require.NoError(t, err, "the guard must be released after a prepare failure")
}

// TestManagerStartBackup_ForeignOwnerHardStopNoRow proves a foreign-owned repo is
// a HARD STOP surfaced inline (no row, pgBackRest never invoked), mirroring
// Backup — the ownership claim runs synchronously before any row is inserted.
func TestManagerStartBackup_ForeignOwnerHardStopNoRow(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "should not run"})

	os := newFakeObjectStore()
	os.seedForeignMarker(t, 1*time.Minute) // recent => non-stale => HARD STOP
	owner := identity.NewOwner(testIdentity(), os, core.Discard())

	st := newTestStore(t)
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	id, err := m.StartBackup(ctx, TypeFull)
	require.Error(t, err)
	require.Equal(t, core.CodeOwnership, core.CodeOf(err))
	require.Zero(t, id)

	for _, c := range runner.Calls() {
		require.NotContains(t, c.Args, "backup")
	}
	recs, lerr := st.ListBackups(ctx, 10)
	require.NoError(t, lerr)
	require.Empty(t, recs)
}

func TestManagerBackup_NoOwnerDegrades(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "ok"})
	runner.On("info", exec.FakeResponse{Stdout: `[{"name":"main","backup":[]}]`})

	st := newTestStore(t)
	// testConfig configures no remote target (no bucket/endpoint), so the repo is
	// explicitly local-only and a nil Owner is allowed to proceed.
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Logger: core.Discard()})

	res, err := m.Backup(ctx, TypeFull)
	require.NoError(t, err)
	require.True(t, res.OK)
}

// TestManagerBackup_NilOwnerWithRemoteTargetFailsClosed proves the fail-closed
// guard: when a remote/S3 target is configured but no Owner is wired, Backup
// refuses (ownership error) and never invokes pgBackRest, rather than silently
// writing a shared repo without single-writer protection.
func TestManagerBackup_NilOwnerWithRemoteTargetFailsClosed(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "should not run"})

	cfg := testConfig()
	cfg.Backup.Bucket = "my-bucket" // remote target configured

	st := newTestStore(t)
	m := New(Options{Runner: runner, Store: st, Config: cfg, Logger: core.Discard()})

	_, err := m.Backup(ctx, TypeFull)
	require.Error(t, err)
	require.Equal(t, core.CodeOwnership, core.CodeOf(err))

	// pgBackRest must never have been invoked, and no history row written.
	require.Zero(t, runner.CallCount())
	recs, err := st.ListBackups(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, recs)
}

// TestManagerBackup_NilOwnerWithEndpointOnlyFailsClosed proves the guard also
// trips when only an endpoint (no bucket) names a remote target.
func TestManagerBackup_NilOwnerWithEndpointOnlyFailsClosed(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "should not run"})

	cfg := testConfig()
	cfg.Backup.Endpoint = "s3.us-west-002.backblazeb2.com"

	m := New(Options{Runner: runner, Config: cfg, Logger: core.Discard()})

	_, err := m.Backup(ctx, TypeFull)
	require.Error(t, err)
	require.Equal(t, core.CodeOwnership, core.CodeOf(err))
	require.Zero(t, runner.CallCount())
}

// TestManagerBackup_FailureRowPersistedOnCancelledCtx proves the terminal
// failure history row is written even when the operation ctx is already
// cancelled (e.g. a shutdown cancelled the backup): the record uses a detached
// context so the failure is not lost.
func TestManagerBackup_FailureRowPersistedOnCancelledCtx(t *testing.T) {
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{ExitCode: 50, Err: core.ExecError("pgbackrest failed")})

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	// Cancel the ctx before the run resolves; the terminal record must still land.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := m.Backup(ctx, TypeIncr)
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))

	// The fail row is persisted despite the cancelled operation ctx, because the
	// store write runs on a detached context.
	recs, err := st.ListBackups(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "fail", recs[0].Result)
	require.NotEmpty(t, recs[0].Error)
}

// TestManagerBackup_FailureRecordsInMemoryOutcomeWithoutStore proves the
// store-independent failure signal: a failed backup records its outcome in
// memory (LastOutcome → failed) even when NO history row is written at all (nil
// store). This is the path that keeps the backup-failed alert loud when a
// failed backup's history insert itself fails — the collector reads this signal.
func TestManagerBackup_FailureRecordsInMemoryOutcomeWithoutStore(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{ExitCode: 50, Err: core.ExecError("pgbackrest failed")})

	// No Store: recordBackup is a no-op, so the ONLY record of this failure is the
	// in-memory outcome.
	m := New(Options{Runner: runner, Config: testConfig(), Logger: core.Discard()})

	before := time.Now().UTC()
	_, err := m.Backup(ctx, TypeIncr)
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))

	at, failed, ok := m.LastOutcome()
	require.True(t, ok, "an attempted backup must leave an in-memory outcome")
	require.True(t, failed, "the run failed")
	require.False(t, at.Before(before), "outcome timestamp is the run's completion time")
}

// TestManagerBackup_SuccessRecordsInMemoryOutcome proves a successful backup
// records a non-failed in-memory outcome, so a recovery clears the signal even
// independent of the store.
func TestManagerBackup_SuccessRecordsInMemoryOutcome(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "completed"})
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})

	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	_, err := m.Backup(ctx, TypeFull)
	require.NoError(t, err)

	_, failed, ok := m.LastOutcome()
	require.True(t, ok)
	require.False(t, failed, "a successful backup must clear the in-memory failure signal")
}

// TestManagerBackup_NoBackupLeavesOutcomeUnset proves a manager that never ran a
// backup reports no in-memory outcome, so a fresh box is not treated as failed.
func TestManagerBackup_NoBackupLeavesOutcomeUnset(t *testing.T) {
	m := New(Options{Runner: exec.NewFakeRunner(), Config: testConfig(), Logger: core.Discard()})
	_, _, ok := m.LastOutcome()
	require.False(t, ok)
}

func TestManagerBackup_InvalidStanza(t *testing.T) {
	runner := exec.NewFakeRunner()
	cfg := testConfig()
	cfg.Stanza = "Invalid Stanza"
	m := New(Options{Runner: runner, Config: cfg, Logger: core.Discard()})
	_, err := m.Backup(context.Background(), TypeFull)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Zero(t, runner.CallCount())
}

func TestManagerRestore_RequiresConfirmation(t *testing.T) {
	runner := exec.NewFakeRunner()
	runner.On("restore", exec.FakeResponse{Stdout: "ok"})
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())

	m := New(Options{Runner: runner, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	// Wrong confirmation -> safety error, restore never runs.
	_, err := m.Restore(context.Background(), nil, false, "wrong")
	require.Error(t, err)
	require.Equal(t, core.CodeSafety, core.CodeOf(err))
	require.Zero(t, runner.CallCount())
}

func TestManagerRestore_Confirmed(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	// A safety backup is taken before the destructive restore, so the runner must
	// answer the pre-restore backup + its info refresh as well as the restore.
	runner.On("backup", exec.FakeResponse{Stdout: "ok"})
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	runner.On("restore", exec.FakeResponse{Stdout: "ok"})

	// Repo is unclaimed (empty store) -> Verify returns NotFound, which is fine
	// for a read-side restore.
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	res, err := m.Restore(ctx, nil, true, "main")
	require.NoError(t, err)
	require.True(t, res.OK)

	// The safety backup label is surfaced as the operator's recovery point.
	require.NotEmpty(t, res.Data["safety_backup_label"])

	// Verify the restore command actually ran with --delta. It is the last call,
	// after the safety backup + info refresh.
	calls := runner.Calls()
	restoreCall := calls[len(calls)-1]
	require.Contains(t, restoreCall.Args, "restore")
	require.Contains(t, restoreCall.Args, "--delta")
}

func TestManagerRestore_PITRConfirmed(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "ok"})
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	runner.On("restore", exec.FakeResponse{Stdout: "ok"})
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	tm := time.Date(2026, 6, 21, 0, 0, 0, 0, time.UTC)
	res, err := m.Restore(ctx, &RecoveryTarget{Time: &tm}, false, "main")
	require.NoError(t, err)
	require.Equal(t, true, res.Data["pitr"])
}

// TestManagerRestore_TakesSafetyBackupFirst proves the Safety DNA: before the
// destructive restore overwrites the live cluster, a full safety backup runs and
// is recorded in history, and the restore command runs strictly after it.
func TestManagerRestore_TakesSafetyBackupFirst(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "ok"})
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	runner.On("restore", exec.FakeResponse{Stdout: "ok"})

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	res, err := m.Restore(ctx, nil, false, "main")
	require.NoError(t, err)
	require.True(t, res.OK)
	require.NotEmpty(t, res.Data["safety_backup_label"])

	// The safety backup must have been written to history as a full backup.
	recs, err := st.ListBackups(ctx, 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "success", recs[0].Result)
	require.Equal(t, "full", recs[0].BackupType)

	// The backup command must precede the restore command in call order.
	var backupIdx, restoreIdx = -1, -1
	for i, c := range runner.Calls() {
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, "backup") && backupIdx == -1 {
			backupIdx = i
		}
		if strings.Contains(joined, "restore") {
			restoreIdx = i
		}
	}
	require.GreaterOrEqual(t, backupIdx, 0)
	require.GreaterOrEqual(t, restoreIdx, 0)
	require.Less(t, backupIdx, restoreIdx, "safety backup must run before the restore")
}

// TestManagerRestore_SafetyBackupFailureHardStops proves that if the pre-restore
// safety backup fails, the restore is refused (HARD STOP) and pgBackRest restore
// is never invoked — the live cluster is left untouched.
func TestManagerRestore_SafetyBackupFailureHardStops(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{ExitCode: 50, Err: core.ExecError("pgbackrest backup failed")})
	runner.On("restore", exec.FakeResponse{Stdout: "should not run"})

	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	_, err := m.Restore(ctx, nil, false, "main")
	require.Error(t, err)
	require.Equal(t, core.CodeSafety, core.CodeOf(err))

	// Restore must never have been invoked.
	for _, c := range runner.Calls() {
		require.NotContains(t, c.Args, "restore")
	}
}

func TestManagerRestore_SafetySucceedsButRestoreFails(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("backup", exec.FakeResponse{Stdout: "ok"})
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	runner.On("restore", exec.FakeResponse{ExitCode: 1, Err: core.ExecError("pgbackrest restore failed")})

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	_, err := m.Restore(ctx, nil, false, "main")
	require.Error(t, err)
	require.Contains(t, err.Error(), "restore failed")

	// The safety backup must still be recorded as a success in history.
	recs, err := st.ListBackups(ctx, 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "success", recs[0].Result)
	require.Equal(t, "full", recs[0].BackupType)
}

func TestManagerRestore_ForeignOwnerHardStop(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("restore", exec.FakeResponse{Stdout: "should not run"})

	os := newFakeObjectStore()
	os.seedForeignMarker(t, 1*time.Minute) // non-stale foreign owner
	owner := identity.NewOwner(testIdentity(), os, core.Discard())

	m := New(Options{Runner: runner, Config: testConfig(), Owner: owner, Logger: core.Discard()})
	_, err := m.Restore(ctx, nil, false, "main")
	require.Error(t, err)
	require.Equal(t, core.CodeOwnership, core.CodeOf(err))
	require.Zero(t, runner.CallCount())
}

// TestManagerRestoreTest_SuccessRecordsHistory proves a passing repo
// verification records a "success" restore-test row, labels the verified backup,
// and — crucially — runs `pgbackrest verify` and NEVER restore/backup, so it can
// never touch the live data directory.
func TestManagerRestoreTest_SuccessRecordsHistory(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	runner.On("verify", exec.FakeResponse{Stdout: "repository ok"})

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	res, err := m.RestoreTest(ctx)
	require.NoError(t, err)
	require.True(t, res.OK)
	require.Equal(t, "pgbackrest verify", res.Data["method"])

	recs, err := st.ListRestoreTests(ctx, 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "success", recs[0].Result)
	// Labelled with the newest backup from the info refresh.
	require.Equal(t, "20260102-030000F_20260102-040000I", recs[0].SourceLabel)
	// verify performs no restore, so no rows are counted — must stay honest at 0.
	require.Zero(t, recs[0].VerifiedRows)

	// A restore test must NEVER invoke restore or backup against the live cluster.
	for _, c := range runner.Calls() {
		require.NotContains(t, c.Args, "restore")
		require.NotContains(t, c.Args, "backup")
	}
	// And it must actually have run verify.
	require.NotZero(t, len(runner.Calls()))
	require.Contains(t, runner.Calls()[len(runner.Calls())-1].Args, "verify")
}

// TestManagerRestoreTest_FailureRecordsFailRow proves a failed verification is
// recorded as a "fail" restore-test row (so the surfacing shows danger) and the
// underlying exec error is returned.
func TestManagerRestoreTest_FailureRecordsFailRow(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	runner.On("verify", exec.FakeResponse{ExitCode: 28, Err: core.ExecError("checksum mismatch")})

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	_, err := m.RestoreTest(ctx)
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))

	recs, err := st.ListRestoreTests(ctx, 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "fail", recs[0].Result)
	require.NotEmpty(t, recs[0].Detail)
}

// TestManagerRestoreTest_FailRowPersistedOnCancelledCtx proves the fail row is
// recorded on a detached context even when the operation ctx is already
// cancelled (e.g. shutdown), so a failed verification is never silently lost.
func TestManagerRestoreTest_FailRowPersistedOnCancelledCtx(t *testing.T) {
	runner := exec.NewFakeRunner()
	runner.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	runner.On("verify", exec.FakeResponse{ExitCode: 28, Err: core.ExecError("checksum mismatch")})

	st := newTestStore(t)
	owner := identity.NewOwner(testIdentity(), newFakeObjectStore(), core.Discard())
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := m.RestoreTest(ctx)
	require.Error(t, err)

	recs, err := st.ListRestoreTests(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "fail", recs[0].Result)
}

// TestManagerRestoreTest_ForeignOwnerHardStop proves a foreign-owned repo is a
// HARD STOP: verify is never invoked and no restore-test row is written.
func TestManagerRestoreTest_ForeignOwnerHardStop(t *testing.T) {
	ctx := context.Background()
	runner := exec.NewFakeRunner()
	runner.On("verify", exec.FakeResponse{Stdout: "should not run"})

	os := newFakeObjectStore()
	os.seedForeignMarker(t, 1*time.Minute) // non-stale foreign owner
	owner := identity.NewOwner(testIdentity(), os, core.Discard())

	st := newTestStore(t)
	m := New(Options{Runner: runner, Store: st, Config: testConfig(), Owner: owner, Logger: core.Discard()})

	_, err := m.RestoreTest(ctx)
	require.Error(t, err)
	require.Equal(t, core.CodeOwnership, core.CodeOf(err))

	require.Zero(t, runner.CallCount())
	recs, err := st.ListRestoreTests(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, recs)
}

func TestManagerRestoreTest_InvalidStanza(t *testing.T) {
	runner := exec.NewFakeRunner()
	cfg := testConfig()
	cfg.Stanza = "Invalid Stanza"
	m := New(Options{Runner: runner, Config: cfg, Logger: core.Discard()})
	_, err := m.RestoreTest(context.Background())
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Zero(t, runner.CallCount())
}

func TestManagerRestore_InvalidTarget(t *testing.T) {
	tm := time.Now()
	m := New(Options{Runner: exec.NewFakeRunner(), Config: testConfig(), Logger: core.Discard()})
	_, err := m.Restore(context.Background(), &RecoveryTarget{Time: &tm, XID: "1"}, false, "main")
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

// TestManagerWithBackupGuard_ConflictsWithRunningBackup proves non-backup repo
// work (config self-heal on a settings save, stanza-upgrade after a major
// upgrade) is refused with a clean conflict while a backup holds the guard, never
// runs fn, and runs normally once the guard is free.
func TestManagerWithBackupGuard_ConflictsWithRunningBackup(t *testing.T) {
	ctx := context.Background()
	fake := exec.NewFakeRunner()
	fake.On("backup", exec.FakeResponse{Stdout: "completed"})
	fake.On("info", exec.FakeResponse{Stdout: sampleInfoJSON})
	gate := newGateRunner(fake)
	st := newTestStore(t)
	m := New(Options{Runner: gate, Store: st, Config: testConfig(), Logger: core.Discard()})

	_, err := m.StartBackup(ctx, TypeFull)
	require.NoError(t, err)
	<-gate.started

	ran := false
	err = m.WithBackupGuard(ctx, func(context.Context) error { ran = true; return nil })
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.False(t, ran, "fn must not run while a backup holds the guard")

	close(gate.release)
	require.Eventually(t, func() bool {
		return m.WithBackupGuard(ctx, func(context.Context) error { ran = true; return nil }) == nil
	}, 5*time.Second, 10*time.Millisecond)
	require.True(t, ran)

	// While fn holds the guard, a backup is the clean overlap conflict.
	err = m.WithBackupGuard(ctx, func(ctx context.Context) error {
		_, berr := m.Backup(ctx, TypeIncr)
		return berr
	})
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
}
