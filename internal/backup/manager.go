package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/identity"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// ErrBackupBusy is wrapped by the CodeConflict returned when the backup
// single-flight guard is already held (a backup or restore is running). Callers
// use errors.Is to tell that benign overlap apart from any other conflict, such
// as a hand-edited pgbackrest.conf, which is a real failure.
var ErrBackupBusy = errors.New("backup single-flight guard is held")

// Manager orchestrates pgBackRest operations with single-writer ownership
// enforcement and store-backed history.
//
// Before any repo-writing operation (backup), the Manager claims (or verifies)
// ownership of the configured repo prefix and updates its heartbeat. A foreign,
// non-stale owner is a HARD STOP: the operation aborts with a
// *core.OwnershipError before pgBackRest is ever invoked, because two panels
// sharing a repository would corrupt both.
type Manager struct {
	runner exec.Runner
	store  *store.Store
	log    *core.Logger
	// confDir is the directory holding the managed pgbackrest.conf. It defaults
	// to /etc/pgbackrest and is overridable (tests) so the config-writing path is
	// exercisable without touching the real system directory.
	confDir string
	// localRepo is the local (posix) repo path; see LocalRepoPath.
	localRepo string

	// mu guards cfg and owner, which Reconfigure swaps when the operator saves new
	// settings (e.g. wiring an S3 target + ownership guard) without restarting the
	// panel. Every read goes through config()/currentOwner().
	mu    sync.RWMutex
	cfg   config.Config
	owner *identity.Owner

	// backupMu is a process-local single-flight guard for repo-writing backups.
	// pgBackRest already takes its own on-disk lock, but a second concurrent
	// attempt would lose that lock and be recorded as a FAILED backup — tripping
	// the critical backup-failed alert on what is really just an overlap (a manual
	// backup during a scheduled one, or a long full overlapping the next
	// incremental). Held via TryLock so an overlap becomes a clean, typed skip
	// (CodeConflict) with no failure row, never a false alarm.
	backupMu sync.Mutex

	// restoreMu is the process-local single-flight guard for the restore paths
	// (the destructive Restore and the deep restore-test). A retried request (for
	// example after a client timeout) must get a clean conflict, never a second
	// overwrite of the live cluster or a second scratch restore. Held via TryLock.
	// Lock order when both are held: restoreMu, then backupMu (both TryLock, so an
	// overlap is refused rather than blocking).
	restoreMu sync.Mutex

	// outcomeMu guards lastOutcome, the most recent backup result observed this
	// process. The immediate backup-failed alert is normally derived from the
	// newest backup_history row, but recordBackup is best-effort — if a failed
	// backup's history insert ALSO fails (store contention / disk pressure on the
	// panel volume), the newest row stays the prior success and the alert goes
	// silent. lastOutcome records the result independent of that store write so
	// the telemetry collector can keep the alert loud. See LastOutcome.
	outcomeMu   sync.RWMutex
	lastOutcome backupOutcome

	// Deep restore-test seams. scratchRoot is the directory the deep restore-test
	// restores its throwaway scratch cluster into (never the live data dir).
	// diskFree and resolvePGBin are injectable so the orchestration is unit-testable
	// without a real filesystem volume or a Postgres install (see restore_deep.go).
	scratchRoot  string
	diskFree     func(path string) (uint64, error)
	resolvePGBin func(dataDir string) (string, error)

	// cluster stops/starts the live managed cluster around a destructive restore.
	// pgBackRest refuses to restore over a running cluster (ERROR [038]), so
	// Restore stops it first and starts it after (PostgreSQL then replays WAL to
	// the recovery target and promotes). It is nil only for local-only uses (and
	// in unit tests that exercise Restore without a cluster), where Restore keeps
	// its legacy behaviour of running the restore directly.
	cluster ClusterController
}

// ClusterController stops and starts the live managed Postgres cluster around a
// destructive restore. It is satisfied structurally by *pg.Manager
// (StopCluster/StartCluster), wired in by the server so the backup package does
// not import internal/pg.
type ClusterController interface {
	StopCluster(ctx context.Context) error
	StartCluster(ctx context.Context) error
}

// LocalRepoPath is the on-disk path of the local (posix) repo, used when no S3
// target is configured.
func (m *Manager) LocalRepoPath() string { return m.localRepo }

// config returns the current configuration snapshot under the read lock.
func (m *Manager) config() config.Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// currentOwner returns the current ownership guard (possibly nil) under the read
// lock.
func (m *Manager) currentOwner() *identity.Owner {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.owner
}

// Reconfigure swaps the live configuration and ownership guard. The server calls
// it after a settings save so a freshly-configured S3 target (and its
// single-writer Owner) takes effect immediately, without a restart. A nil owner
// is valid (local-only, or S3 with the guard unavailable — see acquireForWrite).
func (m *Manager) Reconfigure(cfg config.Config, owner *identity.Owner) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg = cfg
	m.owner = owner
}

// Options configure a Manager. Owner may be nil only for an explicitly
// local-only repo (no remote/S3 target configured), where there is no shared
// resource to corrupt. When a remote/S3 target IS configured, a nil Owner is
// fail-closed: repo writes return an error rather than silently dropping the
// single-writer guard.
type Options struct {
	Runner exec.Runner
	Store  *store.Store
	Config config.Config
	Owner  *identity.Owner // claims/heartbeats the repo before writing
	Logger *core.Logger
	// ConfDir overrides where the managed pgbackrest.conf is written. Empty uses
	// the default /etc/pgbackrest. Intended for tests.
	ConfDir string
	// LocalRepoPath overrides the on-disk path of the local (posix) repo. Empty
	// uses the default /var/lib/pgbackrest. Intended for tests.
	LocalRepoPath string
	// ScratchRoot is the directory under which the deep restore-test creates its
	// throwaway scratch cluster. Empty uses the OS temp dir. Point it at a volume
	// with headroom; the deep test never writes anywhere else and always cleans up.
	ScratchRoot string
	// Cluster stops/starts the live managed cluster around a destructive restore.
	// Required for a real restore (pgBackRest refuses to restore over a running
	// cluster); nil is allowed for local-only/test use, where Restore runs the
	// pgBackRest restore directly without a stop/start.
	Cluster ClusterController
}

// New builds a Manager from Options. A nil logger is replaced with a discard
// logger.
func New(opts Options) *Manager {
	log := opts.Logger
	if log == nil {
		log = core.Discard()
	}
	confDir := opts.ConfDir
	if confDir == "" {
		confDir = defaultConfDir
	}
	scratchRoot := opts.ScratchRoot
	if scratchRoot == "" {
		scratchRoot = os.TempDir()
	}
	return &Manager{
		runner:       opts.Runner,
		store:        opts.Store,
		cfg:          opts.Config,
		owner:        opts.Owner,
		log:          log,
		confDir:      confDir,
		localRepo:    ConfigParams{LocalRepoPath: opts.LocalRepoPath}.localRepoPath(),
		scratchRoot:  scratchRoot,
		diskFree:     defaultDiskFree,
		resolvePGBin: defaultResolvePGBin,
		cluster:      opts.Cluster,
	}
}

// repoPrefix is the ownership-marker prefix for this manager's repo. It is the
// configured backup prefix (namespaced by instance id at install time).
func (m *Manager) repoPrefix() string {
	return m.config().Backup.Prefix
}

// Info parses the current backups from the stanza by running `pgbackrest info`
// and parsing its JSON. It is a read-only operation and does not touch
// ownership.
func (m *Manager) Info(ctx context.Context) ([]BackupInfo, error) {
	stanza := m.config().Stanza
	if err := validateStanza(stanza); err != nil {
		return nil, err
	}
	res, err := m.runner.Run(ctx, InfoCmd(stanza))
	if err != nil {
		return nil, err
	}
	return ParseInfoJSON([]byte(res.Stdout), stanza)
}

// Backup claims/verifies ownership of the repo, heartbeats, runs pgBackRest of
// the requested type, and records the result in store.backup_history.
//
// A foreign owner is a HARD STOP: it returns *core.OwnershipError and never
// runs pgBackRest. A pgBackRest failure is recorded as a failed history row and
// returned as the underlying exec error.
func (m *Manager) Backup(ctx context.Context, t Type) (core.Result, error) {
	return m.BackupPrepared(ctx, t, nil)
}

// BackupPrepared is Backup with a prepare step (the caller's pgBackRest config
// self-heal, which runs stanza-create) run while holding the single-flight
// guard, before ownership and pgBackRest. Running prepare outside the guard let
// a second trigger's stanza-create collide with a running backup's stanza lock
// and fail with a confusing error instead of the clean overlap conflict. A nil
// prepare is skipped; a prepare error is returned as-is and nothing is recorded.
func (m *Manager) BackupPrepared(ctx context.Context, t Type, prepare func(context.Context) error) (core.Result, error) {
	stanza := m.config().Stanza
	if err := validateStanza(stanza); err != nil {
		return core.Result{}, err
	}
	if _, err := ParseType(string(t)); err != nil {
		return core.Result{}, err
	}

	// Process-local single-flight: an overlapping backup is a benign SKIP, not a
	// failure. Without this, a manual backup launched during a scheduled one (or a
	// long full overlapping the next incremental) would collide on pgBackRest's own
	// lock, be recorded as a "fail" row, and raise a false backup-failed alert.
	if !m.backupMu.TryLock() {
		return core.Result{}, core.ConflictError("a backup is already running; skipping this %s backup", t).
			WithHint("backups run one at a time; the in-progress backup will finish on its own").Wrap(ErrBackupBusy)
	}
	defer m.backupMu.Unlock()
	if prepare != nil {
		if err := prepare(ctx); err != nil {
			return core.Result{}, err
		}
	}
	return m.backupLocked(ctx, stanza, BackupCmd(stanza, t), t)
}

// WithBackupGuard runs fn while holding the backup single-flight guard, for
// repo-touching work that is not itself a backup: re-rendering the pgBackRest
// config and running stanza-create on a settings save, or stanza-upgrade/check
// after a major upgrade. Either would collide with a running backup's stanza
// lock (or rewrite its config mid-run), and a restore holds the same guard for
// its whole run. Like the backup paths it only TryLocks: when the guard is held
// it returns CodeConflict at once and never runs fn, so it cannot deadlock.
func (m *Manager) WithBackupGuard(ctx context.Context, fn func(context.Context) error) error {
	if !m.backupMu.TryLock() {
		return core.ConflictError("a backup or restore is running; refusing to touch the backup repo now").
			WithHint("wait for the running backup or restore to finish, then retry").Wrap(ErrBackupBusy)
	}
	defer m.backupMu.Unlock()
	return fn(ctx)
}

// backupLocked is Backup's body. The caller must hold backupMu (Backup, or a
// Restore taking its pre-restore safety backup under the guard it already holds).
func (m *Manager) backupLocked(ctx context.Context, stanza string, spec exec.RunSpec, t Type) (core.Result, error) {
	// Single-writer ownership: claim (or verify mine), then heartbeat. A foreign
	// non-stale owner returns *core.OwnershipError and stops us cold.
	if err := m.acquireForWrite(ctx); err != nil {
		return core.Result{}, err
	}

	started := time.Now().UTC()
	rec, runErr := m.executeBackup(ctx, spec, t, started)

	// Persist the terminal row regardless of outcome, on a detached context: a
	// shutdown that cancels the operation ctx must not also drop the record of how
	// the backup ended.
	recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	id := m.recordBackup(recCtx, rec)
	if runErr != nil {
		return core.Result{}, runErr
	}
	return backupResult(string(t), stanza, rec, id), nil
}

// StartBackup begins an asynchronous backup and returns the id of its history
// row immediately, so the HTTP handler can respond at once and the UI can poll
// backup history for live status instead of holding a request open for the whole
// — potentially hours-long — run.
//
// The fast, fail-fast gates run synchronously so the caller still gets a clean
// inline error rather than a phantom row, exactly matching Backup: an overlapping
// backup is a typed CodeConflict (no row), and a foreign-owned repo is a HARD
// STOP *core.OwnershipError (no row). Only once those pass is a "running" row
// inserted and the pgBackRest run handed to a background goroutine, which updates
// that row to its terminal state (success/fail) when it finishes.
//
// The single-flight guard is acquired here and released by the goroutine, so it
// spans the entire run exactly as the synchronous Backup's defer does.
func (m *Manager) StartBackup(ctx context.Context, t Type) (int64, error) {
	return m.StartBackupPrepared(ctx, t, nil)
}

// StartBackupPrepared is StartBackup with a prepare step run synchronously under
// the single-flight guard, before the ownership claim and the "running" row (see
// BackupPrepared). A prepare error is returned inline and writes no row.
func (m *Manager) StartBackupPrepared(ctx context.Context, t Type, prepare func(context.Context) error) (int64, error) {
	stanza := m.config().Stanza
	if err := validateStanza(stanza); err != nil {
		return 0, err
	}
	if _, err := ParseType(string(t)); err != nil {
		return 0, err
	}
	if m.store == nil {
		return 0, core.InternalError("cannot start an asynchronous backup without a store")
	}

	// Process-local single-flight: an overlapping backup is a benign SKIP, not a
	// failure (see Backup). No row is written, so an overlap never raises a false
	// backup-failed alert.
	if !m.backupMu.TryLock() {
		return 0, core.ConflictError("a backup is already running; skipping this %s backup", t).
			WithHint("backups run one at a time; the in-progress backup will finish on its own").Wrap(ErrBackupBusy)
	}

	// The lock is now held. Every early-return path below must release it; on the
	// success path ownership transfers to the background goroutine instead.
	release := true
	defer func() {
		if release {
			m.backupMu.Unlock()
		}
	}()

	if prepare != nil {
		if err := prepare(ctx); err != nil {
			return 0, err
		}
	}

	// Claim ownership synchronously so a foreign-owner HARD STOP surfaces inline
	// (no "running" row), mirroring Backup.
	if err := m.acquireForWrite(ctx); err != nil {
		return 0, err
	}

	started := time.Now().UTC()
	insCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	id, err := m.store.InsertBackup(insCtx, store.BackupRecord{
		BackupType: string(t),
		StartedAt:  started,
		Result:     "running",
		RepoPath:   m.repoPrefix(),
	})
	if err != nil {
		return 0, err
	}

	// Hand the long run to a goroutine on a background context (NOT the request
	// ctx, which is cancelled when the handler returns — see the migration worker
	// for the same discipline). The goroutine owns the single-flight lock until
	// the run completes, then updates the row in place to its terminal state.
	release = false
	go func() {
		defer m.backupMu.Unlock()
		defer func() {
			if r := recover(); r != nil {
				m.log.Error("panic in async backup goroutine", "id", id, "panic", r)
				m.recordOutcome(time.Now().UTC(), true)
				upCtx, upCancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer upCancel()
				rec := store.BackupRecord{
					ID:         id,
					BackupType: string(t),
					StartedAt:  started,
					Result:     "fail",
					Error:      fmt.Sprintf("internal panic: %v", r),
					RepoPath:   m.repoPrefix(),
				}
				stopped := time.Now().UTC()
				rec.StoppedAt = &stopped
				if uerr := m.updateBackup(upCtx, rec); uerr != nil {
					m.log.Error("failed to update backup history after panic", "id", id, "error", uerr)
				}
			}
		}()
		rec, _ := m.executeBackup(context.Background(), BackupCmd(stanza, t), t, started)
		rec.ID = id
		upCtx, upCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer upCancel()
		if uerr := m.updateBackup(upCtx, rec); uerr != nil {
			m.log.Error("failed to update backup history after async run", "id", id, "error", uerr)
		}
	}()
	return id, nil
}

// executeBackup runs pgBackRest of the requested type and builds the terminal
// history record (without persisting it), recording the in-memory outcome first
// so the backup-failed alert stays honest even if the row write later fails. The
// caller must already hold the single-flight guard and have claimed ownership.
// On success the record is enriched, best-effort, with stats from `pgbackrest
// info`. It is shared by the synchronous Backup (which inserts the record) and
// the asynchronous StartBackup (which updates a pre-inserted "running" row).
func (m *Manager) executeBackup(ctx context.Context, spec exec.RunSpec, t Type, started time.Time) (store.BackupRecord, error) {
	_, runErr := m.runner.Run(ctx, spec)
	stopped := time.Now().UTC()

	// Remember this outcome in memory FIRST, independent of the history-row write
	// (see lastOutcome): if the row write fails, the in-memory signal keeps the
	// backup-failed alert honest.
	m.recordOutcome(stopped, runErr != nil)

	rec := store.BackupRecord{
		BackupType: string(t),
		StartedAt:  started,
		StoppedAt:  &stopped,
		RepoPath:   m.repoPrefix(),
	}
	if runErr != nil {
		rec.Result = "fail"
		rec.Error = runErr.Error()
		return rec, runErr
	}
	rec.Result = "success"

	// Best-effort: enrich the history row with stats from the just-created
	// backup (newest first). A parse/info failure here must not fail the backup.
	if info, err := m.Info(ctx); err == nil && len(info) > 0 {
		latest := info[0]
		rec.Label = latest.Label
		rec.SizeBytes = latest.Size
		rec.DatabaseBytes = latest.DatabaseSize
		rec.RepoBytes = latest.RepoSize
		rec.WALStart = latest.WALStart
		rec.WALStop = latest.WALStop
		if !latest.StartTime.IsZero() {
			rec.StartedAt = latest.StartTime
		}
		if !latest.StopTime.IsZero() {
			stop := latest.StopTime
			rec.StoppedAt = &stop
		}
	} else if err != nil {
		m.log.Warn("backup succeeded but info refresh failed", "error", err)
	}
	return rec, nil
}

// backupResult builds the success Result returned by a completed backup from its
// terminal record. id <= 0 (a failed history write) simply omits history_id.
func backupResult(t, stanza string, rec store.BackupRecord, id int64) core.Result {
	result := core.Ok("backup completed").
		WithData("type", t).
		WithData("stanza", stanza).
		WithData("repo_size_bytes", rec.RepoBytes).
		WithData("database_size_bytes", rec.DatabaseBytes)
	if rec.Label != "" {
		result = result.WithData("label", rec.Label)
	}
	if id > 0 {
		result = result.WithData("history_id", id)
	}
	return result
}

// Restore runs a guarded restore. A PITR/overwrite restore is destructive — it
// rewinds the live cluster — so it requires typed-name confirmation equal to the
// stanza name (confirmTyped == stanza). A latest-WAL restore with no target and
// no delta still overwrites the data directory, so confirmation is required in
// all cases.
//
// Because the restore irreversibly overwrites the live cluster, a safety backup
// of the current state is taken first (Safety DNA, design §5.5/§7). If that
// safety backup fails, the restore is a HARD STOP: it returns the failure with
// recovery instructions and never invokes pgBackRest restore. On success the
// safety backup label is recorded on the Result ("safety_backup_label") so the
// operator has an explicit recovery point. If pgBackRest restore itself fails,
// PostgreSQL is left stopped and a *core.SafetyError carries that label and the
// exact rollback command.
//
// Restore does not write the repo (other than the safety backup), so it verifies
// (not claims) ownership when an Owner is configured: restoring from a repo owned
// by a foreign panel is a HARD STOP.
func (m *Manager) Restore(ctx context.Context, target *RecoveryTarget, delta bool, confirmTyped string) (core.Result, error) {
	stanza := m.config().Stanza
	if err := validateStanza(stanza); err != nil {
		return core.Result{}, err
	}
	if target != nil {
		if err := target.Validate(); err != nil {
			return core.Result{}, err
		}
	}

	// Typed-name confirmation gates the destructive overwrite.
	if serr := core.RequireConfirmation("restore stanza "+stanza, stanza, confirmTyped); serr != nil {
		return core.Result{}, serr
	}

	// Single-flight: one restore at a time, and never alongside a backup. Holding
	// the backup guard for the whole restore also keeps a scheduled or manual
	// backup from starting between the safety backup and the cluster stop, where
	// it would fail and raise a false backup-failed alert.
	if !m.restoreMu.TryLock() {
		return core.Result{}, errRestoreRunning()
	}
	defer m.restoreMu.Unlock()
	if !m.backupMu.TryLock() {
		return core.Result{}, core.ConflictError("a backup is running; refusing to start a restore now").
			WithHint("wait for the running backup to finish, then retry the restore; the live cluster was not touched").Wrap(ErrBackupBusy)
	}
	defer m.backupMu.Unlock()

	// Verify we own (or the repo is unclaimed by) the repo we restore from.
	if err := m.verifyForRead(ctx); err != nil {
		return core.Result{}, err
	}

	// Preflight the recovery target against the repo BEFORE any destructive step.
	// A TIME target earlier than every available backup can never be reached, so
	// refuse it loudly here instead of stopping the cluster, taking a safety
	// backup, and only then letting pgBackRest fail with an opaque error at the
	// most data-critical moment.
	if err := m.preflightTargetReachable(ctx, target); err != nil {
		return core.Result{}, err
	}

	// Safety net: snapshot the current cluster before the irreversible overwrite.
	// A failed safety backup is a HARD STOP — we must never overwrite the live
	// cluster without a recovery point. Backup also claims/heartbeats ownership,
	// which is appropriate since the safety backup writes the repo.
	safetyLabel, serr := m.takeSafetyBackup(ctx)
	if serr != nil {
		return core.Result{}, serr
	}

	// Check reachability again now that the safety backup exists, before the
	// cluster is stopped. The safety backup skips auto-expire, but retention can
	// still move under us (a concurrent expire from another tool), and stopping
	// Postgres for a restore that cannot reach its target is the worst outcome.
	if err := m.preflightTargetReachable(ctx, target); err != nil {
		return core.Result{}, err
	}

	// Pin the backup set so the recovery target stays reachable even though the
	// safety backup we just took is now the NEWEST set (BUG-3). pgBackRest only
	// auto-selects an older set for --type=time; for xid/lsn/name it picks the
	// newest (the safety backup), which already contains state PAST the target. So
	// for any non-zero target, select an appropriate older set and restore --set
	// from it. A zero target (recover-to-latest) is left untouched: pgBackRest
	// auto-selects as before. We work on a copy so the caller's target is unchanged.
	restoreTarget := target
	if target != nil && !target.IsZero() {
		sel := *target
		if label := m.selectRestoreSet(ctx, &sel, safetyLabel); label != "" {
			sel.Set = label
		}
		restoreTarget = &sel
	}

	spec, err := RestoreCmd(stanza, restoreTarget, delta)
	if err != nil {
		return core.Result{}, err
	}

	// pgBackRest refuses to restore over a RUNNING cluster (ERROR [038]: unable to
	// restore while PostgreSQL is running, because postmaster.pid is present). So
	// stop the managed cluster, run the restore into the now-stopped data dir, then
	// start it again — on start PostgreSQL replays WAL to the recovery target and
	// promotes. The safety backup above was taken while the cluster was still up.
	//
	// Safety ordering:
	//   - A failed STOP is a HARD STOP before the restore: the data dir is untouched
	//     and the cluster is still up, so we surface the error and restore nothing.
	//   - A FAILED restore leaves PostgreSQL stopped: the data dir may be
	//     half-written, and booting it could serve (and accept writes on)
	//     inconsistent data. The operator gets a safety error with the exact
	//     rollback to the safety backup instead.
	//   - After a SUCCESSFUL restore we start the cluster on a context detached
	//     from cancellation, so a cancelled request never leaves it down.
	if m.cluster != nil {
		if serr := m.cluster.StopCluster(ctx); serr != nil {
			return core.Result{}, core.ExecError(
				"refusing to restore: could not stop PostgreSQL before the restore; the live cluster was left untouched and is still running").Wrap(serr)
		}
	}

	if _, runErr := m.runner.Run(ctx, spec); runErr != nil {
		m.log.Error("restore failed; PostgreSQL left stopped for a manual rollback", "safety_backup_label", safetyLabel, "error", runErr)
		return core.Result{}, restoreFailedError(stanza, safetyLabel, runErr)
	}

	if m.cluster != nil {
		// Detached so a cancelled operation ctx never leaves PostgreSQL down.
		startCtx := context.WithoutCancel(ctx)
		if startErr := m.cluster.StartCluster(startCtx); startErr != nil {
			return core.Result{}, core.ExecError(
				"restore completed but restarting PostgreSQL (to replay WAL and promote) failed; start the cluster manually").Wrap(startErr)
		}
	}

	result := core.Ok("restore completed").
		WithData("stanza", stanza).
		WithData("delta", delta)
	if safetyLabel != "" {
		result = result.WithData("safety_backup_label", safetyLabel)
	}
	if target != nil && !target.IsZero() {
		result = result.WithData("pitr", true)
	}
	return result, nil
}

// restoreFailedError is the HARD-STOP error for a pgBackRest restore that failed
// after the cluster was stopped. PostgreSQL is deliberately not started on the
// possibly half-written data dir. The error carries the pre-restore safety
// backup label and the exact command that rolls the data dir back to it (a delta
// restore of that set, replaying WAL to the end of the archive, which is the
// state just before this restore). The hint carries the command because the UI
// renders hints.
func restoreFailedError(stanza, safetyLabel string, runErr error) *core.SafetyError {
	rollback := "sudo -u " + pgUser + " " + pgbackrestBin + " --stanza=" + stanza + " --delta"
	point := "the newest backup set, which is the pre-restore safety backup"
	if safetyLabel != "" {
		rollback += " --set=" + safetyLabel
		point = "the pre-restore safety backup " + safetyLabel
	}
	rollback += " restore"
	se := core.NewSafetyError(
		"restore stanza "+stanza,
		[]string{"a manual rollback to the pre-restore safety backup"},
		"restore failed; PostgreSQL was NOT started because its data directory may be half-written",
	)
	se.Err = se.Err.
		WithHint("to roll back to "+point+", run `"+rollback+"`, then start PostgreSQL "+
			"(`sudo pg_ctlcluster <version> main start`). Do not start PostgreSQL before the rollback succeeds.").
		WithDetail("safety_backup_label", safetyLabel).
		WithDetail("rollback_command", rollback).
		WithDetail("restore_error", runErr.Error()).
		Wrap(runErr)
	return se
}

// errRestoreRunning is the single-flight conflict returned when a restore or
// deep restore-test is already in flight.
func errRestoreRunning() error {
	return core.ConflictError("a restore is already running; refusing to start another").
		WithHint("wait for the running restore or deep restore test to finish, and check its result on the backups page before retrying")
}

// selectRestoreSet enumerates the available backup sets and returns the label
// the restore should pin via --set so target is reachable (or "" to let
// pgBackRest auto-select). safetyLabel is the just-taken pre-restore safety
// backup, which is always the NEWEST set and must never be the base for a target
// that precedes it (BUG-3).
//
// Enumeration is best-effort: a failed `info` must not block the restore. Without
// an explicit set pgBackRest falls back to its auto-selection — that is the
// pre-existing behaviour, not a new regression — so we log and proceed.
func (m *Manager) selectRestoreSet(ctx context.Context, target *RecoveryTarget, safetyLabel string) string {
	backups, err := m.Info(ctx)
	if err != nil {
		m.log.Warn("could not enumerate backups to pin the restore set; pgBackRest will auto-select", "error", err)
		return ""
	}
	return chooseRestoreSet(target, safetyLabel, backups)
}

// preflightTargetReachable rejects a recovery target we can PROVE is unreachable
// before any destructive step (safety backup, cluster stop, overwrite) runs. Only
// a TIME target is checkable here — xid/lsn/name have no wall-clock to compare
// against the repo. A TIME target strictly earlier than the earliest available
// backup can never be satisfied: recovery restores a base backup and replays WAL
// FORWARD, and no backup exists that early to start from. Rejecting it here turns
// an opaque, mid-restore pgBackRest failure (after the live cluster is already
// down) into a clear, actionable error while the cluster is still untouched.
//
// It is fail-open on uncertainty. A nil/zero/non-time target, a repo that can't be
// enumerated, or backups without a usable start time all return nil so the restore
// proceeds — wrongly refusing recovery (the most data-critical operation) would be
// worse than a late pgBackRest error. pgBackRest remains the final arbiter; this
// only catches the case we can prove is doomed.
func (m *Manager) preflightTargetReachable(ctx context.Context, target *RecoveryTarget) error {
	if target == nil || target.Time == nil {
		return nil
	}
	backups, err := m.Info(ctx)
	if err != nil {
		m.log.Warn("could not enumerate backups to preflight the recovery target; proceeding", "error", err)
		return nil
	}
	earliest, ok := earliestBackupStart(backups)
	if !ok {
		return nil
	}
	if target.Time.Before(earliest) {
		return core.ValidationError(
			"recovery target time %s is before the earliest available backup (%s); no backup exists that early to recover from — choose a later target, or take an earlier backup",
			target.Time.UTC().Format(time.RFC3339),
			earliest.UTC().Format(time.RFC3339),
		)
	}
	return nil
}

// earliestBackupStart returns the minimum non-zero StartTime across backups and
// whether one was found. Backups with an unknown (zero) start time are ignored so
// incomplete pgBackRest metadata makes the preflight fail open rather than
// reject on a bogus zero boundary.
func earliestBackupStart(backups []BackupInfo) (time.Time, bool) {
	var earliest time.Time
	found := false
	for _, b := range backups {
		if b.StartTime.IsZero() {
			continue
		}
		if !found || b.StartTime.Before(earliest) {
			earliest = b.StartTime
			found = true
		}
	}
	return earliest, found
}

// chooseRestoreSet selects the backup-set label to restore from for target.
// backups must be newest-first (as Info returns). It returns "" for a zero target
// or when no suitable set exists, leaving pgBackRest to auto-select.
func chooseRestoreSet(target *RecoveryTarget, safetyLabel string, backups []BackupInfo) string {
	if target == nil || target.IsZero() {
		return ""
	}
	// TIME target: recovery stops at a known wall-clock, so pick the newest set
	// whose stop precedes it — exactly the set selection pgBackRest already does
	// for --type=time, made explicit so it is consistent with the types below.
	if target.Time != nil {
		want := *target.Time
		for _, b := range backups { // newest-first
			if !b.StopTime.IsZero() && !b.StopTime.After(want) {
				return b.Label
			}
		}
		return ""
	}
	// xid/lsn/name target: there is no wall-clock for the target, so we cannot
	// compare it to backup stop times directly. But the target was generated BEFORE
	// this restore, and the pre-restore safety backup (taken moments ago) is the
	// NEWEST set and already contains state PAST the target — so it can never be the
	// base. Pin the newest set OLDER than the safety backup; its WAL is replayed
	// forward to the target.
	safetyStop := stopTimeOf(safetyLabel, backups)
	for i, b := range backups { // newest-first
		// Skip the safety backup. Normally we skip it by label, but if the safety
		// label is UNKNOWN (takeSafetyBackup's post-backup `info` enrichment failed
		// on a transient S3 error, so it returned an empty label) we cannot match by
		// label — yet the safety backup is still the newest set just taken, i.e.
		// index 0. Skip index 0 as the presumed safety backup in that case. Without
		// this, an empty label makes the loop return backups[0] — the safety backup
		// itself — and pinning an xid/lsn/name restore to a set whose state already
		// postdates the target makes recovery unreachable, turning the destructive
		// restore into a hard failure (the BUG-3 hazard this pin exists to prevent).
		if b.Label == safetyLabel || (safetyLabel == "" && i == 0) {
			continue
		}
		// Defensive: never pick a set at/after the safety backup (it would already be
		// past the target). The safety backup is normally strictly newest, so this
		// only guards odd ordering.
		if !safetyStop.IsZero() && !b.StopTime.IsZero() && !b.StopTime.Before(safetyStop) {
			continue
		}
		return b.Label
	}
	return ""
}

// stopTimeOf returns the stop time of the backup with the given label, or the
// zero time if no such backup is present.
func stopTimeOf(label string, backups []BackupInfo) time.Time {
	for _, b := range backups {
		if b.Label == label {
			return b.StopTime
		}
	}
	return time.Time{}
}

// RestoreTest verifies that the backup repository is intact and recoverable
// WITHOUT performing a restore. It runs `pgbackrest verify`, which checks that
// every backup and WAL file in the repo is present and matches its recorded
// checksum/size — the cheapest meaningful proof that a restore could succeed.
//
// This is the deliberate first slice of restore-verification: it never touches
// the live data directory, needs no scratch space or disk-headroom precheck, and
// cannot itself cause data loss. A deeper scratch-restore-and-boot proof (which
// would populate VerifiedRows with a real row count) is a separate, heavier
// capability and intentionally not done here.
//
// Like Restore, RestoreTest only reads the repo, so it verifies (does not claim)
// ownership: a foreign, non-stale owner is a HARD STOP. The outcome — pass or
// fail — is recorded in store.restore_tests regardless, so the durability
// surfacing can answer "have my backups been proven recoverable, and when?".
func (m *Manager) RestoreTest(ctx context.Context) (core.Result, error) {
	stanza := m.config().Stanza
	if err := validateStanza(stanza); err != nil {
		return core.Result{}, err
	}

	// Reading a foreign-owned repo is a HARD STOP (mirrors Restore's read side).
	if err := m.verifyForRead(ctx); err != nil {
		return core.Result{}, err
	}

	// Label the backup being verified (newest, best-effort) so the history row
	// records WHAT was checked. An info failure here must not fail the verify.
	sourceLabel := ""
	if info, err := m.Info(ctx); err == nil && len(info) > 0 {
		sourceLabel = info[0].Label
	}

	started := time.Now().UTC()
	_, runErr := m.runner.Run(ctx, VerifyCmd(stanza))
	elapsed := time.Since(started)

	rec := store.RestoreTestRecord{
		TestedAt:    started,
		SourceLabel: sourceLabel,
		DurationMS:  elapsed.Milliseconds(),
	}
	if runErr != nil {
		rec.Result = "fail"
		rec.Detail = "pgbackrest verify failed: " + runErr.Error()
		// Record on a detached context so a shutdown that cancels the operation
		// ctx never drops the record of a failed (and thus alarming) verification.
		recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		m.recordRestoreTest(recCtx, rec)
		return core.Result{}, runErr
	}
	rec.Result = "success"
	rec.Detail = "pgbackrest verify passed: repository integrity confirmed (no restore performed)"

	recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	id := m.recordRestoreTest(recCtx, rec)

	result := core.Ok("restore test passed").
		WithData("stanza", stanza).
		WithData("method", "pgbackrest verify").
		WithData("duration_ms", elapsed.Milliseconds())
	if sourceLabel != "" {
		result = result.WithData("source_label", sourceLabel)
	}
	if id > 0 {
		result = result.WithData("history_id", id)
	}
	return result, nil
}

// remoteTargetConfigured reports whether a remote/S3 backup destination is
// wired (a bucket or endpoint is set). A repo with neither is treated as
// explicitly local-only, where there is no shared resource to corrupt and the
// single-writer guard may be safely skipped.
func (m *Manager) remoteTargetConfigured() bool {
	cfg := m.config()
	return cfg.Backup.Bucket != "" || cfg.Backup.Endpoint != ""
}

// acquireForWrite claims (or verifies mine) the repo and heartbeats. A nil Owner
// is fail-closed when a remote/S3 target is configured: rather than silently
// dropping the single-writer guard (two panels sharing a repo would corrupt
// both), it returns an ownership error. Only an explicitly local-only repo (no
// bucket/endpoint) is allowed to proceed without an Owner. A foreign owner is
// propagated unchanged (HARD STOP).
func (m *Manager) acquireForWrite(ctx context.Context) error {
	owner := m.currentOwner()
	if owner == nil {
		if m.remoteTargetConfigured() {
			oe := core.NewOwnershipError(
				m.repoPrefix(), "", "", "", false,
				"refusing to write remote backup repo %q without a single-writer ownership guard; wire an Owner so two panels can never share (and corrupt) the same repository",
				m.repoPrefix(),
			)
			oe.Err = oe.Err.WithHint("construct the backup Manager with Options.Owner set (identity.NewOwner)")
			return oe
		}
		m.log.Warn("no ownership guard configured; proceeding without single-writer protection (local-only repo)")
		return nil
	}
	prefix := m.repoPrefix()
	if _, err := owner.Claim(ctx, prefix); err != nil {
		return err
	}
	if err := owner.Heartbeat(ctx, prefix); err != nil {
		return err
	}
	return nil
}

// takeSafetyBackup snapshots the current cluster with a full backup before a
// destructive restore overwrites it. It returns the resulting backup label (for
// the operator's recovery point) or, on failure, a HARD-STOP *core.SafetyError
// carrying recovery instructions — the caller must not proceed with the restore.
//
// It reuses Backup's body, so the safety snapshot is recorded in backup_history
// and goes through the same single-writer ownership discipline. The caller
// (Restore) already holds backupMu.
func (m *Manager) takeSafetyBackup(ctx context.Context) (string, error) {
	stanza := m.config().Stanza
	res, err := m.backupLocked(ctx, stanza, SafetyBackupCmd(stanza), TypeFull)
	if err != nil {
		m.log.Error("safety backup before restore failed; refusing to overwrite the live cluster", "error", err)
		return "", core.NewSafetyError(
			"restore stanza "+m.config().Stanza,
			[]string{"a successful safety backup of the current cluster"},
			"refusing to restore: the pre-restore safety backup failed (%v); the live cluster was left untouched — fix the backup target/repo and retry, or take a manual backup before restoring",
			err,
		)
	}
	label, _ := res.Data["label"].(string)
	return label, nil
}

// verifyForRead verifies the repo is mine (or unclaimed) for a read-side
// operation (restore). A nil Owner degrades to a warning. An unclaimed repo
// (*core.NotFoundError) is acceptable for a read — we are not corrupting it — so
// it is not treated as fatal.
func (m *Manager) verifyForRead(ctx context.Context) error {
	owner := m.currentOwner()
	if owner == nil {
		m.log.Warn("no ownership guard configured; restoring without single-writer verification")
		return nil
	}
	_, err := owner.Verify(ctx, m.repoPrefix())
	if err == nil {
		return nil
	}
	// An unclaimed repo is fine to read from; only a foreign owner is fatal.
	if core.CodeOf(err) == core.CodeNotFound {
		return nil
	}
	return err
}

// backupOutcome is the most recent backup result observed this process, used as
// a store-independent source for the immediate backup-failed alert.
type backupOutcome struct {
	at     time.Time
	failed bool
	valid  bool // false until the first backup of this process completes
}

// recordOutcome remembers the result of a just-finished backup run in memory,
// independent of whether its history row was persisted.
func (m *Manager) recordOutcome(at time.Time, failed bool) {
	m.outcomeMu.Lock()
	defer m.outcomeMu.Unlock()
	m.lastOutcome = backupOutcome{at: at, failed: failed, valid: true}
}

// LastOutcome reports the most recent backup result observed this process (its
// completion time and whether it failed). ok is false until the first backup of
// this process finishes. It reflects the actual run regardless of whether the
// backup_history row was successfully written, so the telemetry collector can
// raise the backup-failed alert even when the failure-row insert itself failed.
func (m *Manager) LastOutcome() (at time.Time, failed bool, ok bool) {
	m.outcomeMu.RLock()
	defer m.outcomeMu.RUnlock()
	return m.lastOutcome.at, m.lastOutcome.failed, m.lastOutcome.valid
}

// recordBackup inserts a history row, logging (not failing) on a store error so
// a transient store hiccup never masks a successful backup. Returns the new row
// id (0 on failure or when no store is configured).
func (m *Manager) recordBackup(ctx context.Context, rec store.BackupRecord) int64 {
	if m.store == nil {
		return 0
	}
	id, err := m.store.InsertBackup(ctx, rec)
	if err != nil {
		m.log.Error("failed to record backup history", "error", err)
		return 0
	}
	return id
}

// updateBackup overwrites an existing history row (by rec.ID) with a completed
// run's terminal state. Used by the asynchronous path to resolve the "running"
// row it inserted up front. A nil store is a no-op (mirrors recordBackup).
func (m *Manager) updateBackup(ctx context.Context, rec store.BackupRecord) error {
	if m.store == nil {
		return nil
	}
	return m.store.UpdateBackup(ctx, rec)
}

// recordRestoreTest inserts a restore-test history row, logging (not failing) on
// a store error so a transient store hiccup never masks the verification result.
// Returns the new row id (0 on failure or when no store is configured).
func (m *Manager) recordRestoreTest(ctx context.Context, rec store.RestoreTestRecord) int64 {
	if m.store == nil {
		return 0
	}
	id, err := m.store.InsertRestoreTest(ctx, rec)
	if err != nil {
		m.log.Error("failed to record restore-test history", "error", err)
		return 0
	}
	return id
}
