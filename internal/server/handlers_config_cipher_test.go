package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/backup"
	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// cipherTestServer builds a test server with an S3 target (and optional cipher)
// already saved, whose backup Manager keeps its managed pgbackrest.conf in a
// temp dir.
func cipherTestServer(t *testing.T, storedCipher string) (*Server, string) {
	t.Helper()
	srv, st := newTestServer(t)
	cfg := config.Default()
	cfg.Backup.Endpoint = "s3.example.com"
	cfg.Backup.Bucket = "bkt"
	cfg.Backup.Prefix = "/indiepg/one"
	cfg.Backup.AccessKey = "AK"
	cfg.Backup.SecretKey = "SK"
	cfg.Backup.CipherPass = storedCipher
	require.NoError(t, config.Save(context.Background(), st, cfg))
	srv.backups = backup.New(backup.Options{Store: st, Config: cfg, Logger: core.Discard(), ConfDir: t.TempDir()})
	return srv, login(t, srv, testPassword)
}

// markRepoInitialised puts indiepg's managed pgBackRest config on disk, which
// ensureBackupConfigured writes right before enabling archiving + stanza-create.
func markRepoInitialised(t *testing.T, srv *Server) {
	t.Helper()
	body, err := backup.RenderConfig(backup.ConfigParams{
		Stanza: "main", PGDataDir: "/var/lib/postgresql/17/main", PGPort: "5432",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(srv.backups.ConfigPath(), []byte(body), 0o600))
}

func requireCipherLocked(t *testing.T, srv *Server, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	require.Equal(t, http.StatusConflict, rec.Code, "body: %s", rec.Body.String())
	var ae apiError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ae))
	require.Equal(t, core.CodeConflict, ae.Code)
	require.Contains(t, strings.ToLower(ae.Hint), "new repo prefix")
	saved, err := config.Load(context.Background(), srv.store)
	require.NoError(t, err)
	require.Equal(t, want, saved.Backup.CipherPass, "a rejected cipher change must not persist")
}

func putCipher(t *testing.T, srv *Server, token string, backupFields map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return authedRequest(t, srv, http.MethodPut, "/api/config", token, map[string]any{"backup": backupFields})
}

func TestUpdateConfigRejectsCipherChangeOnInitialisedRepo(t *testing.T) {
	srv, token := cipherTestServer(t, "old-pass")
	markRepoInitialised(t, srv)

	requireCipherLocked(t, srv, putCipher(t, srv, token, map[string]any{"cipher_pass": "new-pass"}), "old-pass")

	// Re-sending the SAME passphrase is not a change and stays allowed.
	rec := putCipher(t, srv, token, map[string]any{"cipher_pass": "old-pass"})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
}

func TestUpdateConfigRejectsEnablingCipherOnInitialisedUnencryptedRepo(t *testing.T) {
	srv, token := cipherTestServer(t, "")
	markRepoInitialised(t, srv)

	requireCipherLocked(t, srv, putCipher(t, srv, token, map[string]any{"cipher_pass": "fresh"}), "")
}

func TestUpdateConfigRejectsCipherChangeAfterSuccessfulBackup(t *testing.T) {
	srv, token := cipherTestServer(t, "old-pass")
	now := time.Now().UTC()
	_, err := srv.store.InsertBackup(context.Background(), store.BackupRecord{
		Label: "20260101-000000F", BackupType: "full", StartedAt: now, StoppedAt: &now, Result: "success",
	})
	require.NoError(t, err)

	requireCipherLocked(t, srv, putCipher(t, srv, token, map[string]any{"cipher_pass": "new-pass"}), "old-pass")
}

func TestUpdateConfigAllowsFirstTimeCipher(t *testing.T) {
	srv, token := cipherTestServer(t, "")

	rec := putCipher(t, srv, token, map[string]any{"cipher_pass": "first"})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	saved, err := config.Load(context.Background(), srv.store)
	require.NoError(t, err)
	require.Equal(t, "first", saved.Backup.CipherPass)
}

func TestUpdateConfigAllowsCipherChangeWithNewRepoPrefix(t *testing.T) {
	srv, token := cipherTestServer(t, "old-pass")
	markRepoInitialised(t, srv)

	rec := putCipher(t, srv, token, map[string]any{"prefix": "/indiepg/two", "cipher_pass": "new-pass"})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	saved, err := config.Load(context.Background(), srv.store)
	require.NoError(t, err)
	require.Equal(t, "new-pass", saved.Backup.CipherPass)
	require.Equal(t, "/indiepg/two", saved.Backup.Prefix)
}

// A settings save while a backup (or restore) holds the backup guard must not
// run stanza-create against the busy repo: the config still saves, and the
// pgBackRest re-apply is reported as the non-fatal "busy" warning.
func TestUpdateConfigBackupReapplyRespectsBackupGuard(t *testing.T) {
	srv, token := cipherTestServer(t, "")
	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.backups.WithBackupGuard(context.Background(), func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	rec := putCipher(t, srv, token, map[string]any{"bucket": "bkt"})
	close(release)
	<-done

	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var env struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	resp := env.Data
	require.Equal(t, false, resp["backup_configured"])
	require.Contains(t, resp["backup_warning"], "backup or restore is running")
}
