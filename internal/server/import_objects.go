package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// importSettleInterval is how often the panel looks for what a stopped import left. It
// asks PostgreSQL only when something is on record.
const importSettleInterval = 30 * time.Second

var _ migrate.MadeLedger = (*storeRecorder)(nil)

// RecordMade puts what this import makes on record (see migrate.MadeLedger).
func (r *storeRecorder) RecordMade(ctx context.Context, m migrate.MadeObject) error {
	m.MigrationID = r.id
	return r.store.RecordImportObject(ctx, importObject(m))
}

// ListMade returns what all unfinished imports made.
func (r *storeRecorder) ListMade(ctx context.Context) ([]migrate.MadeObject, error) {
	return listMade(ctx, r.store)
}

// ForgetMade takes an entry off the list. It is often reached on a cleanup path, so it
// has its own time like SwapEnded.
func (r *storeRecorder) ForgetMade(ctx context.Context, m migrate.MadeObject) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), swapBookkeepingTimeout)
	defer cancel()
	return r.store.ForgetImportObject(ctx, m.Token, m.Kind, m.Name)
}

// PendingSwaps lists the originals that other imports have set aside.
func (r *storeRecorder) PendingSwaps(ctx context.Context) ([]migrate.SwapRecord, error) {
	swaps, err := r.store.ListMigrationSwaps(ctx)
	if err != nil {
		return nil, err
	}
	var out []migrate.SwapRecord
	for _, sw := range swaps {
		if sw.MigrationID != r.id {
			out = append(out, swapRecord(sw))
		}
	}
	return out, nil
}

func swapRecord(sw store.MigrationSwap) migrate.SwapRecord {
	return migrate.SwapRecord{Name: sw.TargetDatabase, Backup: sw.ReplacedDatabase,
		OriginalOID: uint32(sw.OriginalOID), CreatedOID: uint32(sw.CreatedOID)}
}

func listMade(ctx context.Context, st *store.Store) ([]migrate.MadeObject, error) {
	rows, err := st.ListImportObjects(ctx)
	if err != nil {
		return nil, err
	}
	return migrate.MadeObjects(rows), nil
}

// importRunning reports whether an import may still be at work. One whose record can't be
// read counts as running, so that nothing of it is touched; one without a record doesn't.
func (s *Server) importRunning(ctx context.Context, id int64) bool {
	rec, err := s.store.GetMigration(ctx, id)
	if err != nil {
		return core.CodeOf(err) != core.CodeNotFound
	}
	return rec.Status != string(migrate.StatusCompleted) && rec.Status != string(migrate.StatusFailed)
}

// settleStoppedImports finishes what a stopped import left half-done: it puts the
// originals back, and removes the copies nobody can know of yet. What is worth a decision
// stays, and the panel shows it (handleListLeftovers).
//
// It waits while a job that stops or replaces Postgres is running, and keeps a version
// upgrade and an update of indiepg out while it works. Other imports go on: what this one
// sets right is not theirs, and its app may be waiting for the original.
func (s *Server) settleStoppedImports(ctx context.Context) error {
	swaps, err := s.store.ListMigrationSwaps(ctx)
	if err != nil {
		return err
	}
	made, err := s.store.ListImportObjects(ctx)
	if err != nil {
		return err
	}
	if len(swaps) == 0 && len(made) == 0 {
		return nil
	}
	if !s.upgradeMu.TryLock() {
		return nil
	}
	busy := s.restoreInFlight() || s.backupConfigInFlight()
	if !busy {
		s.settling.Store(true)
		defer s.settling.Store(false)
	}
	s.upgradeMu.Unlock()
	if busy {
		return nil
	}
	allowUpdates, err := oplock.StopsPostgres(ctx, s.lockPath, 0)
	switch {
	case core.CodeOf(err) == oplock.CodeBusy:
		return nil
	case err != nil: // originals have to come back even without it
		s.log.Warn("settling stopped imports without the lock against updates", "err", err)
	default:
		defer allowUpdates()
	}
	s.recoverInterruptedSwaps(ctx)
	left, target, err := s.leftovers(ctx)
	if err != nil {
		return err
	}
	for _, l := range left {
		// An original has such a name when dropping it failed. The record of its import says
		// that it is kept until somebody removes it.
		if l.Kind == migrate.MadeOriginal || !l.Nameless() || l.Open {
			continue
		}
		if err := s.dropLeftover(ctx, target, l); err != nil {
			return err
		}
	}
	return nil
}

// goSettleStoppedImports runs settleStoppedImports until the server stops: PostgreSQL may
// not have answered at the start, or gone away while an import undid its work.
func (s *Server) goSettleStoppedImports() {
	s.healWG.Add(1)
	go func() {
		defer s.healWG.Done()
		tick := time.NewTicker(importSettleInterval)
		defer tick.Stop()
		for {
			ctx, cancel := context.WithTimeout(s.bgCtx, startupRecoveryTimeout)
			if err := s.settleStoppedImports(ctx); err != nil && s.bgCtx.Err() == nil {
				s.log.Warn("could not settle what a stopped import left; trying again", "err", err)
			}
			cancel()
			select {
			case <-s.bgCtx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

// leftovers lists the databases that stopped imports made and did not finish. Entries
// without a database are forgotten. A copy that lets logins in is a database like any
// other: the record of its import says so, and it leaves the list.
func (s *Server) leftovers(ctx context.Context) ([]migrate.Leftover, migrate.ConnInfo, error) {
	made, err := listMade(ctx, s.store)
	if err != nil {
		return nil, migrate.ConnInfo{}, err
	}
	if !slices.ContainsFunc(made, func(m migrate.MadeObject) bool { return m.Kind != migrate.MadeRole && !m.Done }) {
		return nil, migrate.ConnInfo{}, nil
	}
	for _, m := range made {
		if m.Kind != migrate.MadeContents || s.importRunning(ctx, m.MigrationID) {
			continue
		}
		if err := s.noteFilled(ctx, m); err != nil {
			return nil, migrate.ConnInfo{}, err
		}
	}
	target, err := s.localTargetConn(ctx)
	if err != nil {
		return nil, target, err
	}
	found, gone, err := migrate.Leftovers(ctx, s.migrateEngine, target, made, func(id int64) bool { return s.importRunning(ctx, id) })
	if err != nil {
		return nil, target, err
	}
	swaps, err := s.store.ListMigrationSwaps(ctx)
	if err != nil {
		return nil, target, err
	}
	var left []migrate.Leftover
	for _, l := range found {
		if !l.Open {
			left = append(left, l)
			continue
		}
		if slices.ContainsFunc(swaps, func(sw store.MigrationSwap) bool { return sw.CreatedOID == int64(l.OID) }) {
			continue // recoverSwaps has to see it on the list, or it drops the copy
		}
		if err := s.openedCopy(ctx, l.MadeObject, made); err != nil {
			return nil, target, err
		}
		if err := s.store.AppendMigrationNote(ctx, l.MigrationID, fmt.Sprintf(
			"database %s is open to its logins: it had passed the check before the import was stopped, or somebody opened it since. Nothing removes it now. To import it once more, turn on Replace; a whole-server import can also leave it out",
			quote(l.Current))); err != nil && core.CodeOf(err) != core.CodeNotFound {
			return nil, target, err
		}
	}
	for _, m := range gone {
		if err := s.store.ForgetImportObject(ctx, m.Token, m.Kind, m.Name); err != nil {
			return nil, target, err
		}
	}
	return left, target, nil
}

// noteFilled says on the record of a stopped import that it was filling a database that was
// here before. That one is not the import's, so it is not on the list of what is left.
func (s *Server) noteFilled(ctx context.Context, m migrate.MadeObject) error {
	rec, err := s.store.GetMigration(ctx, m.MigrationID)
	if err == nil && rec.Status != string(migrate.StatusCompleted) {
		err = s.store.AppendMigrationNote(ctx, m.MigrationID, migrate.FilledNote(m.Name))
	}
	if err != nil && core.CodeOf(err) != core.CodeNotFound {
		return err
	}
	return s.store.ForgetImportObject(ctx, m.Token, m.Kind, m.Name)
}

// openedCopy takes a copy that its logins can use off the list of what is unfinished. That
// of a server import stays on record as finished: the roles the import added are used
// there, and a repeat has to know that nobody else uses them.
func (s *Server) openedCopy(ctx context.Context, m migrate.MadeObject, made []migrate.MadeObject) error {
	if !slices.ContainsFunc(made, func(o migrate.MadeObject) bool {
		return o.Kind == migrate.MadeRole && o.Source == m.Source && o.Cluster == m.Cluster
	}) {
		return s.store.ForgetImportObject(ctx, m.Token, m.Kind, m.Name)
	}
	m.Done = true
	return s.store.RecordImportObject(ctx, importObject(m))
}

func importObject(m migrate.MadeObject) store.ImportObject {
	return store.ImportObject{MigrationID: m.MigrationID, Token: m.Token, Kind: m.Kind, Name: m.Name,
		OID: int64(m.OID), Cluster: m.Cluster, Source: m.Source, Done: m.Done}
}

// isLeftover reports whether a database is an unfinished copy, which an import makes anew.
func (s *Server) isLeftover(ctx context.Context, name string) bool {
	left, _, err := s.leftovers(ctx)
	return err == nil && slices.ContainsFunc(left, func(l migrate.Leftover) bool { return l.Kind == migrate.MadeDatabase && l.Current == name })
}

func (s *Server) dropLeftover(ctx context.Context, target migrate.ConnInfo, l migrate.Leftover) error {
	if err := s.migrateEngine.DropExact(ctx, target, l.Current, l.OID); err != nil {
		return err
	}
	return s.store.ForgetImportObject(ctx, l.Token, l.Kind, l.Name)
}

// leftoverCheck is the kind of a copy that only tried out the tables before an import wrote
// anything. It stays when dropping it fails, also after an import that is complete.
const leftoverCheck = "check"

// emptyShownAfter is how long an empty database that an import replaced may wait for its
// removal before the panel shows it: every import into an empty database leaves one.
const emptyShownAfter = 10 * time.Minute

// leftoverResponse is what a stopped import left as the panel shows it: an unfinished
// copy (kind "database"), an original that stays aside (kind "original"), an empty one that
// was replaced (kind "empty") or a copy that only tried out the tables (leftoverCheck).
type leftoverResponse struct {
	OID         uint32 `json:"oid"`
	Kind        string `json:"kind"`
	Database    string `json:"database"`
	MigrationID int64  `json:"migration_id"`
	// Target is the name the import was to give, or had given, to its copy.
	Target string `json:"target"`
	// Original is where the original waits that this copy was to replace, if there is one.
	Original string `json:"original,omitempty"`
}

// handleListLeftovers lists the databases that stopped imports left.
// GET /migrate/leftovers.
func (s *Server) handleListLeftovers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	left, _, err := s.leftovers(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	swaps, err := s.store.ListMigrationSwaps(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]leftoverResponse, 0, len(left))
	for _, l := range left {
		if l.Kind == migrate.MadeEmpty && time.Since(l.At) < emptyShownAfter {
			continue
		}
		item := leftoverResponse{OID: l.OID, Kind: l.Kind, Database: l.Current, MigrationID: l.MigrationID, Target: l.Name}
		if l.Kind == migrate.MadeDatabase && l.Nameless() && l.Current == l.Name {
			item.Kind = leftoverCheck
		}
		for _, sw := range swaps {
			if l.Kind == migrate.MadeDatabase && sw.MigrationID == l.MigrationID && sw.TargetDatabase == l.Name {
				item.Original = sw.ReplacedDatabase
			}
		}
		out = append(out, item)
	}
	writeData(w, http.StatusOK, map[string]any{"leftovers": out})
}

type removeLeftoverRequest struct {
	OID     uint32 `json:"oid"`
	Confirm string `json:"confirm"`
}

// handleRemoveLeftover deletes one of them: exactly the database that was shown, and only
// while it is still on the list. POST /migrate/leftovers/remove.
func (s *Server) handleRemoveLeftover(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req removeLeftoverRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}
	name, err := locked(ctx, s, func() (string, error) {
		left, target, err := s.leftovers(ctx)
		if err != nil {
			return "", err
		}
		i := slices.IndexFunc(left, func(l migrate.Leftover) bool { return req.OID != 0 && l.OID == req.OID })
		if i < 0 {
			return "", core.NotFoundError("this is not left over from a stopped import any more; nothing was deleted")
		}
		l := left[i]
		if err := core.RequireConfirmation("delete the database "+l.Current, l.Current, req.Confirm); err != nil {
			return l.Current, err
		}
		return l.Current, s.dropLeftover(ctx, target, l)
	})
	if err != nil {
		s.audit(ctx, "migrate_leftover_remove", name, "failure", "could not delete what a stopped import left", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "migrate_leftover_remove", name, "success", "deleted what a stopped import left", "")
	writeData(w, http.StatusOK, map[string]any{"deleted": name})
}
