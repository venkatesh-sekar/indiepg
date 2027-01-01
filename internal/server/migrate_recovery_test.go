package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/backup"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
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
	dropTime  time.Duration
	shut      map[string]bool // closed to all logins
}

func (e *swapEngine) ClusterID(context.Context, migrate.ConnInfo) (string, error) { return "7/1", nil }

func (e *swapEngine) DatabaseByOID(ctx context.Context, conn migrate.ConnInfo, oid uint32) (string, migrate.DBIdentity, error) {
	for name, o := range e.dbs {
		if o == oid {
			id, err := e.DatabaseIdentity(ctx, conn, name)
			return name, id, err
		}
	}
	return "", migrate.DBIdentity{}, nil
}

func (e *swapEngine) DropExact(ctx context.Context, conn migrate.ConnInfo, name string, oid uint32) error {
	if e.dbs[name] != oid {
		return core.ConflictError("another database")
	}
	return e.DropDatabase(ctx, conn, name)
}

func (e *swapEngine) RenameExact(ctx context.Context, conn migrate.ConnInfo, from, to string, oid uint32) error {
	if e.dbs[from] != oid {
		return core.ConflictError("another database")
	}
	return e.RenameDatabase(ctx, conn, from, to)
}

func (e *swapEngine) AllowConnections(_ context.Context, _ migrate.ConnInfo, name string) error {
	e.allowed = append(e.allowed, name)
	return nil
}

func (e *swapEngine) DatabaseIdentity(_ context.Context, _ migrate.ConnInfo, name string) (migrate.DBIdentity, error) {
	oid, ok := e.dbs[name]
	return migrate.DBIdentity{Exists: ok, OID: oid, Valid: ok, Open: ok && !e.shut[name]}, nil
}

func (e *swapEngine) DropDatabase(ctx context.Context, _ migrate.ConnInfo, name string) error {
	e.dropTime = timeLeft(ctx)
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

// startupDropTime is what a DROP DATABASE must be given at startup: it waits until the
// archiver has finished the archive command it runs, which takes minutes with a
// slow backup target.
const startupDropTime = 4 * time.Minute

func timeLeft(ctx context.Context) time.Duration {
	deadline, _ := ctx.Deadline()
	return time.Until(deadline)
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
	require.Greater(t, eng.dropTime, startupDropTime, "the original stays away until the drop is done")
	require.Equal(t, uint32(100), eng.dbs["appdb"], "the original is back")
	m, err := st.GetMigration(ctx, id)
	require.NoError(t, err)
	require.Contains(t, m.Error, "interrupted by panel restart; startup recovery put the original")
	left, err := st.ListMigrationSwaps(ctx)
	require.NoError(t, err)
	require.Empty(t, left)
}

// A copy that apps can use stays, however often the recovery is stopped: it may only leave
// the list once nothing names it as the unfinished half of an overwrite any more.
func TestRecoverSwaps_neverDropsAnOpenCopy(t *testing.T) {
	backup := migrate.ReplacedName("shop")
	for name, before := range map[string]func(*testing.T, *Server){
		"stopped before the journal is cleared": func(t *testing.T, srv *Server) {
			_, err := srv.store.DB().Exec("CREATE TRIGGER stop BEFORE DELETE ON migration_swaps BEGIN SELECT RAISE(ABORT, 'stopped'); END")
			require.NoError(t, err)
			swaps, err := srv.store.ListMigrationSwaps(t.Context())
			require.NoError(t, err)
			srv.recoverSwaps(t.Context(), migrate.ConnInfo{}, swaps)
			_, err = srv.store.DB().Exec("DROP TRIGGER stop")
			require.NoError(t, err)
		},
		"the list is looked at first": func(t *testing.T, srv *Server) {
			left, _, err := srv.leftovers(t.Context())
			require.NoError(t, err)
			require.Empty(t, left, "it is not offered for deletion")
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, st, eng, id := leftServer(t, map[string]uint32{backup: 100, "shop": 200}, false, store.ImportObject{Kind: "database", Name: "shop", OID: 200})
			require.NoError(t, st.BeginMigrationSwap(t.Context(), store.MigrationSwap{MigrationID: id, TargetDatabase: "shop", ReplacedDatabase: backup, OriginalOID: 100}))
			require.NoError(t, st.SetMigrationSwapCreated(t.Context(), id, "shop", 200))
			before(t, srv)

			swaps, err := st.ListMigrationSwaps(t.Context())
			require.NoError(t, err)
			require.Len(t, swaps, 1)
			srv.recoverSwaps(t.Context(), migrate.ConnInfo{}, swaps)
			require.Empty(t, eng.dropped)
			require.Equal(t, map[string]uint32{backup: 100, "shop": 200}, eng.dbs)
			swaps, err = st.ListMigrationSwaps(t.Context())
			require.NoError(t, err)
			require.Empty(t, swaps)
			left, _, err := srv.leftovers(t.Context())
			require.NoError(t, err)
			require.Len(t, left, 1, "the previous copy is still offered")
			require.Equal(t, backup, left[0].Current)
		})
	}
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

// cleanupEngine is a Postgres that does not answer the cleanup until it is told to stop.
type cleanupEngine struct {
	migrate.PgEngine
	asked   chan migrate.ConnInfo
	stopped chan error
}

func (e *cleanupEngine) CleanupRestores(ctx context.Context, conn migrate.ConnInfo) error {
	e.asked <- conn
	<-ctx.Done()
	e.stopped <- ctx.Err()
	return ctx.Err()
}

// What an interrupted import left behind goes away with the next start, not only
// with the next import. That asks Postgres at every start, so a Postgres that
// does not answer must not keep the panel from answering.
func TestStartupCleansUpInterruptedImportsWhileServing(t *testing.T) {
	srv, st := newTestServer(t)
	eng := &cleanupEngine{asked: make(chan migrate.ConnInfo, 2), stopped: make(chan error, 2)}
	srv.migrateEngine = eng
	srv.migrateWorkBase = t.TempDir()
	runner := exec.NewFakeRunner().On("SHOW port", exec.FakeResponse{Stdout: "5433\n"})
	free, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv.cfg.BindAddr = free.Addr().String()
	require.NoError(t, free.Close())
	srv.cfg.PGSocketDir = t.TempDir()
	srv.pg = pg.New(pg.Options{Runner: runner, Config: srv.cfg, Logger: core.Discard()})
	srv.backups = backup.New(backup.Options{
		Runner: runner, Store: st, Config: srv.cfg, Logger: core.Discard(),
		ConfDir: t.TempDir(), LocalRepoPath: t.TempDir(),
	})

	began := time.Now()
	srv.startupRecover()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe(ctx) }()

	select {
	case conn := <-eng.asked:
		require.Equal(t, migrate.ConnInfo{Host: srv.cfg.PGSocketDir, Port: "5433"}, conn)
	case <-time.After(10 * time.Second):
		t.Fatal("nothing looked for the leftovers of an interrupted import")
	}
	require.Eventually(t, func() bool {
		res, gerr := http.Get("http://" + srv.cfg.BindAddr + "/readyz")
		if gerr != nil {
			return false
		}
		defer res.Body.Close()
		return res.StatusCode == http.StatusOK
	}, 10*time.Second, 20*time.Millisecond, "the panel must answer while the cleanup waits")
	require.Less(t, time.Since(began), 30*time.Second)
	require.Empty(t, eng.stopped, "the cleanup must still be waiting")

	stop()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("the cleanup kept the panel from stopping")
	}
	require.ErrorIs(t, <-eng.stopped, context.Canceled)
}

// The logins of the source that a killed import left here still work, so its record says so.
func TestStartupNotesTheRolesOfAKilledImport(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	srv.migrateWorkBase = filepath.Join(t.TempDir(), "migrate")
	roles, completed, single := insertSweptMigration(t, st, "running"), insertSweptMigration(t, st, "completed"), insertSweptMigration(t, st, "running")
	for _, id := range []int64{roles, completed, single} {
		dir := filepath.Join(srv.migrateWorkBase, strconv.FormatInt(id, 10))
		require.NoError(t, os.MkdirAll(dir, 0o700))
		if id != single {
			require.NoError(t, os.WriteFile(filepath.Join(dir, migrate.GlobalsFile), []byte("x"), 0o600))
		}
	}

	srv.startupRecover()
	require.NoDirExists(t, srv.migrateWorkBase)
	for id, noted := range map[int64]bool{roles: true, completed: false, single: false} {
		m, err := st.GetMigration(ctx, id)
		require.NoError(t, err)
		require.Equal(t, noted, strings.Contains(m.Error, rolesStayNote), m.Error)
	}
}
