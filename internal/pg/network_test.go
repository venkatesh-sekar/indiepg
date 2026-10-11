package pg

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

type inspectRestartRunner struct {
	base             *exec.FakeRunner
	hbaPath          string
	restarts         int
	secondRestartHBA string
}

func (r *inspectRestartRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	res, err := r.base.Run(ctx, spec)
	if spec.Name == "systemctl" && strings.Join(spec.Args, " ") == "restart postgresql" {
		r.restarts++
		if r.restarts == 1 {
			return res, core.ExecError("injected first restart failure").Wrap(errors.New("restart failed"))
		}
		if r.restarts == 2 {
			data, readErr := os.ReadFile(r.hbaPath)
			if readErr != nil {
				return res, readErr
			}
			r.secondRestartHBA = string(data)
		}
	}
	return res, err
}

func (r *inspectRestartRunner) DryRun() bool { return r.base.DryRun() }

func TestReplaceRemoteHBA(t *testing.T) {
	original := "local all all peer\nhost all all 127.0.0.1/32 scram-sha-256\n"
	private, err := replaceRemoteHBA(original, NetworkPrivate)
	require.NoError(t, err)
	require.Contains(t, private, remoteHBABegin)
	require.Contains(t, private, "10.0.0.0/8")
	require.Contains(t, private, "0.0.0.0/0        reject")
	require.Contains(t, private, "127.0.0.1/32     scram-sha-256")
	require.Contains(t, private, "::1/128          scram-sha-256")
	require.Less(t,
		strings.Index(private, "127.0.0.1/32     scram-sha-256"),
		strings.Index(private, "0.0.0.0/0        reject"),
		"managed private mode must allow PgBouncer/local TCP before its catch-all reject",
	)
	require.Contains(t, private, original)
	idempotent, err := replaceRemoteHBA(private, NetworkPrivate)
	require.NoError(t, err)
	require.Equal(t, private, idempotent, "apply must be idempotent")

	public, err := replaceRemoteHBA(private, NetworkPublic)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(public, remoteHBABegin))
	require.Contains(t, public, "0.0.0.0/0")
	require.NotContains(t, public, "10.0.0.0/8")
	require.Contains(t, public, "host    all    all    0.0.0.0/0        scram-sha-256")
	require.Contains(t, public, "host    replication    all    0.0.0.0/0        reject")

	local, err := replaceRemoteHBA(public, NetworkLocal)
	require.NoError(t, err)
	require.Equal(t, original, local)
}

func TestReplaceRemoteHBANormalizesDuplicateCompleteBlocks(t *testing.T) {
	original := "local all all peer\n"
	duplicated := remoteHBABlock(NetworkPrivate) + "\n" + remoteHBABlock(NetworkPublic) + "\n" + original
	updated, err := replaceRemoteHBA(duplicated, NetworkPrivate)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(updated, remoteHBABegin))
	require.Equal(t, NetworkPrivate, detectNetworkMode("*", updated))
	local, err := replaceRemoteHBA(updated, NetworkLocal)
	require.NoError(t, err)
	require.Equal(t, original, local)
}

func TestReplaceRemoteHBARefusesMalformedMarkers(t *testing.T) {
	for name, hba := range map[string]string{
		"missing end":  remoteHBABegin + "\nhost all all 0.0.0.0/0 reject\n",
		"orphan end":   remoteHBAEnd + "\nlocal all all peer\n",
		"nested begin": remoteHBABegin + "\n" + remoteHBABegin + "\n" + remoteHBAEnd + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := replaceRemoteHBA(hba, NetworkLocal)
			require.Error(t, err)
			require.Equal(t, core.CodeConflict, core.CodeOf(err))
			require.Equal(t, NetworkCustom, detectNetworkMode("*", hba))
		})
	}
}

func networkManager(t *testing.T, hbaErrors string) (*Manager, *exec.FakeRunner, string, string) {
	t.Helper()
	dir := t.TempDir()
	hbaPath := filepath.Join(dir, "pg_hba.conf")
	original := "local all all peer\nhost all all 127.0.0.1/32 scram-sha-256\n"
	require.NoError(t, os.WriteFile(hbaPath, []byte(original), 0o640))
	r := exec.NewFakeRunner()
	r.On("hba_file", exec.FakeResponse{Stdout: hbaPath + "\n"})
	r.On("listen_addresses", exec.FakeResponse{Stdout: "*\n"})
	r.On("data_directory", exec.FakeResponse{Stdout: dir + "\n"})
	r.On("postgresql.auto.conf", exec.FakeResponse{Stdout: "# previous\n"})
	r.On("pg_hba_file_rules", exec.FakeResponse{Stdout: hbaErrors + "\n"})
	return newManager(r), r, hbaPath, original
}

func TestConfigureNetworkBacksUpRestartsAndVerifies(t *testing.T) {
	m, r, hbaPath, original := networkManager(t, "0")
	result, err := m.ConfigureNetwork(context.Background(), "private")
	require.NoError(t, err)
	require.True(t, result.Changed)
	require.True(t, result.Restarted)
	backup, err := os.ReadFile(hbaPath + ".indiepg.bak")
	require.NoError(t, err)
	require.Equal(t, original, string(backup))
	applied, err := os.ReadFile(hbaPath)
	require.NoError(t, err)
	require.Contains(t, string(applied), "# mode: private")
	require.True(t, psqlIssued(r.Calls(), "pg_hba_file_rules"), "apply must verify HBA parsing")
	require.Equal(t, 1, restartCount(r.Calls()))
}

func TestConfigureNetworkRollsBackWhenHBAValidationFails(t *testing.T) {
	m, r, hbaPath, original := networkManager(t, "1")
	_, err := m.ConfigureNetwork(context.Background(), "private")
	require.Error(t, err)
	require.Equal(t, core.CodeSafety, core.CodeOf(err))
	restored, readErr := os.ReadFile(hbaPath)
	require.NoError(t, readErr)
	require.Equal(t, original, string(restored))
	require.Equal(t, 2, restartCount(r.Calls()), "failed verification must restart again after restoring last-known-good")
	require.True(t, callNamed(r.Calls(), "tee"), "rollback must restore postgresql.auto.conf")
}

func TestConfigureNetworkRestoresBothFilesBeforeRollbackRestart(t *testing.T) {
	m, base, hbaPath, original := networkManager(t, "0")
	runner := &inspectRestartRunner{base: base, hbaPath: hbaPath}
	m.runner = runner

	_, err := m.ConfigureNetwork(context.Background(), "private")
	require.Error(t, err)
	require.Equal(t, core.CodeSafety, core.CodeOf(err))
	require.Equal(t, 2, runner.restarts)
	require.Equal(t, original, runner.secondRestartHBA,
		"the old HBA must be restored before attempting the rollback restart")
	restored, readErr := os.ReadFile(hbaPath)
	require.NoError(t, readErr)
	require.Equal(t, original, string(restored))
}

func TestConfigureNetworkMalformedManagedBlockFailsBeforeIO(t *testing.T) {
	m, r, hbaPath, _ := networkManager(t, "0")
	malformed := remoteHBABegin + "\nhost all all 0.0.0.0/0 reject\n"
	require.NoError(t, os.WriteFile(hbaPath, []byte(malformed), 0o640))

	_, err := m.ConfigureNetwork(context.Background(), "local")
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.False(t, psqlIssued(r.Calls(), "ALTER SYSTEM"))
	require.Equal(t, 0, restartCount(r.Calls()))
	_, statErr := os.Stat(hbaPath + ".indiepg.bak")
	require.True(t, os.IsNotExist(statErr))
}

func TestConfigureNetworkDoesNotCallInvalidHBAUpToDate(t *testing.T) {
	m, r, hbaPath, _ := networkManager(t, "1")
	require.NoError(t, os.WriteFile(hbaPath, []byte(remoteHBABlock(NetworkPrivate)), 0o640))

	_, err := m.ConfigureNetwork(context.Background(), "private")
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Equal(t, 0, restartCount(r.Calls()))
}

func TestNetworkStatusReportsHBAParseErrorsAsCustom(t *testing.T) {
	m, _, hbaPath, _ := networkManager(t, "2")
	require.NoError(t, os.WriteFile(hbaPath, []byte(remoteHBABlock(NetworkPrivate)), 0o640))
	status, err := m.NetworkStatus(context.Background())
	require.NoError(t, err)
	require.Equal(t, NetworkCustom, status.Mode)
}

func callNamed(calls []exec.RunSpec, name string) bool {
	for _, call := range calls {
		if call.Name == name {
			return true
		}
	}
	return false
}

func TestDetectNetworkMode(t *testing.T) {
	require.Equal(t, NetworkLocal, detectNetworkMode("localhost", "local all all peer\n"))
	require.Equal(t, NetworkLocal, detectNetworkMode("", "local all all peer\n"))
	require.Equal(t, NetworkLocal, detectNetworkMode(" ::1, 127.0.0.1 ", "local all all peer\n"))
	require.Equal(t, NetworkPrivate, detectNetworkMode("*", remoteHBABlock(NetworkPrivate)))
	require.Equal(t, NetworkPublic, detectNetworkMode("*", remoteHBABlock(NetworkPublic)))
	drifted := strings.Replace(remoteHBABlock(NetworkPrivate), "host    all    all    127.0.0.1/32     scram-sha-256\n", "", 1)
	require.Equal(t, NetworkCustom, detectNetworkMode("*", drifted), "comments alone must not hide a missing loopback rule")
	require.Equal(t, NetworkCustom, detectNetworkMode("*", remoteHBABlock(NetworkPrivate)+remoteHBABlock(NetworkPrivate)))
	require.Equal(t, NetworkCustom, detectNetworkMode("*", "host all all 203.0.113.0/24 scram-sha-256\n"))
}

// A network apply whose caller gives up mid-restart must still finish: a
// successful restart is verified and kept (not rolled back on the spent
// context), and a failed one is rolled back on a fresh context.
func TestConfigureNetworkSurvivesCallerCancelDuringRestart(t *testing.T) {
	t.Run("restart succeeds", func(t *testing.T) {
		m, base, hbaPath, _ := networkManager(t, "0")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &ctxStrictRunner{FakeRunner: base, onFirstRestart: cancel}
		m.runner = r

		result, err := m.ConfigureNetwork(ctx, "private")
		require.NoError(t, err)
		require.True(t, result.Restarted)
		require.Equal(t, 1, r.restarts, "a good change must not be rolled back because the caller left")
		applied, readErr := os.ReadFile(hbaPath)
		require.NoError(t, readErr)
		require.Contains(t, string(applied), "# mode: private")
	})

	t.Run("restart fails", func(t *testing.T) {
		m, base, hbaPath, original := networkManager(t, "0")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &ctxStrictRunner{FakeRunner: base, onFirstRestart: cancel, failFirstRestart: true}
		m.runner = r

		_, err := m.ConfigureNetwork(ctx, "private")
		require.Equal(t, core.CodeSafety, core.CodeOf(err), "the rollback must complete on a fresh context")
		require.Equal(t, 2, r.restarts)
		restored, readErr := os.ReadFile(hbaPath)
		require.NoError(t, readErr)
		require.Equal(t, original, string(restored))
	})
}
