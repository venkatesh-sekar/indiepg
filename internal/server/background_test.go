package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/alert"
	"github.com/venkatesh-sekar/indiepg/internal/store"
	"github.com/venkatesh-sekar/indiepg/internal/telemetry"
)

// TestSeedDefaultAlertRulesIsIdempotentAndPreservesEdits proves the startup seed
// installs every shipped rule on a fresh store, never duplicates on re-run, and
// never overwrites an operator's edit (a disabled rule stays disabled).
func TestSeedDefaultAlertRulesIsIdempotentAndPreservesEdits(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()

	// Fresh store: a seed installs exactly the default set.
	require.NoError(t, srv.seedDefaultAlertRules(ctx))
	got, err := st.ListAlerts(ctx)
	require.NoError(t, err)
	require.Len(t, got, len(alert.DefaultRules()))

	// Operator disables one rule.
	var pgDown bool
	for _, rec := range got {
		if rec.ID == "pg-down" {
			rec.Enabled = false
			require.NoError(t, st.UpsertAlert(ctx, rec))
			pgDown = true
		}
	}
	require.True(t, pgDown, "expected a default pg-down rule to disable")

	// Re-seeding must not duplicate or re-enable the operator's edit.
	require.NoError(t, srv.seedDefaultAlertRules(ctx))
	after, err := st.ListAlerts(ctx)
	require.NoError(t, err)
	require.Len(t, after, len(alert.DefaultRules()), "re-seed must not duplicate rules")
	for _, rec := range after {
		if rec.ID == "pg-down" {
			require.False(t, rec.Enabled, "re-seed must not re-enable an operator-disabled rule")
		}
	}
}

// TestStartBackgroundJobsRegistersScheduledBackups proves the runtime actually
// schedules full + incremental backups (the alert loop alone made the gap loud;
// this is the fix that makes a left-alone box back itself up). It also confirms
// the telemetry/alert loop stays registered alongside them.
func TestStartBackgroundJobsRegistersScheduledBackups(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.startBackgroundJobs(context.Background())
	defer srv.stopBackgroundJobs()

	names := map[string]bool{}
	for _, j := range srv.sched.Jobs() {
		names[j.Name] = true
	}
	require.True(t, names[fullBackupJob], "full backup must be scheduled so a left-alone box still backs up")
	require.True(t, names[incrementalBackupJob], "incremental backup must be scheduled")
	require.True(t, names[restoreTestJob], "restore verification must be scheduled so backups are proven recoverable without a manual click")
	require.True(t, names[telemetrySampleJob], "telemetry/alert loop must remain scheduled")
	require.True(t, names[migrationSessionSweepJob], "expired ssh-less migration dumps must be swept from S3")
}

// TestSweepExpiredMigrationSessionsNoS3 proves the sweep is a harmless no-op when
// no S3 target is configured (there can be no sessions).
func TestSweepExpiredMigrationSessionsNoS3(t *testing.T) {
	srv, _ := newTestServer(t)
	require.Nil(t, srv.migrateService())
	require.NoError(t, srv.sweepExpiredMigrationSessions(context.Background()))
}

// TestStartBackgroundJobsEmptyRestoreTestScheduleDisables proves an empty
// restore-test schedule is the operator's explicit opt-out: the job is not
// registered (rather than erroring or scheduling a broken job).
func TestStartBackgroundJobsEmptyRestoreTestScheduleDisables(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.cfg.Schedules.RestoreTest = ""
	srv.startBackgroundJobs(context.Background())
	defer srv.stopBackgroundJobs()

	for _, j := range srv.sched.Jobs() {
		require.NotEqual(t, restoreTestJob, j.Name, "an empty schedule must not register the job")
	}
}

// TestStartBackgroundJobsEmptyScheduleDisablesBackup proves an empty schedule
// disables that backup job (the operator's explicit opt-out) rather than erroring
// or scheduling a broken job.
func TestStartBackgroundJobsEmptyScheduleDisablesBackup(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.cfg.Schedules.FullBackup = ""
	srv.startBackgroundJobs(context.Background())
	defer srv.stopBackgroundJobs()

	for _, j := range srv.sched.Jobs() {
		require.NotEqual(t, fullBackupJob, j.Name, "an empty schedule must not register the job")
	}
}

// TestRunTelemetryCycleFiresAndDispatches drives one full cycle end-to-end: a
// breaching snapshot is sampled, the engine fires the backup-failed rule, and the
// firing event is delivered to a configured webhook channel. This is the proof
// that the previously-dormant alert loop now actually notifies.
func TestRunTelemetryCycleFiresAndDispatches(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()

	require.NoError(t, srv.seedDefaultAlertRules(ctx))

	// A breaching snapshot: the most recent backup failed. backup-failed has
	// For:0, so it fires on the first cycle; nothing else breaches immediately.
	srv.collector = telemetry.NewCollector(
		telemetry.SamplerFunc(func(context.Context) (telemetry.Snapshot, error) {
			return telemetry.Snapshot{LastBackupFailed: 1}, nil
		}), st, nil, srv.log)

	// Capture webhook deliveries. The alert package's wire payload is unexported,
	// so decode into the subset of fields this test asserts on.
	type webhookDelivery struct {
		Event string `json:"event"`
		Rule  string `json:"rule"`
	}
	var (
		mu       sync.Mutex
		received []webhookDelivery
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p webhookDelivery
		_ = json.Unmarshal(body, &p)
		mu.Lock()
		received = append(received, p)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts.Close)

	// Configure an enabled webhook channel pointed at the test server.
	raw, err := json.Marshal([]alertChannelConfig{{Kind: "webhook", Enabled: true, WebhookURL: ts.URL}})
	require.NoError(t, err)
	require.NoError(t, st.SetConfig(ctx, alertChannelsConfigKey, string(raw)))

	require.NoError(t, srv.runTelemetryCycle(ctx))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, received, 1, "expected exactly one firing notification")
	require.Equal(t, "firing", received[0].Event)
	require.Equal(t, "backup-failed", received[0].Rule)

	// The rule's firing state is persisted so the panel reflects it even though
	// delivery is the only side effect tested above.
	recs, err := st.ListAlerts(ctx)
	require.NoError(t, err)
	var firing bool
	for _, rec := range recs {
		if rec.ID == "backup-failed" {
			firing = rec.State == string(alert.StateFiring)
		}
	}
	require.True(t, firing, "backup-failed should be persisted as firing")

	history, err := st.ListAlertHistory(ctx, 10)
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Equal(t, "backup-failed", history[0].RuleID)
	require.Equal(t, "webhook", history[0].Channel)
	require.Equal(t, "sent", history[0].Result)
}

// TestRunTelemetryCycleWithoutChannelsDoesNotError proves a firing rule with no
// configured channel still completes the cycle cleanly (state persisted, nothing
// to deliver) rather than erroring or blocking.
func TestRunTelemetryCycleWithoutChannelsDoesNotError(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()

	require.NoError(t, srv.seedDefaultAlertRules(ctx))
	srv.collector = telemetry.NewCollector(
		telemetry.SamplerFunc(func(context.Context) (telemetry.Snapshot, error) {
			return telemetry.Snapshot{LastBackupFailed: 1}, nil
		}), st, nil, srv.log)

	require.NoError(t, srv.runTelemetryCycle(ctx))

	recs, err := st.ListAlerts(ctx)
	require.NoError(t, err)
	var firing bool
	for _, rec := range recs {
		if rec.ID == "backup-failed" {
			firing = rec.State == string(alert.StateFiring)
		}
	}
	require.True(t, firing, "rule should fire and persist even with no channel to notify")

	history, err := st.ListAlertHistory(ctx, 10)
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Equal(t, "backup-failed", history[0].RuleID)
	require.Equal(t, "skipped", history[0].Result)
	require.Contains(t, history[0].Error, "no enabled notification channels")
}

// TestStartBackgroundJobsWiresOTLPExporterEndToEnd proves that when
// cfg.OTLPEndpoint is configured, startBackgroundJobs wires a live OTLP
// Exporter with the panel's instance ID into the collector and stopBackgroundJobs
// flushes all sampled gauges to the collector before shutting down.
func TestStartBackgroundJobsWiresOTLPExporterEndToEnd(t *testing.T) {
	var hits atomic.Int32
	var gotPath atomic.Value
	var gotBodyLen atomic.Int64

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotPath.Store(r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		gotBodyLen.Add(int64(len(body)))
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	srv, st := newTestServer(t)
	ctx := context.Background()
	require.NoError(t, st.SaveInstance(ctx, store.Instance{
		InstanceID:   "inst-server-otlp-test",
		Label:        "test-pg",
		Hostname:     "test-pg",
		PanelVersion: "v0.22.0-test",
		CreatedAt:    time.Now().UTC(),
	}))

	srv.cfg.OTLPEndpoint = ts.URL
	srv.cfg.Schedules.TelemetrySample = "" // drive cycle explicitly without racing cron
	srv.collector = telemetry.NewCollector(
		telemetry.SamplerFunc(func(context.Context) (telemetry.Snapshot, error) {
			return telemetry.Snapshot{
				TakenAt:               time.Now().UTC(),
				CPUPercent:            12.5,
				MemUsedBytes:          1024,
				MemTotalBytes:         4096,
				DiskUsedBytes:         2048,
				DiskTotalBytes:        8192,
				Load1:                 0.4,
				Connections:           4,
				MaxConnections:        100,
				CacheHitRatio:         0.99,
				TPS:                   15.2,
				Deadlocks:             0,
				ReplicationLagSeconds: 0,
				LastBackupAgeSeconds:  300,
				LastBackupFailed:      0,
			}, nil
		}), st, nil, srv.log)

	srv.startBackgroundJobs(ctx)
	require.NotNil(t, srv.exporter, "exporter must be wired when OTLPEndpoint is set")
	require.True(t, srv.exporter.Enabled())

	require.NoError(t, srv.runTelemetryCycle(ctx))

	srv.stopBackgroundJobs()
	require.Nil(t, srv.exporter, "stopBackgroundJobs must clear exporter after shutdown")
	require.GreaterOrEqual(t, hits.Load(), int32(1), "OTLP collector must receive flushed metrics on shutdown")
	require.Equal(t, "/v1/metrics", gotPath.Load())
	require.Greater(t, gotBodyLen.Load(), int64(0), "OTLP payload must be non-empty")
}

// TestStartBackgroundJobsOTLPDisabledWhenEmpty proves no OTLP exporter is
// created when cfg.OTLPEndpoint is blank.
func TestStartBackgroundJobsOTLPDisabledWhenEmpty(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.startBackgroundJobs(context.Background())
	defer srv.stopBackgroundJobs()

	require.Nil(t, srv.exporter)
}

// TestStartBackgroundJobsInvalidOTLPEndpointDoesNotBreakServer proves a
// malformed OTLP endpoint degrades gracefully (logs and leaves exporter nil)
// without breaking the scheduler or panel startup.
func TestStartBackgroundJobsInvalidOTLPEndpointDoesNotBreakServer(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.cfg.OTLPEndpoint = "ftp://invalid-scheme:4318"
	srv.startBackgroundJobs(context.Background())
	defer srv.stopBackgroundJobs()

	require.Nil(t, srv.exporter)
	require.NotEmpty(t, srv.sched.Jobs(), "background jobs must still start despite invalid OTLP endpoint")
}
