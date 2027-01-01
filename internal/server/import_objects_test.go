package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

const leftToken = "00000000000000aa"

// leftServer is a panel after a stopped import of "shop", with what the import made on
// record and the databases of dbs on the server.
func leftServer(t *testing.T, dbs map[string]uint32, shut bool, objects ...store.ImportObject) (*Server, *store.Store, *swapEngine, int64) {
	t.Helper()
	srv, st := newTestServer(t)
	runner := exec.NewFakeRunner().On("SHOW port", exec.FakeResponse{Stdout: "5433\n"})
	srv.pg = pg.New(pg.Options{Runner: runner, Config: srv.cfg, Logger: core.Discard()})
	eng := &swapEngine{dbs: dbs, shut: map[string]bool{"shop": shut}}
	srv.migrateEngine = eng
	id := insertSweptMigration(t, st, "failed")
	for _, o := range objects {
		o.MigrationID, o.Token, o.Cluster, o.Source = id, cmp.Or(o.Token, leftToken), "7/1", "system 9"
		require.NoError(t, st.RecordImportObject(t.Context(), o))
	}
	return srv, st, eng, id
}

func leftList(t *testing.T, srv *Server, token string) []leftoverResponse {
	t.Helper()
	rec := authedRequest(t, srv, http.MethodGet, "/api/migrate/leftovers", token, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		Data struct {
			Leftovers []leftoverResponse `json:"leftovers"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return body.Data.Leftovers
}

func TestLeftoverIsShownAndRemovedByID(t *testing.T) {
	srv, st, eng, id := leftServer(t, map[string]uint32{"shop": 7, "blog": 8}, true, store.ImportObject{Kind: "database", Name: "shop", OID: 7})
	token := login(t, srv, testPassword)
	require.Equal(t, []leftoverResponse{{OID: 7, Kind: "database", Database: "shop", MigrationID: id, Target: "shop"}}, leftList(t, srv, token))

	remove := func(oid uint32, confirm string) int {
		return authedRequest(t, srv, http.MethodPost, "/api/migrate/leftovers/remove", token, map[string]any{"oid": oid, "confirm": confirm}).Code
	}
	require.Equal(t, http.StatusNotFound, remove(8, "blog"), "it is not from an import")
	require.Equal(t, http.StatusNotFound, remove(0, ""))
	require.NotEqual(t, http.StatusOK, remove(7, "blog"), "the typed name does not fit")
	require.Empty(t, eng.dropped)

	eng.dbs["shop"] = 9 // removed by hand and made anew
	require.Equal(t, http.StatusNotFound, remove(7, "shop"))
	require.Empty(t, eng.dropped)

	eng.dbs["shop"] = 7
	require.NoError(t, st.RecordImportObject(t.Context(), store.ImportObject{MigrationID: id, Token: leftToken, Kind: "database", Name: "shop", OID: 7, Cluster: "7/1"}))
	require.Equal(t, http.StatusOK, remove(7, "shop"))
	require.Equal(t, []string{"shop"}, eng.dropped)
	require.Empty(t, leftList(t, srv, token))
}

// While its import runs, nothing of it is a leftover.
func TestLeftoversWaitForARunningImport(t *testing.T) {
	srv, st, eng, _ := leftServer(t, map[string]uint32{"shop": 7}, true)
	id := insertSweptMigration(t, st, string(migrate.StatusImporting))
	require.NoError(t, st.RecordImportObject(t.Context(), store.ImportObject{MigrationID: id, Token: leftToken, Kind: "database", Name: "shop", OID: 7, Cluster: "7/1"}))
	require.Empty(t, leftList(t, srv, login(t, srv, testPassword)))
	require.NoError(t, srv.settleStoppedImports(t.Context()))
	require.Empty(t, eng.dropped)
}

// A copy that never got its real name is removed without asking; any other waits for a
// decision.
func TestSettleRemovesOnlyNamelessCopies(t *testing.T) {
	nameless := "indiepg_import_" + leftToken
	srv, _, eng, _ := leftServer(t, map[string]uint32{"shop": 7, nameless: 8}, true,
		store.ImportObject{Kind: "database", Name: "shop", OID: 7}, store.ImportObject{Kind: "database", Name: "blog"})
	eng.shut[nameless] = true
	require.NoError(t, srv.settleStoppedImports(t.Context()))
	require.Equal(t, []string{nameless}, eng.dropped)
	require.Len(t, leftList(t, srv, login(t, srv, testPassword)), 1)
}

// What stays when its DROP DATABASE runs out of time has a random name too. The previous
// copy is kept until somebody removes it, as the record says. A trial copy is not called
// unfinished: its import may be complete.
func TestSettleAfterADropThatFailed(t *testing.T) {
	previous, trial := "indiepg_import_"+leftToken, "indiepg_import_fedcba9876543210"
	srv, _, eng, _ := leftServer(t, map[string]uint32{"shop": 7, previous: 8, trial: 9}, true,
		store.ImportObject{Kind: migrate.MadeOriginal, Name: "shop", OID: 8}, store.ImportObject{Kind: migrate.MadeDatabase, Token: "fedcba9876543210", Name: trial, OID: 9})
	eng.shut[previous], eng.shut[trial] = true, true
	token := login(t, srv, testPassword)
	kinds := map[string]string{}
	for _, l := range leftList(t, srv, token) {
		kinds[l.Database] = l.Kind
	}
	require.Equal(t, map[string]string{previous: "original", trial: "check"}, kinds)
	require.NoError(t, srv.settleStoppedImports(t.Context()))
	require.Equal(t, []string{trial}, eng.dropped)
	require.Len(t, leftList(t, srv, token), 1)
}

// A copy that logins can use is a database like any other: the panel says so once and
// never offers to remove it. The roles of a server import still count as used there.
func TestOpenedCopyLeavesTheList(t *testing.T) {
	for name, withRole := range map[string]bool{"one database": false, "server import": true} {
		t.Run(name, func(t *testing.T) {
			objects := []store.ImportObject{{Kind: "database", Name: "shop", OID: 7}}
			if withRole {
				objects = append(objects, store.ImportObject{Kind: "role", Name: "app", OID: 5})
			}
			srv, st, eng, id := leftServer(t, map[string]uint32{"shop": 7}, false, objects...)
			token := login(t, srv, testPassword)
			for range 2 {
				require.Empty(t, leftList(t, srv, token))
			}
			require.Empty(t, eng.dropped)
			m, err := st.GetMigration(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(m.Error, "is open to its logins"), m.Error)
			require.Contains(t, m.Error, `database "shop" is open to its logins`)
			made, err := st.ListImportObjects(t.Context())
			require.NoError(t, err)
			if !withRole {
				require.Empty(t, made)
				return
			}
			require.Len(t, made, 2)
			require.True(t, made[0].Done, fmt.Sprintf("%+v", made))
		})
	}
}

// The state file can fail between the two steps that close the case of an opened copy. The
// next start must still know that the copy is in use, and not put the original back.
func TestOpenedCopyStaysWhenTheStateFileFails(t *testing.T) {
	previous := migrate.ReplacedName("shop")
	srv, st, eng, id := leftServer(t, map[string]uint32{"shop": 7, previous: 8}, false, store.ImportObject{Kind: migrate.MadeDatabase, Name: "shop", OID: 7})
	require.NoError(t, st.BeginMigrationSwap(t.Context(), store.MigrationSwap{MigrationID: id, TargetDatabase: "shop", ReplacedDatabase: previous, OriginalOID: 8}))
	require.NoError(t, st.SetMigrationSwapCreated(t.Context(), id, "shop", 7))
	for _, trigger := range []string{`CREATE TRIGGER fails BEFORE DELETE ON migration_swaps BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`, `DROP TRIGGER fails`} {
		_, err := st.DB().Exec(trigger)
		require.NoError(t, err)
		swaps, err := st.ListMigrationSwaps(t.Context())
		require.NoError(t, err)
		require.Len(t, swaps, 1)
		srv.recoverSwaps(t.Context(), migrate.ConnInfo{Host: "/run/postgresql", Port: "5432"}, swaps)
		require.Empty(t, eng.dropped)
		require.Equal(t, uint32(7), eng.dbs["shop"])
	}
	swaps, err := st.ListMigrationSwaps(t.Context())
	require.NoError(t, err)
	require.Empty(t, swaps)
	made, err := st.ListImportObjects(t.Context())
	require.NoError(t, err)
	require.Len(t, made, 1, "only the original is left to look at")
	require.Equal(t, migrate.MadeOriginal, made[0].Kind)
}

// A database that was here before an import is never offered for removal, but the record
// says once that part of the stopped import can be in it.
func TestStoppedFillingIsNoted(t *testing.T) {
	srv, st, eng, id := leftServer(t, map[string]uint32{"shop": 7}, false, store.ImportObject{Kind: migrate.MadeContents, Name: "shop", OID: 7})
	token := login(t, srv, testPassword)
	for range 2 {
		require.Empty(t, leftList(t, srv, token))
	}
	require.Empty(t, eng.dropped)
	m, err := st.GetMigration(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(m.Error, `"shop" was here before this import and was filled in place`), m.Error)
	made, err := st.ListImportObjects(t.Context())
	require.NoError(t, err)
	require.Empty(t, made)
}

// An app's database can have a name like those of an import, and an import keeps it. So
// only the list tells what is indiepg's own.
func TestDatabaseNamedLikeACopyOfAnImport(t *testing.T) {
	const name = "indiepg_import_fedcba9876543210"
	srv, _, eng, _ := leftServer(t, map[string]uint32{name: 7}, false, store.ImportObject{Kind: migrate.MadeDatabase, Name: name, OID: 7})
	require.NoError(t, srv.settleStoppedImports(t.Context()))
	require.Empty(t, eng.dropped, "it was imported under its real name and is in use")

	srv, _, eng, _ = leftServer(t, map[string]uint32{name: 7}, true, store.ImportObject{Kind: migrate.MadeDatabase, Name: name, OID: 7})
	eng.shut[name] = true
	require.NoError(t, srv.settleStoppedImports(t.Context()))
	require.Empty(t, eng.dropped, "it waits for a decision like any unfinished copy")
	left := leftList(t, srv, login(t, srv, testPassword))
	require.Len(t, left, 1)
	require.Equal(t, migrate.MadeDatabase, left[0].Kind)
}

func TestImportTargetOnRecordOfAnotherImport(t *testing.T) {
	const own = "indiepg_import_" + leftToken
	srv, _, _, _ := leftServer(t, nil, true, store.ImportObject{Kind: migrate.MadeDatabase, Name: "shop", OID: 7})
	oid := uint32(7)
	srv.describeDatabase = func(context.Context, string) (pg.DatabaseIdentity, error) { return pg.DatabaseIdentity{OID: oid}, nil }
	for _, check := range []func(context.Context, string) error{srv.admitImportTarget, srv.confirmImportTarget} {
		oid = 7
		require.ErrorContains(t, check(t.Context(), own), "belongs to another import")
		require.NoError(t, check(t.Context(), "shop"), "a stopped import is repeated into the same name")
		oid = 8
		require.NoError(t, check(t.Context(), own), "an app's own database")
	}
}

// Settling renames and drops databases, so it stays out of the way of whatever stops or
// replaces Postgres, and an update of indiepg stays out of its way.
func TestSettleWaitsForJobsThatStopPostgres(t *testing.T) {
	const nameless = "indiepg_import_" + leftToken
	for name, hold := range map[string]func(*testing.T, *Server) func(){
		"upgrade": func(t *testing.T, s *Server) func() { require.NoError(t, s.claimUpgrade()); return s.upgradeMu.Unlock },
		"restore": func(t *testing.T, s *Server) func() {
			release, ok := s.claimRestoreExclusive()
			require.True(t, ok)
			return release
		},
		"update": func(t *testing.T, s *Server) func() {
			require.NoError(t, os.MkdirAll(filepath.Dir(s.lockPath), 0o700))
			release, err := oplock.Updating(t.Context(), s.lockPath, 0)
			require.NoError(t, err)
			return release
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, eng, _ := leftServer(t, map[string]uint32{nameless: 8}, true, store.ImportObject{Kind: migrate.MadeDatabase, Name: "blog"})
			eng.shut[nameless] = true
			release := hold(t, srv)
			require.NoError(t, srv.settleStoppedImports(t.Context()))
			require.Empty(t, eng.dropped)
			release()
			require.NoError(t, srv.settleStoppedImports(t.Context()))
			require.Equal(t, []string{nameless}, eng.dropped)
		})
	}
}

// Every import into an empty database leaves the empty one behind. The panel removes it
// without a word, and shows it only when that doesn't work for a while.
func TestSettleRemovesAnEmptyOriginal(t *testing.T) {
	const nameless = "indiepg_import_" + leftToken
	srv, st, eng, id := leftServer(t, map[string]uint32{"shop": 7, nameless: 8}, true, store.ImportObject{Kind: migrate.MadeEmpty, Name: "shop", OID: 8})
	eng.shut[nameless] = true
	token := login(t, srv, testPassword)
	require.Empty(t, leftList(t, srv, token))
	_, err := st.DB().ExecContext(t.Context(), `UPDATE import_objects SET created_at = '2026-01-01T00:00:00Z'`)
	require.NoError(t, err)
	require.Equal(t, []leftoverResponse{{OID: 8, Kind: "empty", Database: nameless, MigrationID: id, Target: "shop"}}, leftList(t, srv, token))
	require.NoError(t, srv.settleStoppedImports(t.Context()))
	require.Equal(t, []string{nameless}, eng.dropped)
	require.Empty(t, leftList(t, srv, token))
}

// A version upgrade stops Postgres. It waits for a DROP DATABASE of the panel, and is
// refused when that takes long.
func TestUpgradeWaitsForSettling(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.settling.Store(true)
	time.AfterFunc(300*time.Millisecond, func() { srv.settling.Store(false) })
	require.NoError(t, srv.claimUpgrade())
	srv.upgradeMu.Unlock()
	srv.settling.Store(true)
	require.ErrorContains(t, srv.claimUpgrade(), "no longer needs")
	require.True(t, srv.upgradeMu.TryLock(), "the claim was given back")
}
