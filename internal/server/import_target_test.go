package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbadmin"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// importRequests names the target of every request that admits an import into one
// database. Starting a drop-off is covered by its creation and by claimImport.
var importRequests = []struct{ name, path, before, after string }{
	{"single database", "/api/migrate/single-db",
		`{"source":{"host":"db.example.com","port":"5432","user":"app","database":"appdb"},"target_database":"`, `"}`},
	{"session", "/api/migrate/sessions", `{"database":"`, `"}`},
	{"drop-off link", "/api/migrate/drops", `{"target_database":"`, `"}`},
}

func TestImportsKeepOutOfSystemDatabases(t *testing.T) {
	for _, imp := range importRequests {
		for _, target := range []string{"postgres", "template0", "template1", "blueprint", "indiepg_replaced_0123456789abcdef", "indiepg_deleting_0123456789abcdef"} {
			t.Run(imp.name+"/"+target, func(t *testing.T) {
				srv, st, engine := newImportServer(t)
				withSessionService(t, srv)
				srv.drops = newFakeServerDrop()
				srv.describeDatabase = func(_ context.Context, name string) (pg.DatabaseIdentity, error) {
					return pg.DatabaseIdentity{OID: 16400, Template: name == "blueprint"}, nil
				}
				token := login(t, srv, testPassword)

				rec := authedRequest(t, srv, http.MethodPost, imp.path, token, json.RawMessage(imp.before+target+imp.after))
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), "cannot be the target of an import")
				requireNoImports(t, st)
				require.Empty(t, engine.asked())
			})
		}
	}
}

func requireNoImports(t *testing.T, st *store.Store) {
	t.Helper()
	imports, err := st.ListMigrations(t.Context(), 10)
	require.NoError(t, err)
	require.Empty(t, imports)
	drops, err := st.ListActiveDropoffs(t.Context(), time.Now(), 10)
	require.NoError(t, err)
	require.Empty(t, drops)
}

// The target may change, or Postgres may be back, between the request and the
// moment the import begins to write.
func TestImportWorkersCheckTheTargetAgain(t *testing.T) {
	for _, imp := range trustedImports {
		if imp.auditAction == "migrate_cluster" {
			continue
		}
		for name, later := range map[string]struct {
			db  pg.DatabaseIdentity
			err error
		}{
			"a template by now": {db: pg.DatabaseIdentity{OID: 16400, Template: true}},
			"no answer":         {err: core.ExecError("no answer")},
		} {
			t.Run(imp.name+"/"+name, func(t *testing.T) {
				srv, st, engine := newImportServer(t)
				recorded := func() bool {
					rows, err := st.ListMigrations(context.Background(), 1)
					return err == nil && len(rows) == 1
				}
				srv.describeDatabase = func(context.Context, string) (pg.DatabaseIdentity, error) {
					if recorded() {
						return later.db, later.err
					}
					return pg.DatabaseIdentity{}, nil
				}
				token := login(t, srv, testPassword)
				id := imp.start(t, srv, token, "")
				m := failedImport(t, st, id)
				require.Contains(t, m.Error, `database "appdb"`)
				require.Empty(t, engine.asked(), "the dump must not get as far as its check")
			})
		}
	}
}

func failedImport(t *testing.T, st *store.Store, id int64) store.MigrationRecord {
	t.Helper()
	var last store.MigrationRecord
	require.Eventually(t, func() bool {
		m, err := st.GetMigration(t.Context(), id)
		if err != nil || m.Status != string(migrate.StatusFailed) {
			return false
		}
		last = *m
		return true
	}, 15*time.Second, 20*time.Millisecond)
	return last
}

// An upload that is replaced after Start is not the one the operator started.
func TestDropoffImportsTheUploadThatWasStarted(t *testing.T) {
	srv, st, engine := newImportServer(t)
	token := login(t, srv, testPassword)
	looks := 0
	srv.describeDatabase = func(context.Context, string) (pg.DatabaseIdentity, error) {
		looks++ // first when the link is made, then once Start has seen the upload
		if drops, ok := srv.drops.(*fakeServerDrop); ok && looks == 2 {
			drops.mu.Lock()
			defer drops.mu.Unlock()
			for key, object := range drops.objects {
				another := bytes.Repeat([]byte("x"), len(object))
				if json.Valid(object) {
					another = []byte(`{"schema_version":1,"source_db":"appdb","pg_version":"17.2","sha256":"` +
						sha256Of(bytes.Repeat([]byte("x"), 10)) + `","byte_size":10,"tables":[]}`)
				}
				drops.objects[key] = another
			}
		}
		return pg.DatabaseIdentity{}, nil
	}
	id := trustedImports[3].start(t, srv, token, `,"trusted_source":true`)
	require.Contains(t, failedImport(t, st, id).Error, "checksum")
	require.Empty(t, engine.asked(), "the trust given to the first upload must not reach the second")
}

type droppingEngine struct {
	migrate.PgEngine
	dropped  []string
	dropTime time.Duration
	open     bool
}

func (e *droppingEngine) DatabaseIdentity(context.Context, migrate.ConnInfo, string) (migrate.DBIdentity, error) {
	return migrate.DBIdentity{Exists: true, OID: 16401, Valid: true, Open: e.open}, nil
}

func (e *droppingEngine) DropExact(ctx context.Context, _ migrate.ConnInfo, name string, _ uint32) error {
	e.dropTime = timeLeft(ctx)
	e.dropped = append(e.dropped, name)
	return nil
}

// After a restart only the very database that the interrupted import created is
// cleaned up, never one that merely has its name.
func TestStartupDropsOnlyWhatTheImportCreated(t *testing.T) {
	const oid = 16401
	tests := map[string]struct {
		noted   uint32
		now     pg.DatabaseIdentity
		err     error
		open    bool
		dropped bool
		note    string
	}{
		"open to its logins":       {noted: oid, now: pg.DatabaseIdentity{OID: oid}, open: true, note: "can be used by its logins"},
		"the same database":        {noted: oid, now: pg.DatabaseIdentity{OID: oid}, dropped: true},
		"already gone":             {noted: oid, dropped: true},
		"created again since":      {noted: oid, now: pg.DatabaseIdentity{OID: oid + 1}, note: "was created after the import began"},
		"noted by an old release":  {noted: 1, now: pg.DatabaseIdentity{OID: oid}, note: "nothing proves that this import created it"},
		"Postgres does not answer": {noted: oid, err: core.ExecError("no answer"), note: "it is not known"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			srv, st, _ := newImportServer(t)
			engine := &droppingEngine{open: tc.open}
			srv.migrateEngine = engine
			srv.describeDatabase = func(context.Context, string) (pg.DatabaseIdentity, error) { return tc.now, tc.err }
			_, err := st.InsertDropoff(t.Context(), store.DropoffRecord{Code: "BROKEN", TargetDatabase: "appdb",
				DumpKey: "d", MetaKey: "m", Status: "uploaded", ExpiresAt: time.Now().Add(time.Hour)})
			require.NoError(t, err)
			won, err := st.ClaimDropoffForImport(t.Context(), "BROKEN")
			require.NoError(t, err)
			require.True(t, won)
			require.NoError(t, st.MarkDropoffTargetCreated(t.Context(), "BROKEN", tc.noted))

			srv.reconcileInterruptedDropoffs(t.Context())

			require.Equal(t, tc.dropped, len(engine.dropped) == 1, engine.dropped)
			require.Equal(t, tc.dropped, engine.dropTime > startupDropTime, engine.dropTime)
			d, err := st.GetDropoffByCode(t.Context(), "BROKEN")
			require.NoError(t, err)
			require.Equal(t, "failed", d.Status, "it can be tried again")
			require.Contains(t, d.Error, "interrupted by panel restart")
			require.Contains(t, d.Error, tc.note)
		})
	}
}

// Creating or deleting a database waits until no import writes to one of that name.
func TestDatabasesUnderImportAreLeftAlone(t *testing.T) {
	srv, st := newTestServer(t)
	token := login(t, srv, testPassword)
	_, err := st.InsertMigration(t.Context(), store.MigrationRecord{Mode: string(migrate.ModeSingleDB),
		Role: "target", Status: string(migrate.StatusImporting), TargetDatabase: "Orders"})
	require.NoError(t, err)

	for name, call := range map[string]func(database string) (int, string){
		"delete": func(database string) (int, string) {
			rec := authedRequest(t, srv, http.MethodDelete, "/api/databases/"+database, token, map[string]any{"confirm": database, "oid": 16384})
			return rec.Code, rec.Body.String()
		},
		"create": func(database string) (int, string) {
			rec := authedRequest(t, srv, http.MethodPost, "/api/databases", token, map[string]any{"name": database})
			return rec.Code, rec.Body.String()
		},
		"new app": func(database string) (int, string) {
			rec := authedRequest(t, srv, http.MethodPost, "/api/databases/new-app", token, map[string]any{"database": database})
			return rec.Code, rec.Body.String()
		},
	} {
		t.Run(name, func(t *testing.T) {
			code, body := call("Orders")
			require.Equal(t, http.StatusConflict, code, body)
			require.Contains(t, body, `an import into database \"Orders\" is running`)
			_, body = call("Invoices")
			require.NotContains(t, body, "import")
		})
	}
}

// A request that can be read in two ways starts nothing.
func TestRequestsAreUnambiguous(t *testing.T) {
	srv, st, _ := newImportServer(t)
	token := login(t, srv, testPassword)
	const source = `"source":{"host":"db.example.com","port":"5432","user":"app","database":"appdb"}`
	for name, body := range map[string]string{
		"a field twice":             `{` + source + `,"target_database":"appdb","trusted_source":false,"trusted_source":true}`,
		"twice in different case":   `{` + source + `,"target_database":"appdb","trusted_source":false,"Trusted_Source":true}`,
		"twice with a letter alike": `{` + source + `,"target_database":"appdb","trusted_source":false,"tru\u017fted_source":true}`,
		"twice further down":        `{"source":{"host":"a.example.com","host":"b.example.com","port":"5432","user":"app","database":"appdb"},"target_database":"appdb"}`,
		"a second request":          `{` + source + `,"target_database":"appdb"}{"trusted_source":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			// Not authedRequest: it would encode the body again.
			rec := rawRequest(t, srv, http.MethodPost, "/api/migrate/single-db", token, body)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			requireNoImports(t, st)
		})
	}
	rec := rawRequest(t, srv, http.MethodPost, "/api/migrate/cluster", token, `{`+source+`,"overwrite":true,"overwrite":false}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	requireNoImports(t, st)
}

// rawRequest is authedRequest with a body that is sent as it is.
func rawRequest(t *testing.T, srv *Server, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, r)
	return rec
}

type nonEmptyEngine struct{ migrate.PgEngine }

func (nonEmptyEngine) DatabaseNonEmpty(context.Context, migrate.ConnInfo, string) (bool, error) {
	return true, nil
}

// A target that holds tables asks for the Replace option, also when the request
// already carries the typed name.
func TestDropoffIntoANonEmptyDatabaseNeedsReplace(t *testing.T) {
	srv, _, _ := newImportServer(t)
	srv.migrateEngine = nonEmptyEngine{}
	srv.drops = newFakeServerDrop()
	token := login(t, srv, testPassword)
	for _, confirm := range []string{"", "appdb"} {
		rec := authedRequest(t, srv, http.MethodPost, "/api/migrate/drops", token, map[string]any{"target_database": "appdb", "confirm": confirm})
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		var answer apiError
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
		require.Equal(t, core.CodeSafety, answer.Code)
		require.Contains(t, answer.Hint, "enable Replace")
	}
}

func TestDeletedDatabaseSaysWhatItLeavesBehind(t *testing.T) {
	srv, st := newTestServer(t)
	require.Empty(t, srv.deletionResult(t.Context(), "appdb", dbadmin.DeleteData{}).Data)

	require.NoError(t, st.SetConfig(t.Context(), pgbouncer.SettingsConfigKey, `{"databases":["appdb"],"roles":["appdb_app"]}`))
	res := srv.deletionResult(t.Context(), "appdb", dbadmin.DeleteData{LoginsDeleted: []string{"appdb_app"},
		LoginsKept: []dbmodel.KeptLogin{{Name: "reports", Reason: "was not made by indiepg for this database"}, {Name: "appdb_readonly", Reason: "was not chosen"}}})
	require.Equal(t, []string{"appdb_app"}, res.Data["logins_deleted"])
	require.Equal(t, []string{"reports", "appdb_readonly"}, res.Data["logins_kept"])
	require.Contains(t, res.Data["warning"], "reports (was not made by indiepg for this database), appdb_readonly (was not chosen)")
	require.Contains(t, res.Data["warning"], `still list "appdb"`)
	require.NotContains(t, srv.deletionResult(t.Context(), "another", dbadmin.DeleteData{}).Data, "warning")
}

// What was done is recorded although the client has gone by then.
func TestAuditSurvivesTheRequest(t *testing.T) {
	srv, st := newTestServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	srv.audit(ctx, "drop_database", "appdb", "success", "database dropped", "")
	require.Equal(t, "appdb", lastAudit(t, st).Target)
}
