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

func TestVersionCatalog(t *testing.T) {
	require.Equal(t, 17, DefaultMajor())
	require.True(t, IsSupported(16))
	require.False(t, IsSupported(14))

	newer := MajorsNewerThan(16)
	require.Len(t, newer, 1)
	require.Equal(t, 17, newer[0].Major)
	require.True(t, newer[0].Default)

	require.Empty(t, MajorsNewerThan(17))
}

func TestParseAptPolicy(t *testing.T) {
	out := `postgresql-16:
  Installed: 16.2-1.pgdg120+2
  Candidate: 16.4-1.pgdg120+1
  Version table:
 *** 16.2-1.pgdg120+2 100`
	installed, candidate := parseAptPolicy(out)
	require.Equal(t, "16.2-1.pgdg120+2", installed)
	require.Equal(t, "16.4-1.pgdg120+1", candidate)
	require.Equal(t, "16.4", upstreamVersion(candidate))
}

func TestMinorUpdateAvailableUsesDebianVersionOrdering(t *testing.T) {
	runner := exec.NewFakeRunner()
	runner.On("apt-cache policy postgresql-16", exec.FakeResponse{Stdout: `Installed: 16.4-1.pgdg120+2
Candidate: 16.3-1.pgdg120+3`})
	runner.On("dpkg --compare-versions", exec.FakeResponse{ExitCode: 1, Err: errors.New("comparison is false")})
	m := New(Options{Runner: runner})

	available, target, err := m.MinorUpdateAvailable(context.Background(), 16)
	require.NoError(t, err)
	require.False(t, available, "an older pinned candidate is not an update")
	require.Empty(t, target)

	runner.On("apt-cache policy postgresql-16", exec.FakeResponse{Stdout: `Installed: 1:16.4-1.pgdg120+2
Candidate: 1:16.4-1.pgdg120+3`})
	runner.On("dpkg --compare-versions", exec.FakeResponse{})
	available, target, err = m.MinorUpdateAvailable(context.Background(), 16)
	require.NoError(t, err)
	require.True(t, available, "a newer Debian revision still carries fixes")
	require.Equal(t, "16.4", target)
}

func TestResolveInstallMajorRejectsUnsupported(t *testing.T) {
	m := New(Options{PGMajor: 999})
	_, err := m.resolveInstallMajor()
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

func TestUpgradeClusterPinsRequestedTarget(t *testing.T) {
	runner := exec.NewFakeRunner()
	runner.On("pg_lsclusters --no-header", exec.FakeResponse{Stdout: "16 main 5433 down postgres /var/lib/postgresql/16/main /var/log/postgresql/old.log\n17 main 5432 online postgres /var/lib/postgresql/17/main /var/log/postgresql/new.log\n"})
	m := New(Options{Runner: runner})

	got, err := m.UpgradeCluster(context.Background(), 16, 17)
	require.NoError(t, err)
	require.Equal(t, "5433", got.OldPort)
	require.Equal(t, "/var/lib/postgresql/16/main", got.OldDataDir)

	var command string
	for _, call := range runner.Calls() {
		if call.Name == "pg_upgradecluster" {
			command = call.Name + " " + strings.Join(call.Args, " ")
		}
	}
	require.Equal(t, "pg_upgradecluster --method=upgrade -v 17 16 main", command)
}

func TestRollbackRejectsUnexpectedClusterStateBeforeChangingFiles(t *testing.T) {
	runner := exec.NewFakeRunner()
	runner.On("pg_lsclusters --no-header", exec.FakeResponse{Stdout: "16 main 5433 online postgres /var/lib/postgresql/16/main old.log\n17 main 5432 online postgres /var/lib/postgresql/17/main new.log\n"})
	m := New(Options{Runner: runner})

	_, err := m.RollbackUpgrade(context.Background(), 16, 17, "5433")
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Len(t, runner.Calls(), 1, "validation must happen before stop or config writes")
}

// rollbackFiles gives RollbackUpgrade both clusters' configurations to work on.
func rollbackFiles(t *testing.T) (portOf func(major int) string) {
	t.Helper()
	root := clusterConfRoot
	clusterConfRoot = t.TempDir()
	t.Cleanup(func() { clusterConfRoot = root })
	for major, port := range map[int]string{16: "5433", 17: "5432"} {
		require.NoError(t, os.MkdirAll(filepath.Dir(clusterConfPath(major)), 0o755))
		require.NoError(t, os.WriteFile(clusterConfPath(major), []byte("port = "+port+"\n"), 0o644))
	}
	return func(major int) string {
		data, err := os.ReadFile(clusterConfPath(major))
		require.NoError(t, err)
		return strings.TrimSpace(string(data))
	}
}

// A new cluster that does not run is the case a rollback is for, and a lost record
// of the parked port must not stand in the way.
func TestRollbackWorksWithTheNewClusterDownOrThePortUnrecorded(t *testing.T) {
	for name, tc := range map[string]struct{ status, port string }{
		"running":       {"online", "5433"},
		"down":          {"down", "5433"},
		"port not kept": {"online", ""},
	} {
		t.Run(name, func(t *testing.T) {
			portOf := rollbackFiles(t)
			runner := exec.NewFakeRunner()
			runner.On("pg_lsclusters --no-header", exec.FakeResponse{Stdout: "16 main 5433 down postgres /var/lib/postgresql/16/main old.log\n17 main 5432 " + tc.status + " postgres /var/lib/postgresql/17/main new.log\n"})
			runner.On("pg_ctlcluster 16 main start", exec.FakeResponse{})
			if tc.status == "online" {
				runner.On("pg_ctlcluster 17 main stop --force", exec.FakeResponse{})
			} else {
				runner.On("pg_ctlcluster 17 main stop --force", exec.FakeResponse{Err: errors.New("the cluster is not running")})
			}
			_, err := New(Options{Runner: runner}).RollbackUpgrade(context.Background(), 16, 17, tc.port)
			require.NoError(t, err)
			require.Equal(t, "port = 5432", portOf(16))
			require.Equal(t, "port = 5433", portOf(17))
		})
	}
}

func TestRollbackRefusesClustersItCannotTellApart(t *testing.T) {
	for name, clusters := range map[string]string{
		"new cluster off the live port": "16 main 5433 down postgres /a old.log\n17 main 5434 online postgres /b new.log\n",
		"unknown state":                 "16 main 5433 down postgres /a old.log\n17 main 5432 online,recovery postgres /b new.log\n",
	} {
		t.Run(name, func(t *testing.T) {
			portOf := rollbackFiles(t)
			runner := exec.NewFakeRunner()
			runner.On("pg_lsclusters --no-header", exec.FakeResponse{Stdout: clusters})
			_, err := New(Options{Runner: runner}).RollbackUpgrade(context.Background(), 16, 17, "")
			require.Error(t, err)
			require.Len(t, runner.Calls(), 1)
			require.Equal(t, "port = 5433", portOf(16))
		})
	}
}

// flakyClusters fails the first reads of the cluster list.
type flakyClusters struct {
	*exec.FakeRunner
	failures int
}

func (r *flakyClusters) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if spec.Name == "pg_lsclusters" && r.failures > 0 {
		r.failures--
		return exec.RunResult{}, errors.New("try again")
	}
	return r.FakeRunner.Run(ctx, spec)
}

// The parked port is what a rollback needs, so one failed read after a finished
// upgrade does not lose it.
func TestUpgradeClusterReadsTheParkedPortAgain(t *testing.T) {
	pause := clusterReadPause
	clusterReadPause = 0
	t.Cleanup(func() { clusterReadPause = pause })
	list := exec.FakeResponse{Stdout: "16 main 5433 down postgres /var/lib/postgresql/16/main old.log\n17 main 5432 online postgres /var/lib/postgresql/17/main new.log\n"}
	got, err := New(Options{Runner: &flakyClusters{exec.NewFakeRunner().On("pg_lsclusters --no-header", list), 2}}).
		UpgradeCluster(context.Background(), 16, 17)
	require.NoError(t, err)
	require.Equal(t, "5433", got.OldPort)

	_, err = New(Options{Runner: &flakyClusters{exec.NewFakeRunner().On("pg_lsclusters --no-header", list), clusterReadTries}}).
		UpgradeCluster(context.Background(), 16, 17)
	require.Error(t, err)
}

// Stop and start act on the cluster of the live port, also while a parked one of a
// newer major is around and neither runs.
func TestClusterControlUsesTheClusterOnTheLivePort(t *testing.T) {
	for name, tc := range map[string]struct {
		clusters string
		want     int
	}{
		"rolled back, running":    {"16 main 5432 online postgres /a l\n17 main 5433 down postgres /b l\n", 16},
		"rolled back, both down":  {"16 main 5432 down postgres /a l\n17 main 5433 down postgres /b l\n", 16},
		"parked one running":      {"16 main 5432 down postgres /a l\n17 main 5433 online postgres /b l\n", 16},
		"upgraded, both down":     {"16 main 5433 down postgres /a l\n17 main 5432 down postgres /b l\n", 17},
		"another port":            {"16 main 5500 online postgres /a l\n17 main 5501 down postgres /b l\n", 16},
		"another port, both down": {"16 main 5500 down postgres /a l\n17 main 5501 down postgres /b l\n", 17},
	} {
		t.Run(name, func(t *testing.T) {
			runner := exec.NewFakeRunner().On("pg_lsclusters --no-header", exec.FakeResponse{Stdout: tc.clusters})
			got, err := New(Options{Runner: runner}).clusterMainMajor(context.Background())
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestParseOSReleaseCodename(t *testing.T) {
	debian := `PRETTY_NAME="Debian GNU/Linux 12 (bookworm)"
VERSION_CODENAME=bookworm
ID=debian`
	require.Equal(t, "bookworm", parseOSReleaseCodename(debian))

	ubuntu := `ID=ubuntu
UBUNTU_CODENAME=jammy`
	require.Equal(t, "jammy", parseOSReleaseCodename(ubuntu))

	require.Equal(t, "", parseOSReleaseCodename("ID=weird\n"))
}

func TestRequiredExtensionPackage(t *testing.T) {
	pkg, templated := requiredExtensionPackage("vector", 17)
	require.Equal(t, "postgresql-17-pgvector", pkg)
	require.True(t, templated)

	// contrib modules ship bundled inside postgresql-17; there is no installable
	// postgresql-17-contrib, so a contrib-family extension resolves to the server
	// package (and templated=false means the caller skips a redundant install).
	pkg, templated = requiredExtensionPackage("pg_stat_statements", 17)
	require.Equal(t, "postgresql-17", pkg)
	require.False(t, templated)

	pkg, templated = requiredExtensionPackage("some_unknown_ext", 17)
	require.Equal(t, "", pkg)
	require.False(t, templated)
}

func TestCheckSetHasFail(t *testing.T) {
	cs := CheckSet{
		pass("a", "A", "ok"),
		warn("b", "B", "careful", "hint"),
	}
	require.False(t, cs.HasFail())

	cs = append(cs, fail("c", "C", "blocked", "fix it"))
	require.True(t, cs.HasFail())
}

// memStateStore is an in-memory pg.StateStore for the round-trip test. A missing
// key returns a CodeNotFound error, matching the *store.Store contract.
type memStateStore struct{ m map[string]string }

func (s *memStateStore) GetConfig(_ context.Context, key string) (string, error) {
	if s.m == nil {
		s.m = map[string]string{}
	}
	v, ok := s.m[key]
	if !ok {
		return "", core.NotFoundError("config key %q not set", key)
	}
	return v, nil
}

func (s *memStateStore) SetConfig(_ context.Context, key, value string) error {
	if s.m == nil {
		s.m = map[string]string{}
	}
	s.m[key] = value
	return nil
}

func (s *memStateStore) DeleteConfig(_ context.Context, key string) error {
	delete(s.m, key)
	return nil
}

func TestUpgradeStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	us := NewUpgradeStore(&memStateStore{})

	// A fresh store yields a zero (non-nil) state with no pending finalization.
	st, err := us.Load(ctx)
	require.NoError(t, err)
	require.NotNil(t, st)
	require.Nil(t, st.Pending)

	// Mutate to record a pending finalization and an operation, then reload it.
	_, err = us.Mutate(ctx, func(st *UpgradeState) {
		st.Pending = &PendingFinalization{FromMajor: 16, ToMajor: 17, ReclaimableBytes: 1234}
		st.OldClusterPort = "5433"
		st.Operation = &OperationState{Kind: OpMajor, Status: OpStatusSuccess, TargetMajor: 17}
	})
	require.NoError(t, err)

	got, err := us.Load(ctx)
	require.NoError(t, err)
	require.NotNil(t, got.Pending)
	require.Equal(t, 16, got.Pending.FromMajor)
	require.Equal(t, 17, got.Pending.ToMajor)
	require.Equal(t, int64(1234), got.Pending.ReclaimableBytes)
	require.Equal(t, "5433", got.OldClusterPort)
	require.NotNil(t, got.Operation)
	require.Equal(t, OpMajor, got.Operation.Kind)
}

// A minor upgrade must move the server's client (pg_dump/psql under
// /usr/lib/postgresql/<major>/bin) and libpq5 with it. Upgrading only
// postgresql-<major> left postgresql-client-<major> on the old minor, and
// pg_upgradecluster then refused it ("incorrect version: found 17.11, expected
// 17.10").
func TestMinorUpgradeUpgradesClientWithServer(t *testing.T) {
	runner := exec.NewFakeRunner()
	// The last matching responder wins, so the more specific _num goes last.
	runner.On("SHOW server_version", exec.FakeResponse{Stdout: "17.11\n"})
	runner.On("SHOW server_version_num", exec.FakeResponse{Stdout: "170010\n"})
	m := newManager(runner)

	res, err := m.MinorUpgrade(context.Background())
	require.NoError(t, err)

	var upgrade string
	for _, c := range runner.Calls() {
		if j := joinedCall(c); strings.Contains(j, "--only-upgrade") {
			upgrade = j
		}
	}
	require.Equal(t, "apt-get install --only-upgrade -y postgresql-17 postgresql-client-17 libpq5", upgrade)
	require.Contains(t, strings.Join(res.Statements, "\n"), "postgresql-client-17")
}

// The major-upgrade preflight installs the target's client explicitly so it
// lands on the same minor as the target server (pg_upgradecluster runs the
// target's pg_dump and refuses a mismatch).
func TestMajorUpgradePreflightInstallsMatchingClient(t *testing.T) {
	runner := exec.NewFakeRunner()
	m := newManager(runner)

	_, _ = m.MajorUpgradePreflight(context.Background(), 17, 18)

	var sawInstall bool
	for _, c := range runner.Calls() {
		if joinedCall(c) == "apt-get install -y postgresql-18 postgresql-client-18" {
			sawInstall = true
		}
	}
	require.True(t, sawInstall, "the target server and its matching client must be installed together")
}
