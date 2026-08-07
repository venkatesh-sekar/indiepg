package telemetry

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newNoOpExporter(t *testing.T) *Exporter {
	t.Helper()
	exp, err := NewExporter(context.Background(), Options{
		Config:     config.Default(),
		InstanceID: "test",
		Logger:     core.Discard(),
	})
	require.NoError(t, err)
	return exp
}

// currentSampleSnapshot keeps collector-buffer tests inside the production
// retention window. sampleSnapshot deliberately has a fixed timestamp for
// deterministic value/export tests, but the collector prunes against the real
// clock after every first sample.
func currentSampleSnapshot() Snapshot {
	snap := sampleSnapshot()
	snap.TakenAt = time.Now().UTC()
	return snap
}

func TestCollectorSampleOnceBuffersAndRecords(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	exp := newNoOpExporter(t)

	want := currentSampleSnapshot()
	c := NewCollector(SamplerFunc(func(context.Context) (Snapshot, error) {
		return want, nil
	}), st, exp, core.Discard())

	got, err := c.SampleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, want.CPUPercent, got.CPUPercent)

	// Every metric was buffered into the store.
	for _, key := range MetricKeys {
		rows, err := st.RecentSamples(ctx, key, time.Time{})
		require.NoError(t, err)
		require.Lenf(t, rows, 1, "expected one buffered row for %q", key)
		expVal, _ := want.Value(key)
		require.InDelta(t, expVal, rows[0].Value, 1e-9)
		require.Equal(t, "{}", rows[0].Labels)
	}
}

func TestCollectorSampleOncePropagatesSamplerError(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	sentinel := errors.New("sampler boom")
	c := NewCollector(SamplerFunc(func(context.Context) (Snapshot, error) {
		return Snapshot{}, sentinel
	}), st, nil, core.Discard())

	_, err := c.SampleOnce(ctx)
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
	require.ErrorIs(t, err, sentinel, "underlying cause must be wrapped")

	// Nothing was buffered.
	rows, err := st.RecentSamples(ctx, MetricCPUPercent, time.Time{})
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestCollectorSampleOnceNoSampler(t *testing.T) {
	c := NewCollector(nil, nil, nil, core.Discard())
	_, err := c.SampleOnce(context.Background())
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

func TestCollectorNilStoreSkipsBuffering(t *testing.T) {
	ctx := context.Background()
	exp := newNoOpExporter(t)
	c := NewCollector(SamplerFunc(func(context.Context) (Snapshot, error) {
		return sampleSnapshot(), nil
	}), nil, exp, core.Discard())

	// No store: must not panic, must still return the snapshot and record.
	got, err := c.SampleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, sampleSnapshot().TPS, got.TPS)
}

func TestCollectorNilExporterSkipsRecording(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	c := NewCollector(SamplerFunc(func(context.Context) (Snapshot, error) {
		return currentSampleSnapshot(), nil
	}), st, nil, core.Discard())

	_, err := c.SampleOnce(ctx)
	require.NoError(t, err)

	rows, err := st.RecentSamples(ctx, MetricTPS, time.Time{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

func TestCollectorNilLoggerIsSafe(t *testing.T) {
	c := NewCollector(SamplerFunc(func(context.Context) (Snapshot, error) {
		return sampleSnapshot(), nil
	}), nil, nil, nil)
	require.NotNil(t, c.log)
	_, err := c.SampleOnce(context.Background())
	require.NoError(t, err)
}

func ptrTime(t time.Time) *time.Time { return &t }

func zeroBackupSampler() Sampler {
	// Mirror the real host/Postgres sampler, which never sets backup fields.
	return SamplerFunc(func(context.Context) (Snapshot, error) { return Snapshot{}, nil })
}

func TestCollectorEnrichesBackupFailureFromStore(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	// An older success then a newer failure: a good backup still exists, but the
	// latest scheduled attempt failed — failed must be loud (1) immediately while
	// the age still reflects the last success.
	_, err := st.InsertBackup(ctx, store.BackupRecord{
		BackupType: "full", Result: "success",
		StartedAt: time.Now().Add(-3 * time.Hour),
		StoppedAt: ptrTime(time.Now().Add(-3*time.Hour + time.Minute)),
	})
	require.NoError(t, err)
	_, err = st.InsertBackup(ctx, store.BackupRecord{
		BackupType: "incr", Result: "fail",
		StartedAt: time.Now().Add(-1 * time.Hour),
	})
	require.NoError(t, err)

	c := NewCollector(zeroBackupSampler(), st, nil, core.Discard())
	got, err := c.SampleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1.0, got.LastBackupFailed, "latest attempt failed")
	require.InDelta(t, (3 * time.Hour).Seconds(), got.LastBackupAgeSeconds, 120,
		"age comes from the last successful backup, not the failed one")
}

func TestCollectorEnrichesBackupSuccessClearsFailed(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	_, err := st.InsertBackup(ctx, store.BackupRecord{
		BackupType: "full", Result: "success",
		StartedAt: time.Now().Add(-30 * time.Minute),
		StoppedAt: ptrTime(time.Now().Add(-29 * time.Minute)),
	})
	require.NoError(t, err)

	c := NewCollector(zeroBackupSampler(), st, nil, core.Discard())
	got, err := c.SampleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 0.0, got.LastBackupFailed, "latest attempt succeeded")
	require.Greater(t, got.LastBackupAgeSeconds, 0.0)
}

func TestCollectorNoBackupsLeavesBackupFieldsZero(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	// A fresh box with no backups yet must not be reported as "failed".
	c := NewCollector(zeroBackupSampler(), st, nil, core.Discard())
	got, err := c.SampleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 0.0, got.LastBackupFailed)
	require.Equal(t, 0.0, got.LastBackupAgeSeconds)
}

// fakeBackupOutcome is a store-independent backup-outcome source for tests.
type fakeBackupOutcome struct {
	at     time.Time
	failed bool
	ok     bool
}

func (f fakeBackupOutcome) LastOutcome() (time.Time, bool, bool) { return f.at, f.failed, f.ok }

// TestCollectorBackupFailureFromInMemoryOutcomeWhenStoreStale is the regression
// for the silent backup-failed alert: a scheduled backup FAILED but its history
// insert ALSO failed, so the newest persisted row is the prior SUCCESS. The
// in-memory outcome (newer than that stale row) must still raise the alert.
func TestCollectorBackupFailureFromInMemoryOutcomeWhenStoreStale(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	// The only persisted row is an old success — the recent failure never made it
	// to the store.
	_, err := st.InsertBackup(ctx, store.BackupRecord{
		BackupType: "full", Result: "success",
		StartedAt: time.Now().Add(-3 * time.Hour),
		StoppedAt: ptrTime(time.Now().Add(-3*time.Hour + time.Minute)),
	})
	require.NoError(t, err)

	c := NewCollector(zeroBackupSampler(), st, nil, core.Discard())
	c.UseBackupOutcome(fakeBackupOutcome{at: time.Now().Add(-1 * time.Minute), failed: true, ok: true})

	got, err := c.SampleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1.0, got.LastBackupFailed,
		"a failed backup whose history insert failed must still fire the alert")
	require.Greater(t, got.LastBackupAgeSeconds, 0.0,
		"age still reflects the last successful backup")
}

// TestCollectorInMemoryRecoveryClearsStaleStoreFailure proves the in-memory
// signal also clears: a newer in-memory SUCCESS overrides an older stored fail.
func TestCollectorInMemoryRecoveryClearsStaleStoreFailure(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	_, err := st.InsertBackup(ctx, store.BackupRecord{
		BackupType: "incr", Result: "fail",
		StartedAt: time.Now().Add(-2 * time.Hour),
	})
	require.NoError(t, err)

	c := NewCollector(zeroBackupSampler(), st, nil, core.Discard())
	c.UseBackupOutcome(fakeBackupOutcome{at: time.Now().Add(-1 * time.Minute), failed: false, ok: true})

	got, err := c.SampleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 0.0, got.LastBackupFailed, "a newer in-memory success clears the signal")
}

// TestCollectorStoreWinsOnTieOrNewer proves the persisted row stays authoritative
// when it is at least as recent as the in-memory outcome (the normal path: both
// agree, store row carries richer detail).
func TestCollectorStoreWinsOnTieOrNewer(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	_, err := st.InsertBackup(ctx, store.BackupRecord{
		BackupType: "incr", Result: "fail",
		StartedAt: time.Now().Add(-1 * time.Minute),
	})
	require.NoError(t, err)

	c := NewCollector(zeroBackupSampler(), st, nil, core.Discard())
	// An OLDER in-memory success must not override the newer stored failure.
	c.UseBackupOutcome(fakeBackupOutcome{at: time.Now().Add(-2 * time.Hour), failed: false, ok: true})

	got, err := c.SampleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1.0, got.LastBackupFailed, "the newer stored failure stays authoritative")
}

// TestCollectorInMemoryOnlyOutcome proves the in-memory outcome drives the signal
// when there are no stored rows at all (e.g. the very first backup's insert
// failed) — a real failure still fires rather than reading as a fresh box.
func TestCollectorInMemoryOnlyOutcome(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	c := NewCollector(zeroBackupSampler(), st, nil, core.Discard())
	c.UseBackupOutcome(fakeBackupOutcome{at: time.Now(), failed: true, ok: true})

	got, err := c.SampleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1.0, got.LastBackupFailed)
}

func TestCollectorMultipleCyclesAccumulate(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	c := NewCollector(SamplerFunc(func(context.Context) (Snapshot, error) {
		return currentSampleSnapshot(), nil
	}), st, nil, core.Discard())

	const cycles = 3
	for i := 0; i < cycles; i++ {
		_, err := c.SampleOnce(ctx)
		require.NoError(t, err)
	}

	rows, err := st.RecentSamples(ctx, MetricCPUPercent, time.Time{})
	require.NoError(t, err)
	require.Len(t, rows, cycles)
}
