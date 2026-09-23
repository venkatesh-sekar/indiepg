package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

func newProvisionManager(t *testing.T, runner exec.Runner) *Manager {
	t.Helper()
	dir := t.TempDir()
	return New(Options{Runner: runner, Logger: core.Discard(), ConfDir: dir})
}

func TestEnsureConfigured_WritesFileAndCreatesStanza(t *testing.T) {
	runner := exec.NewFakeRunner().On("stanza-create", exec.FakeResponse{Stdout: "ok"})
	m := newProvisionManager(t, runner)

	changed, err := m.EnsureConfigured(context.Background(), baseS3Params())
	require.NoError(t, err)
	require.True(t, changed)

	// File exists, carries the marker and the secret, and is 0600.
	data, err := os.ReadFile(m.ConfigPath())
	require.NoError(t, err)
	require.True(t, HasManagedMarker(string(data)))
	require.Contains(t, string(data), "repo1-s3-key-secret=s3cr3t/with+base64=chars")

	info, err := os.Stat(m.ConfigPath())
	require.NoError(t, err)
	require.Equal(t, confFileMode, info.Mode().Perm(), "config must be 0600 (carries the S3 secret)")

	// stanza-create ran, as the postgres user, pointed at our config file.
	calls := runner.Calls()
	require.Len(t, calls, 1)
	require.Equal(t, "pgbackrest", calls[0].Name)
	require.Equal(t, "postgres", calls[0].AsUser)
	require.Contains(t, calls[0].Args, "stanza-create")
	require.Contains(t, calls[0].Args, "--config="+m.ConfigPath())
	require.Contains(t, calls[0].Args, "--stanza=main")
}

// baseLocalParams is a local (posix) repo config: no S3 target, with the repo
// directory redirected into a temp dir so provisioning is exercisable off-root.
func baseLocalParams(repoDir string) ConfigParams {
	p := baseS3Params()
	p.Endpoint = ""
	p.Region = ""
	p.Bucket = ""
	p.AccessKey = ""
	p.SecretKey = ""
	p.LocalRepoPath = repoDir
	return p
}

// TestEnsureConfigured_LocalCreatesRepoDir is the regression test for a local
// backup failing with "backup command requires option: pg1-path": a local repo
// must get both a managed config (with pg1-path) AND an initialized repo
// directory the postgres user can write.
func TestEnsureConfigured_LocalCreatesRepoDir(t *testing.T) {
	runner := exec.NewFakeRunner().On("stanza-create", exec.FakeResponse{Stdout: "ok"})
	m := newProvisionManager(t, runner)

	repoDir := filepath.Join(t.TempDir(), "pgbackrest-repo")
	changed, err := m.EnsureConfigured(context.Background(), baseLocalParams(repoDir))
	require.NoError(t, err)
	require.True(t, changed)

	// The config names the local repo and carries the stanza's pg1-path.
	data, err := os.ReadFile(m.ConfigPath())
	require.NoError(t, err)
	require.Contains(t, string(data), "repo1-type=posix")
	require.Contains(t, string(data), "repo1-path="+repoDir)
	require.Contains(t, string(data), "pg1-path=/var/lib/postgresql/16/main")

	// The repo directory exists, owner-only, and stanza-create ran.
	info, err := os.Stat(repoDir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	require.Equal(t, localRepoDirMode, info.Mode().Perm(), "local repo dir must be 0700")
	require.Contains(t, runner.Calls()[0].Args, "stanza-create")
}

func TestEnsureConfigured_IdempotentNoRewriteNoStanzaCreate(t *testing.T) {
	runner := exec.NewFakeRunner().On("stanza-create", exec.FakeResponse{Stdout: "ok"})
	m := newProvisionManager(t, runner)

	changed, err := m.EnsureConfigured(context.Background(), baseS3Params())
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 1, runner.CallCount())

	// Second identical call: no change, so no second stanza-create.
	changed, err = m.EnsureConfigured(context.Background(), baseS3Params())
	require.NoError(t, err)
	require.False(t, changed, "unchanged config must be a no-op")
	require.Equal(t, 1, runner.CallCount(), "stanza-create must not re-run when config is unchanged")
}

func TestEnsureConfigured_RewritesWhenChanged(t *testing.T) {
	runner := exec.NewFakeRunner().On("stanza-create", exec.FakeResponse{Stdout: "ok"})
	m := newProvisionManager(t, runner)

	_, err := m.EnsureConfigured(context.Background(), baseS3Params())
	require.NoError(t, err)

	p := baseS3Params()
	p.RetentionDays = 30
	changed, err := m.EnsureConfigured(context.Background(), p)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 2, runner.CallCount())
	data, _ := os.ReadFile(m.ConfigPath())
	require.Contains(t, string(data), "repo1-retention-full=30")
}

// TestEnsureConfigured_RefusesForeignConfig is the safety-critical case: a config
// file indiepg did NOT write (no marker) must never be clobbered.
func TestEnsureConfigured_RefusesForeignConfig(t *testing.T) {
	runner := exec.NewFakeRunner().On("stanza-create", exec.FakeResponse{Stdout: "ok"})
	m := newProvisionManager(t, runner)

	// Pre-place an operator's hand-written config.
	require.NoError(t, os.MkdirAll(filepath.Dir(m.ConfigPath()), 0o755))
	foreign := "[global]\nrepo1-type=s3\n# my own config\n"
	require.NoError(t, os.WriteFile(m.ConfigPath(), []byte(foreign), 0o600))

	_, err := m.EnsureConfigured(context.Background(), baseS3Params())
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Equal(t, 0, runner.CallCount(), "must not run stanza-create when refusing to overwrite")

	// The operator's file is untouched.
	data, _ := os.ReadFile(m.ConfigPath())
	require.Equal(t, foreign, string(data))
}

func TestEnsureConfigured_PropagatesStanzaCreateFailure(t *testing.T) {
	runner := exec.NewFakeRunner().On("stanza-create", exec.FakeResponse{
		ExitCode: 1, Stderr: "ERROR: unable to reach repo", Err: os.ErrPermission,
	})
	m := newProvisionManager(t, runner)

	_, err := m.EnsureConfigured(context.Background(), baseS3Params())
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	// The config file is still written (so a retry sees it); the error is the run.
	_, statErr := os.Stat(m.ConfigPath())
	require.NoError(t, statErr)
}

// stanzaCreateErr runs StanzaCreate against a runner whose stanza-create fails
// with the given stderr and returns the typed error.
func stanzaCreateErr(t *testing.T, stderr string) *core.Error {
	t.Helper()
	runner := exec.NewFakeRunner().On("stanza-create", exec.FakeResponse{
		ExitCode: 1, Err: core.ExecError("command failed").WithDetail("stderr", stderr),
	})
	m := newProvisionManager(t, runner)
	err := m.StanzaCreate(context.Background(), "main")
	require.Error(t, err)
	pe, ok := core.AsError(err)
	require.True(t, ok)
	return pe
}

// TestStanzaCreate_HintNeverSuggestsStanzaDeleteForBenignFailures proves a lock
// collision with a running backup, or a bad/rotated S3 key, never tells the
// operator to run stanza-delete, which permanently deletes every backup (P2-4).
func TestStanzaCreate_HintNeverSuggestsStanzaDeleteForBenignFailures(t *testing.T) {
	for name, stderr := range map[string]string{
		"lock":    "ERROR: [050]: unable to acquire lock on file '/tmp/pgbackrest/main.lock': Resource temporarily unavailable",
		"s3 auth": "ERROR: [039]: HTTP request failed with 403 (Forbidden)",
		"generic": "",
	} {
		t.Run(name, func(t *testing.T) {
			pe := stanzaCreateErr(t, stderr)
			require.NotContains(t, pe.Hint, "stanza-delete")
			require.Contains(t, pe.Hint, "credentials")
			require.Contains(t, pe.Hint, "running backup")
		})
	}
}

// TestStanzaCreate_PartialRepoHintWarnsStanzaDeleteDeletesEverything proves the
// stanza-delete escape hatch is only mentioned for a detected partial repo, and
// then only with an explicit data-loss warning.
func TestStanzaCreate_PartialRepoHintWarnsStanzaDeleteDeletesEverything(t *testing.T) {
	pe := stanzaCreateErr(t, "ERROR: [055]: archive.info exists but backup.info is missing\n"+
		"HINT: this may be a symptom of repository corruption!")
	require.Contains(t, pe.Hint, "stanza-delete")
	require.Contains(t, pe.Hint, "permanently deletes ALL backups")
}

func TestEnsureConfigured_RejectsInjectionBeforeAnyWrite(t *testing.T) {
	runner := exec.NewFakeRunner().On("stanza-create", exec.FakeResponse{Stdout: "ok"})
	m := newProvisionManager(t, runner)

	p := baseS3Params()
	p.SecretKey = "x\nrepo1-path=/evil"
	_, err := m.EnsureConfigured(context.Background(), p)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.Equal(t, 0, runner.CallCount())
	_, statErr := os.Stat(m.ConfigPath())
	require.True(t, os.IsNotExist(statErr), "no file may be written when rendering is rejected")
}

func TestEnsureConfigured_DoesNotLeakSecretIntoStanzaArgv(t *testing.T) {
	runner := exec.NewFakeRunner().On("stanza-create", exec.FakeResponse{Stdout: "ok"})
	m := newProvisionManager(t, runner)

	_, err := m.EnsureConfigured(context.Background(), baseS3Params())
	require.NoError(t, err)

	for _, c := range runner.Calls() {
		joined := strings.Join(append([]string{c.Name}, c.Args...), " ")
		require.NotContains(t, joined, "s3cr3t", "the S3 secret must never appear in a command argv")
	}
}

func TestConfigInstalled(t *testing.T) {
	m := newProvisionManager(t, exec.NewFakeRunner())

	// Nothing on disk yet: not installed.
	ok, err := m.ConfigInstalled()
	require.NoError(t, err)
	require.False(t, ok)

	// A hand-written file without our marker is not an indiepg-managed repo.
	require.NoError(t, os.WriteFile(m.ConfigPath(), []byte("[global]\n"), 0o600))
	ok, err = m.ConfigInstalled()
	require.NoError(t, err)
	require.False(t, ok)

	// Once indiepg has written its managed config, it reports installed.
	require.NoError(t, os.Remove(m.ConfigPath()))
	_, err = m.EnsureConfig(context.Background(), baseS3Params())
	require.NoError(t, err)
	ok, err = m.ConfigInstalled()
	require.NoError(t, err)
	require.True(t, ok)
}

func TestStanzaUpgradeAndCheck_RunAgainstManagedConfig(t *testing.T) {
	runner := exec.NewFakeRunner().
		On("stanza-upgrade", exec.FakeResponse{Stdout: "ok"}).
		On(" check", exec.FakeResponse{Stdout: "ok"})
	m := newProvisionManager(t, runner)

	require.NoError(t, m.StanzaUpgrade(context.Background(), "main"))
	require.NoError(t, m.Check(context.Background(), "main"))

	calls := runner.Calls()
	require.Len(t, calls, 2)
	require.Equal(t, []string{"--config=" + m.ConfigPath(), "--stanza=main", "stanza-upgrade"}, calls[0].Args)
	require.Equal(t, []string{"--config=" + m.ConfigPath(), "--stanza=main", "check"}, calls[1].Args)
	for _, c := range calls {
		require.Equal(t, pgUser, c.AsUser)
	}
}

func TestStanzaUpgradeAndCheck_SurfaceFailureWithStderr(t *testing.T) {
	runner := exec.NewFakeRunner().
		On("stanza-upgrade", exec.FakeResponse{ExitCode: 1, Err: core.ExecError("exit 1").WithDetail("stderr", "ERROR: [055]: unable to load info file")}).
		On(" check", exec.FakeResponse{ExitCode: 1, Err: core.ExecError("exit 1").WithDetail("stderr", "ERROR: [082]: WAL segment was not archived")})
	m := newProvisionManager(t, runner)

	err := m.StanzaUpgrade(context.Background(), "main")
	require.Error(t, err)
	ce, ok := core.AsError(err)
	require.True(t, ok)
	require.Contains(t, ce.Message, "stanza-upgrade")
	require.NotEmpty(t, ce.Hint)
	require.Contains(t, ce.Details["stderr"], "unable to load info file")

	err = m.Check(context.Background(), "main")
	require.Error(t, err)
	ce, ok = core.AsError(err)
	require.True(t, ok)
	require.Contains(t, ce.Message, "check")
	require.NotEmpty(t, ce.Hint)
	require.Contains(t, ce.Details["stderr"], "not archived")

	require.Error(t, m.StanzaUpgrade(context.Background(), "bad stanza"), "stanza names are validated")
}
