package migrate

import (
	"context"
	"fmt"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// SwapJournal is an optional Recorder extension that persists, outside Postgres,
// what an overwrite is doing to its target. An overwrite renames the original
// database aside (ReplacedName) and only drops it once the import has been
// restored and verified; if the panel dies in between, the journal is what lets
// the next start put the original back (RecoverSwap) instead of leaving it
// stranded under its indiepg_replaced_<hash> name.
//
// The calls bracket the swap: SwapBegun right before the rename (with the
// original's OID), SwapCreated once the import's own database exists under the
// real name (with its OID — the proof recovery needs before it may drop it), and
// SwapEnded once the swap was committed or cleanly rolled back.
type SwapJournal interface {
	SwapBegun(ctx context.Context, name, backup string, originalOID uint32) error
	SwapCreated(ctx context.Context, name string, oid uint32) error
	SwapEnded(ctx context.Context, name string) error
}

// bindJournal picks up the Recorder's SwapJournal and MadeLedger, if it has them.
func (o *Orchestrator) bindJournal(rec Recorder) {
	if j, ok := rec.(SwapJournal); ok {
		o.journal = j
	}
	if l, ok := rec.(MadeLedger); ok {
		o.ledger = l
	}
}

// journalSwapBegun records an overwrite about to rename name aside to backup.
// It returns the original as it was found.
// Failing to record it refuses the overwrite (nothing has changed yet): without
// the entry a crash mid-swap could not be recovered automatically.
func (o *Orchestrator) journalSwapBegun(ctx context.Context, tgt ConnInfo, name, backup string) (DBIdentity, error) {
	id, err := o.engine.DatabaseIdentity(ctx, tgt, name)
	if err != nil {
		return DBIdentity{}, err
	}
	if !id.Exists {
		return DBIdentity{}, core.ConflictError("database %s disappeared before it could be moved aside; nothing was changed", core.QuoteIdent(name))
	}
	if o.journal == nil {
		return id, nil
	}
	if err := o.journal.SwapBegun(ctx, name, backup, id.OID); err != nil {
		return DBIdentity{}, core.InternalError("could not record the overwrite of %s before moving it aside; nothing was changed",
			core.QuoteIdent(name)).Wrap(err)
	}
	return id, nil
}

// forgetUnmovedSwap drops the journal entry of a rename that failed and reports
// whether the original is as it was. That has to be confirmed: it is still under
// its own name, and accepts connections if it did before. Otherwise the entry is
// kept for recovery (say, a connection lost after the server applied the rename
// or refused connections for it).
func (o *Orchestrator) forgetUnmovedSwap(ctx context.Context, tgt ConnInfo, name string, before DBIdentity) bool {
	id, err := o.engine.DatabaseIdentity(ctx, tgt, name)
	if err != nil || id.OID != before.OID {
		return false
	}
	if id.Closed && !before.Closed {
		if err := o.engine.AllowConnections(ctx, tgt, name); err != nil {
			o.log.Warn("could not allow connections to a database again after a failed rename", "database", name, "error", err)
			return false
		}
	}
	if err := o.journal.SwapEnded(ctx, name); err != nil {
		o.log.Warn("could not clear the overwrite journal entry", "database", name, "error", err)
	}
	return true
}

// journalSwapCreated records the OID of the database this import created under
// sw.name while an original is moved aside. An error makes the caller roll the
// swap back: an unrecorded copy is one recovery could never prove is ours.
func (o *Orchestrator) journalSwapCreated(ctx context.Context, sw *targetSwap) error {
	if o.journal == nil || sw == nil || sw.backup == "" {
		return nil
	}
	if err := o.journal.SwapCreated(ctx, sw.name, sw.oid); err != nil {
		return core.InternalError("could not record the database this import created as %s", core.QuoteIdent(sw.name)).Wrap(err)
	}
	return nil
}

// journalSwapEnded forgets a swap that is over and reports whether that worked. A failure
// only logs: the next start finds the entry, sees the original back in place (or the
// verified copy with no original left) and drops it without touching anything.
func (o *Orchestrator) journalSwapEnded(ctx context.Context, sw *targetSwap) bool {
	if o.journal == nil || sw == nil || sw.backup == "" {
		return true
	}
	if err := o.journal.SwapEnded(ctx, sw.name); err != nil {
		o.log.Warn("could not clear the overwrite journal entry", "database", sw.name, "error", err)
		return false
	}
	return true
}

// SwapRecord is a journaled overwrite swap left behind by an interrupted job.
type SwapRecord struct {
	// Name is the target database; Backup is where its original was renamed.
	Name   string
	Backup string
	// OriginalOID is the original's OID (a rename keeps it); CreatedOID is the
	// OID of the database the import created under Name, 0 when not recorded.
	OriginalOID uint32
	CreatedOID  uint32
	// Listed is true when the copy is on the list of what imports made (MadeLedger), so
	// it was closed to all logins until it was verified. Taken is true when that list
	// gives the copy, or the name, to a later import.
	Listed bool
	Taken  bool
}

// SwapOutcome is what RecoverSwap did. Note is the operator-facing sentence for
// the failed job's record ("" when there is nothing new to say). Done is true
// when the journal entry can be forgotten: the swap was undone, there was
// nothing to undo, or the state needs the operator and Note says so. It is false
// only when recovery could not look or act (Postgres unreachable, a rename that
// failed), so the next start tries again.
type SwapOutcome struct {
	Done     bool
	Note     string
	Restored bool
	// Opened is true when the copy stays and its logins can use it. Kept is true when the
	// original stays where it was set aside.
	Opened bool
	Kept   bool
}

// RecoverSwap puts back the original of an overwrite whose job was interrupted
// (the panel stopped between moving the original aside and finishing the swap).
// Every interrupted overwrite ends as a failed job, so the target is returned to
// what it was before the job:
//
//   - the original is under Backup and Name is free: Backup is renamed to Name;
//   - Name holds the import's own copy — its OID is the journaled CreatedOID —
//     which is dropped first, whether it is partial or was fully verified (the
//     import can be re-run; the original cannot be re-created). One that is open to
//     its logins stays, because apps may have written to it, and so does the
//     original, under Backup;
//   - the original is already back under Name: nothing to do.
//
// It never drops an original, and it never drops anything it cannot prove is
// the import's copy. When the state is anything else — Name holds a database
// that is not provably the import's, Backup holds something other than the
// original, the original was marked invalid by an interrupted DROP, or the
// original is gone and Name is not the import's verified copy — it changes
// nothing and the note says exactly which databases exist and what to do.
func RecoverSwap(ctx context.Context, engine PgEngine, conn ConnInfo, rec SwapRecord) SwapOutcome {
	name, backup := core.QuoteIdent(rec.Name), core.QuoteIdent(rec.Backup)
	if rec.Backup != ReplacedName(rec.Name) || rec.OriginalOID == 0 {
		return SwapOutcome{Done: true, Note: fmt.Sprintf(
			"startup recovery skipped an inconsistent overwrite record for %s (moved-aside name %s); nothing was changed — check both databases yourself",
			name, backup)}
	}
	tgt, err := engine.DatabaseIdentity(ctx, conn, rec.Name)
	if err != nil {
		return SwapOutcome{}
	}
	orig, err := engine.DatabaseIdentity(ctx, conn, rec.Backup)
	if err != nil {
		return SwapOutcome{}
	}
	ours := tgt.Exists && rec.CreatedOID != 0 && tgt.OID == rec.CreatedOID

	if !orig.Exists {
		// Dropping it begins with a random name (DropExact). That only happens once the copy
		// is verified, so the drop is finished then; without the copy, the original stays.
		now, id, err := engine.DatabaseByOID(ctx, conn, rec.OriginalOID)
		if err != nil {
			return SwapOutcome{}
		}
		if id.Exists && importDBRE.MatchString(now) {
			if ours {
				if err := engine.DropExact(ctx, conn, now, rec.OriginalOID); err != nil {
					return SwapOutcome{Note: fmt.Sprintf("%s holds the imported copy, which had passed verification; the previous copy, %s, could not be dropped (%s), and the panel tries again by itself",
						name, core.QuoteIdent(now), firstLine(err.Error()))}
				}
			} else {
				rec.Backup, backup, orig = now, core.QuoteIdent(now), id
			}
		}
	}
	if !orig.Exists {
		switch {
		case tgt.Exists && tgt.OID == rec.OriginalOID:
			// A crash between refusing connections and the rename leaves the
			// original refusing them: allow them again.
			if err := engine.AllowConnections(ctx, conn, rec.Name); err != nil {
				return SwapOutcome{Note: fmt.Sprintf(
					"startup recovery could not allow connections to the original %s again (%s); it is unchanged, and the panel tries again by itself — or run ALTER DATABASE %s ALLOW_CONNECTIONS true yourself",
					name, firstLine(err.Error()), name)}
			}
			return SwapOutcome{Done: true, Note: fmt.Sprintf(
				"the original %s was never moved aside (or was already put back) and is unchanged", name)}
		case ours:
			// The original is only dropped after verification (commitTarget), so
			// this is the verified import with its original already gone.
			return SwapOutcome{Done: true, Opened: tgt.Open, Note: fmt.Sprintf(
				"%s holds the imported copy, which had passed verification; the previous copy (%s) had already been dropped, so nothing was changed",
				name, backup)}
		default:
			return SwapOutcome{Done: true, Note: fmt.Sprintf(
				"startup recovery changed nothing: the original of %s is not on this server under %s, and %s %s — check it before using it",
				name, backup, name, describeTarget(tgt, rec))}
		}
	}

	if orig.OID != rec.OriginalOID {
		return SwapOutcome{Done: true, Note: fmt.Sprintf(
			"startup recovery changed nothing: %s exists but is not the original of %s that this job moved aside, and %s %s — check both databases yourself",
			backup, name, name, describeTarget(tgt, rec))}
	}
	if !orig.Valid {
		return SwapOutcome{Done: true, Note: fmt.Sprintf(
			"startup recovery changed nothing: the original of %s, kept as %s, is marked invalid by PostgreSQL (an interrupted DROP DATABASE) and cannot be put back; %s %s",
			name, backup, name, describeTarget(tgt, rec))}
	}
	if rec.Taken || ours && rec.Listed && tgt.Open {
		why := "is open to its logins: it had passed the check before the import was stopped, or somebody opened it since"
		if rec.Taken {
			why = "was written by a later import"
		}
		return SwapOutcome{Done: true, Opened: ours && tgt.Open, Kept: true, Note: fmt.Sprintf(
			"startup recovery changed nothing: %s %s. The previous copy is kept as %s; remove it on the Migrate page when you no longer need it",
			name, why, backup)}
	}
	if tgt.Exists && !ours {
		return SwapOutcome{Done: true, Kept: true, Note: fmt.Sprintf(
			"startup recovery changed nothing: the original of %s is safe as %s, but %s %s, so it was not dropped. "+
				"If it is the partial import, drop %s and rename %s back to %s",
			name, backup, name, describeTarget(tgt, rec), name, backup, name)}
	}
	if ours {
		if err := engine.DropExact(ctx, conn, rec.Name, rec.CreatedOID); err != nil {
			return SwapOutcome{Note: fmt.Sprintf(
				"startup recovery could not drop this import's copy %s (%s); the original is safe as %s and the panel tries again by itself — or drop %s and rename %s back to %s yourself",
				name, firstLine(err.Error()), backup, name, backup, name)}
		}
	}
	if err := engine.RenameExact(ctx, conn, rec.Backup, rec.Name, rec.OriginalOID); err != nil {
		return SwapOutcome{Note: fmt.Sprintf(
			"startup recovery could not rename the original %s back to %s (%s); it is safe, and the panel tries again by itself — or rename it yourself",
			backup, name, firstLine(err.Error()))}
	}
	// The interrupted rename may have left the original refusing connections
	// (RenameDatabase keeps that as it found it).
	if err := engine.AllowConnections(ctx, conn, rec.Name); err != nil {
		return SwapOutcome{Done: true, Restored: true, Note: fmt.Sprintf(
			"startup recovery put the original %s back, but could not allow connections to it again (%s) — run ALTER DATABASE %s ALLOW_CONNECTIONS true",
			name, firstLine(err.Error()), name)}
	}
	what := "the original was renamed back from " + backup
	if ours {
		what = "this import's copy was dropped and the original was renamed back from " + backup
	}
	return SwapOutcome{Done: true, Restored: true, Note: fmt.Sprintf("startup recovery put the original %s back unchanged (%s)", name, what)}
}

// describeTarget says what is under the swap's target name, for a recovery note.
func describeTarget(tgt DBIdentity, rec SwapRecord) string {
	switch {
	case !tgt.Exists:
		return "does not exist"
	case rec.CreatedOID == 0:
		return fmt.Sprintf("exists (OID %d) but this job never recorded creating it", tgt.OID)
	case tgt.OID != rec.CreatedOID:
		return fmt.Sprintf("exists (OID %d) but is not the copy this job created (OID %d)", tgt.OID, rec.CreatedOID)
	default:
		return fmt.Sprintf("holds this import's copy (OID %d)", tgt.OID)
	}
}

// firstLine returns the first line of s.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
