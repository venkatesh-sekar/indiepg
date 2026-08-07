package pg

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

func TestReplaceRemoteHBA(t *testing.T) {
	original := "local all all peer\nhost all all 127.0.0.1/32 scram-sha-256\n"
	private := replaceRemoteHBA(original, NetworkPrivate)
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
	require.Equal(t, private, replaceRemoteHBA(private, NetworkPrivate), "apply must be idempotent")

	public := replaceRemoteHBA(private, NetworkPublic)
	require.Equal(t, 1, strings.Count(public, remoteHBABegin))
	require.Contains(t, public, "0.0.0.0/0")
	require.NotContains(t, public, "10.0.0.0/8")
	require.Contains(t, public, "host    all    all    0.0.0.0/0        scram-sha-256")
	require.Contains(t, public, "host    replication    all    0.0.0.0/0        reject")

	local := replaceRemoteHBA(public, NetworkLocal)
	require.Equal(t, original, local)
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
	require.Equal(t, NetworkLocal, detectNetworkMode(" ::1, 127.0.0.1 ", "local all all peer\n"))
	require.Equal(t, NetworkPrivate, detectNetworkMode("*", remoteHBABlock(NetworkPrivate)))
	require.Equal(t, NetworkPublic, detectNetworkMode("*", remoteHBABlock(NetworkPublic)))
	require.Equal(t, NetworkCustom, detectNetworkMode("*", "host all all 203.0.113.0/24 scram-sha-256\n"))
}
