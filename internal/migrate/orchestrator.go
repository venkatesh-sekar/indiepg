package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// Phase is the finer-grained step within a migration that the UI surfaces in
// addition to the coarse Status. Because pg_dump/pg_restore give no clean
// progress percent, the phase plus elapsed time is the primary signal the panel
// shows while a job runs.
type Phase string

const (
	// PhaseValidating is the pre-flight: source reachable, tools present, and the
	// overwrite-safety gate on a non-empty target.
	PhaseValidating Phase = "validating"
	// PhaseDumping means pg_dump (or pg_dumpall -g) is running against the source.
	PhaseDumping Phase = "dumping"
	// PhaseUploading means the dump is being written to the shared S3 bucket
	// (ssh-less SOURCE side only).
	PhaseUploading Phase = "uploading"
	// PhaseDownloading means the dump is being fetched from the shared S3 bucket
	// (ssh-less TARGET side only).
	PhaseDownloading Phase = "downloading"
	// PhaseRestoring means pg_restore is running against the local target.
	PhaseRestoring Phase = "restoring"
	// PhaseVerifying means source and target row counts are being compared.
	PhaseVerifying Phase = "verifying"
)

// Recorder is the local-store sink the orchestrator writes its progress to. It
// is the SOURCE OF TRUTH for this panel's view of a migration (status, phase,
// progress, errors, row counts). The migrate package deliberately does NOT
// import internal/store; the server provides a small adapter over
// (*store.Store, id) that satisfies this interface.
//
// Stage/Progress are advisory: an error from them is logged by the orchestrator
// but never masks the migration outcome. Fail/Succeed are the terminal sinks.
type Recorder interface {
	// Stage records a status + phase boundary (e.g. status=importing phase=dumping).
	Stage(ctx context.Context, status Status, phase Phase) error
	// Progress records a coarse done/total step count plus the total bytes dumped
	// so far. For single-db, total is 1; for cluster, total is the database count.
	Progress(ctx context.Context, done, total, bytesTotal int64) error
	// Fail marks the migration failed with the (already scrubbed) cause and a
	// finished timestamp.
	Fail(ctx context.Context, cause error) error
	// Succeed marks the migration completed with the verified row counts and a
	// finished timestamp.
	Succeed(ctx context.Context, src, tgt map[string]int64) error
}

// Job describes one DIRECT-PULL migration the orchestrator runs end to end.
// Source and Target are ConnInfo values; for direct pull the Target is always
// the panel's own local Postgres (Target.Local() == true).
//
// Note: the per-job temp directory lives on the Orchestrator (set via
// NewOrchestrator's workDir), not on the Job, so it is shared by the direct and
// ssh-less session entry points alike.
type Job struct {
	Mode           Mode
	Source         ConnInfo
	Target         ConnInfo
	TargetDatabase string
	Overwrite      bool
	// Exclude lists tables to skip in the dump (single-db only) — passed through
	// to DumpOpts.ExcludeTables.
	Exclude []string
	// ExcludeDatabases lists source databases a cluster migration skips entirely:
	// they are never dumped, dropped, or restored (cluster only).
	ExcludeDatabases []string
}

// Orchestrator runs the actual data movement for a migration job. It composes
// the PgEngine (dump/restore/psql), the session Service + ObjectStore (only the
// ssh-less mode needs S3), and a Recorder (the local-store progress sink),
// writing all dumps under a per-job temp directory it cleans up on return.
//
// One Orchestrator is built per request by the server with a fresh workDir.
type Orchestrator struct {
	engine  PgEngine
	svc     *Service
	os      ObjectStore
	log     *core.Logger
	workDir string
	// hardenPanelRoles re-applies the panel roles' provisioning hardening on the
	// local target (see SetPanelRoleHardener). Required for cluster mode.
	hardenPanelRoles func(ctx context.Context, migratedRoles []string) error
	// diskFree reports the bytes free on the filesystem holding a path; swapped
	// in tests. Defaults to statfs.
	diskFree func(path string) (uint64, error)
	// sameFS reports whether two paths live on one filesystem (the work dir and
	// the data directory usually do, and then the dump and the restored copy
	// need room at once); swapped in tests.
	sameFS func(a, b string) bool
	// journal persists overwrite swaps for crash recovery; bound from the
	// Recorder at each import entry point (see bindJournal). Nil disables it.
	journal SwapJournal
	// notes are the operator-facing remarks a run attaches to its record, whether
	// it succeeds or fails (who owns the data, roles that lost SUPERUSER, a
	// snapshot that could not be taken, a grant that failed). See NotesRecorder
	// and FailNotesRecorder.
	notes []string
	// unfrozen is set when source row counts could not be taken inside the dump's
	// snapshot, so a mismatch may just mean the source was written to meanwhile.
	unfrozen bool
}

// NotesRecorder is an optional Recorder extension. When the Recorder implements
// it, a successful run that produced operator notes (see Orchestrator.note) is
// finished through SucceedWithNotes instead of Succeed, so the notes are stored
// with the completed record and shown next to the result.
type NotesRecorder interface {
	SucceedWithNotes(ctx context.Context, src, tgt map[string]int64, notes []string) error
}

// FailNotesRecorder is the failure-side counterpart of NotesRecorder: a failed
// run that produced operator notes (roles stripped of SUPERUSER, a snapshot that
// could not be taken, ...) is finished through FailWithNotes, so what the run
// already did to the server is not lost with the failure.
type FailNotesRecorder interface {
	FailWithNotes(ctx context.Context, cause error, notes []string) error
}

// SetPanelRoleHardener sets the hook a cluster migration runs right after the
// source globals are replayed, to restore the panel roles' attributes and
// grants (the server passes pg.Manager.HardenPanelRoles, which re-runs the
// provisioning SQL). The globals are already filtered so they never name the
// panel roles; this is the defense-in-depth second layer. migratedRoles are the
// roles the replay created, which the hook grants to the panel admin role the
// way the panel's own role creation would (the source's copy of that grant is
// filtered out). Cluster mode refuses to replay globals when it is unset.
func (o *Orchestrator) SetPanelRoleHardener(fn func(ctx context.Context, migratedRoles []string) error) {
	o.hardenPanelRoles = fn
}

// SetDiskFree overrides how free disk space is measured (tests).
func (o *Orchestrator) SetDiskFree(fn func(path string) (uint64, error)) {
	o.diskFree = fn
}

// SetSameFilesystem overrides how two paths are found to share a filesystem
// (tests).
func (o *Orchestrator) SetSameFilesystem(fn func(a, b string) bool) {
	o.sameFS = fn
}

// NewOrchestrator builds an Orchestrator.
//
// FINAL SIGNATURE (server wiring depends on this):
//
//		func NewOrchestrator(engine PgEngine, svc *Service, os ObjectStore, workDir string, log *core.Logger) *Orchestrator
//
//	  - engine is required.
//	  - svc and os are used ONLY by the ssh-less session methods
//	    (ExportToSession/ImportFromSession) and may be nil for direct-only use;
//	    the Direct path never touches S3.
//	  - workDir is the per-job temp directory (the server creates it private);
//	    all dumps are written under it and it is removed on return. May be "" only
//	    in tests that stub the engine so no file is ever written.
//	  - log is nil-safe (falls back to core.Discard()).
func NewOrchestrator(engine PgEngine, svc *Service, os ObjectStore, workDir string, log *core.Logger) *Orchestrator {
	if log == nil {
		log = core.Discard()
	}
	return &Orchestrator{engine: engine, svc: svc, os: os, workDir: workDir, log: log, diskFree: statfsFree, sameFS: sameFilesystem}
}

// Direct runs a DIRECT-PULL migration (no S3): the panel dumps from a
// user-supplied source and restores into its own local Postgres. It dispatches
// on job.Mode to the single-database or whole-cluster flow. On any error it
// records the (scrubbed) failure via rec.Fail and returns that error; on success
// it calls rec.Succeed. The workDir is always cleaned up on return.
func (o *Orchestrator) Direct(ctx context.Context, job Job, rec Recorder) error {
	defer o.cleanup()
	o.bindJournal(rec)
	switch job.Mode {
	case ModeSingleDB:
		return o.directSingle(ctx, job, rec)
	case ModeCluster:
		return o.directCluster(ctx, job, rec)
	default:
		return o.fail(ctx, rec, core.ValidationError("unsupported direct migration mode %q", job.Mode))
	}
}

// directSingle pulls one database: validate -> dump -> restore -> verify.
//
// The target is changed only through a swap (see prepareSingleTarget): an
// overwritten database is renamed aside, not dropped, and is only dropped once
// the new copy has been restored AND verified. Any failure before that puts the
// original back, so a failed migration leaves the target as it found it.
func (o *Orchestrator) directSingle(ctx context.Context, job Job, rec Recorder) error {
	// --- validating ------------------------------------------------------
	o.stage(ctx, rec, StatusImporting, PhaseValidating)
	srcVersion, err := o.validateSource(ctx, job.Source)
	if err != nil {
		return o.fail(ctx, rec, err)
	}
	if err := o.checkVersions(ctx, srcVersion, job.Target); err != nil {
		return o.fail(ctx, rec, err)
	}
	if err := o.validateTargetOverwrite(ctx, job); err != nil {
		return o.fail(ctx, rec, err)
	}
	srcSize, err := o.checkDumpSpace(ctx, job.Source, []string{job.Source.Database})
	if err != nil {
		return o.fail(ctx, rec, err)
	}
	if err := o.checkSingleRestoreSpace(ctx, job.Target, job.TargetDatabase, job.Overwrite, srcSize, srcSize); err != nil {
		return o.fail(ctx, rec, err)
	}

	// --- dumping ---------------------------------------------------------
	o.stage(ctx, rec, StatusImporting, PhaseDumping)
	_ = rec.Progress(ctx, 0, 1, 0)
	dumpPath := filepath.Join(o.workDir, "single.dump")
	info, srcCounts, err := o.dumpWithCounts(ctx, job.Source, job.Source.Database, dumpPath, DumpOpts{ExcludeTables: job.Exclude})
	if err != nil {
		return o.fail(ctx, rec, err)
	}
	_ = rec.Progress(ctx, 0, 1, info.SizeBytes)

	// --- restoring -------------------------------------------------------
	o.stage(ctx, rec, StatusImporting, PhaseRestoring)
	sw, err := o.restoreSingle(ctx, job.Target, job.TargetDatabase, dumpPath, job.Overwrite, nil)
	if err != nil {
		return o.fail(ctx, rec, err)
	}
	_ = rec.Progress(ctx, 1, 1, info.SizeBytes)

	// --- verifying -------------------------------------------------------
	o.stage(ctx, rec, StatusImporting, PhaseVerifying)
	tgtCounts, err := o.engine.RowCounts(ctx, job.Target, job.TargetDatabase)
	if err != nil {
		return o.fail(ctx, rec, o.rollbackTarget(ctx, job.Target, sw, err))
	}
	if diffs := CompareRowCounts(srcCounts, tgtCounts); len(diffs) > 0 {
		return o.fail(ctx, rec, o.rollbackTarget(ctx, job.Target, sw, o.rowMismatchError(diffs)))
	}
	o.commitTarget(ctx, job.Target, sw)
	if err := o.succeed(ctx, rec, srcCounts, tgtCounts); err != nil {
		return o.fail(ctx, rec, err)
	}
	return nil
}

// directCluster moves every non-template source database plus globals:
// validate -> dump globals -> per-db dump+restore+verify loop -> succeed.
//
// Globals (roles/grants/tablespaces) are captured with pg_dumpall -g into the
// workDir and replayed into the local target via RestoreGlobals BEFORE any
// per-database restore, so every role the per-db archives name exists. The
// archives are then restored WITH their ownership (no --no-owner): each table,
// schema and database keeps the owner it had on the source, so the app roles the
// globals recreated can read and alter their own data. (Restoring --no-owner
// would leave everything owned by postgres, and the migrated app roles locked
// out of their own tables.)
//
// Globals safety: the dump is sanitized (sanitizeGlobals) so it never redefines
// the local postgres superuser or the panel's own roles, no migrated role keeps
// SUPERUSER / REPLICATION / BYPASSRLS / CREATEROLE, a membership in a predefined
// pg_ role or a privilege on a server parameter, and the panel role hardening is
// re-applied right after the replay. A source role
// that already exists locally would have its password, attributes, and
// memberships reset by the replay, so that is refused unless Overwrite is set.
//
// Safety: every source database name is validated, and (without Overwrite) every
// target that already holds user tables is refused, BEFORE anything is written.
// A target that exists but is empty is restored into in place (no --create),
// exactly like single-database mode. With Overwrite (the handler already
// required the typed sentinel), each existing target is swapped: renamed aside,
// the copy restored and verified, and only then is the original dropped — a
// failure puts the original back. Databases are verified one by one right after
// their restore, so a failure leaves earlier databases migrated and verified and
// later ones untouched.
func (o *Orchestrator) directCluster(ctx context.Context, job Job, rec Recorder) error {
	// --- validating ------------------------------------------------------
	o.stage(ctx, rec, StatusImporting, PhaseValidating)
	srcVersion, err := o.validateSource(ctx, job.Source)
	if err != nil {
		return o.fail(ctx, rec, err)
	}
	if err := o.checkVersions(ctx, srcVersion, job.Target); err != nil {
		return o.fail(ctx, rec, err)
	}
	dbs, err := o.engine.ListDatabases(ctx, job.Source)
	if err != nil {
		return o.fail(ctx, rec, err)
	}
	dbs = withoutDatabases(dbs, job.ExcludeDatabases)
	total := int64(len(dbs))
	_ = rec.Progress(ctx, 0, total, 0)
	if o.hardenPanelRoles == nil {
		return o.fail(ctx, rec, core.InternalError("cluster migration requires the panel role hardening hook"))
	}
	// Source names are EXISTING catalog names (my-app, user, order are all legal);
	// they are always quoted, so only control characters/overlong names are
	// refused — and all of them up front, before anything is written.
	for _, db := range dbs {
		if err := core.ValidateCatalogName(db.Name, "source database"); err != nil {
			return o.fail(ctx, rec, err)
		}
	}

	// Safety: refuse to write over a non-empty target database unless the
	// operator opted into overwrite (the handler already required the typed
	// sentinel confirmation for that). Mirrors directSingle's gate, and runs for
	// every database BEFORE the globals replay so a refusal changes nothing.
	if !job.Overwrite {
		for _, db := range dbs {
			nonEmpty, err := o.engine.DatabaseNonEmpty(ctx, job.Target, db.Name)
			if err != nil {
				return o.fail(ctx, rec, err)
			}
			if nonEmpty {
				return o.fail(ctx, rec, core.RequireConfirmation(
					"overwrite database "+db.Name, db.Name, ""))
			}
		}
	}
	// Dumps are written (and removed) one database at a time, so the largest one
	// bounds the space needed.
	var largest int64
	for _, db := range dbs {
		if db.SizeBytes > largest {
			largest = db.SizeBytes
		}
	}
	if err := o.checkDiskSpace(largest, "largest database dump"); err != nil {
		return o.fail(ctx, rec, err)
	}
	if err := o.checkRestoreSpace(ctx, job.Target, "the cluster", largest, o.clusterRestorePeak(ctx, job, dbs), job.Overwrite); err != nil {
		return o.fail(ctx, rec, err)
	}

	// --- globals first ---------------------------------------------------
	o.stage(ctx, rec, StatusImporting, PhaseDumping)
	globalsPath := filepath.Join(o.workDir, "globals.sql")
	gd, err := o.engine.DumpGlobals(ctx, job.Source, globalsPath)
	if err != nil {
		return o.fail(ctx, rec, err)
	}
	if gd.NoRolePasswords {
		o.note("The source did not allow reading role passwords (normal on managed Postgres), so the migrated roles " +
			"were created without one. Set a new password for each login role in Roles & Databases before your app connects.")
	}
	migratedRoles, err := o.prepareGlobals(ctx, job, globalsPath)
	if err != nil {
		return o.fail(ctx, rec, err)
	}
	// Replay globals into the local target BEFORE per-database restores so the
	// roles/grants the archives reference exist. The panel role hardening runs
	// even when the replay reports an error, since a partial replay may still
	// have applied statements.
	o.stage(ctx, rec, StatusImporting, PhaseRestoring)
	restoreErr := o.engine.RestoreGlobals(ctx, job.Target, globalsPath)
	hardenErr := o.hardenPanelRoles(ctx, migratedRoles)
	if restoreErr != nil {
		return o.fail(ctx, rec, restoreErr)
	}
	if hardenErr != nil {
		return o.fail(ctx, rec, core.ExecError("re-applying panel role hardening after the globals replay failed").Wrap(hardenErr))
	}

	// --- per-database loop ----------------------------------------------
	var bytesTotal int64
	mergedSrc := map[string]int64{}
	mergedTgt := map[string]int64{}
	var done []string
	for i, db := range dbs {
		o.stage(ctx, rec, StatusImporting, PhaseDumping)
		dumpPath := filepath.Join(o.workDir, "db_"+strconv.Itoa(i)+".dump")
		info, srcCounts, err := o.dumpWithCounts(ctx, job.Source, db.Name, dumpPath, DumpOpts{})
		if err != nil {
			return o.fail(ctx, rec, clusterProgress(err, done))
		}
		bytesTotal += info.SizeBytes
		_ = rec.Progress(ctx, int64(i), total, bytesTotal)

		o.stage(ctx, rec, StatusImporting, PhaseRestoring)
		sw, err := o.restoreClusterDB(ctx, job, db.Name, dumpPath)
		if err != nil {
			return o.fail(ctx, rec, clusterProgress(err, done))
		}
		o.grantPanelRead(ctx, job.Target, db.Name)

		o.stage(ctx, rec, StatusImporting, PhaseVerifying)
		tgtCounts, err := o.engine.RowCounts(ctx, job.Target, db.Name)
		if err != nil {
			return o.fail(ctx, rec, clusterProgress(o.rollbackTarget(ctx, job.Target, sw, err), done))
		}
		if diffs := CompareRowCounts(srcCounts, tgtCounts); len(diffs) > 0 {
			return o.fail(ctx, rec, clusterProgress(o.rollbackTarget(ctx, job.Target, sw, o.rowMismatchError(diffs)), done))
		}
		o.commitTarget(ctx, job.Target, sw)
		mergeCounts(mergedSrc, db.Name, srcCounts)
		mergeCounts(mergedTgt, db.Name, tgtCounts)
		done = append(done, db.Name)

		// Bound disk use across a large cluster; the workDir is also removed
		// wholesale on return.
		_ = os.Remove(dumpPath)
		_ = rec.Progress(ctx, int64(i+1), total, bytesTotal)
	}

	if err := o.succeed(ctx, rec, mergedSrc, mergedTgt); err != nil {
		return o.fail(ctx, rec, err)
	}
	return nil
}

// restoreClusterDB restores one cluster archive with its ownership preserved:
//   - target absent: pg_restore --create builds it from the archive (owner,
//     settings and database grants included); it is dropped again on failure.
//   - target present + Overwrite: the original is renamed aside, then --create
//     as above; on failure the partial copy is dropped and the original renamed
//     back.
//   - target present, no Overwrite (already proven to hold no tables): restored
//     into in place without --create; never dropped, on failure it is left as is.
func (o *Orchestrator) restoreClusterDB(ctx context.Context, job Job, name, dumpPath string) (*targetSwap, error) {
	exists, err := o.engine.DatabaseExists(ctx, job.Target, name)
	if err != nil {
		return nil, err
	}
	sw := &targetSwap{name: name}
	if exists && !job.Overwrite {
		if err := o.engine.Restore(ctx, job.Target, dumpPath, name, RestoreOpts{}); err != nil {
			return nil, o.rollbackTarget(ctx, job.Target, sw, err)
		}
		return sw, nil
	}
	if exists {
		backup, err := o.moveAside(ctx, job.Target, name)
		if err != nil {
			return nil, err
		}
		sw.backup = backup
	}
	sw.created = true
	// --create makes pg_restore issue CREATE DATABASE (and ALTER DATABASE ...
	// OWNER) from the archive, connecting to the maintenance database first.
	if err := o.engine.Restore(ctx, job.Target, dumpPath, "postgres", RestoreOpts{Create: true}); err != nil {
		return nil, o.rollbackTarget(ctx, job.Target, sw, err)
	}
	// pg_restore created the database itself, so its OID is only known now: a
	// crash mid-restore leaves a copy startup recovery cannot prove is this
	// import's, and it then leaves both databases for the operator.
	if err := o.journalSwapCreated(ctx, job.Target, sw); err != nil {
		return nil, o.rollbackTarget(ctx, job.Target, sw, err)
	}
	return sw, nil
}

// clusterProgress appends which databases a failed cluster run had already
// migrated and verified, so the operator knows what state the server is in.
func clusterProgress(err error, done []string) error {
	if len(done) == 0 {
		return err
	}
	quoted := make([]string, len(done))
	for i, d := range done {
		quoted[i] = core.QuoteIdent(d)
	}
	return withSuffix(err, "; databases already migrated and verified: "+strings.Join(quoted, ", "))
}

// maxListedRoles bounds how many colliding role names an error message lists.
const maxListedRoles = 10

// prepareGlobals rewrites the dumped globals file in place with sanitizeGlobals
// (dropping every statement that would redefine postgres or a panel role, or
// that is not part of a roles-and-tablespaces dump, and every membership in a
// predefined pg_ role or privilege on a server parameter; no migrated role keeps
// SUPERUSER, REPLICATION, BYPASSRLS or CREATEROLE) and notes per role exactly
// what was removed, then refuses — unless the job opted into overwrite — when any role
// the source would create already exists locally, since the replay would reset
// its password, attributes, and memberships. It returns the roles the filtered
// script creates.
func (o *Orchestrator) prepareGlobals(ctx context.Context, job Job, path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, core.InternalError("cannot read globals dump").Wrap(err)
	}
	filtered, removed := sanitizeGlobals(string(raw))
	// The file holds password hashes: keep it owner-only (WriteFile keeps the mode
	// of an existing file, so set it explicitly too).
	if err := os.WriteFile(path, []byte(filtered), 0o600); err != nil {
		return nil, core.InternalError("cannot write filtered globals dump").Wrap(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, core.InternalError("cannot restrict filtered globals dump").Wrap(err)
	}
	if n := removed.note(); n != "" {
		o.note(n)
	}
	created := globalsCreatedRoles(filtered)
	if job.Overwrite {
		return created, nil
	}
	local, err := o.engine.ListRoles(ctx, job.Target)
	if err != nil {
		return nil, err
	}
	exists := make(map[string]bool, len(local))
	for _, r := range local {
		exists[r] = true
	}
	var clash []string
	for _, r := range created {
		if exists[r] {
			clash = append(clash, r)
		}
	}
	if len(clash) == 0 {
		return created, nil
	}
	return nil, core.NewSafetyError("overwrite existing roles", []string{"overwrite", "confirm"},
		"%d source role(s) already exist on this server: %s; migrating would reset their passwords, attributes, and memberships to the source's (turn on overwrite to allow this)",
		len(clash), quoteRoleList(clash))
}

// quoteRoleList renders up to maxListedRoles quoted role names.
func quoteRoleList(roles []string) string {
	listed, more := roles, ""
	if len(listed) > maxListedRoles {
		more = fmt.Sprintf(", and %d more", len(listed)-maxListedRoles)
		listed = listed[:maxListedRoles]
	}
	quoted := make([]string, len(listed))
	for i, r := range listed {
		quoted[i] = core.QuoteIdent(r)
	}
	return strings.Join(quoted, ", ") + more
}

// MaxSessionDumpBytes caps the size of a dump moved through the ssh-less
// (shared S3 bucket) migration path. That path buffers the WHOLE dump in memory
// — ExportToSession reads the dump file into a []byte to upload it and
// ImportFromSession downloads it into a []byte — so an unbounded dump can
// OOM-kill the single indiepg binary mid-migration. A dump over this limit is
// refused (before it is read into RAM) with a clear pointer to the direct-pull
// migration, which streams the dump to a file and has no such ceiling. 1 GiB is
// generous for the small boxes indiepg targets while bounding the worst-case
// memory spike to something a modest host can absorb.
const MaxSessionDumpBytes int64 = 1 << 30

// errDumpTooLarge builds the consistent error returned when a dump exceeds the
// ssh-less in-memory transfer ceiling, on both the export and import sides. It
// points the operator at direct-pull, which streams the dump to disk.
func errDumpTooLarge(code string, size int64) error {
	return core.ValidationError(
		"dump for session %s is %d MiB, over the %d MiB limit for the shared-bucket (ssh-less) transfer, which buffers the whole dump in memory — use the direct-pull migration instead",
		code, size>>20, MaxSessionDumpBytes>>20).
		WithHint("direct-pull streams the dump to disk and has no size limit")
}

// ExportToSession is the SOURCE side of an ssh-less migration: it dumps the
// source database locally, uploads the dump to the shared S3 bucket, records
// the dump size/checksum/source row counts/server version on the session
// document, and transitions the session waiting -> exporting -> exported. The
// dump is written under workDir and cleaned up on return.
//
// The database dumped is src.Database — the SOURCE database the operator chose
// on this panel. sess.Database is the name the receiving panel will restore
// INTO, which can differ; it is only the fallback when src names no database.
//
// Requires the ObjectStore (S3); if the orchestrator was built without one this
// returns a validation error via rec.Fail.
func (o *Orchestrator) ExportToSession(ctx context.Context, sess *MigrationSession, src ConnInfo, rec Recorder) error {
	defer o.cleanup()
	if o.os == nil || o.svc == nil {
		return o.fail(ctx, rec, core.ValidationError("ssh-less export requires S3 object storage"))
	}
	if sess == nil {
		return o.fail(ctx, rec, core.ValidationError("session is nil"))
	}
	sourceDB := src.Database
	if sourceDB == "" {
		sourceDB = sess.Database
	}

	// --- validating ------------------------------------------------------
	o.stage(ctx, rec, StatusExporting, PhaseValidating)
	if err := sess.ValidateForExport(time.Now().UTC()); err != nil {
		return o.fail(ctx, rec, err)
	}
	srcVersion, err := o.validateSource(ctx, src)
	if err != nil {
		return o.fail(ctx, rec, err)
	}
	if _, err := o.checkDumpSpace(ctx, src, []string{sourceDB}); err != nil {
		return o.fail(ctx, rec, err)
	}
	if err := o.svc.Transition(ctx, sess, StatusExporting); err != nil {
		return o.fail(ctx, rec, err)
	}

	// --- dumping ---------------------------------------------------------
	// From here on the session is already in StatusExporting, so every off-ramp
	// must move it to StatusFailed (via failSession) so the source panel does not
	// leave the cross-panel channel stuck in "exporting".
	o.stage(ctx, rec, StatusExporting, PhaseDumping)
	dumpPath := filepath.Join(o.workDir, "export.dump")
	// The row counts are captured here, inside the dump's snapshot when the source
	// allows it, so the target can verify after restore without ever talking to
	// the source.
	info, srcCounts, err := o.dumpWithCounts(ctx, src, sourceDB, dumpPath, DumpOpts{})
	if err != nil {
		return o.failSession(ctx, sess, rec, err)
	}
	info.PGVersion = srcVersion
	_ = rec.Progress(ctx, 0, 1, info.SizeBytes)

	// The ssh-less path buffers the whole dump in memory to upload it, so refuse
	// an oversized dump HERE — before reading it into RAM — rather than risk an
	// OOM mid-migration. Direct-pull streams to disk and has no such ceiling.
	if info.SizeBytes > MaxSessionDumpBytes {
		return o.failSession(ctx, sess, rec, errDumpTooLarge(sess.Code, info.SizeBytes))
	}

	// --- uploading -------------------------------------------------------
	o.stage(ctx, rec, StatusExporting, PhaseUploading)
	data, err := os.ReadFile(dumpPath)
	if err != nil {
		return o.failSession(ctx, sess, rec, core.InternalError("cannot read dump for upload").Wrap(err))
	}
	if err := o.os.PutObject(ctx, DumpKey(sess.Code), data); err != nil {
		return o.failSession(ctx, sess, rec, core.InternalError("failed to upload dump for session %s", sess.Code).Wrap(err))
	}

	// Record dump metadata on the session so the target can verify the download
	// and refuse a dump from a newer major version before downloading it.
	sess.DumpKey = DumpKey(sess.Code)
	sess.DumpSize = info.SizeBytes
	sess.DumpChecksum = info.Checksum
	sess.SourceRowCounts = srcCounts
	sess.SourcePGVersion = info.PGVersion
	if err := o.svc.UpdateSession(ctx, sess); err != nil {
		return o.failSession(ctx, sess, rec, err)
	}
	if err := o.svc.Transition(ctx, sess, StatusExported); err != nil {
		return o.failSession(ctx, sess, rec, err)
	}

	_ = rec.Progress(ctx, 1, 1, info.SizeBytes)
	// From this panel's local-record perspective the export work is done once the
	// dump is uploaded and the session is exported; the target restores+verifies
	// against its own record. Record the source counts on both sides so this
	// panel's history shows what it exported.
	if err := o.succeed(ctx, rec, srcCounts, srcCounts); err != nil {
		return o.fail(ctx, rec, err)
	}
	return nil
}

// ImportFromSession is the TARGET side of an ssh-less migration: it downloads
// the dump the source uploaded, verifies its checksum against the session
// document, restores it into the target database, captures target row counts,
// compares them to the source counts the session recorded, and transitions the
// session importing -> completed. The downloaded dump is written under workDir
// and cleaned up on return. A target database this import created is dropped
// again if the restore or verification fails, so a retry starts clean.
func (o *Orchestrator) ImportFromSession(ctx context.Context, sess *MigrationSession, tgt ConnInfo, rec Recorder) error {
	defer o.cleanup()
	o.bindJournal(rec)
	if o.os == nil || o.svc == nil {
		return o.fail(ctx, rec, core.ValidationError("ssh-less import requires S3 object storage"))
	}
	if sess == nil {
		return o.fail(ctx, rec, core.ValidationError("session is nil"))
	}

	// --- validating ------------------------------------------------------
	o.stage(ctx, rec, StatusImporting, PhaseValidating)
	if err := sess.ValidateForImport(); err != nil {
		return o.fail(ctx, rec, err)
	}
	if err := o.svc.Transition(ctx, sess, StatusImporting); err != nil {
		return o.fail(ctx, rec, err)
	}

	// From here on the session is already in StatusImporting, so every off-ramp
	// must move it to StatusFailed (via failSession) so the source panel observing
	// the cross-panel channel sees the failure rather than a session stuck in
	// "importing".
	if err := o.checkVersions(ctx, sess.SourcePGVersion, tgt); err != nil {
		return o.failSession(ctx, sess, rec, err)
	}

	// --- downloading -----------------------------------------------------
	// Refuse an oversized dump before pulling it into memory (GetObject buffers
	// the whole object as a []byte). DumpSize is what the exporter recorded; the
	// exporter enforces the same ceiling before uploading, so an honest counterpart
	// never records an over-cap value. NOTE this guard TRUSTS the recorded size: a
	// peer that records a small DumpSize but uploads a large object would still OOM
	// here. That residual is acceptable for the interim fix (both panels run trusted
	// indiepg builds and the bucket is short-lived per session); closing it fully
	// needs streaming GetObject. Direct-pull has no ceiling because it streams.
	if sess.DumpSize > MaxSessionDumpBytes {
		return o.failSession(ctx, sess, rec, errDumpTooLarge(sess.Code, sess.DumpSize))
	}
	if err := o.checkDiskSpace(sess.DumpSize, "downloaded dump"); err != nil {
		return o.failSession(ctx, sess, rec, err)
	}
	// The source's database size is not on the session, so the dump size (a
	// lower bound: indexes and compression make the restored copy larger) is
	// the estimate. A session never overwrites.
	if err := o.checkSingleRestoreSpace(ctx, tgt, sess.Database, false, sess.DumpSize, sess.DumpSize); err != nil {
		return o.failSession(ctx, sess, rec, err)
	}
	o.stage(ctx, rec, StatusImporting, PhaseDownloading)
	data, err := o.os.GetObject(ctx, sess.DumpKey)
	if err != nil {
		return o.failSession(ctx, sess, rec, core.InternalError("failed to download dump for session %s", sess.Code).Wrap(err))
	}
	got := sha256Hex(data)
	if got != sess.DumpChecksum {
		return o.failSession(ctx, sess, rec, core.ValidationError(
			"dump checksum mismatch for session %s (got %s, expected %s)", sess.Code, got, sess.DumpChecksum).
			WithHint("the uploaded dump is corrupt or incomplete; re-run the export"))
	}
	// The LOCAL restore runs pg_restore as the "postgres" OS user, which must read
	// this staged dump. Create it owner-only first, then hand it to the restore user
	// so no other local account can read the full database contents. It lives in
	// the private per-job dir and is removed when the job ends.
	dumpPath := filepath.Join(o.workDir, "import.dump")
	if err := createPrivateFile(dumpPath); err != nil {
		return o.failSession(ctx, sess, rec, core.InternalError("cannot stage downloaded dump").Wrap(err))
	}
	if err := os.WriteFile(dumpPath, data, 0o600); err != nil {
		return o.failSession(ctx, sess, rec, core.InternalError("cannot stage downloaded dump").Wrap(err))
	}
	if err := restrictDumpToRestoreUser(dumpPath); err != nil {
		return o.failSession(ctx, sess, rec, core.InternalError("cannot make staged dump readable for the postgres restore user").Wrap(err))
	}
	_ = rec.Progress(ctx, 0, 1, int64(len(data)))

	// --- restoring -------------------------------------------------------
	o.stage(ctx, rec, StatusImporting, PhaseRestoring)
	targetDB := sess.Database
	nonEmpty, err := o.engine.DatabaseNonEmpty(ctx, tgt, targetDB)
	if err != nil {
		return o.failSession(ctx, sess, rec, err)
	}
	if nonEmpty {
		// The target side of an ssh-less session expects a fresh database; if it
		// already holds tables that is a safety stop (no silent overwrite).
		return o.failSession(ctx, sess, rec, core.RequireConfirmation(
			"overwrite database "+targetDB, targetDB, ""))
	}
	sw, err := o.restoreSingle(ctx, tgt, targetDB, dumpPath, false, nil)
	if err != nil {
		return o.failSession(ctx, sess, rec, err)
	}
	_ = rec.Progress(ctx, 1, 1, int64(len(data)))

	// --- verifying -------------------------------------------------------
	o.stage(ctx, rec, StatusImporting, PhaseVerifying)
	tgtCounts, err := o.engine.RowCounts(ctx, tgt, targetDB)
	if err != nil {
		return o.failSession(ctx, sess, rec, o.rollbackTarget(ctx, tgt, sw, err))
	}
	if diffs := CompareRowCounts(sess.SourceRowCounts, tgtCounts); len(diffs) > 0 {
		return o.failSession(ctx, sess, rec, o.rollbackTarget(ctx, tgt, sw, o.rowMismatchError(diffs)))
	}
	o.commitTarget(ctx, tgt, sw)

	// Record target counts on the session and finish it.
	sess.TargetRowCounts = tgtCounts
	if err := o.svc.UpdateSession(ctx, sess); err != nil {
		return o.failSession(ctx, sess, rec, err)
	}
	if err := o.svc.Transition(ctx, sess, StatusCompleted); err != nil {
		return o.failSession(ctx, sess, rec, err)
	}
	// The import is verified, so the full plaintext dump has no further use in the
	// shared bucket. The session document stays so the source panel still sees
	// "completed"; the expiry sweep reclaims it (and this dump, if this delete fails).
	o.deleteSessionDump(ctx, sess.Code)
	if err := o.succeed(ctx, rec, sess.SourceRowCounts, tgtCounts); err != nil {
		return o.fail(ctx, rec, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// internal helpers
// ---------------------------------------------------------------------------

// validateSource confirms the source is reachable and the client tools work by
// asking for its server version, which it returns. A failure here is the common
// "source unreachable / wrong password" off-ramp and is surfaced (scrubbed).
func (o *Orchestrator) validateSource(ctx context.Context, src ConnInfo) (string, error) {
	v, err := o.engine.Version(ctx, src)
	if err != nil {
		return "", carryStderr(core.ExecError("cannot reach source %s", src.Redacted()).
			WithHint("check the host, port, credentials, and that the source allows this connection"), err).
			Wrap(err)
	}
	return v, nil
}

// carryStderr copies the (already password-scrubbed) "stderr" diagnostic of an
// inner engine error onto the outer error that wraps it. The failure record
// shows the outermost error's diagnostic, so without this the actual reason
// ("password authentication failed for user ...") would be hidden behind
// "cannot reach source".
func carryStderr(outer *core.Error, inner error) *core.Error {
	if pe, ok := core.AsError(inner); ok {
		if s, ok := pe.Details["stderr"].(string); ok && s != "" {
			return outer.WithDetail("stderr", s)
		}
	}
	return outer
}

// ServerMajor parses the major version out of a server_version string such as
// "16.4 (Debian 16.4-1.pgdg120+1)", "17beta1" or "9.6.24" (major 9 is enough to
// order it below 10). ok is false when no leading number is present.
func ServerMajor(v string) (major int, ok bool) {
	v = strings.TrimSpace(v)
	end := 0
	for end < len(v) && v[end] >= '0' && v[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(v[:end])
	if err != nil {
		return 0, false
	}
	return n, true
}

// checkVersions refuses, before anything is downloaded or written, a dump from a
// NEWER PostgreSQL major than this server runs: pg_restore cannot load an
// archive or catalog features from a future major, and the failure it produces
// mid-restore ("unsupported version in file header", unknown syntax) is far less
// clear than this. An unknown version on either side skips the check.
func (o *Orchestrator) checkVersions(ctx context.Context, srcVersion string, tgt ConnInfo) error {
	srcMajor, ok := ServerMajor(srcVersion)
	if !ok {
		return nil
	}
	tgtVersion, err := o.engine.Version(ctx, tgt)
	if err != nil {
		return core.ExecError("cannot read this server's PostgreSQL version").Wrap(err)
	}
	tgtMajor, ok := ServerMajor(tgtVersion)
	if !ok || srcMajor <= tgtMajor {
		return nil
	}
	return core.ValidationError(
		"the source runs PostgreSQL %d but this server runs PostgreSQL %d; a database from a newer major version cannot be restored into an older one",
		srcMajor, tgtMajor).
		WithHint(fmt.Sprintf("upgrade this server to PostgreSQL %d or newer first (PostgreSQL version page), then retry", srcMajor))
}

// minDiskHeadroom is the floor of the free space kept in reserve on top of a
// dump's expected size, so a migration never fills the disk the live database
// and the panel's state also live on.
const minDiskHeadroom int64 = 256 << 20

// checkDiskSpace refuses up front when the filesystem holding the work dir
// (under /var/lib/indiepg, usually the same disk as the Postgres data) lacks room
// for need bytes plus headroom (10%, at least minDiskHeadroom). A disk that fills
// mid-dump also starves the live database, so failing early is the safe default.
// need <= 0 (unknown) or an unmeasurable filesystem skips the check.
func (o *Orchestrator) checkDiskSpace(need int64, what string) error {
	if need <= 0 || o.workDir == "" || o.diskFree == nil {
		return nil
	}
	free, err := o.diskFree(o.workDir)
	if err != nil {
		o.log.Warn("could not measure free disk space before the migration", "dir", o.workDir, "error", err)
		return nil
	}
	headroom := need / 10
	if headroom < minDiskHeadroom {
		headroom = minDiskHeadroom
	}
	required := need + headroom
	if free >= uint64(required) {
		return nil
	}
	return core.ValidationError(
		"not enough free disk space for the %s: it needs about %d MiB (including %d MiB headroom) but only %d MiB is free",
		what, required>>20, headroom>>20, free>>20).
		WithHint("free up disk space on this server (or grow the volume), then retry")
}

// checkDumpSpace estimates the dump of the given source databases from
// pg_database_size (an upper bound: a compressed custom-format dump is smaller)
// and checks the largest against the free space. It returns that largest size
// (also the estimate of the restored copy). A size the source will not report
// is logged and skipped rather than blocking the migration.
func (o *Orchestrator) checkDumpSpace(ctx context.Context, src ConnInfo, dbs []string) (int64, error) {
	var largest int64
	for _, db := range dbs {
		n, err := o.engine.DatabaseSize(ctx, src, db)
		if err != nil {
			o.log.Warn("could not read the source database size for the disk check", "database", db, "error", err)
			continue
		}
		if n > largest {
			largest = n
		}
	}
	return largest, o.checkDiskSpace(largest, "dump")
}

// checkSingleRestoreSpace checks the data disk for a single-database restore
// into name. restoreNeed is the estimated restored size; when it is unknown and
// an existing database is being replaced, the original's size stands in for
// it (the copy is usually about as large).
func (o *Orchestrator) checkSingleRestoreSpace(ctx context.Context, tgt ConnInfo, name string, overwrite bool, dumpNeed, restoreNeed int64) error {
	if !tgt.Local() {
		return nil
	}
	replacing := false
	if overwrite {
		exists, err := o.engine.DatabaseExists(ctx, tgt, name)
		if err != nil {
			return err
		}
		replacing = exists
		if exists {
			if orig, err := o.engine.DatabaseSize(ctx, tgt, name); err == nil && orig > restoreNeed {
				restoreNeed = orig
			}
		}
	}
	return o.checkRestoreSpace(ctx, tgt, core.QuoteIdent(name), dumpNeed, restoreNeed, replacing)
}

// clusterRestorePeak estimates the most extra data-disk space a cluster
// restore occupies at once. Databases are restored one after another and each
// copy stays; with overwrite, an original is only dropped once its copy is
// verified, so the peak is reached while the copy and its original coexist.
func (o *Orchestrator) clusterRestorePeak(ctx context.Context, job Job, dbs []DatabaseSize) int64 {
	if !job.Target.Local() {
		return 0
	}
	var running, peak int64
	for _, db := range dbs {
		running += db.SizeBytes
		if running > peak {
			peak = running
		}
		if job.Overwrite {
			if exists, err := o.engine.DatabaseExists(ctx, job.Target, db.Name); err == nil && exists {
				if orig, err := o.engine.DatabaseSize(ctx, job.Target, db.Name); err == nil {
					running -= orig
				}
			}
		}
	}
	return peak
}

// checkRestoreSpace refuses, before anything is written, a restore the
// PostgreSQL data disk has no room for: restoreNeed bytes for the restored copy
// plus headroom (10%, at least minDiskHeadroom). A disk that fills mid-restore
// stops the live database, not just the migration. When the work dir shares
// the filesystem, the dump (dumpNeed) must fit there at the same time. An
// overwrite keeps the database it replaces until the copy is verified, so that
// original's space is never freed in time to help. The target's data directory
// is only measured for the local Postgres; an unknown size or an unmeasurable
// disk skips the check, like checkDiskSpace.
func (o *Orchestrator) checkRestoreSpace(ctx context.Context, tgt ConnInfo, what string, dumpNeed, restoreNeed int64, replacing bool) error {
	if restoreNeed <= 0 || !tgt.Local() || o.diskFree == nil {
		return nil
	}
	dataDir, err := o.engine.DataDirectory(ctx, tgt)
	if err != nil || dataDir == "" {
		o.log.Warn("could not find the PostgreSQL data directory for the disk check", "error", err)
		return nil
	}
	free, err := o.diskFree(dataDir)
	if err != nil {
		o.log.Warn("could not measure free space on the PostgreSQL data disk", "dir", dataDir, "error", err)
		return nil
	}
	need := restoreNeed
	shared := dumpNeed > 0 && o.workDir != "" && o.sameFS != nil && o.sameFS(o.workDir, dataDir)
	if shared {
		need += dumpNeed
	}
	headroom := need / 10
	if headroom < minDiskHeadroom {
		headroom = minDiskHeadroom
	}
	required := need + headroom
	if free >= uint64(required) {
		return nil
	}
	detail := fmt.Sprintf("the restored copy needs about %d MiB", restoreNeed>>20)
	if shared {
		detail += fmt.Sprintf(" and the dump another %d MiB on the same disk", dumpNeed>>20)
	}
	hint := "free up disk space on this server (or grow the volume), then retry"
	if replacing {
		hint = "the database being replaced is kept until its new copy is verified, so both must fit at once; " + hint
	}
	return core.ValidationError(
		"not enough free space on the PostgreSQL data disk (%s) to restore %s: %s (%d MiB with headroom) but only %d MiB is free; nothing was changed",
		dataDir, what, detail, required>>20, free>>20).WithHint(hint)
}

// sameFilesystem reports whether a and b are on one filesystem (same device).
func sameFilesystem(a, b string) bool {
	var sa, sb syscall.Stat_t
	if syscall.Stat(a, &sa) != nil || syscall.Stat(b, &sb) != nil {
		return false
	}
	return sa.Dev == sb.Dev
}

// statfsFree reports the bytes available on the filesystem backing path.
func statfsFree(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// dumpWithCounts dumps database from src and returns the source row counts the
// verification will compare against. When the source can export a snapshot, the
// counts are read inside that snapshot and pg_dump runs in it (--snapshot), so
// both describe the same instant and a live source cannot cause a false
// mismatch. Otherwise the counts are read right after the dump and a note tells
// the operator that writes during the dump can make verification fail.
func (o *Orchestrator) dumpWithCounts(ctx context.Context, src ConnInfo, database, dumpPath string, opts DumpOpts) (DumpInfo, map[string]int64, error) {
	snap, err := o.engine.ExportSnapshot(ctx, src, database)
	if err != nil {
		o.log.Warn("could not take a source snapshot; counting rows after the dump", "database", database, "error", err)
		o.unfrozen = true
		o.note(fmt.Sprintf("The source database %s could not be frozen in a snapshot, so its row counts were read after "+
			"the dump. If it was written to during the migration, verification would have reported a mismatch.", core.QuoteIdent(database)))
		info, err := o.engine.Dump(ctx, src, database, dumpPath, opts)
		if err != nil {
			return DumpInfo{}, nil, err
		}
		counts, err := o.engine.RowCounts(ctx, src, database)
		if err != nil {
			return DumpInfo{}, nil, err
		}
		return info, counts, nil
	}
	defer snap.Close()
	counts, err := snap.RowCounts(ctx)
	if err != nil {
		return DumpInfo{}, nil, err
	}
	opts.Snapshot = snap.ID()
	info, err := o.engine.Dump(ctx, src, database, dumpPath, opts)
	if err != nil {
		return DumpInfo{}, nil, err
	}
	return info, counts, nil
}

// targetSwap tracks what a restore did to its target database so a failure can
// undo exactly that and nothing more.
type targetSwap struct {
	name string
	// backup is the name the original database was renamed to, or "" when there
	// was no original (or it was restored into in place).
	backup string
	// created is true when this import created the database called name; only
	// then may a failure drop it.
	created bool
}

// ReplacedName is the name an overwritten database is renamed to while its
// replacement is restored and verified. It is derived from the name (not random)
// so an interrupted job's leftover is recognisable and can be renamed back, and
// so a second overwrite cannot silently clobber an earlier leftover (the rename
// fails instead). It is always a short, plain identifier.
func ReplacedName(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "indiepg_replaced_" + hex.EncodeToString(sum[:8])
}

// moveAside renames an existing target to ReplacedName(name) so its replacement
// can be built under the real name while the original is kept intact.
func (o *Orchestrator) moveAside(ctx context.Context, tgt ConnInfo, name string) (string, error) {
	backup := ReplacedName(name)
	exists, err := o.engine.DatabaseExists(ctx, tgt, backup)
	if err != nil {
		return "", err
	}
	if exists {
		return "", core.ConflictError(
			"a previous interrupted migration left the original of %s as database %s; nothing was changed",
			core.QuoteIdent(name), core.QuoteIdent(backup)).
			WithHint(fmt.Sprintf("rename %s back to %s, or drop it if you no longer need it, then retry",
				core.QuoteIdent(backup), core.QuoteIdent(name)))
	}
	journaled, err := o.journalSwapBegun(ctx, tgt, name, backup)
	if err != nil {
		return "", err
	}
	if err := o.engine.RenameDatabase(ctx, tgt, name, backup); err != nil {
		if journaled {
			o.forgetUnmovedSwap(ctx, tgt, name)
		}
		return "", core.ExecError("could not move database %s aside before replacing it; nothing was changed", core.QuoteIdent(name)).Wrap(err)
	}
	return backup, nil
}

// restoreSingle prepares the target database and restores a single-database
// dump into it with --no-owner/--no-acl (the source's roles do not exist here),
// then hands the restored objects to the database's owner and grants the panel
// read access. Preparation:
//   - overwrite + target exists: the original is renamed aside and a fresh
//     database with the SAME owner is created in its place.
//   - target absent: it is created (owned by postgres).
//   - target exists, no overwrite (the caller proved it holds no tables): used
//     in place.
//
// onCreated fires once the database this import created exists (the drop-off
// worker persists that so a crash can be reconciled). A restore failure undoes
// the preparation via rollbackTarget; the returned swap must be committed
// (commitTarget) after verification, or rolled back on a verification failure.
func (o *Orchestrator) restoreSingle(ctx context.Context, tgt ConnInfo, name, dumpPath string, overwrite bool, onCreated func(context.Context)) (*targetSwap, error) {
	sw := &targetSwap{name: name}
	exists, err := o.engine.DatabaseExists(ctx, tgt, name)
	if err != nil {
		return nil, err
	}
	if !exists || overwrite {
		owner := ""
		if exists {
			if owner, err = o.engine.DatabaseOwner(ctx, tgt, name); err != nil {
				return nil, err
			}
			if sw.backup, err = o.moveAside(ctx, tgt, name); err != nil {
				return nil, err
			}
		}
		if err := o.engine.CreateDatabase(ctx, tgt, name, owner); err != nil {
			return nil, o.rollbackTarget(ctx, tgt, sw, err)
		}
		sw.created = true
		if err := o.journalSwapCreated(ctx, tgt, sw); err != nil {
			return nil, o.rollbackTarget(ctx, tgt, sw, err)
		}
		if onCreated != nil {
			onCreated(ctx)
		}
	}
	if err := o.engine.Restore(ctx, tgt, dumpPath, name, RestoreOpts{NoOwner: true, NoACL: true}); err != nil {
		return nil, o.rollbackTarget(ctx, tgt, sw, err)
	}
	o.handOverToOwner(ctx, tgt, name)
	o.grantPanelRead(ctx, tgt, name)
	return sw, nil
}

// handOverToOwner gives the objects a --no-owner restore left owned by postgres
// to the target database's owner, so an app role that owns the database can
// read, alter and drop its tables in every schema. A database owned by postgres
// (or by one of the panel's own roles) keeps postgres as the owner. Either way
// the outcome is recorded as a note so the result says who owns the data. A
// failure is a note, not a job failure: the data itself was restored.
func (o *Orchestrator) handOverToOwner(ctx context.Context, tgt ConnInfo, name string) {
	owner, err := o.engine.DatabaseOwner(ctx, tgt, name)
	if err != nil {
		o.log.Warn("could not read the target database owner", "database", name, "error", err)
		o.note(fmt.Sprintf("The imported objects in %s are owned by postgres (the database owner could not be read).", core.QuoteIdent(name)))
		return
	}
	if owner == "" || owner == "postgres" || protectedGlobalsRoles[owner] {
		o.note(fmt.Sprintf("The imported objects in %s are owned by postgres, because the database is not owned by an app role. "+
			"To hand them to your app role, create the database in Roles & Databases with that role as owner before importing.", core.QuoteIdent(name)))
		return
	}
	if err := o.engine.ReassignRestoredObjects(ctx, tgt, name, owner); err != nil {
		o.log.Warn("could not hand restored objects to the database owner", "database", name, "owner", owner, "error", err)
		o.note(fmt.Sprintf("The data was restored, but handing the imported objects in %s to its owner %s failed, so they are still owned by postgres: %v",
			core.QuoteIdent(name), core.QuoteIdent(owner), err))
		return
	}
	o.note(fmt.Sprintf("The imported objects in %s are owned by %s, the database owner.", core.QuoteIdent(name), core.QuoteIdent(owner)))
}

// grantPanelRead grants the panel's read-only role access to a restored
// database. A failure is a note, not a job failure: the restore is good and the
// grant can be re-applied from the Data page's repair action.
func (o *Orchestrator) grantPanelRead(ctx context.Context, tgt ConnInfo, name string) {
	if err := o.engine.GrantPanelReadAccess(ctx, tgt, name); err != nil {
		o.log.Warn("could not grant the panel read access to a migrated database", "database", name, "error", err)
		o.note(fmt.Sprintf("The data in %s was restored, but granting the panel read access failed, so the Data page "+
			"cannot browse it yet: %v", core.QuoteIdent(name), err))
	}
}

// targetCleanupTimeout bounds the detached cleanup of a failed restore.
const targetCleanupTimeout = 2 * time.Minute

// rollbackTarget undoes what a failed import did to its target and returns cause
// with a sentence saying what state the target was left in:
//   - a database this import created is dropped;
//   - an original that was moved aside is renamed back;
//   - a pre-existing database restored into in place is left untouched.
//
// It runs on a context detached from the job's cancellation (a frequent cause of
// failure is the job deadline itself), re-bounded by targetCleanupTimeout.
func (o *Orchestrator) rollbackTarget(ctx context.Context, tgt ConnInfo, sw *targetSwap, cause error) error {
	if sw == nil {
		return cause
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), targetCleanupTimeout)
	defer cancel()
	name := core.QuoteIdent(sw.name)
	if sw.created {
		if err := o.engine.DropDatabase(ctx, tgt, sw.name); err != nil {
			o.log.Warn("could not drop the partially restored database", "database", sw.name, "error", err)
			if sw.backup != "" {
				return withSuffix(cause, fmt.Sprintf("; the partial copy of %s could not be dropped, and the original is kept as database %s — drop %s and rename %s back to it",
					name, core.QuoteIdent(sw.backup), name, core.QuoteIdent(sw.backup)))
			}
			return withSuffix(cause, fmt.Sprintf("; the partially restored database %s could not be dropped — drop it before retrying", name))
		}
	}
	if sw.backup != "" {
		if err := o.engine.RenameDatabase(ctx, tgt, sw.backup, sw.name); err != nil {
			o.log.Error("could not rename the original database back", "database", sw.name, "backup", sw.backup, "error", err)
			return withSuffix(cause, fmt.Sprintf("; the original database is safe but still named %s — rename it back to %s",
				core.QuoteIdent(sw.backup), name))
		}
		o.journalSwapEnded(ctx, sw)
		return withSuffix(cause, fmt.Sprintf("; the original %s was put back unchanged", name))
	}
	if sw.created {
		return withSuffix(cause, fmt.Sprintf("; the database %s this import created was removed", name))
	}
	return withSuffix(cause, fmt.Sprintf("; %s existed before this import so it was left as is — clear it (or choose Replace) before retrying", name))
}

// commitTarget finalises a verified swap by dropping the original that was moved
// aside. A failure only leaves the old copy behind, which a note reports.
func (o *Orchestrator) commitTarget(ctx context.Context, tgt ConnInfo, sw *targetSwap) {
	if sw == nil || sw.backup == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), targetCleanupTimeout)
	defer cancel()
	if err := o.engine.DropDatabase(ctx, tgt, sw.backup); err != nil {
		o.log.Warn("could not drop the replaced database", "backup", sw.backup, "error", err)
		o.note(fmt.Sprintf("The previous copy of %s is still on this server as database %s (dropping it failed); drop it when you no longer need it.",
			core.QuoteIdent(sw.name), core.QuoteIdent(sw.backup)))
	}
	// The verified copy stays either way, so the swap is over: recovery must
	// never put a leftover original back over it.
	o.journalSwapEnded(ctx, sw)
}

// withSuffix appends text to an error's message, keeping its code, hint and
// details (the persisted stderr diagnostic lives in the details).
func withSuffix(err error, suffix string) error {
	var pe *core.Error
	if errors.As(err, &pe) && pe == err {
		cp := *pe
		cp.Message += suffix
		return &cp
	}
	return core.InternalError("%s", strings.TrimPrefix(suffix, "; ")).Wrap(err)
}

// validateTargetOverwrite enforces the overwrite-safety gate: if the target
// database already holds user tables and the job did not opt into overwrite,
// refuse with a typed-name SafetyError so the UI can prompt for confirmation.
func (o *Orchestrator) validateTargetOverwrite(ctx context.Context, job Job) error {
	if job.Overwrite {
		return nil
	}
	nonEmpty, err := o.engine.DatabaseNonEmpty(ctx, job.Target, job.TargetDatabase)
	if err != nil {
		return err
	}
	if nonEmpty {
		return core.RequireConfirmation(
			"overwrite database "+job.TargetDatabase, job.TargetDatabase, "")
	}
	return nil
}

// verify pulls row counts from both sides and fails on any mismatch. It returns
// the two count maps so the caller can record them on success.
func (o *Orchestrator) verify(ctx context.Context, src ConnInfo, srcDB string, tgt ConnInfo, tgtDB string) (map[string]int64, map[string]int64, error) {
	srcCounts, err := o.engine.RowCounts(ctx, src, srcDB)
	if err != nil {
		return nil, nil, err
	}
	tgtCounts, err := o.engine.RowCounts(ctx, tgt, tgtDB)
	if err != nil {
		return nil, nil, err
	}
	if diffs := CompareRowCounts(srcCounts, tgtCounts); len(diffs) > 0 {
		return nil, nil, rowMismatchError(diffs)
	}
	return srcCounts, tgtCounts, nil
}

// note records an operator-facing remark for the job's record.
func (o *Orchestrator) note(msg string) {
	o.notes = append(o.notes, msg)
}

// Notes returns the remarks collected so far (tests, and callers that record a
// failure next to them).
func (o *Orchestrator) Notes() []string {
	return append([]string(nil), o.notes...)
}

// stage records a status+phase boundary, logging (not failing) a Recorder error.
func (o *Orchestrator) stage(ctx context.Context, rec Recorder, status Status, phase Phase) {
	if err := rec.Stage(ctx, status, phase); err != nil {
		o.log.Warn("migration recorder Stage failed", "phase", string(phase), "error", err)
	}
}

// fail records the (scrubbed) failure — with the run's notes, when the Recorder
// can store them — and returns it unchanged so callers can `return o.fail(...)`.
// A Recorder error is logged, never masking the cause.
func (o *Orchestrator) fail(ctx context.Context, rec Recorder, cause error) error {
	if nr, ok := rec.(FailNotesRecorder); ok && len(o.notes) > 0 {
		if rerr := nr.FailWithNotes(ctx, cause, o.Notes()); rerr != nil {
			o.log.Warn("migration recorder FailWithNotes failed", "error", rerr)
		}
		return cause
	}
	if rerr := rec.Fail(ctx, cause); rerr != nil {
		o.log.Warn("migration recorder Fail failed", "error", rerr)
	}
	return cause
}

// failSession marks the cross-panel S3 session failed (best-effort) AND records
// the local failure. It is used by the ssh-less export/import paths for any
// off-ramp that occurs after the session has already advanced past StatusWaiting
// (i.e. it is in exporting/importing): without this the session document would
// rot in a non-terminal state on S3 and the other panel — which only ever
// observes the session — would never see the failure or be able to retry.
//
// The session's Error is set to the already-redacted cause and a transition to
// StatusFailed is attempted only when the state machine permits it; transition
// errors are logged, never masking the original cause.
//
// A failed session is terminal, so any dump already uploaded for it can never be
// imported; it is deleted from the shared bucket best-effort (the expiry sweep
// is the backstop).
func (o *Orchestrator) failSession(ctx context.Context, sess *MigrationSession, rec Recorder, cause error) error {
	if sess != nil && o.svc != nil && CanTransition(sess.Status, StatusFailed) {
		sess.Error = cause.Error()
		if terr := o.svc.Transition(ctx, sess, StatusFailed); terr != nil {
			o.log.Warn("could not transition session to failed", "code", sess.Code, "error", terr)
		}
	}
	if sess != nil && o.svc != nil {
		o.deleteSessionDump(ctx, sess.Code)
	}
	return o.fail(ctx, rec, cause)
}

// deleteSessionDump deletes a session's dump from the shared bucket, logging
// (never returning) a failure: the expiry sweep retries it.
func (o *Orchestrator) deleteSessionDump(ctx context.Context, code string) {
	if err := o.svc.DeleteDump(ctx, code); err != nil {
		o.log.Warn("could not delete migration session dump; the expiry sweep will retry", "code", code, "error", err)
	}
}

// succeed records completion with verified counts (and any notes, when the
// Recorder can store them) and returns any Recorder error.
func (o *Orchestrator) succeed(ctx context.Context, rec Recorder, src, tgt map[string]int64) error {
	if nr, ok := rec.(NotesRecorder); ok && len(o.notes) > 0 {
		return nr.SucceedWithNotes(ctx, src, tgt, o.Notes())
	}
	return rec.Succeed(ctx, src, tgt)
}

// cleanup removes the per-job temp directory best-effort. An empty workDir is a
// no-op (tests that stub the engine never write a file). A failed overwrite never
// needs the dump for recovery: the original database is renamed aside, not
// dropped, and is put back by rollbackTarget.
func (o *Orchestrator) cleanup() {
	if o.workDir == "" {
		return
	}
	if err := os.RemoveAll(o.workDir); err != nil {
		o.log.Warn("migration workdir cleanup failed", "dir", o.workDir, "error", err)
	}
}

// rowMismatchError is the package-level rowMismatchError plus, when the source
// could not be frozen in a snapshot, a hint that writes during the dump are the
// likely cause.
func (o *Orchestrator) rowMismatchError(diffs []RowCountDiff) error {
	err := rowMismatchError(diffs)
	if !o.unfrozen {
		return err
	}
	if pe, ok := err.(*core.Error); ok {
		return pe.WithHint("the source could not be frozen in a snapshot, so writes to it during the migration change its counts; stop writes to the source (or put the app in maintenance mode) and retry")
	}
	return err
}

// rowMismatchError builds a verification failure carrying a compact, redaction-
// safe summary of the mismatched tables.
func rowMismatchError(diffs []RowCountDiff) error {
	var b strings.Builder
	for i, d := range diffs {
		if i >= 10 {
			fmt.Fprintf(&b, ", and %d more", len(diffs)-i)
			break
		}
		if i > 0 {
			b.WriteString(", ")
		}
		// Render an absent side as "absent" rather than a misleading 0 so a table that
		// exists on only one side reads as the schema mismatch it is.
		src := strconv.FormatInt(d.Source, 10)
		if d.SourceMissing {
			src = "absent"
		}
		tgt := strconv.FormatInt(d.Target, 10)
		if d.TargetMissing {
			tgt = "absent"
		}
		fmt.Fprintf(&b, "%s(src=%s,tgt=%s)", d.Table, src, tgt)
	}
	return core.InternalError("row count verification failed: %d table(s) differ", len(diffs)).
		WithDetail("mismatches", b.String()).
		WithHint("the restore did not reproduce the source row counts")
}

// withoutDatabases returns dbs minus any whose name is in exclude, preserving
// order. Names match exactly (Postgres database names are case-sensitive).
func withoutDatabases(dbs []DatabaseSize, exclude []string) []DatabaseSize {
	if len(exclude) == 0 {
		return dbs
	}
	skip := make(map[string]bool, len(exclude))
	for _, name := range exclude {
		skip[name] = true
	}
	out := make([]DatabaseSize, 0, len(dbs))
	for _, db := range dbs {
		if !skip[db.Name] {
			out = append(out, db)
		}
	}
	return out
}

// mergeCounts folds a per-database count map into an aggregate map, prefixing
// each table key with the database name so keys stay unique across databases.
func mergeCounts(dst map[string]int64, db string, counts map[string]int64) {
	for table, n := range counts {
		dst[db+"."+table] = n
	}
}

// sha256Hex returns the hex-encoded SHA-256 of a byte slice.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
