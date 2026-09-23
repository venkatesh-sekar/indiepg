package backup

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// sampleInfoJSON's earliest backup started 2026-01-01 03:00:00 UTC (unix
// 1767236400). These tests pin the recovery-target preflight to that boundary.
var earliestSampleBackupStart = time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)

// TestManagerRestore_RejectsTargetBeforeEarliestBackup proves a TIME target that
// predates the earliest available backup is rejected LOUDLY and EARLY — before
// any destructive step. Recovery replays WAL forward from a base backup, so a
// target earlier than every backup can never be reached; letting pgBackRest
// discover that would fail partway through, after the live cluster is already
// stopped and a safety backup taken. The preflight refuses up front instead.
func TestManagerRestore_RejectsTargetBeforeEarliestBackup(t *testing.T) {
	events := &[]string{}
	m, fake := newRestoreManager(t, events, &recordingCluster{events: events}, nil)

	before := earliestSampleBackupStart.Add(-1 * time.Hour)
	_, err := m.Restore(context.Background(), &RecoveryTarget{Time: &before}, false, "main")

	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err),
		"an unreachable target is an operator/validation error, not an exec failure")
	require.Contains(t, err.Error(), "before the earliest available backup",
		"the error must name why the target is unreachable")

	// The whole point of a preflight: nothing destructive runs. The cluster is
	// never stopped, and neither the safety backup nor the restore is issued.
	require.Empty(t, *events,
		"a rejected target must not stop/start the live cluster")
	for _, c := range fake.Calls() {
		joined := strings.Join(c.Args, " ")
		require.NotContains(t, joined, "restore",
			"pgBackRest restore must not run for an unreachable target")
		require.NotContains(t, joined, "backup",
			"the destructive safety backup must not run for an unreachable target")
	}
}

// TestManagerRestore_AllowsTargetAtEarliestBackupStart proves the preflight is
// conservative: a target exactly at the earliest backup's start is NOT rejected.
// The guard only refuses targets it can PROVE are unreachable (strictly earlier
// than every backup); anything at/after the earliest backup is left to pgBackRest,
// the final arbiter. This guarantees the preflight never false-rejects a
// legitimately recoverable target.
func TestManagerRestore_AllowsTargetAtEarliestBackupStart(t *testing.T) {
	events := &[]string{}
	m, _ := newRestoreManager(t, events, &recordingCluster{events: events}, nil)

	atStart := earliestSampleBackupStart
	res, err := m.Restore(context.Background(), &RecoveryTarget{Time: &atStart}, false, "main")

	require.NoError(t, err)
	require.True(t, res.OK)
	require.Equal(t, []string{"stop", "restore", "start"}, *events,
		"a target at/after the earliest backup proceeds through the normal restore sequence")
}

// TestManagerRestore_PreflightSkipsNonTimeTarget locks the TIME-only scope: an
// xid/lsn/name target has no wall-clock to compare against backup start times, so
// the preflight must leave it entirely to pgBackRest and proceed with the restore.
// This guards against a future refactor that starts (wrongly) range-checking
// non-TIME targets here.
func TestManagerRestore_PreflightSkipsNonTimeTarget(t *testing.T) {
	events := &[]string{}
	m, _ := newRestoreManager(t, events, &recordingCluster{events: events}, nil)

	res, err := m.Restore(context.Background(), &RecoveryTarget{XID: "1"}, false, "main")

	require.NoError(t, err)
	require.True(t, res.OK)
	require.Equal(t, []string{"stop", "restore", "start"}, *events,
		"a non-TIME target is not preflighted and proceeds through the normal restore")
}

// TestManagerRestore_PreflightFailsOpenWhenInfoUnavailable proves the preflight
// fails OPEN: if the repo can't be enumerated, even a target that would otherwise
// be rejected proceeds. Wrongly refusing recovery (the most data-critical
// operation) on a transient `info` hiccup would be worse than a late pgBackRest
// error — so uncertainty defers to pgBackRest rather than blocking.
func TestManagerRestore_PreflightFailsOpenWhenInfoUnavailable(t *testing.T) {
	events := &[]string{}
	fake := exec.NewFakeRunner()
	fake.On("backup", exec.FakeResponse{Stdout: "ok"})
	fake.On("info", exec.FakeResponse{ExitCode: 1, Err: core.ExecError("info boom")})
	fake.On("restore", exec.FakeResponse{Stdout: "restored"})
	m := New(Options{
		Runner:  &orderRunner{inner: fake, events: events},
		Store:   newTestStore(t),
		Config:  testConfig(),
		Logger:  core.Discard(),
		Cluster: &recordingCluster{events: events},
	})

	before := earliestSampleBackupStart.Add(-1 * time.Hour)
	res, err := m.Restore(context.Background(), &RecoveryTarget{Time: &before}, false, "main")

	require.NoError(t, err, "an info failure must not block recovery")
	require.True(t, res.OK)
	require.Equal(t, []string{"stop", "restore", "start"}, *events,
		"the restore proceeds when the target can't be preflighted")
}

// TestEarliestBackupStart locks the boundary helper: it returns the minimum
// non-zero start time and ignores backups with an unknown (zero) start, and
// reports not-found when no backup carries a usable start time — the branch that
// makes the preflight fail open on incomplete pgBackRest metadata.
func TestEarliestBackupStart(t *testing.T) {
	newer := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	older := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	got, ok := earliestBackupStart([]BackupInfo{
		{Label: "newer", StartTime: newer},
		{Label: "zero", StartTime: time.Time{}}, // unknown start — must be ignored
		{Label: "older", StartTime: older},
	})
	require.True(t, ok)
	require.Equal(t, older, got, "earliest is the minimum non-zero start time")

	_, ok = earliestBackupStart([]BackupInfo{{Label: "no-start"}})
	require.False(t, ok, "no usable start time -> not found (preflight fails open)")

	_, ok = earliestBackupStart(nil)
	require.False(t, ok, "no backups -> not found")
}

// TestChooseRestoreSetSkipsSafetyBackup locks the xid/lsn/name set-pin: the
// restore must base off a set OLDER than the just-taken safety backup, never the
// safety backup itself (whose state already postdates the target). Critically it
// must still skip the safety backup when its label is UNKNOWN (an empty label
// from a failed post-backup info enrichment) — the newest set is the safety
// backup regardless, so pinning to it would make an xid recovery unreachable.
// expiringRunner answers `info` with before until a pgBackRest backup has run,
// then with after, modelling a safety backup whose expire removed older sets.
type expiringRunner struct {
	inner         *exec.FakeRunner
	before, after string
	backedUp      bool
}

func (r *expiringRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	joined := strings.Join(spec.Args, " ")
	switch {
	case strings.HasSuffix(joined, " backup"):
		r.backedUp = true
	case strings.HasSuffix(joined, " info"):
		out := r.before
		if r.backedUp {
			out = r.after
		}
		res, err := r.inner.Run(ctx, spec)
		res.Stdout = out
		return res, err
	}
	return r.inner.Run(ctx, spec)
}

func (r *expiringRunner) DryRun() bool { return false }

// TestManagerRestore_SafetyBackupSkipsExpireAndPreflightRerunsBeforeStop proves
// the safety backup runs with --expire-auto=n, and that reachability is checked
// again after it: if the repo no longer holds a base for the target, the restore
// is refused while the live cluster is still up (P2-7).
func TestManagerRestore_SafetyBackupSkipsExpireAndPreflightRerunsBeforeStop(t *testing.T) {
	events := &[]string{}
	fake := exec.NewFakeRunner()
	fake.On("backup", exec.FakeResponse{Stdout: "ok"})
	fake.On("restore", exec.FakeResponse{Stdout: "ok"})
	// After the safety backup only the incr (started 2026-01-02 03:00) is left.
	var parsed []map[string]any
	require.NoError(t, json.Unmarshal([]byte(sampleInfoJSON), &parsed))
	parsed[0]["backup"] = parsed[0]["backup"].([]any)[1:]
	after, err := json.Marshal(parsed)
	require.NoError(t, err)
	runner := &expiringRunner{inner: fake, before: sampleInfoJSON, after: string(after)}
	m := New(Options{Runner: runner, Store: newTestStore(t), Config: testConfig(),
		Logger: core.Discard(), Cluster: &recordingCluster{events: events}})

	target := earliestSampleBackupStart.Add(1 * time.Hour)
	_, err = m.Restore(context.Background(), &RecoveryTarget{Time: &target}, false, "main")
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Empty(t, *events, "the cluster must not be stopped once the target is unreachable")

	var sawSafety bool
	for _, c := range fake.Calls() {
		joined := strings.Join(c.Args, " ")
		require.NotContains(t, joined, "restore")
		if strings.HasSuffix(joined, " backup") {
			sawSafety = true
			require.Contains(t, c.Args, "--expire-auto=n")
		}
	}
	require.True(t, sawSafety, "the safety backup must have run")
}

func TestChooseRestoreSetSkipsSafetyBackup(t *testing.T) {
	t3 := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC) // newest = the safety backup
	t2 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	backups := []BackupInfo{ // newest-first, as Info returns
		{Label: "safety", StopTime: t3},
		{Label: "mid", StopTime: t2},
		{Label: "old", StopTime: t1},
	}
	target := &RecoveryTarget{XID: "500"}

	// Known safety label: skip it, pin the newest older set.
	require.Equal(t, "mid", chooseRestoreSet(target, "safety", backups))

	// UNKNOWN safety label (enrichment failed): must NOT return the newest set
	// ("safety") — that is the regression. The newest set is presumed to be the
	// safety backup and is skipped, so the next set is chosen.
	require.Equal(t, "mid", chooseRestoreSet(target, "", backups))
}
