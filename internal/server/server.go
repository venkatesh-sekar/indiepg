// Package server is the HTTP panel: a chi router serving a small JSON API for
// every feature plus the embedded SPA, behind a signed-session auth middleware.
// It also exposes Install and ResetPassword orchestration invoked by the CLI.
//
// Network binding is private by default (enforced by config.Validate); the
// router never exposes a mutating verb outside the authenticated /api surface,
// and every typed core error is rendered as a stable JSON envelope so the SPA
// can branch on the failure kind.
package server

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/alert"
	"github.com/venkatesh-sekar/indiepg/internal/auth"
	"github.com/venkatesh-sekar/indiepg/internal/backup"
	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/identity"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
	"github.com/venkatesh-sekar/indiepg/internal/pg/guard"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
	"github.com/venkatesh-sekar/indiepg/internal/scheduler"
	"github.com/venkatesh-sekar/indiepg/internal/server/web"
	"github.com/venkatesh-sekar/indiepg/internal/store"
	"github.com/venkatesh-sekar/indiepg/internal/telemetry"
)

// defaultSessionTTL is how long an issued session token stays valid.
const defaultSessionTTL = 12 * time.Hour

// maxBodyBytes caps JSON request bodies to a sane size for an admin API.
const maxBodyBytes = 1 << 20 // 1 MiB

// Options configure the Server. Feature managers are constructed internally
// from Config + Store; tests inject fakes via the unexported builder newServer.
type Options struct {
	Config config.Config
	Store  *store.Store
	Logger *core.Logger
	// StatePath is the store's file. The lock shared with "indiepg db" lives next
	// to it.
	StatePath string
}

// Server is the HTTP panel. It owns the chi router, the authenticator, and the
// embedded SPA filesystem.
type Server struct {
	// swapRecovery lets one recovery of stopped imports run at a time.
	swapRecovery sync.Mutex

	cfg   config.Config
	store *store.Store
	log   *core.Logger
	auth  *auth.Authenticator

	// lockPath is the lock shared with "indiepg db"; lockFile keeps it open while
	// the panel runs, see holdLockFile.
	lockPath string
	lockWait time.Duration // how long a request waits for it
	lockFile *os.File

	// Feature managers, constructed from cfg+store in newServer. pg owns the
	// Postgres connection pools (read-only + privileged) used by the query box,
	// schema/role/database browsing, and guided admin actions; guard is the
	// read-only SQL gate for the query box; backups drives pgBackRest; sampler
	// produces the dashboard telemetry snapshot.
	pg      *pg.Manager
	guard   *guard.Guard
	backups *backup.Manager
	sampler *pg.Sampler

	// pooler drives the opt-in PgBouncer pooler (package install + config/auth_file
	// + service lifecycle). It is OFF by default and does nothing until the operator
	// explicitly enables it via POST /api/pooler/enable.
	pooler *pgbouncer.Manager

	// migrateEngine wraps pg_dump/pg_restore/psql for both migration modes; it is
	// always built (direct pull needs no S3). migrate is the S3-backed session
	// coordinator and is nil unless an S3 backup target is configured — that nil
	// is the ONLY honest reason the ssh-less handshake reports "S3 required". It is
	// read through migrateService() and swapped through setMigrateService() under
	// migrateMu so a config save can rebuild it against a freshly-configured S3
	// target without a restart (mirroring the backup Manager + drop transport), and
	// without racing the migration handlers/workers that read it.
	migrateEngine migrate.PgEngine
	// describeDatabase replaces pg.DescribeDatabase in tests, see describe.
	describeDatabase func(ctx context.Context, name string) (pg.DatabaseIdentity, error)
	// migrateWorkBase is migrateWorkBaseDir; tests use a directory of their own.
	migrateWorkBase string
	migrateMu       sync.RWMutex
	migrate         *migrate.Service
	// runner is the shared OS command runner the feature managers were built with.
	// It is retained so a config save can rebuild the S3-backed migration Service
	// (migrateServiceFor needs it) without a restart.
	runner exec.Runner

	// drops is the S3 transport for the "drop-off link" migration mode (presigned
	// PUT mint + streaming download + stat + cleanup). Like migrate it is nil
	// unless an S3 backup target is configured — that nil is the ONLY honest reason
	// the drop-off endpoints report "requires S3". It is read through dropTransport()
	// and swapped through setDropTransport() under dropsMu so a config save can
	// atomically re-point it at a new bucket/credentials without a restart (and
	// without racing the in-flight drop handlers that read it).
	dropsMu sync.RWMutex
	drops   migrate.DropTransport

	// dropLifecycleMu serializes a drop-off MINT (read-transport -> probe -> presign
	// -> insert, in handleCreateDropoff) against an S3-target CHANGE (the uncleaned-
	// session check -> config save -> transport swap, in handleUpdateConfig). Without
	// it, Create could capture the OLD transport, a concurrent config save could
	// observe no session and swap s.drops, and Create would then insert a session
	// whose presigned URLs point at the now-inaccessible old bucket. Both paths take
	// THIS lock, so the check+swap and the read+insert are mutually exclusive. It is
	// distinct from dropsMu (which only guards the transport pointer read/write).
	dropLifecycleMu sync.Mutex

	// importTargetsMu guards inFlightImportTargets, the set of local target databases
	// (plus a whole-cluster sentinel) that a migration import worker is currently
	// restoring into. This single panel process owns the local Postgres, so it is a
	// PROCESS-LOCAL admission gate: a target a worker is already restoring into must
	// reject a SECOND concurrent Start — another drop-off code, or a single-db /
	// ssh-less / cluster import — that would otherwise race DROP/CREATE/pg_restore and
	// cleanup into the same database. A target is claimed at Start and released when
	// the worker exits.
	importTargetsMu       sync.Mutex
	inFlightImportTargets map[string]struct{}

	// upgrades persists the version-upgrade feature's durable state (the in-
	// flight operation + the pending-finalization record), backed by the config
	// key/value table so it survives a panel restart. upgradeMu is the single
	// global lock that makes every upgrade operation mutually exclusive (§10):
	// it is acquired by a handler and released by the async worker, exactly like
	// the backup single-flight guard.
	upgrades  *pg.UpgradeStore
	upgradeMu sync.Mutex
	// settling is set while settleStoppedImports works. It is set holding upgradeMu, so a
	// version upgrade never stops Postgres in the middle of a DROP DATABASE.
	settling atomic.Bool

	// Background telemetry + alerting. collector samples host/PG metrics (folding
	// in backup health) and buffers them; exporter pushes snapshots over OTLP
	// when cfg.OTLPEndpoint is configured; engine evaluates the persisted alert
	// rules against each snapshot; sched drives the loop on the configured
	// cadence. The exporter and scheduler are started only when ListenAndServe
	// starts background jobs — see background.go.
	collector *telemetry.Collector
	exporter  *telemetry.Exporter
	engine    *alert.Engine
	sched     *scheduler.Scheduler

	// tuningMu serializes the whole apply-a-workload-profile sequence
	// (ApplyProfile + persist + re-read) in handleApplyTuning. Two overlapping
	// authenticated applies could otherwise interleave ALTER SYSTEM / restart /
	// rollback / persist, leaving the persisted profile disagreeing with the
	// settings that actually won (and one rollback undoing the other).
	tuningMu sync.Mutex

	sessionTTL time.Duration
	spa        http.Handler
	handler    http.Handler

	// bgCtx is the server-lifetime context for detached background work (the
	// panel read self-heals, goHealPanelRead); bgCancel ends it when
	// ListenAndServe returns, and healWG lets ListenAndServe wait for that work
	// to stop before it returns.
	bgCtx    context.Context
	bgCancel context.CancelFunc
	healWG   sync.WaitGroup
}

// panelReadHealTimeout bounds the startup/post-restore panel read self-heal
// across all databases, including its retries while Postgres is still starting
// up or replaying WAL after a restore (which can take minutes on a slow disk).
// It runs in the background, so a generous bound costs nothing.
const panelReadHealTimeout = 10 * time.Minute

// New builds a Server from Options, wiring the authenticator over the store and
// loading the embedded SPA. It returns a *core.Error if a dependency is missing
// or the embedded SPA cannot be opened.
func New(opts Options) (*Server, error) {
	if opts.Store == nil {
		return nil, core.InternalError("server: Store is required")
	}
	if opts.StatePath == "" {
		return nil, core.InternalError("server: StatePath is required")
	}
	log := opts.Logger
	if log == nil {
		log = core.Discard()
	}

	dist, err := web.DistFS()
	if err != nil {
		return nil, core.InternalError("server: open embedded SPA").Wrap(err)
	}

	authn := auth.New(opts.Store, auth.DefaultLockoutPolicy(), defaultSessionTTL)

	srv, err := newServer(opts.Config, opts.Store, log, authn, dist, defaultSessionTTL)
	if err != nil {
		return nil, err
	}

	srv.lockPath = oplock.Path(opts.StatePath)
	srv.holdLockFile()

	srv.startup()

	return srv, nil
}

// Startup step budgets. Each step runs on its OWN context: a shared budget let
// an early step (or a slow Postgres restart) spend it all, so `systemctl
// restart` was killed midway, its rollback failed on the same expired context,
// and Postgres was left "shutting down" — with every later step failing too.
// Variables, not constants, so tests can shrink them.
var (
	// startupConnectTimeout bounds the quick reachability work: the pg_hba
	// socket-auth self-heal and opening the pools. Postgres either answers on
	// its local socket promptly or it is down.
	startupConnectTimeout = 10 * time.Second
	// startupBackupConfigTimeout bounds the background pgBackRest self-heal,
	// which may enable WAL archiving (a Postgres restart, slow under load) and
	// run stanza-create against S3.
	startupBackupConfigTimeout = 10 * time.Minute
	// startupSweepTimeout bounds each local-store sweep/reconcile step.
	startupSweepTimeout = 30 * time.Second
	// startupRecoveryTimeout bounds the steps that touch Postgres or S3 to
	// recover interrupted work (swap recovery, drop-off reconcile/expiry).
	startupRecoveryTimeout = 5 * time.Minute
)

// startupStep runs fn on a fresh context bounded by timeout, independent of
// every other step's budget.
func startupStep(timeout time.Duration, fn func(ctx context.Context)) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	fn(ctx)
}

// startup runs the best-effort connect-time work New performs before the panel
// serves. Every step is best-effort (failures only log) and has its own budget.
// The pgBackRest self-heal is not among them: it can wait minutes on S3 or a
// Postgres restart, so ListenAndServe runs it in the background once the panel
// is serving (see goConfigureBackups).
func (s *Server) startup() {
	s.startupConnect()
	s.startupRecover()
}

// startupConnect self-heals socket auth and opens the pools so the query box,
// browsing, admin actions, and dashboard work immediately. A failure here is not
// fatal: the panel still serves login and config, and database features return
// a typed "not connected" error until Postgres is reachable.
func (s *Server) startupConnect() {
	// Self-heal pg_hba.conf so the panel's dedicated roles can authenticate over
	// the local socket. Idempotent (a no-op once the rule is present), so an
	// existing install is fixed by a binary upgrade + restart without re-running
	// install. Best-effort: a failure (e.g. Postgres down, not root) just leaves
	// Connect to fail with a clear warning.
	startupStep(startupConnectTimeout, func(ctx context.Context) {
		if _, herr := s.pg.EnsureSocketAuth(ctx); herr != nil {
			s.log.Warn("could not configure pg_hba.conf socket auth; database features may be unavailable", "err", herr)
		}
	})
	startupStep(startupConnectTimeout, func(ctx context.Context) {
		if cerr := s.pg.Connect(ctx); cerr != nil {
			s.log.Warn("postgres not connected at startup; database features unavailable until reachable", "err", cerr)
		}
	})
	// The panel read self-heal is deliberately NOT run here: it walks every
	// database and can wait on app locks. ListenAndServe starts it in the
	// background once the panel is serving.
}

// connectPoll is how soon goConnect looks for Postgres; it then waits longer each
// time, up to connectPollMax.
var (
	connectPoll    = 2 * time.Second
	connectPollMax = 15 * time.Second
)

// goConnect connects the panel to a Postgres that was not there when the panel
// started, as soon as it is: a server that boots starts them in any order. It ends
// then, or with the server (bgCtx), tracked by healWG.
func (s *Server) goConnect() {
	s.healWG.Add(1)
	go func() {
		defer s.healWG.Done()
		for wait := connectPoll; !s.connectNow(); wait = min(wait*2, connectPollMax) {
			select {
			case <-s.bgCtx.Done():
				return
			case <-time.After(wait):
			}
		}
		s.log.Info("connected to postgres, which was not reachable when the panel started")
		s.goHealPanelRead("connected")
		s.goCleanUpInterruptedRestores()
	}()
}

// connectNow is one try of goConnect. It does what the start would have done, and
// like there no job may run meanwhile that restarts Postgres, imports into it or
// changes its databases. The work directories of interrupted imports are not its
// business: the start has removed them, and those that exist now belong to jobs of
// this run.
func (s *Server) connectNow() bool {
	ctx, cancel := context.WithTimeout(s.bgCtx, startupRecoveryTimeout)
	defer cancel()
	if up, err := s.pg.IsRunning(ctx); err != nil || !up {
		return false
	}
	release, ok := s.tryBackupConfigGate()
	if !ok {
		return false
	}
	defer release()
	s.startupConnect()
	if s.pg.PrivPool() == nil {
		return false
	}
	s.recoverInterruptedSwaps(ctx)
	return true
}

// finishDeletionsEvery is how often goFinishDeletions looks.
var finishDeletionsEvery = time.Minute

// goFinishDeletions gives databases their names back whose deletion was interrupted
// (pg.Manager.FinishDeletions), by a crash of the panel, of "indiepg db", of Postgres
// or of the whole server. It leaves them alone while another job runs.
func (s *Server) goFinishDeletions() {
	s.healWG.Add(1)
	go func() {
		defer s.healWG.Done()
		for {
			s.finishDeletions()
			select {
			case <-s.bgCtx.Done():
				return
			case <-time.After(finishDeletionsEvery):
			}
		}
	}()
}

func (s *Server) finishDeletions() {
	ctx, cancel := context.WithTimeout(s.bgCtx, startupRecoveryTimeout)
	defer cancel()
	if found, err := s.pg.HasDeletionToFinish(ctx); err != nil || !found {
		return // no connection: the next look will tell
	}
	release, ok := s.tryBackupConfigGate()
	if !ok {
		return
	}
	defer release()
	if err := s.pg.FinishDeletions(ctx, ""); err != nil && ctx.Err() == nil {
		s.log.Warn("could not finish an interrupted deletion; will retry", "err", err)
	}
}

// startupConfigureBackups self-heals the pgBackRest config from the persisted
// S3 settings so an upgrade/restart re-applies a backup target configured in a
// prior run. Best effort: a failure (Postgres down, not root, bad credentials)
// only logs — the panel still serves, and a later config save re-attempts it.
// It may restart Postgres (enabling WAL archiving), so it gets a budget sized
// for a restart, not the connect window. That restart and its rollback run on
// contexts detached from parent (the pg package's restart budget), so parent
// ending mid-restart never leaves Postgres half-restarted.
func (s *Server) startupConfigureBackups(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, startupBackupConfigTimeout)
	defer cancel()
	if berr := s.backups.WithBackupGuard(ctx, func(ctx context.Context) error {
		_, cerr := s.applySavedBackupConfig(ctx)
		return cerr
	}); berr != nil {
		s.log.Warn("could not configure pgBackRest from stored settings; backups may be unavailable until fixed", "err", berr)
	}
}

// backupConfigGatePoll is how often the background backup self-heal retries the
// admission gate while an import, restore or upgrade holds it.
var backupConfigGatePoll = 2 * time.Second

// goConfigureBackups runs startupConfigureBackups in the background once the
// panel is serving, so a hanging S3 endpoint can no longer keep the panel
// unreachable for the whole budget. It may restart Postgres, so it first takes
// the import admission gate exclusively (waiting while a migration import,
// backup restore or version upgrade runs) and holds it throughout: no import
// starts under it, and swap recovery already finished inside New. It stops with
// the server (bgCtx), tracked by healWG.
func (s *Server) goConfigureBackups() {
	s.healWG.Add(1)
	go func() {
		defer s.healWG.Done()
		release, ok := s.awaitBackupConfigGate(s.bgCtx)
		if !ok {
			s.log.Warn("skipped the startup backup self-heal: the server stopped while another job held the server", "err", s.bgCtx.Err())
			return
		}
		defer release()
		s.startupConfigureBackups(s.bgCtx)
	}()
}

// awaitBackupConfigGate claims the admission gate for the backup self-heal
// (startup or scheduled), polling until it is free or ctx ends (ok=false). The
// claim is made holding upgradeMu, like claimImport, so it cannot interleave
// with a version upgrade starting; while a version upgrade runs (upgradeMu
// held) it keeps waiting. The returned release is idempotent.
func (s *Server) awaitBackupConfigGate(ctx context.Context) (func(), bool) {
	for {
		if release, ok := s.tryBackupConfigGate(); ok {
			return release, true
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(backupConfigGatePoll):
		}
	}
}

// tryBackupConfigGate makes one attempt at the backup self-heal's admission
// gate claim (see awaitBackupConfigGate). The returned release is idempotent.
func (s *Server) tryBackupConfigGate() (func(), bool) {
	if !s.upgradeMu.TryLock() {
		return nil, false
	}
	defer s.upgradeMu.Unlock()
	// Also keep out changes to databases (the panel's and "indiepg db") and updates of
	// indiepg: this may restart Postgres. A lock file that cannot be opened must not
	// stop backups.
	unlock, err := s.lockAgainstUpdates(context.Background(), func(ctx context.Context, path string, _ time.Duration) (func(), error) {
		return oplock.Shared(ctx, path, 0)
	})
	if core.CodeOf(err) == oplock.CodeBusy {
		return nil, false
	}
	if err != nil {
		s.log.Warn("applying the backup settings without the locks against database changes and updates", "err", err)
		unlock = func() {}
	}
	release, ok := s.claimExclusive(backupConfigInFlightTarget)
	if !ok {
		unlock()
		return nil, false
	}
	return sync.OnceFunc(func() {
		release()
		unlock()
	}), true
}

// configSaveGateWait bounds how long a settings save waits for ANOTHER backup
// self-heal (the startup or scheduled one, which is short-lived) to release the
// admission gate. A variable so tests can shrink it.
var configSaveGateWait = 3 * time.Minute

// claimGateForConfigSave claims the backup self-heal's admission gate for a
// settings save, which re-applies the backup config and so may restart
// PostgreSQL. It waits (up to configSaveGateWait) only while another backup
// self-heal holds the gate — the save must not fail just because the panel is
// re-applying settings after starting — and gives up at once when a migration
// import, backup restore or version upgrade has the server (those run for
// minutes to hours; the saved settings are applied before the next backup).
func (s *Server) claimGateForConfigSave(ctx context.Context) (func(), bool) {
	ctx, cancel := context.WithTimeout(ctx, configSaveGateWait)
	defer cancel()
	for {
		if release, ok := s.tryBackupConfigGate(); ok {
			return release, true
		}
		if !s.backupConfigInFlight() && !s.databaseChangeRunning() {
			return nil, false
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(backupConfigGatePoll):
		}
	}
}

// databaseChangeRunning reports whether a change to a database, a login or the
// pooler holds the lock. Those take seconds, so a settings save waits for them.
func (s *Server) databaseChangeRunning() bool {
	unlock, err := oplock.Shared(context.Background(), s.lockPath, 0)
	if err != nil {
		return core.CodeOf(err) == oplock.CodeBusy
	}
	unlock()
	return false
}

// errConfigSaveGateBusy is the non-fatal warning a settings save returns when
// it could not apply the backup config because the server is busy.
func errConfigSaveGateBusy() error {
	return core.ConflictError("settings saved but not applied yet: a migration import, backup restore, PostgreSQL version upgrade or database change is running, and applying backup settings can restart PostgreSQL").
		WithHint("they are applied automatically before the next scheduled backup; or save again once that work finishes")
}

// startupRecover reconciles work a panel restart interrupted. Best-effort:
// failures only log.
func (s *Server) startupRecover() {
	// Sweep any migration jobs left "running" by a panel restart: the goroutine
	// that owned each job is gone, so its local record would otherwise show a
	// phantom in-flight migration forever. SweepRunningMigrations marks them failed
	// with an "interrupted by panel restart" error. Stale per-job temp dirs are
	// removed too so a crash mid-dump does not leak disk.
	startupStep(startupSweepTimeout, func(ctx context.Context) {
		if swept, serr := s.store.SweepRunningMigrations(ctx); serr != nil {
			s.log.Warn("could not sweep interrupted migrations on startup", "err", serr)
		} else if swept > 0 {
			s.log.Warn("marked interrupted migrations as failed on startup", "count", swept)
		}
	})
	// Put back the originals of overwrite migrations the restart interrupted
	// mid-swap (they would otherwise stay renamed as indiepg_replaced_<hash>).
	// After the sweep, so every such job is already marked failed and the
	// recovery note lands on its record.
	startupStep(startupRecoveryTimeout, s.recoverInterruptedSwaps)
	startupStep(startupRecoveryTimeout, s.clearImportDirs)

	// Reconcile drop-off sessions left "importing" by a panel restart (their worker
	// goroutine is gone): the linked migration decides the terminal status (a genuinely-
	// completed import -> completed; otherwise failed), and a partially-restored target
	// THIS import created in a non-overwrite restore is dropped so a retry is not blocked.
	// Then expire any past-TTL sessions — deleting the full database at rest from S3.
	startupStep(startupRecoveryTimeout, s.reconcileInterruptedDropoffs)
	startupStep(startupRecoveryTimeout, func(ctx context.Context) {
		if serr := s.sweepExpiredDropoffs(ctx); serr != nil {
			s.log.Warn("could not sweep expired drop-off sessions on startup", "err", serr)
		}
	})

	// Sweep any backup left "running" by a panel restart: the async backup's
	// goroutine is gone, so its row would otherwise show a phantom backup in flight
	// forever. Mirrors the migration sweep above.
	startupStep(startupSweepTimeout, func(ctx context.Context) {
		if swept, serr := s.store.SweepRunningBackups(ctx); serr != nil {
			s.log.Warn("could not sweep interrupted backups on startup", "err", serr)
		} else if swept > 0 {
			s.log.Warn("marked interrupted backups as failed on startup", "count", swept)
		}
	})

	// Sweep an upgrade operation left "running" by a panel restart: its goroutine
	// died with the previous process. The pending-finalization state is left
	// intact so the banner reappears after a restart mid-window.
	startupStep(startupSweepTimeout, s.sweepInterruptedUpgrade)
}

// ensureBackupConfigured renders and installs the pgBackRest config (and runs
// stanza-create on change) from cfg, for BOTH local and S3 repos. A local-only
// repo still needs the managed config (the [stanza] section with pg1-path) and
// an initialized repository, or `pgbackrest backup` fails with "backup command
// requires option: pg1-path". The Postgres data directory and port are discovered
// live, so Postgres must be reachable; an error there is returned to the caller,
// which decides whether it is fatal. The render is deterministic, so an unchanged
// config is a cheap no-op that does not re-run stanza-create.
func (s *Server) ensureBackupConfigured(ctx context.Context, cfg config.Config) (bool, error) {
	prefixChanged, err := ensureNamespacedBackupPrefix(ctx, s.store, &cfg, s.log)
	if err != nil {
		return false, err
	}
	if prefixChanged {
		if err := cfg.Validate(); err != nil {
			return false, err
		}
		if err := config.Save(ctx, s.store, cfg); err != nil {
			return false, err
		}
		s.backups.Reconfigure(cfg, backupOwnerFor(ctx, s.store, cfg, s.log))
	}

	params, err := s.backupConfigParams(ctx, cfg)
	if err != nil {
		return false, err
	}

	// Provision in the order pgBackRest requires (ported from the predecessor):
	//   1. write the managed pgBackRest config (+ local repo dir),
	//   2. enable Postgres WAL archiving (archive_mode/command, wal_level) and
	//      restart Postgres if a postmaster-only setting changed — without this
	//      `pgbackrest backup` fails with "archive_mode must be enabled",
	//   3. initialize the repository (stanza-create) once 1+2 are in place.
	cfgChanged, err := s.backups.EnsureConfig(ctx, params)
	if err != nil {
		return false, err
	}

	archChanged, err := s.pg.EnsureArchiving(ctx, cfg.Stanza)
	if err != nil {
		// EnsureArchiving returns a typed error: CodeSafety when a config change
		// was auto-rolled-back (Postgres is running) or CodeInternal when Postgres
		// is down. Both messages are self-descriptive — return as-is so that signal
		// reaches the operator rather than burying it under a generic CodeInternal.
		return false, err
	}

	// stanza-create is idempotent, so run it on every pass: it self-heals a repo
	// that a prior run failed to initialize (where cfgChanged would now be false),
	// rather than leaving backups permanently broken until the config next changes.
	if err := s.backups.StanzaCreate(ctx, cfg.Stanza); err != nil {
		return false, err
	}

	return prefixChanged || cfgChanged || archChanged, nil
}

// applySavedBackupConfig is ensureBackupConfigured for the settings as they are
// saved now. Callers wait for the server or for another backup first, and settings
// read before that may have been replaced since.
func (s *Server) applySavedBackupConfig(ctx context.Context) (bool, error) {
	cfg, err := config.Load(ctx, s.store)
	if err != nil {
		return false, err
	}
	return s.ensureBackupConfigured(ctx, cfg)
}

// backupConfigParams builds the pgBackRest config params from cfg plus the live
// Postgres data directory and port, so Postgres must be reachable.
func (s *Server) backupConfigParams(ctx context.Context, cfg config.Config) (backup.ConfigParams, error) {
	dataDir, err := s.pg.DataDirectory(ctx)
	if err != nil {
		return backup.ConfigParams{}, core.InternalError("server: discover Postgres data directory for backup config").Wrap(err)
	}
	port, err := s.pg.Port(ctx)
	if err != nil {
		return backup.ConfigParams{}, core.InternalError("server: discover Postgres port for backup config").Wrap(err)
	}

	return backup.ConfigParams{
		Stanza:        cfg.Stanza,
		Endpoint:      cfg.Backup.Endpoint,
		Region:        cfg.Backup.Region,
		Bucket:        cfg.Backup.Bucket,
		Prefix:        cfg.Backup.Prefix,
		AccessKey:     cfg.Backup.AccessKey,
		SecretKey:     cfg.Backup.SecretKey,
		UseSSL:        cfg.Backup.UseSSL,
		URIStyle:      cfg.Backup.URIStyle,
		RetentionDays: cfg.RetentionDays,
		CipherPass:    cfg.Backup.CipherPass,
		PGDataDir:     dataDir,
		PGPort:        port,
		PGSocketDir:   cfg.PGSocketDir,
		LocalRepoPath: s.backups.LocalRepoPath(),
		ProcessMax:    backup.DefaultProcessMax(),
	}, nil
}

// ensureNamespacedBackupPrefix makes a remote backup target collision-proof when
// the operator leaves Prefix blank. Blank means "use indiepg's safe default",
// not "write at bucket root": a root repo makes every fresh install share
// backup/main and pgBackRest rejects the first stanza-create if that bucket was
// used by another cluster. Explicit prefixes are preserved for operators who are
// intentionally separating repos themselves.
func ensureNamespacedBackupPrefix(ctx context.Context, st *store.Store, cfg *config.Config, log *core.Logger) (bool, error) {
	if cfg.Backup.Bucket == "" && cfg.Backup.Endpoint == "" {
		return false, nil
	}
	if strings.TrimSpace(cfg.Backup.Prefix) != "" {
		return false, nil
	}
	id, err := identity.Load(ctx, st)
	if err != nil {
		return false, core.InternalError("server: namespace remote backup prefix").Wrap(err)
	}
	cfg.Backup.Prefix = id.DefaultPrefix("")
	if log != nil {
		log.InfoCtx(ctx, "namespaced blank backup prefix by instance id", "prefix", cfg.Backup.Prefix)
	}
	return true, nil
}

// backupOwnerFor builds the single-writer ownership guard for the configured S3
// repo, or returns nil when there is no remote target (local-only: nothing to
// guard). The marker lives in the SAME bucket as the backups, so a second panel
// pointed at the repo will see it and refuse to share. A nil return when S3 IS
// configured is fail-closed by design: the Manager's acquireForWrite then aborts
// the backup rather than silently dropping the guard.
//
// It is a free function (not a method) so newServer can call it while still
// assembling the Server.
func backupOwnerFor(ctx context.Context, st *store.Store, cfg config.Config, log *core.Logger) *identity.Owner {
	if cfg.Backup.Bucket == "" && cfg.Backup.Endpoint == "" {
		return nil // local-only; no shared resource to corrupt.
	}
	id, err := identity.Load(ctx, st)
	if err != nil {
		log.Warn("backup ownership guard unavailable: panel identity not loaded", "err", err)
		return nil
	}
	objstore, err := backup.NewS3ObjectStore(backup.S3StoreParams{
		Endpoint:  cfg.Backup.Endpoint,
		Region:    cfg.Backup.Region,
		Bucket:    cfg.Backup.Bucket,
		AccessKey: cfg.Backup.AccessKey,
		SecretKey: cfg.Backup.SecretKey,
		UseSSL:    cfg.Backup.UseSSL,
		PathStyle: cfg.Backup.PathStyle(),
	})
	if err != nil {
		log.Warn("backup ownership guard unavailable: could not build S3 client", "err", err)
		return nil
	}
	return identity.NewOwner(id, objstore, log)
}

// migrateServiceFor builds the S3-backed migration session Service when an S3
// backup target is configured, or returns nil when there is none. A nil Service
// is what makes the ssh-less handshake honestly report "requires S3"; the direct
// pull path never consults it. It reuses the backup S3 client (the same bucket
// the panel already uses) so no second credential is needed.
//
// It is a free function (not a method) so newServer can call it while still
// assembling the Server.
func migrateServiceFor(cfg config.Config, runner exec.Runner, log *core.Logger) *migrate.Service {
	if cfg.Backup.Bucket == "" && cfg.Backup.Endpoint == "" {
		return nil // no S3 target: ssh-less handshake is unavailable, direct pull still works.
	}
	objstore, err := backup.NewS3ObjectStore(backup.S3StoreParams{
		Endpoint:  cfg.Backup.Endpoint,
		Region:    cfg.Backup.Region,
		Bucket:    cfg.Backup.Bucket,
		AccessKey: cfg.Backup.AccessKey,
		SecretKey: cfg.Backup.SecretKey,
		UseSSL:    cfg.Backup.UseSSL,
		PathStyle: cfg.Backup.PathStyle(),
	})
	if err != nil {
		log.Warn("ssh-less migration unavailable: could not build S3 client", "err", err)
		return nil
	}
	return migrate.NewService(objstore, runner, log)
}

// dropTransportFor builds the S3 transport for the drop-off migration mode when an
// S3 backup target is configured, or returns nil when there is none (a nil
// transport is what makes the drop-off endpoints honestly report "requires S3").
// It reuses the same bucket/credentials as the backup repo, so no second
// credential is needed.
//
// It is a free function (not a method) so newServer can call it while still
// assembling the Server.
func dropTransportFor(cfg config.Config, log *core.Logger) migrate.DropTransport {
	if cfg.Backup.Bucket == "" && cfg.Backup.Endpoint == "" {
		return nil // no S3 target: drop-off is unavailable, direct pull still works.
	}
	objstore, err := backup.NewS3ObjectStore(backup.S3StoreParams{
		Endpoint:  cfg.Backup.Endpoint,
		Region:    cfg.Backup.Region,
		Bucket:    cfg.Backup.Bucket,
		AccessKey: cfg.Backup.AccessKey,
		SecretKey: cfg.Backup.SecretKey,
		UseSSL:    cfg.Backup.UseSSL,
		PathStyle: cfg.Backup.PathStyle(),
	})
	if err != nil {
		log.Warn("drop-off migration unavailable: could not build S3 client", "err", err)
		return nil
	}
	return objstore
}

// dropTransport returns the current drop-off S3 transport under a read lock, so a
// handler reads a coherent value even while a config save swaps it. Callers should
// capture it ONCE per request and use the local copy for the whole operation.
func (s *Server) dropTransport() migrate.DropTransport {
	s.dropsMu.RLock()
	defer s.dropsMu.RUnlock()
	return s.drops
}

// setDropTransport atomically swaps the drop-off transport, called when an S3
// config save re-points the panel at a new bucket/credentials. The refusal in
// handleUpdateConfig guarantees no active drop-off session still depends on the old
// transport when this runs.
func (s *Server) setDropTransport(tr migrate.DropTransport) {
	s.dropsMu.Lock()
	s.drops = tr
	s.dropsMu.Unlock()
}

// migrateService returns the current S3-backed ssh-less migration Service (nil
// when no S3 target is configured) under a read lock, so a config save can swap
// it without racing the migration handlers and workers that read it.
func (s *Server) migrateService() *migrate.Service {
	s.migrateMu.RLock()
	defer s.migrateMu.RUnlock()
	return s.migrate
}

// setMigrateService swaps the ssh-less migration Service. The server calls it
// after a config save so a freshly-configured (or removed) S3 target takes effect
// immediately, without a restart — the same self-heal the backup Manager and the
// drop transport already do.
func (s *Server) setMigrateService(svc *migrate.Service) {
	s.migrateMu.Lock()
	s.migrate = svc
	s.migrateMu.Unlock()
}

// clusterImportTarget is the reserved admission-gate key for a whole-cluster import,
// which has no single target database name. A real database can never be named this
// (a NUL byte is not a legal identifier), so it cannot collide with a per-database
// claim. A whole-cluster import drops/restores EVERY database, so unlike a per-
// database claim it conflicts with ANY other in-flight import — see claimImportTarget.
const clusterImportTarget = "\x00whole-cluster"

// claimImportTarget reserves a local target for an import worker, returning false
// when it conflicts with an already-claimed target. The caller MUST call
// releaseImportTarget(target) when the worker exits (or on any Start error after a
// successful claim). It is the process-local guard against two imports racing into
// the same database (or a cluster import racing a per-database one); see
// inFlightImportTargets.
//
// Conflict rules — a whole-cluster import touches every database, so it cannot be
// excluded by its own sentinel alone:
//   - A CLUSTER claim (target == clusterImportTarget) succeeds only when NO target is
//     currently claimed; it conflicts with any in-flight import, cluster or per-database.
//   - A PER-DATABASE claim is refused while the cluster sentinel is held (that cluster
//     import covers this database too) or while the SAME database is already claimed.
//
// Two DIFFERENT per-database targets may still be claimed concurrently — they never
// touch each other's database. The single lock keeps every path deadlock-free.
func (s *Server) claimImportTarget(target string) bool {
	s.importTargetsMu.Lock()
	defer s.importTargetsMu.Unlock()
	if s.inFlightImportTargets == nil {
		s.inFlightImportTargets = make(map[string]struct{})
	}
	if target == clusterImportTarget {
		// A whole-cluster import races DROP/CREATE/restore across every database, so it
		// may proceed only when nothing else is in flight.
		if len(s.inFlightImportTargets) > 0 {
			return false
		}
	} else {
		// A per-database import conflicts with an in-flight whole-cluster import (which
		// covers this database) and with another import into the SAME database.
		if _, clusterBusy := s.inFlightImportTargets[clusterImportTarget]; clusterBusy {
			return false
		}
		if _, busy := s.inFlightImportTargets[target]; busy {
			return false
		}
	}
	s.inFlightImportTargets[target] = struct{}{}
	return true
}

// releaseImportTarget frees a target claimed by claimImportTarget. A delete of an
// absent key (nil map included) is a safe no-op.
func (s *Server) releaseImportTarget(target string) {
	s.importTargetsMu.Lock()
	defer s.importTargetsMu.Unlock()
	delete(s.inFlightImportTargets, target)
}

// errImportTargetBusy is the typed conflict returned when a Start would restore into
// a local database another import is already restoring into.
func errImportTargetBusy(target string) error {
	return core.ConflictError("a migration is already importing into %q on this panel", target).
		WithHint("wait for the in-progress import to finish or fail before starting another into the same database")
}

// newServer is the unexported builder used by New and by tests to inject a
// pre-wired authenticator and SPA filesystem.
func newServer(cfg config.Config, st *store.Store, log *core.Logger, authn *auth.Authenticator, dist fs.FS, ttl time.Duration) (*Server, error) {
	return newServerWithRunner(exec.NewOSRunner(log, false), cfg, st, log, authn, dist, ttl)
}

// newServerWithRunner is newServer with the runner for all its commands: a test
// must not run any on the machine it happens to be on.
func newServerWithRunner(runner exec.Runner, cfg config.Config, st *store.Store, log *core.Logger, authn *auth.Authenticator, dist fs.FS, ttl time.Duration) (*Server, error) {
	// Feature managers share one OS command runner. These are pure constructors
	// with no IO until first use, so they are safe to build here (tests that call
	// newServer get a Manager that is simply never Connect-ed).
	pgmgr := pg.New(pg.Options{Runner: runner, Config: cfg, Logger: log})

	bgCtx, bgCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:      cfg,
		store:    st,
		log:      log,
		auth:     authn,
		lockWait: oplock.DefaultWait,
		pg:       pgmgr,
		runner:   runner,
		guard:    guard.New(guard.Options{ReadOnly: true, AutoLimit: cfg.QueryLimit}),
		backups: backup.New(backup.Options{
			Runner: runner, Store: st, Config: cfg, Logger: log,
			// Wire the single-writer ownership guard when an S3 target is already
			// configured, so backups are protected immediately on startup.
			Owner: backupOwnerFor(context.Background(), st, cfg, log),
			// A destructive restore must stop the live cluster (pgBackRest refuses to
			// restore over a running one) and start it again afterwards. The pg.Manager
			// shares this runner and implements StopCluster/StartCluster.
			Cluster: pgmgr,
		}),
		sampler: pg.NewSampler(pgmgr),

		// Opt-in pooler: shares the same OS runner; constructed pure (no IO until an
		// explicit Enable), so building it here is free for test servers.
		pooler: pgbouncer.New(pgbouncer.Options{Runner: runner, Logger: log}),

		// Migration: the dump/restore engine is always available (direct pull needs
		// no S3); the S3 session Service is built only when an S3 target exists.
		migrateEngine:   migrate.NewEngine(runner, log),
		migrateWorkBase: migrateWorkBaseDir,
		migrate:         migrateServiceFor(cfg, runner, log),
		drops:           dropTransportFor(cfg, log),

		// Version-upgrade durable state, backed by the panel's local store (config
		// key/value table). The *store.Store satisfies pg.StateStore directly.
		upgrades: pg.NewUpgradeStore(st),

		sessionTTL: ttl,
		spa:        newSPAHandler(dist),

		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}

	// Telemetry collector + alert engine. The collector buffers samples into the
	// store for the dashboard and folds backup health in from the store. Both
	// the OTLP exporter (when cfg.OTLPEndpoint != "") and the scheduler are
	// started when ListenAndServe starts background jobs and torn down on stop,
	// so test servers built via newServer (and never served) carry no running
	// goroutines or PeriodicReader tickers.
	s.collector = telemetry.NewCollector(s.sampler, st, nil, log)
	// Keep the backup-failed alert loud even if a failed backup's history-row
	// insert also fails: the collector consults the manager's in-memory outcome,
	// not just the newest stored row.
	s.collector.UseBackupOutcome(s.backups)
	s.engine = alert.NewEngine(st, log)

	s.handler = s.buildRouter()
	return s, nil
}

// telemetryExporterFor builds and starts the OTLP/HTTP metrics exporter when
// cfg.OTLPEndpoint is configured, or returns nil when empty or on error.
// Best-effort by design: a bad OTLP endpoint logs a warning and disables export
// rather than preventing the panel from serving.
func telemetryExporterFor(ctx context.Context, st *store.Store, cfg config.Config, log *core.Logger) *telemetry.Exporter {
	if strings.TrimSpace(cfg.OTLPEndpoint) == "" {
		return nil
	}
	var instanceID string
	if st != nil {
		if id, err := identity.Load(ctx, st); err == nil {
			instanceID = id.InstanceID
		} else if core.CodeOf(err) != core.CodeNotFound {
			log.Warn("OTLP telemetry exporter: could not load panel identity; continuing without service.instance.id", "err", err)
		}
	}
	exp, err := telemetry.NewExporter(ctx, telemetry.Options{
		Config:     cfg,
		InstanceID: instanceID,
		Logger:     log,
	})
	if err != nil {
		log.Warn("OTLP telemetry exporter disabled: could not initialize", "endpoint", cfg.OTLPEndpoint, "err", err)
		return nil
	}
	if err := exp.Start(ctx); err != nil {
		log.Warn("OTLP telemetry exporter disabled: could not start instruments", "endpoint", cfg.OTLPEndpoint, "err", err)
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = exp.Stop(stopCtx)
		cancel()
		return nil
	}
	return exp
}

// Handler returns the composed http.Handler (chi router) for tests via
// httptest and for embedding behind another mux.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// ListenAndServe binds cfg.BindAddr and serves until ctx is cancelled, then
// shuts down gracefully within a bounded timeout. The private-bind rule was
// already enforced by config.Validate at load time.
func (s *Server) ListenAndServe(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.cfg.BindAddr,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       90 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	ln, err := net.Listen("tcp", s.cfg.BindAddr)
	if err != nil {
		return core.InternalError("server: bind %s", s.cfg.BindAddr).Wrap(err)
	}

	// Start the telemetry sampling + alert evaluation loop. It samples on the
	// configured cadence, evaluates the persisted rules, and dispatches firing/
	// recovery events to the configured channels. Tied to ctx, so it stops with
	// the server; the deferred Stop makes that deterministic on every return path.
	s.startBackgroundJobs(ctx)
	defer s.stopBackgroundJobs()

	defer closeQuietly(s.lockFile)

	// Background work (the panel read self-heals) stops when serving stops, and
	// is waited for — the runner stops its psql promptly — so nothing outlives
	// the server. Deferred in this order so the cancel runs before the wait.
	defer s.healWG.Wait()
	defer s.bgCancel()

	// Self-heal the panel's read access on every database, so databases created
	// before the panel granted itself read access (or by hand, or by an app that
	// started creating objects as a new role) open on the Data page after a binary
	// upgrade + restart. In the background: it walks every database and may wait
	// out lock timeouts, so it must neither delay serving nor eat another startup
	// step's budget.
	if s.pg.PrivPool() != nil {
		s.goHealPanelRead("startup")
	} else {
		s.goConnect()
	}
	s.goFinishDeletions()
	// Re-apply the stored backup settings in the background too: it may wait on
	// S3 or restart Postgres, which must not keep the panel from serving.
	s.goConfigureBackups()
	s.goCleanUpInterruptedRestores()
	s.goSettleStoppedImports()

	errCh := make(chan error, 1)
	go func() {
		s.log.Info("http server listening", "addr", s.cfg.BindAddr)
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		s.log.Info("http server shutting down")
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return core.InternalError("server: graceful shutdown").Wrap(err)
		}
		return nil
	case err := <-errCh:
		if err != nil {
			return core.InternalError("server: serve").Wrap(err)
		}
		return nil
	}
}
