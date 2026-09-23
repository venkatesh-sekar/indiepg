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

// legacyTrustBlock is the exact managed block older releases wrote: trust auth
// for both panel roles. Existing installs carry it and must be migrated.
const legacyTrustBlock = "# >>> indiepg managed (socket auth for panel roles) — do not edit >>>\n" +
	"# indiepg connects as these dedicated roles over the local unix socket.\n" +
	"# Trust is scoped to the local socket and to these roles only; the\n" +
	"# read-only role's real boundary is privilege denial, not this rule.\n" +
	"local   all   indiepg_readonly   trust\n" +
	"local   all   indiepg_admin   trust\n" +
	"# <<< indiepg managed <<<\n"

func TestHBAManagedBlock_PeerWithMapNeverTrust(t *testing.T) {
	block := hbaManagedBlock()
	for _, role := range []string{ReadOnlyRole, AdminRole} {
		require.Contains(t, block, "local   all   "+role+"   peer map="+identMapName)
	}
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		require.NotContains(t, line, "trust", "the managed hba block must never emit trust auth")
		require.NotContains(t, line, "host", "the managed hba block is local-socket only")
	}
}

func TestIdentManagedBlock_MapsOnlyRootToPanelRoles(t *testing.T) {
	block := identManagedBlock()
	require.Contains(t, block, identMapName+"   root   "+ReadOnlyRole)
	require.Contains(t, block, identMapName+"   root   "+AdminRole)
	var rules []string
	for _, line := range strings.Split(block, "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			rules = append(rules, line)
		}
	}
	require.Len(t, rules, 2, "exactly the two root→panel-role mappings")
}

func TestInjectHBARules_AddsBlockWhenAbsent(t *testing.T) {
	existing := "local   all   all   peer\nhost    all   all   127.0.0.1/32   scram-sha-256\n"
	updated, changed, err := injectHBARules(existing)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, hbaManagedBlock()+"\n"+existing, updated,
		"managed block must precede the default peer rule (first match wins) and keep operator content")
}

func TestInjectHBARules_EmptyInput(t *testing.T) {
	updated, changed, err := injectHBARules("")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, hbaManagedBlock(), updated)
}

func TestInjectHBARules_Idempotent(t *testing.T) {
	once, changed, err := injectHBARules("local   all   all   peer\n")
	require.NoError(t, err)
	require.True(t, changed)
	twice, changed, err := injectHBARules(once)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, once, twice)
	require.Equal(t, 1, strings.Count(twice, hbaMarkerBegin))
}

func TestInjectHBARules_MigratesLegacyTrustBlockInPlace(t *testing.T) {
	remote := remoteHBABlock(NetworkPrivate)
	tail := "local   all   postgres   peer\nlocal   all   all   peer\n"
	for name, existing := range map[string]string{
		"top":          legacyTrustBlock + "\n" + tail,
		"after remote": remote + "\n" + legacyTrustBlock + "\n" + tail,
	} {
		t.Run(name, func(t *testing.T) {
			updated, changed, err := injectHBARules(existing)
			require.NoError(t, err)
			require.True(t, changed, "a legacy trust block must be rewritten")
			require.NotContains(t, updated, "trust\n")
			require.Equal(t, strings.Replace(existing, legacyTrustBlock, hbaManagedBlock(), 1), updated,
				"the block is replaced in place so it keeps its position relative to other managed blocks")
			again, changed, err := injectHBARules(updated)
			require.NoError(t, err)
			require.False(t, changed)
			require.Equal(t, updated, again)
		})
	}
}

func TestInjectHBARules_NormalizesDuplicateBlocks(t *testing.T) {
	existing := legacyTrustBlock + "local all all peer\n" + legacyTrustBlock
	updated, changed, err := injectHBARules(existing)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, hbaManagedBlock()+"\nlocal all all peer\n", updated)
}

func TestInjectHBARules_RefusesMalformedMarkers(t *testing.T) {
	for name, hba := range map[string]string{
		"missing end":  hbaMarkerBegin + "\nlocal all indiepg_admin trust\nlocal all all peer\n",
		"orphan end":   hbaMarkerEnd + "\nlocal all all peer\n",
		"nested begin": hbaMarkerBegin + "\n" + hbaMarkerBegin + "\n" + hbaMarkerEnd + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := injectHBARules(hba)
			require.Error(t, err)
			require.Equal(t, core.CodeConflict, core.CodeOf(err))
		})
	}
}

func TestInjectIdentMap(t *testing.T) {
	existing := "# MAPNAME SYSTEM-USERNAME PG-USERNAME\n"
	updated, changed, err := injectIdentMap(existing)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, identManagedBlock()+"\n"+existing, updated)

	again, changed, err := injectIdentMap(updated)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, updated, again)

	empty, changed, err := injectIdentMap("")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, identManagedBlock(), empty)

	_, _, err = injectIdentMap(identMarkerBegin + "\nindiepg root indiepg_admin\n")
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
}

// socketAuthManager wires a FakeRunner to real temp pg_hba.conf/pg_ident.conf
// files. verifyOut is what the combined parse-error count query returns.
func socketAuthManager(t *testing.T, hba, ident, verifyOut string) (*Manager, *exec.FakeRunner, string, string) {
	t.Helper()
	dir := t.TempDir()
	hbaPath := filepath.Join(dir, "pg_hba.conf")
	identPath := filepath.Join(dir, "pg_ident.conf")
	require.NoError(t, os.WriteFile(hbaPath, []byte(hba), 0o640))
	require.NoError(t, os.WriteFile(identPath, []byte(ident), 0o640))
	r := exec.NewFakeRunner()
	r.On("SHOW hba_file", exec.FakeResponse{Stdout: hbaPath + "\n"})
	r.On("SHOW ident_file", exec.FakeResponse{Stdout: identPath + "\n"})
	r.On("pg_reload_conf", exec.FakeResponse{})
	r.On("pg_ident_file_mappings", exec.FakeResponse{Stdout: verifyOut + "\n"})
	return newManager(r), r, hbaPath, identPath
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestEnsureSocketAuth_MigratesBacksUpVerifiesAndReloads(t *testing.T) {
	hba := legacyTrustBlock + "\nlocal   all   postgres   peer\n"
	ident := "# MAPNAME SYSTEM-USERNAME PG-USERNAME\n"
	m, r, hbaPath, identPath := socketAuthManager(t, hba, ident, "0")

	changed, err := m.EnsureSocketAuth(context.Background())
	require.NoError(t, err)
	require.True(t, changed)

	gotHBA := readFile(t, hbaPath)
	require.Contains(t, gotHBA, "local   all   "+AdminRole+"   peer map="+identMapName)
	require.NotContains(t, gotHBA, "trust\n")
	require.Contains(t, gotHBA, "local   all   postgres   peer", "the postgres peer rule Provision relies on is kept")
	require.Contains(t, readFile(t, identPath), identMapName+"   root   "+AdminRole)

	require.Equal(t, hba, readFile(t, hbaPath+".indiepg.bak"))
	require.Equal(t, ident, readFile(t, identPath+".indiepg.bak"))
	info, err := os.Stat(hbaPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o640), info.Mode().Perm())

	require.True(t, psqlIssued(r.Calls(), "pg_hba_file_rules"), "must verify HBA parsing")
	require.True(t, psqlIssued(r.Calls(), "pg_ident_file_mappings"), "must verify ident parsing")
	require.Equal(t, 1, countReloads(r.Calls()))

	// Second run: nothing to do, no reload.
	changed, err = m.EnsureSocketAuth(context.Background())
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, 1, countReloads(r.Calls()))
}

func TestEnsureSocketAuth_RollsBackWhenParseVerificationFails(t *testing.T) {
	hba := legacyTrustBlock + "\nlocal   all   all   peer\n"
	ident := ""
	m, r, hbaPath, identPath := socketAuthManager(t, hba, ident, "1")

	changed, err := m.EnsureSocketAuth(context.Background())
	require.Error(t, err)
	require.False(t, changed)
	require.Equal(t, hba, readFile(t, hbaPath), "pg_hba.conf must be restored")
	require.Equal(t, ident, readFile(t, identPath), "pg_ident.conf must be restored")
	require.Zero(t, countReloads(r.Calls()), "a config that fails to parse is never loaded")
}

func TestEnsureSocketAuth_RollsBackWhenReloadFails(t *testing.T) {
	hba := "local   all   all   peer\n"
	ident := ""
	m, r, hbaPath, identPath := socketAuthManager(t, hba, ident, "0")
	r.On("pg_reload_conf", exec.FakeResponse{ExitCode: 2, Err: errors.New("reload failed")})

	_, err := m.EnsureSocketAuth(context.Background())
	require.Error(t, err)
	require.Equal(t, hba, readFile(t, hbaPath))
	require.Equal(t, ident, readFile(t, identPath))
}

func TestEnsureSocketAuth_MalformedMarkersWriteNothing(t *testing.T) {
	hba := hbaMarkerBegin + "\nlocal all all peer\n"
	m, r, hbaPath, identPath := socketAuthManager(t, hba, "", "0")
	_, err := m.EnsureSocketAuth(context.Background())
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Equal(t, hba, readFile(t, hbaPath))
	require.Equal(t, "", readFile(t, identPath))
	require.Zero(t, countReloads(r.Calls()))
}
