package server

import (
	"context"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/backup"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// Compile-time assertion that the real S3 adapter satisfies the drop-off
// transport surface, so dropTransportFor can hand it to ImportFromDrop.
var _ migrate.DropTransport = (*backup.S3ObjectStore)(nil)

// runDropImportWorker is the background worker for a drop-off import: it streams
// the dump the source pushed to S3 into the local target, verifies it, and
// records the outcome. It runs on a BOUNDED background context (workerContext) so
// it survives the HTTP response but a stalled transfer cannot wedge it forever.
// The Orchestrator records migration progress via the recorder; this wrapper also
// updates the dropoff_sessions status terminally. meta is the upload's description
// as it was when the import was started.
func (s *Server) runDropImportWorker(id int64, code, targetDB string, meta []byte, trusted trustedFlag) {
	ctx, cancel := workerContext()
	defer cancel()
	// Release the process-local target claim handleStartDropoff acquired, so the next
	// import into this local target is admitted once this worker exits.
	defer s.releaseImportTarget(targetDB)
	rec := newStoreRecorder(s.store, id)

	// Capture the transport ONCE for the whole import: a config save cannot swap it
	// mid-run anyway (handleUpdateConfig refuses to change the S3 target while a
	// non-terminal drop-off session like this one exists), and reading it once keeps
	// the dump's read/cleanup bound to the bucket it was uploaded to.
	drops := s.dropTransport()
	if drops == nil {
		err := errDropRequiresS3()
		_ = rec.Fail(ctx, err)
		s.finishDropoff(ctx, code, err)
		return
	}

	tgt, err := s.localTargetConn(ctx)
	if err != nil {
		ferr := core.InternalError("cannot reach local Postgres to restore into").Wrap(err)
		_ = rec.Fail(ctx, ferr)
		s.finishDropoff(ctx, code, ferr)
		return
	}

	drec, err := s.store.GetDropoffByCode(ctx, code)
	if err != nil {
		_ = rec.Fail(ctx, err)
		// Match the other early-exit branches: move the dropoff record to a terminal
		// state too, so a failed reload doesn't leave the session wedged 'importing'
		// (with a failed underlying migration) until a restart/expiry sweep.
		s.finishDropoff(ctx, code, err)
		return
	}

	if err := s.confirmImportTarget(ctx, drec.TargetDatabase); err != nil {
		_ = rec.Fail(ctx, err)
		s.finishDropoff(ctx, code, err)
		return
	}

	workDir, err := jobWorkDir(s.migrateWorkBase, id)
	if err != nil {
		_ = rec.Fail(ctx, err)
		s.finishDropoff(ctx, code, err)
		return
	}

	spec := migrate.DropImportSpec{
		Code:           code,
		DumpKey:        drec.DumpKey,
		MetaKey:        drec.MetaKey,
		TargetDatabase: drec.TargetDatabase,
		Overwrite:      drec.Overwrite,
		Target:         tgt,
		// Persist created_target the moment the import creates the target DB, so a crash
		// mid-restore can be reconciled (the partially-restored target dropped) on the
		// next startup instead of permanently blocking a non-overwrite retry.
		OnTargetCreated: func(cctx context.Context) error {
			db, err := s.describe(cctx, drec.TargetDatabase)
			if err != nil {
				return err
			}
			return s.store.MarkDropoffTargetCreated(cctx, code, db.OID)
		},
	}
	// svc/os are nil: ImportFromDrop takes the DropTransport as an argument and
	// never touches the Orchestrator's ssh-less session plumbing.
	orch := migrate.NewOrchestrator(s.migrateEngine, nil, nil, workDir, s.log)
	orch.SetTrustedSource(bool(trusted))
	ierr := orch.ImportFromDrop(ctx, approvedUpload{DropTransport: drops, metaKey: drec.MetaKey, meta: meta}, spec, rec)
	if ierr != nil {
		s.log.Warn("drop-off import failed", "id", id, "code", code, "err", ierr)
	}
	s.finishDropoff(ctx, code, ierr)
}

// finishDropoff records the terminal dropoff_sessions status. Like the recorder's
// Fail/Succeed, the write runs on a context detached from the worker's
// cancellation/deadline (then re-bounded), so a timeout-expired worker context —
// the headline stalled-transfer scenario — still persists the outcome instead of
// leaving the session stuck "importing".
//
// The write is CONDITIONAL on the session still being 'importing'
// (FinalizeDropoffFromImporting): if a concurrent cancel — or the expiry sweep —
// moved it to a terminal state while this worker was mid-restore, that decision is
// authoritative and must not be clobbered. Without this guard a cancelled import
// whose restore happened to finish would resurrect itself to 'completed', silently
// reporting success for an import the operator had cancelled.
func (s *Server) finishDropoff(ctx context.Context, code string, jobErr error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	status := string(migrate.DropCompleted)
	errMsg := ""
	if jobErr != nil {
		status = string(migrate.DropFailed)
		errMsg = errorAndHint(jobErr)
	}
	won, err := s.store.FinalizeDropoffFromImporting(ctx, code, status, errMsg)
	if err != nil {
		s.log.Warn("could not finalize drop-off status", "code", code, "err", err)
		return
	}
	if !won {
		s.log.Info("drop-off already finalized by cancel or sweep; worker outcome not applied",
			"code", code, "worker_status", status)
	}
}

// sweepExpiredDropoffs deletes the S3 objects of past-TTL drop-off sessions (a
// full database at rest must not linger past its TTL) and moves them to a terminal
// 'expired' state. ListExpiredDropoffs excludes actively-'importing' sessions
// (never reclaim a live import's dump) and includes 'failed' ones (whose
// kept-for-retry dump must still be reclaimed) AND 'completed' ones (a backstop for
// a success-path delete that failed transiently, which would otherwise orphan the
// dump forever). Deletes are idempotent, so a session whose objects are already
// gone is a cheap no-op. Best-effort: per-session errors only log. Called on
// startup and on a periodic schedule.
func (s *Server) sweepExpiredDropoffs(ctx context.Context) error {
	drops := s.dropTransport()
	expired, err := s.store.ListExpiredDropoffs(ctx, time.Now().UTC(), 100)
	if err != nil {
		return err
	}
	for _, rec := range expired {
		// Re-read immediately before reclaiming: the list ran a moment ago and a
		// start could have raced in and claimed this session to 'importing' since
		// (ClaimDropoffForImport flips atomically from waiting/uploaded/failed).
		// Deleting a just-started import's dump out from under its worker would fail
		// the job spuriously, so skip a row that is no longer reclaimable. (A tiny
		// window between this re-read and the delete remains; its worst case is a
		// recoverable spurious failure, not data loss — the worker's first act is a
		// StatObject that surfaces the missing object as a retryable error.)
		cur, gerr := s.store.GetDropoffByCode(ctx, rec.Code)
		if gerr != nil {
			s.log.Warn("could not re-read drop-off before reclaim", "code", rec.Code, "err", gerr)
			continue
		}
		switch migrate.DropStatus(cur.Status) {
		case migrate.DropImporting, migrate.DropExpired:
			continue
		}
		// A persisted 'expired' is the panel's promise that the full database at rest
		// was reclaimed (the sweep skips 'expired' rows forever after). So only make
		// that transition once BOTH idempotent deletes actually succeed. With no
		// transport configured, or on ANY delete failure (transient S3 error, rotated
		// creds), leave the row non-terminal so the NEXT sweep retries it — marking it
		// 'expired' anyway would orphan the dump permanently.
		if drops == nil {
			s.log.Warn("cannot reclaim expired drop-off objects: no S3 transport configured; will retry", "code", cur.Code)
			continue
		}
		dumpErr := drops.DeleteObject(ctx, cur.DumpKey)
		if dumpErr != nil {
			s.log.Warn("could not delete expired drop-off dump; leaving for the next sweep", "code", cur.Code, "err", dumpErr)
		}
		metaErr := drops.DeleteObject(ctx, cur.MetaKey)
		if metaErr != nil {
			s.log.Warn("could not delete expired drop-off metadata; leaving for the next sweep", "code", cur.Code, "err", metaErr)
		}
		if dumpErr != nil || metaErr != nil {
			continue // not fully reclaimed: do NOT mark expired, retry next sweep
		}
		// The deletes reported success, but a presigned PUT minted at session start is
		// a bearer token valid for the FULL TTL: a source upload begun before expiry can
		// land AFTER this delete and re-create the object. Marking the row terminally
		// 'expired' now (which drains it from EVERY future sweep) would then orphan that
		// late upload — a full database at rest — in S3 indefinitely. So CONFIRM both
		// objects are actually gone with an authoritative StatObject before the terminal
		// transition. If either still exists (a late upload re-created it) or the stat
		// itself fails, leave the row sweep-eligible so the next pass re-deletes and
		// re-checks it — expired/over-deadline sessions keep getting cleaned until the
		// objects are provably gone.
		_, dumpThere, dumpStatErr := drops.StatObject(ctx, cur.DumpKey)
		if dumpStatErr != nil {
			s.log.Warn("could not confirm expired drop-off dump is gone; leaving for the next sweep", "code", cur.Code, "err", dumpStatErr)
			continue
		}
		_, metaThere, metaStatErr := drops.StatObject(ctx, cur.MetaKey)
		if metaStatErr != nil {
			s.log.Warn("could not confirm expired drop-off metadata is gone; leaving for the next sweep", "code", cur.Code, "err", metaStatErr)
			continue
		}
		if dumpThere || metaThere {
			s.log.Warn("expired drop-off object reappeared after delete (a late upload through the still-valid PUT URL); leaving for the next sweep",
				"code", cur.Code, "dump_present", dumpThere, "meta_present", metaThere)
			continue
		}
		// Both objects PROVABLY gone — safe to make the terminal transition. The row
		// drains out of the sweep's set (it won't be reclaimed again every cycle) while
		// preserving any failure Error, so the UI can still explain why a previously-
		// failed drop-off ended.
		cur.Status = string(migrate.DropExpired)
		if uerr := s.store.UpdateDropoff(ctx, *cur); uerr != nil {
			s.log.Warn("could not mark drop-off expired", "code", cur.Code, "err", uerr)
		}
	}
	return nil
}

// reconcileInterruptedDropoffs reconciles drop-off sessions left 'importing' by a panel
// restart. The store decides each session's terminal status from its linked migration
// (a genuinely-completed import -> 'completed'; otherwise 'failed') and returns the
// sessions whose target database THIS import created during a NON-overwrite restore.
// Their partially-restored target is dropped here — via the engine, which the store
// cannot reach — so a non-overwrite retry from the kept-in-S3 dump is not blocked
// forever by a leftover non-empty database. A pre-existing or an overwrite target is
// NEVER dropped here (the store does not return them); an interrupted overwrite is
// put back by recoverInterruptedSwaps, which runs first. Nor is a database dropped that
// merely has the name: it must be the very one the import created, see keptTarget.
// Best-effort: any failure only logs.
// Called on startup, mirroring sweepExpiredDropoffs.
func (s *Server) reconcileInterruptedDropoffs(ctx context.Context) {
	toDrop, err := s.store.ReconcileImportingDropoffs(ctx)
	if err != nil {
		s.log.Warn("could not reconcile interrupted drop-off sessions on startup", "err", err)
		return
	}
	if len(toDrop) == 0 {
		return
	}
	s.log.Warn("dropping partially-restored drop-off targets from interrupted imports so retries are not blocked", "count", len(toDrop))
	target, terr := s.localTargetConn(ctx)
	if terr != nil {
		s.log.Warn("cannot reach local Postgres to drop interrupted drop-off targets; a retry may need a manual drop", "count", len(toDrop), "err", terr)
		return
	}
	for _, d := range toDrop {
		s.dropInterruptedTarget(ctx, target, d)
	}
}

// dropInterruptedTarget drops what an interrupted import left of the database it
// created, or notes in the session why it did not.
func (s *Server) dropInterruptedTarget(ctx context.Context, target migrate.ConnInfo, d store.DropoffRecord) {
	// Detached + bounded, mirroring the import path's rollback (rollbackTarget):
	// the DROP must not be tied to a (possibly short or cancelled) startup context.
	// Its time is long because it waits for a running archive command, and nothing
	// repeats it later.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startupRecoveryTimeout)
	defer cancel()
	// Under the lock no command can create a database of that name in between.
	note, err := locked(ctx, s, func() (string, error) {
		if note := s.keptTarget(ctx, d); note != "" {
			return note, nil
		}
		if d.CreatedTargetOID == 0 {
			return "", nil // the database is gone already
		}
		if id, err := s.migrateEngine.DatabaseIdentity(ctx, target, d.TargetDatabase); err != nil {
			return "", err
		} else if id.Open {
			return "database " + quote(d.TargetDatabase) + " can be used by its logins, because it had passed the check before the import was stopped, or somebody opened it since; it was kept", nil
		}
		return "", s.migrateEngine.DropExact(ctx, target, d.TargetDatabase, d.CreatedTargetOID)
	})
	if err != nil {
		s.log.Warn("could not drop interrupted drop-off target created by this import; a retry may need a manual drop",
			"code", d.Code, "database", d.TargetDatabase, "err", err)
	}
	if note == "" {
		return
	}
	s.log.Warn("kept the target of an interrupted drop-off import", "code", d.Code, "database", d.TargetDatabase, "reason", note)
	if err := s.store.NoteDropoffTargetKept(ctx, d.Code, "interrupted by panel restart; "+note); err != nil {
		s.log.Warn("could not note the kept target in its drop-off session", "code", d.Code, "err", err)
	}
}

// keptTarget says why the database that now has the name of an interrupted import's
// target must stay, or "" if it is the one that import created.
func (s *Server) keptTarget(ctx context.Context, d store.DropoffRecord) string {
	db, err := s.describe(ctx, d.TargetDatabase)
	switch {
	case err != nil:
		return "it is not known whether database " + quote(d.TargetDatabase) + " is the one this import created, so it was kept"
	case db.OID == 0 || db.OID == d.CreatedTargetOID:
		return ""
	case d.CreatedTargetOID == 0:
		return "database " + quote(d.TargetDatabase) + " may hold a part of the import and was kept, because nothing proves that this import created it; look at it, and delete it before the next try if it does"
	default:
		return "database " + quote(d.TargetDatabase) + " was created after the import began and was kept"
	}
}
