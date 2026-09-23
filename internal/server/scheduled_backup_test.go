package server

import (
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/backup"
	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// handEditedConfServer builds a test server whose Postgres and pgBackRest
// managers run on a fake runner (Postgres answers the data-directory/port
// discovery), with an operator's hand-written pgbackrest.conf (no indiepg
// marker) already at the managed path.
func handEditedConfServer(t *testing.T) (*Server, *exec.FakeRunner) {
	t.Helper()
	srv, st := newTestServer(t)
	fake := exec.NewFakeRunner().
		On("SHOW data_directory", exec.FakeResponse{Stdout: "/var/lib/postgresql/16/main\n"}).
		On("SHOW port", exec.FakeResponse{Stdout: "5432\n"})
	srv.pg = pg.New(pg.Options{Runner: fake, Config: config.Default(), Logger: core.Discard()})
	srv.backups = backup.New(backup.Options{Runner: fake, Store: st, Config: config.Default(), Logger: core.Discard(), ConfDir: t.TempDir()})
	require.NoError(t, os.WriteFile(srv.backups.ConfigPath(), []byte("[global]\nrepo1-path=/srv/mine\n"), 0o600))
	return srv, fake
}

// A hand-edited pgbackrest.conf is a real configuration conflict, not an
// overlapping backup: the scheduled job must surface it as a job error instead
// of silently skipping every scheduled backup at Info.
func TestScheduledBackupSurfacesConfigConflict(t *testing.T) {
	srv, _ := handEditedConfServer(t)

	err := srv.scheduledBackup(backup.TypeFull)(context.Background())
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Contains(t, err.Error(), "did not create")
}

// An overlap with a running backup (the single-flight guard is held) stays a
// benign skip: no error, and nothing is run.
func TestScheduledBackupSkipsWhenBackupRunning(t *testing.T) {
	srv, fake := handEditedConfServer(t)

	err := srv.backups.WithBackupGuard(context.Background(), func(ctx context.Context) error {
		return srv.scheduledBackup(backup.TypeFull)(ctx)
	})
	require.NoError(t, err)
	require.Zero(t, fake.CallCount())
}

// The manual trigger returns 409 for both, each with its own message.
func TestRunBackupDistinguishesBusyFromConfigConflict(t *testing.T) {
	srv, _ := handEditedConfServer(t)
	token := login(t, srv, testPassword)
	body := map[string]string{"type": "full"}

	rec := authedRequest(t, srv, http.MethodPost, "/api/backups/run", token, body)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Contains(t, rec.Body.String(), "did not create")

	_ = srv.backups.WithBackupGuard(context.Background(), func(context.Context) error {
		rec = authedRequest(t, srv, http.MethodPost, "/api/backups/run", token, body)
		return nil
	})
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Contains(t, rec.Body.String(), "already running")
}
