package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// memObjectStore is an in-memory migrate.ObjectStore for the ssh-less handlers.
type memObjectStore struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (m *memObjectStore) GetObject(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return nil, core.NotFoundError("no %s", key)
	}
	return append([]byte(nil), b...), nil
}

func (m *memObjectStore) PutObject(_ context.Context, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key] = append([]byte(nil), data...)
	return nil
}

func (m *memObjectStore) DeleteObject(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}

func withSessionService(t *testing.T, srv *Server) (*migrate.Service, *memObjectStore) {
	t.Helper()
	os := &memObjectStore{objs: map[string][]byte{}}
	svc := migrate.NewService(os, exec.NewFakeRunner(), core.Discard())
	srv.setMigrateService(svc)
	return svc, os
}

// #3: the export dumps the SOURCE database typed on this panel, not the name the
// receiving panel will restore into; with no database typed it defaults to it.
func TestExportSession_recordsSourceDatabase(t *testing.T) {
	srv, st := newTestServer(t)
	svc, _ := withSessionService(t, srv)
	token := login(t, srv, testPassword)

	for _, tc := range []struct{ typed, want string }{{"legacy_app", "legacy_app"}, {"", "newname"}} {
		sess, err := svc.CreateSession(context.Background(), "newname", time.Hour)
		require.NoError(t, err)
		rec := authedRequest(t, srv, http.MethodPost, "/api/migrate/sessions/"+sess.Code+"/export", token, map[string]any{
			"source":   map[string]any{"host": "db.invalid", "user": "reader", "database": tc.typed},
			"database": tc.typed,
		})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		got, err := st.GetMigrationByCode(context.Background(), sess.Code)
		require.NoError(t, err)
		require.Equal(t, tc.want, got.TargetDatabase)
		require.Contains(t, got.SourceSummary, "/"+tc.want)
	}
}

// #11: a running cross-panel import cannot be "cancelled" by deleting its
// documents (the worker would keep restoring); waiting sessions still can be.
func TestCancelSession_refusedWhileRunning(t *testing.T) {
	srv, _ := newTestServer(t)
	svc, objs := withSessionService(t, srv)
	token := login(t, srv, testPassword)

	sess, err := svc.CreateSession(context.Background(), "appdb", time.Hour)
	require.NoError(t, err)
	require.NoError(t, svc.Transition(context.Background(), sess, migrate.StatusExporting))
	require.NoError(t, svc.Transition(context.Background(), sess, migrate.StatusExported))
	require.NoError(t, svc.Transition(context.Background(), sess, migrate.StatusImporting))

	rec := authedRequest(t, srv, http.MethodDelete, "/api/migrate/sessions/"+sess.Code, token, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Contains(t, objs.objs, migrate.SessionKey(sess.Code), "nothing is deleted")

	waiting, err := svc.CreateSession(context.Background(), "otherdb", time.Hour)
	require.NoError(t, err)
	rec = authedRequest(t, srv, http.MethodDelete, "/api/migrate/sessions/"+waiting.Code, token, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, objs.objs, migrate.SessionKey(waiting.Code))
}

// The local record alone (this panel's worker importing) also blocks a cancel.
func TestCancelSession_refusedWhileLocalRecordImporting(t *testing.T) {
	srv, st := newTestServer(t)
	svc, _ := withSessionService(t, srv)
	sess, err := svc.CreateSession(context.Background(), "appdb", time.Hour)
	require.NoError(t, err)
	_, err = st.InsertMigration(context.Background(), store.MigrationRecord{
		Mode: string(migrate.ModeSession), Role: "target", Status: string(migrate.StatusImporting),
		Phase: string(migrate.PhaseRestoring), TargetDatabase: "appdb", Code: sess.Code,
	})
	require.NoError(t, err)
	err = srv.sessionCancellable(context.Background(), svc, sess.Code)
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
}

// #12: a backup restore and a migration import exclude each other.
func TestRestoreAndImportExcludeEachOther(t *testing.T) {
	srv, _ := newTestServer(t)
	ctx := context.Background()

	require.NoError(t, srv.claimImport(ctx, "appdb", "appdb"))
	_, ok := srv.claimRestoreExclusive()
	require.False(t, ok, "a restore must wait for the running import")
	require.True(t, srv.migrationImportInFlight())
	srv.releaseImportTarget("appdb")
	require.False(t, srv.migrationImportInFlight())

	release, ok := srv.claimRestoreExclusive()
	require.True(t, ok)
	require.False(t, srv.migrationImportInFlight(), "a restore is not a migration")
	err := srv.claimImport(ctx, "otherdb", "otherdb")
	require.Error(t, err)
	require.Contains(t, err.Error(), "backup restore is running")
	release()
	require.NoError(t, srv.claimImport(ctx, "otherdb", "otherdb"))
}

func TestRestoreHandler_refusedWhileImporting(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)
	require.True(t, srv.claimImportTarget("appdb"))
	rec := authedRequest(t, srv, http.MethodPost, "/api/backups/restore", token, map[string]any{"confirm": "x"})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "migration is importing")
}

// #12: imports are refused while a version upgrade runs or awaits finalize.
func TestClaimImport_refusedDuringUpgrade(t *testing.T) {
	srv, _ := newTestServer(t)
	ctx := context.Background()

	srv.upgradeMu.Lock()
	err := srv.claimImport(ctx, "appdb", "appdb")
	srv.upgradeMu.Unlock()
	require.Error(t, err)
	require.Contains(t, err.Error(), "version upgrade is running")

	_, err = srv.upgrades.Mutate(ctx, func(st *pg.UpgradeState) {
		st.Pending = &pg.PendingFinalization{}
	})
	require.NoError(t, err)
	err = srv.claimImport(ctx, "appdb", "appdb")
	require.Error(t, err)
	require.Contains(t, err.Error(), "waiting to be finalized")
}

// #10: the job dir is private (0700); an unprivileged test process cannot hand
// it to postgres and falls back to traverse-only 0711, never world-listable.
func TestSecureJobDir_modes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "7")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, secureJobDir(dir))
	st, err := os.Stat(dir)
	require.NoError(t, err)
	perm := st.Mode().Perm()
	if os.Geteuid() == 0 {
		require.Equal(t, os.FileMode(0o700), perm)
	} else {
		require.Contains(t, []os.FileMode{0o700, 0o711}, perm)
	}
	require.Zero(t, perm&0o044, "never group/world readable")
}

// Notes on a completed record come back as notes, not as an error.
func TestToMigrationResponse_completedNotes(t *testing.T) {
	resp := toMigrationResponse(store.MigrationRecord{
		Status: string(migrate.StatusCompleted),
		Error:  encodeNotes([]string{`The imported objects in "appdb" are owned by "app", the database owner.`}),
	})
	require.Empty(t, resp.Error)
	require.Equal(t, []string{`The imported objects in "appdb" are owned by "app", the database owner.`}, resp.Notes)

	resp = toMigrationResponse(store.MigrationRecord{Status: string(migrate.StatusCompleted)})
	require.NotNil(t, resp.Notes)
	require.Empty(t, resp.Notes)

	resp = toMigrationResponse(store.MigrationRecord{Status: string(migrate.StatusFailed), Error: "boom"})
	require.Equal(t, "boom", resp.Error)
	require.NotNil(t, resp.Notes)
	require.Empty(t, resp.Notes)
}

// A failed job keeps the notes of what its run already did, next to the error.
func TestStoreRecorder_failureKeepsNotes(t *testing.T) {
	_, st := newTestServer(t)
	ctx := context.Background()
	id, err := st.InsertMigration(ctx, store.MigrationRecord{Mode: "cluster", Status: string(migrate.StatusImporting)})
	require.NoError(t, err)
	rec := newStoreRecorder(st, id)
	notes := []string{`Removed cluster-wide powers from migrated roles — "app": SUPERUSER`}
	require.NoError(t, rec.FailWithNotes(ctx, core.ExecError("pg_restore failed"), notes))

	got, err := st.GetMigration(ctx, id)
	require.NoError(t, err)
	resp := toMigrationResponse(*got)
	require.Equal(t, string(migrate.StatusFailed), resp.Status)
	require.Contains(t, resp.Error, "pg_restore failed")
	require.Equal(t, notes, resp.Notes)

	// A later startup-recovery note is appended to the error; the notes stay.
	require.NoError(t, st.AppendMigrationNote(ctx, id, "startup recovery put the original back"))
	got, err = st.GetMigration(ctx, id)
	require.NoError(t, err)
	require.Equal(t, notes, toMigrationResponse(*got).Notes)

	// A completed job's notes now live in the notes column, with no error.
	require.NoError(t, rec.SucceedWithNotes(ctx, nil, nil, []string{"owned by app"}))
	got, err = st.GetMigration(ctx, id)
	require.NoError(t, err)
	require.Empty(t, got.Error)
	require.Equal(t, []string{"owned by app"}, toMigrationResponse(*got).Notes)
}

func TestValidateDirectSource_acceptsExistingCatalogNames(t *testing.T) {
	for _, name := range []string{"my-app", "user", "order", "Mixed Case"} {
		require.NoError(t, validateDirectSource(migrate.ConnInfo{Host: "db.example.com", Database: name}, true), name)
	}
	require.Error(t, validateDirectSource(migrate.ConnInfo{Host: "db.example.com", Database: "bad\nname"}, true))
}
