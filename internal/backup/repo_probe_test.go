package backup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// Overwriting the managed config first keeps a .bak of the previous one: it is
// the only copy of the old repo's cipher passphrase once the config moves on.
func TestEnsureConfig_BacksUpPreviousConfig(t *testing.T) {
	m := newProvisionManager(t, exec.NewFakeRunner())
	ctx := context.Background()
	bak := m.ConfigPath() + ".bak"

	old := baseS3Params()
	old.CipherPass = "old-pass"
	_, err := m.EnsureConfig(ctx, old)
	require.NoError(t, err)
	_, err = os.Stat(bak)
	require.True(t, os.IsNotExist(err), "a first write has nothing to back up")
	previous, err := os.ReadFile(m.ConfigPath())
	require.NoError(t, err)

	moved := old
	moved.Prefix = "panel/inst-456"
	moved.CipherPass = "new-pass"
	changed, err := m.EnsureConfig(ctx, moved)
	require.NoError(t, err)
	require.True(t, changed)

	got, err := os.ReadFile(bak)
	require.NoError(t, err)
	require.Equal(t, previous, got)
	require.Contains(t, string(got), "repo1-cipher-pass=old-pass")
	info, err := os.Stat(bak)
	require.NoError(t, err)
	require.Equal(t, confFileMode, info.Mode().Perm(), "the backup carries secrets: owner-only")

	// An unchanged render rewrites nothing, so the .bak keeps the old config.
	_, err = m.EnsureConfig(ctx, moved)
	require.NoError(t, err)
	got, err = os.ReadFile(bak)
	require.NoError(t, err)
	require.Contains(t, string(got), "repo1-cipher-pass=old-pass")
}

func TestRepoHoldsStanza_Local(t *testing.T) {
	m := newProvisionManager(t, exec.NewFakeRunner())
	repo := t.TempDir()
	p := ConfigParams{Stanza: "main", LocalRepoPath: repo}

	held, err := m.RepoHoldsStanza(context.Background(), p)
	require.NoError(t, err)
	require.False(t, held, "an empty repo holds no stanza")

	dir := filepath.Join(repo, "archive", "main")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "archive.info"), []byte("[backrest]\n"), 0o600))
	held, err = m.RepoHoldsStanza(context.Background(), p)
	require.NoError(t, err)
	require.True(t, held)

	_, err = m.RepoHoldsStanza(context.Background(), ConfigParams{Stanza: "bad stanza", LocalRepoPath: repo})
	require.Error(t, err, "stanza names are validated before building a path")
}

// s3RepoStub serves HEAD requests for a path-style bucket: 200 for keys in
// present, status for everything else.
func s3RepoStub(t *testing.T, status int, present ...string) (string, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		for _, k := range present {
			if r.URL.Path == "/bkt/"+k {
				w.Header().Set("ETag", `"abc"`)
				w.Header().Set("Last-Modified", "Wed, 23 Sep 2026 10:00:00 GMT")
				w.Header().Set("Content-Length", "10")
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &seen
}

func s3RepoParams(endpoint string) ConfigParams {
	return ConfigParams{
		Stanza: "main", Endpoint: endpoint, Region: "us-east-1", Bucket: "bkt", Prefix: "/indiepg/one",
		AccessKey: "AK", SecretKey: "SK", URIStyle: "path",
	}
}

func TestRepoHoldsStanza_S3(t *testing.T) {
	m := newProvisionManager(t, exec.NewFakeRunner())
	ctx := context.Background()

	url, seen := s3RepoStub(t, http.StatusNotFound)
	held, err := m.RepoHoldsStanza(ctx, s3RepoParams(url))
	require.NoError(t, err)
	require.False(t, held, "no info file under the prefix: a fresh repo")
	require.Contains(t, *seen, "/bkt/indiepg/one/archive/main/archive.info")

	url, _ = s3RepoStub(t, http.StatusNotFound, "indiepg/one/backup/main/backup.info")
	held, err = m.RepoHoldsStanza(ctx, s3RepoParams(url))
	require.NoError(t, err)
	require.True(t, held)

	// A failed probe (denied, unreachable) is an error, never "fresh".
	url, _ = s3RepoStub(t, http.StatusForbidden)
	_, err = m.RepoHoldsStanza(ctx, s3RepoParams(url))
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}
