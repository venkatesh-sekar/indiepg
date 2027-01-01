package server

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/backup"
	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// A restore stops and replaces the cluster, an upgrade restarts or replaces it:
// whichever comes second is refused.
func TestRestoreAndUpgradeExcludeEachOther(t *testing.T) {
	srv, _ := newTestServer(t)
	setPendingUpgrade(t, srv)
	token := login(t, srv, testPassword)

	release, ok := srv.claimRestoreExclusive()
	require.True(t, ok)
	for path, body := range map[string]map[string]any{
		"/api/pg/upgrade/major/preflight": {"target_major": 17},
		"/api/pg/upgrade/major/start":     {"target_major": 17, "confirm": true},
		"/api/pg/upgrade/finalize":        {"confirm_version": 16},
		"/api/pg/upgrade/rollback":        {"confirm_version": 17},
	} {
		// Some handlers ask Postgres first, and there is none in this test.
		srv.pg = pg.New(pg.Options{Runner: running16(), Config: config.Default()})
		rec := authedRequest(t, srv, http.MethodPost, path, token, body)
		require.Equal(t, http.StatusConflict, rec.Code, "%s: %s", path, rec.Body)
		require.Contains(t, rec.Body.String(), "a backup restore is running", path)
	}
	release()

	require.NoError(t, srv.claimUpgrade())
	rec := authedRequest(t, srv, http.MethodPost, "/api/backups/restore", token, map[string]any{"confirm": "main"})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "an upgrade operation is already in progress")
	require.False(t, srv.restoreInFlight())
	srv.upgradeMu.Unlock()
}

// running16 answers like a machine with a running PostgreSQL 16 whose databases
// cannot be listed.
func running16() *exec.FakeRunner {
	return exec.NewFakeRunner().
		On("SHOW data_directory", exec.FakeResponse{Stdout: "/var/lib/postgresql/16/main\n"}).
		On("current_setting('archive_mode')", exec.FakeResponse{Stdout: "on|pgbackrest --stanza=main archive-push %p|replica|on\n"}).
		On("SHOW port", exec.FakeResponse{Stdout: "5432\n"}).
		On("SHOW server_version", exec.FakeResponse{Stdout: "16.4\n"}).
		On("SHOW server_version_num", exec.FakeResponse{Stdout: "160004\n"}).
		On("SELECT 1", exec.FakeResponse{Stdout: "1\n"}).
		On("pg_database", exec.FakeResponse{ExitCode: 1, Err: core.ExecError("no answer")}). // the list of databases
		On("starts_with(m.mark", exec.FakeResponse{Stdout: "[]\n"})                          // interrupted deletions
}

// A check that breaks off leaves no earlier result behind that would do.
func TestPreflightReplacesTheEarlierResult(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.pg = pg.New(pg.Options{Runner: running16(), Config: config.Default()})
	token := login(t, srv, testPassword)
	require.NoError(t, srv.mutateUpgrade(func(st *pg.UpgradeState) {
		st.LastPreflight = &pg.PreflightMemo{TargetMajor: 17, At: time.Now().UTC()}
	}))
	rec := authedRequest(t, srv, http.MethodPost, "/api/pg/upgrade/major/preflight", token, map[string]any{"target_major": 17})
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "psql failed")
	st, err := srv.upgrades.Load(context.Background())
	require.NoError(t, err)
	require.Nil(t, st.LastPreflight)
}

// The checks are repeated after the backup; what is new then stops the upgrade
// before anything is changed.
func TestUpgradeRepeatsTheChecks(t *testing.T) {
	saw := pg.CheckSet{{Title: "Disk", Status: pg.CheckPass, Message: "enough"}, {Title: "Functions", Status: pg.CheckWarn, Message: "databases: a"}}
	seen := warnings(saw)
	require.NoError(t, nothingNew(saw, seen))
	require.NoError(t, nothingNew(saw[:1], seen), "a warning that is gone is no news")
	for name, now := range map[string]pg.CheckSet{
		"a check fails now":   {{Title: "Disk", Status: pg.CheckFail, Message: "full"}, saw[1]},
		"another database":    {saw[0], {Title: "Functions", Status: pg.CheckWarn, Message: "databases: a, b"}},
		"never shown warning": {saw[0], saw[1], {Title: "Packages", Status: pg.CheckWarn, Message: "broken"}},
	} {
		require.Equal(t, core.CodeConflict, core.CodeOf(nothingNew(now, seen)), name)
	}
	require.Error(t, nothingNew(saw, nil), "the release that ran the preflight did not record warnings")

	requireUpgradeStops(t, running16(), "the checks could not be repeated")
}

// In the new cluster a database whose deletion was interrupted could not get its name
// back any more.
func TestUpgradeFinishesDeletionsFirst(t *testing.T) {
	const aside = `[{"oid":16400,"name":"indiepg_deleting_0123456789abcdef","was":"shop","half":false,"running":[]}]`
	runner := running16().On("starts_with(m.mark", exec.FakeResponse{Stdout: aside}).
		On("--single-transaction", exec.FakeResponse{ExitCode: 1, Err: core.ExecError("no answer")})
	requireUpgradeStops(t, runner, `database "shop" was not deleted, and is called "indiepg_deleting_0123456789abcdef"`)
	require.Contains(t, fmt.Sprint(runner.Calls()), `RENAME TO "shop"`)
}

func requireUpgradeStops(t *testing.T, runner *exec.FakeRunner, why string) {
	t.Helper()
	srv, st := newTestServer(t)
	cfg := config.Default()
	cfg.Stanza = "main"
	srv.backups = backup.New(backup.Options{Runner: exec.NewFakeRunner(), Config: cfg, Store: st, Logger: core.Discard(), ConfDir: t.TempDir(), LocalRepoPath: t.TempDir()})
	srv.pg = pg.New(pg.Options{Runner: runner, Config: config.Default()})
	require.NoError(t, srv.claimUpgrade())
	require.NoError(t, srv.beginUpgradeOp(pg.OpMajor, 16, 17, "starting"))
	srv.runMajorUpgrade(16, 17, nil)
	now, err := srv.upgrades.Load(context.Background())
	require.NoError(t, err)
	require.Contains(t, now.Operation.Error, why)
	for _, call := range runner.Calls() {
		require.NotEqual(t, "pg_upgradecluster", call.Name)
		require.NotContains(t, call.Args, "pg_upgradecluster")
	}
	require.NoError(t, srv.claimUpgrade(), "the server is free again")
	srv.upgradeMu.Unlock()
}
