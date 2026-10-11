package server

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// swapEngine models just the catalog calls swap recovery makes: database
// identities, DROP and RENAME. Any other PgEngine call panics (nil embed).
type swapEngine struct {
	migrate.PgEngine
	dbs       map[string]uint32
	renameErr error
	renames   [][2]string
	dropped   []string
	allowed   []string
}

func (e *swapEngine) AllowConnections(_ context.Context, _ migrate.ConnInfo, name string) error {
	e.allowed = append(e.allowed, name)
	return nil
}

func (e *swapEngine) DatabaseIdentity(_ context.Context, _ migrate.ConnInfo, name string) (migrate.DBIdentity, error) {
	oid, ok := e.dbs[name]
	return migrate.DBIdentity{Exists: ok, OID: oid, Valid: ok}, nil
}

func (e *swapEngine) DropDatabase(_ context.Context, _ migrate.ConnInfo, name string) error {
	e.dropped = append(e.dropped, name)
	delete(e.dbs, name)
	return nil
}

func (e *swapEngine) RenameDatabase(_ context.Context, _ migrate.ConnInfo, from, to string) error {
	e.renames = append(e.renames, [2]string{from, to})
	if e.renameErr != nil {
		return e.renameErr
	}
	e.dbs[to] = e.dbs[from]
	delete(e.dbs, from)
	return nil
}

func insertSweptMigration(t *testing.T, st *store.Store, status string) int64 {
	t.Helper()
	rec := store.MigrationRecord{Mode: "single-db", Status: status, TargetDatabase: "appdb", Overwrite: true}
	if status == "failed" {
		rec.Error = "interrupted by panel restart"
	}
	id, err := st.InsertMigration(context.Background(), rec)
	require.NoError(t, err)
	return id
}

// The store-backed recorder journals the swap under its migration id.
func TestStoreRecorder_journalsSwaps(t *testing.T) {
	_, st := newTestServer(t)
	ctx := context.Background()
	rec := newStoreRecorder(st, 42)
	require.NoError(t, rec.SwapBegun(ctx, "appdb", migrate.ReplacedName("appdb"), 100))
	require.NoError(t, rec.SwapCreated(ctx, "appdb", 200))
	swaps, err := st.ListMigrationSwaps(ctx)
	require.NoError(t, err)
	require.Len(t, swaps, 1)
	require.Equal(t, store.MigrationSwap{
		ID: swaps[0].ID, MigrationID: 42, TargetDatabase: "appdb", ReplacedDatabase: migrate.ReplacedName("appdb"),
		OriginalOID: 100, CreatedOID: 200, CreatedAt: swaps[0].CreatedAt,
	}, swaps[0])
	require.NoError(t, rec.SwapEnded(ctx, "appdb"))
	swaps, err = st.ListMigrationSwaps(ctx)
	require.NoError(t, err)
	require.Empty(t, swaps)
}

func TestRecoverSwaps_restoresOriginalAndNotesTheJob(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	backup := migrate.ReplacedName("appdb")
	eng := &swapEngine{dbs: map[string]uint32{backup: 100, "appdb": 200}} // crash mid-restore
	srv.migrateEngine = eng

	id := insertSweptMigration(t, st, "failed")
	require.NoError(t, st.BeginMigrationSwap(ctx, store.MigrationSwap{MigrationID: id, TargetDatabase: "appdb", ReplacedDatabase: backup, OriginalOID: 100}))
	require.NoError(t, st.SetMigrationSwapCreated(ctx, id, "appdb", 200))
	swaps, err := st.ListMigrationSwaps(ctx)
	require.NoError(t, err)

	srv.recoverSwaps(ctx, migrate.ConnInfo{Host: "/run/postgresql", Port: "5432"}, swaps)

	require.Equal(t, []string{"appdb"}, eng.dropped)
	require.Equal(t, uint32(100), eng.dbs["appdb"], "the original is back")
	m, err := st.GetMigration(ctx, id)
	require.NoError(t, err)
	require.Contains(t, m.Error, "interrupted by panel restart; startup recovery put the original")
	left, err := st.ListMigrationSwaps(ctx)
	require.NoError(t, err)
	require.Empty(t, left)
}

func TestRecoverSwaps_keepsEntryWhenRecoveryCannotAct(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	backup := migrate.ReplacedName("appdb")
	eng := &swapEngine{dbs: map[string]uint32{backup: 100}, renameErr: errors.New("connection lost")}
	srv.migrateEngine = eng

	id := insertSweptMigration(t, st, "failed")
	require.NoError(t, st.BeginMigrationSwap(ctx, store.MigrationSwap{MigrationID: id, TargetDatabase: "appdb", ReplacedDatabase: backup, OriginalOID: 100}))
	swaps, _ := st.ListMigrationSwaps(ctx)

	srv.recoverSwaps(ctx, migrate.ConnInfo{Host: "/run/postgresql", Port: "5432"}, swaps)

	left, err := st.ListMigrationSwaps(ctx)
	require.NoError(t, err)
	require.Len(t, left, 1, "retried on the next start")
	m, _ := st.GetMigration(ctx, id)
	require.Contains(t, m.Error, "could not rename the original")
}

// A completed job committed its swap; recovery must never undo it.
func TestRecoverSwaps_completedJobIsNeverUndone(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	backup := migrate.ReplacedName("appdb")
	eng := &swapEngine{dbs: map[string]uint32{backup: 100, "appdb": 200}}
	srv.migrateEngine = eng

	id := insertSweptMigration(t, st, "completed")
	require.NoError(t, st.BeginMigrationSwap(ctx, store.MigrationSwap{MigrationID: id, TargetDatabase: "appdb", ReplacedDatabase: backup, OriginalOID: 100}))
	require.NoError(t, st.SetMigrationSwapCreated(ctx, id, "appdb", 200))
	swaps, _ := st.ListMigrationSwaps(ctx)

	srv.recoverSwaps(ctx, migrate.ConnInfo{Host: "/run/postgresql", Port: "5432"}, swaps)

	require.Empty(t, eng.dropped)
	require.Empty(t, eng.renames)
	left, _ := st.ListMigrationSwaps(ctx)
	require.Empty(t, left)
	m, _ := st.GetMigration(ctx, id)
	require.Empty(t, m.Error)
}
