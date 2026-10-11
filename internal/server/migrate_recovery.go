package server

import (
	"context"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// swapRecoveryTimeout bounds each journaled swap's recovery (two lookups, at
// most one DROP DATABASE and one rename) on startup.
const swapRecoveryTimeout = time.Minute

// swapBookkeepingTimeout bounds recording one swap recovery's outcome in the
// local store.
const swapBookkeepingTimeout = 10 * time.Second

// recoverInterruptedSwaps puts back the originals of overwrite migrations a
// panel restart interrupted mid-swap (see migrate.RecoverSwap). Every overwrite
// mode journals its swap — direct single-database, cluster, and drop-off; the
// cross-panel session never overwrites — so this covers them all. It runs at
// startup after the interrupted jobs were swept to failed and before anything
// can start a new import. A journal entry it cannot act on (Postgres
// unreachable) is kept for the next start; nothing is ever dropped unless it is
// provably the interrupted import's own copy.
func (s *Server) recoverInterruptedSwaps(ctx context.Context) {
	swaps, err := s.store.ListMigrationSwaps(ctx)
	if err != nil {
		s.log.Warn("could not read the overwrite journal on startup", "err", err)
		return
	}
	if len(swaps) == 0 {
		return
	}
	target, err := s.localTargetConn(ctx)
	if err != nil {
		s.log.Warn("cannot reach local Postgres to recover interrupted overwrite migrations; will retry on the next start",
			"count", len(swaps), "err", err)
		return
	}
	s.recoverSwaps(ctx, target, swaps)
}

// recoverSwaps is recoverInterruptedSwaps against an already-resolved target.
func (s *Server) recoverSwaps(ctx context.Context, target migrate.ConnInfo, swaps []store.MigrationSwap) {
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
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), swapRecoveryTimeout)
		out := migrate.RecoverSwap(rctx, s.migrateEngine, target, migrate.SwapRecord{
			Name:        sw.TargetDatabase,
			Backup:      sw.ReplacedDatabase,
			OriginalOID: uint32(sw.OriginalOID),
			CreatedOID:  uint32(sw.CreatedOID),
		})
		cancel()
		attrs := []any{"id", sw.MigrationID, "database", sw.TargetDatabase, "replaced", sw.ReplacedDatabase, "note", out.Note}
		switch {
		case out.Restored:
			s.log.Warn("restored the original database of an interrupted overwrite migration", attrs...)
		case out.Done:
			s.log.Warn("interrupted overwrite migration: nothing was restored", attrs...)
		default:
			s.log.Warn("could not recover an interrupted overwrite migration; will retry on the next start", attrs...)
		}
		// Record what recovery did on a fresh context: the recovery itself ran
		// detached, so its bookkeeping must not fail on a parent budget it outlived.
		bctx, bcancel := context.WithTimeout(context.WithoutCancel(ctx), swapBookkeepingTimeout)
		if out.Note != "" && gerr == nil {
			if nerr := s.store.AppendMigrationNote(bctx, sw.MigrationID, out.Note); nerr != nil {
				s.log.Warn("could not record the recovery note on the migration", "id", sw.MigrationID, "err", nerr)
			}
		}
		if out.Done {
			if eerr := s.store.EndMigrationSwap(bctx, sw.MigrationID, sw.TargetDatabase); eerr != nil {
				s.log.Warn("could not clear a recovered overwrite journal entry", "id", sw.MigrationID, "err", eerr)
			}
		}
		bcancel()
	}
}
