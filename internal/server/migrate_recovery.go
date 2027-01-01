package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// swapBookkeepingTimeout bounds recording one swap recovery's outcome in the
// local store.
const swapBookkeepingTimeout = 10 * time.Second

// goCleanUpInterruptedRestores removes the temporary roles and scratch databases
// of an import that a panel restart interrupted, so that they do not stay until
// the next import. It asks Postgres at every start, so it runs in the background:
// a Postgres that is slow to answer must not keep the panel from serving. The
// recoveries that may still need what the import left are done by then (New runs
// them), and what a new import uses is left alone. It stops with the server
// (bgCtx), tracked by healWG.
func (s *Server) goCleanUpInterruptedRestores() {
	s.healWG.Add(1)
	go func() {
		defer s.healWG.Done()
		ctx, cancel := context.WithTimeout(s.bgCtx, startupRecoveryTimeout)
		defer cancel()
		target, err := s.localTargetConn(ctx)
		if err == nil {
			err = s.migrateEngine.CleanupRestores(ctx, target)
		}
		if err != nil {
			s.log.Warn("could not remove the leftovers of an interrupted import on startup; the next import or start tries again", "err", err)
		}
	}()
}

// recoverInterruptedSwaps puts back the originals of overwrite migrations a
// panel restart interrupted mid-swap (see migrate.RecoverSwap). Every overwrite
// mode journals its swap — direct single-database, cluster, and drop-off; the
// cross-panel session never overwrites — so this covers them all. It runs at
// startup after the interrupted jobs were swept to failed and before anything
// can start a new import, and again in the background (goSettleStoppedImports). A
// journal entry it cannot act on (Postgres unreachable) is kept for the next try, and
// until then no import may write to that database (migrate.settleEarlier). Nothing is
// ever dropped unless it is provably the interrupted import's own copy.
func (s *Server) recoverInterruptedSwaps(ctx context.Context) {
	s.swapRecovery.Lock()
	defer s.swapRecovery.Unlock()
	swaps, err := s.store.ListMigrationSwaps(ctx)
	if err != nil {
		s.log.Warn("could not read the overwrite journal", "err", err)
		return
	}
	swaps = slices.DeleteFunc(swaps, func(sw store.MigrationSwap) bool { return s.importRunning(ctx, sw.MigrationID) })
	if len(swaps) == 0 {
		return
	}
	target, err := s.localTargetConn(ctx)
	if err != nil {
		s.log.Warn("cannot reach local Postgres to recover interrupted overwrite migrations; will retry",
			"count", len(swaps), "err", err)
		return
	}
	s.recoverSwaps(ctx, target, swaps)
}

// recoverSwaps is recoverInterruptedSwaps against an already-resolved target.
func (s *Server) recoverSwaps(ctx context.Context, target migrate.ConnInfo, swaps []store.MigrationSwap) {
	made, err := listMade(ctx, s.store)
	if err != nil {
		s.log.Warn("could not read what stopped imports made; will retry", "err", err)
		return
	}
	for _, sw := range swaps {
		rec, gerr := s.store.GetMigration(ctx, sw.MigrationID)
		if gerr == nil && rec.Status == string(migrate.StatusCompleted) {
			// A completed job committed every swap it made; only the journal
			// cleanup was lost. Its verified copy must never be undone.
			if eerr := s.store.EndMigrationSwap(ctx, sw.MigrationID, sw.TargetDatabase); eerr != nil {
				s.log.Warn("could not clear the overwrite journal entry of a completed migration", "id", sw.MigrationID, "err", eerr)
			}
			continue
		}
		// Each swap has the whole time of the step: its DROP DATABASE waits until
		// the archiver has finished the archive command it runs, and an original
		// that was not put back stays away until the next start.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startupRecoveryTimeout)
		swap := swapRecord(sw)
		for _, m := range made {
			if m.Kind == migrate.MadeDatabase && swap.CreatedOID != 0 && m.OID == swap.CreatedOID {
				swap.Listed, swap.Taken = true, m.MigrationID != sw.MigrationID
			}
		}
		out := migrate.RecoverSwap(rctx, s.migrateEngine, target, swap)
		cancel()
		attrs := []any{"id", sw.MigrationID, "database", sw.TargetDatabase, "replaced", sw.ReplacedDatabase, "note", out.Note}
		switch {
		case out.Restored:
			s.log.Warn("restored the original database of an interrupted overwrite migration", attrs...)
		case out.Done:
			s.log.Warn("interrupted overwrite migration: nothing was restored", attrs...)
		default:
			s.log.Warn("could not recover an interrupted overwrite migration; will retry", attrs...)
		}
		// Record what recovery did on a fresh context: the recovery itself ran
		// detached, so its bookkeeping must not fail on a parent budget it outlived.
		bctx, bcancel := context.WithTimeout(context.WithoutCancel(ctx), swapBookkeepingTimeout)
		// The same failure can come with other words at every try; the first one stays.
		known := false
		if gerr == nil && !out.Done {
			head, _, _ := strings.Cut(out.Note, "(")
			known = strings.Contains(rec.Error, head)
		}
		if out.Note != "" && gerr == nil && !known {
			if nerr := s.store.AppendMigrationNote(bctx, sw.MigrationID, out.Note); nerr != nil {
				s.log.Warn("could not record the recovery note on the migration", "id", sw.MigrationID, "err", nerr)
			}
		}
		if err := s.recordKept(bctx, target, sw, out); err != nil {
			s.log.Warn("could not list what an interrupted overwrite left; will retry", "id", sw.MigrationID, "err", err)
		} else if out.Done {
			// The list is what tells that the copy may be open, so it is the last to change:
			// with the journal entry alone, the next recovery would drop the copy.
			if eerr := s.store.EndMigrationSwap(bctx, sw.MigrationID, sw.TargetDatabase); eerr != nil {
				s.log.Warn("could not clear a recovered overwrite journal entry", "id", sw.MigrationID, "err", eerr)
			} else if oerr := s.recordOpened(bctx, sw, made, out); oerr != nil {
				s.log.Warn("could not take an open copy off the list; will retry", "id", sw.MigrationID, "err", oerr)
			}
		}
		bcancel()
	}
}

// recordKept lists an original that stays where it was set aside. The note of the recovery
// speaks of it.
func (s *Server) recordKept(ctx context.Context, target migrate.ConnInfo, sw store.MigrationSwap, out migrate.SwapOutcome) error {
	if out.Kept {
		cluster, err := s.migrateEngine.ClusterID(ctx, target)
		if err != nil {
			return err
		}
		if err := s.store.RecordImportObject(ctx, store.ImportObject{MigrationID: sw.MigrationID, Token: sw.ReplacedDatabase, Kind: migrate.MadeOriginal,
			Name: sw.TargetDatabase, OID: sw.OriginalOID, Cluster: cluster}); err != nil {
			return err
		}
	}
	return nil
}

// recordOpened takes a copy off the list that its logins can use.
func (s *Server) recordOpened(ctx context.Context, sw store.MigrationSwap, made []migrate.MadeObject, out migrate.SwapOutcome) error {
	for _, m := range made {
		if out.Opened && m.Kind == migrate.MadeDatabase && int64(m.OID) == sw.CreatedOID && m.MigrationID == sw.MigrationID && !m.Done {
			if err := s.openedCopy(ctx, m, made); err != nil {
				return err
			}
		}
	}
	return nil
}

// rolesStayNote is what the record of an interrupted whole-server import says about the
// roles of the source.
const rolesStayNote = "the import may have added roles of the source; they stay for another try, so drop them if you do not repeat it. No other role was changed"

// clearImportDirs removes the work directories of all imports: none is running yet. The
// record of an import that has one says what it did to this server.
func (s *Server) clearImportDirs(ctx context.Context) {
	made, err := listMade(ctx, s.store)
	if err != nil {
		s.log.Warn("could not read what stopped imports made", "err", err)
	}
	started, _ := filepath.Glob(filepath.Join(s.migrateWorkBase, "*", migrate.GlobalsFile))
	for _, f := range started {
		id, err := strconv.ParseInt(filepath.Base(filepath.Dir(f)), 10, 64)
		if err != nil {
			continue
		}
		rec, err := s.store.GetMigration(ctx, id)
		if err == nil && rec.Status != string(migrate.StatusCompleted) {
			note := rolesStayNote
			var finished []string
			for _, m := range made {
				if m.MigrationID == id && m.Done && m.Kind == migrate.MadeDatabase {
					finished = append(finished, quote(m.Name))
				}
			}
			if len(finished) > 0 {
				note += ". Finished and open to their logins: " + strings.Join(finished, ", ") + ". To repeat the import, leave these out or turn on Replace"
			}
			err = s.store.AppendMigrationNote(ctx, id, note)
		}
		if err != nil {
			s.log.Warn("could not note on the import that its roles stay", "id", id, "err", err)
		}
	}
	if err := os.RemoveAll(s.migrateWorkBase); err != nil {
		s.log.Warn("could not clear stale migration work dir on startup", "dir", s.migrateWorkBase, "err", err)
	}
}
