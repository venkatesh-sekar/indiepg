package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// trustEngine lets an import run up to its safety check, notes how the check was
// asked for and then stops the import, so no test needs a Postgres.
type trustEngine struct {
	migrate.PgEngine
	mu   sync.Mutex
	seen []bool
}

var errRefusedDump = core.ValidationError("this dump cannot be restored without superuser rights" +
	"\n- event trigger \"audit_ddl\"\n- extension \"dblink\"")

func (e *trustEngine) note(trusted bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seen = append(e.seen, trusted)
}

func (e *trustEngine) asked() []bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]bool(nil), e.seen...)
}

func (e *trustEngine) CheckRestore(_ context.Context, _ migrate.ConnInfo, _ string, opts migrate.RestoreOpts) error {
	e.note(opts.Trusted)
	return errRefusedDump
}

// The cluster import checks every source database first, unless it is trusted.
func (e *trustEngine) CheckSource(context.Context, migrate.ConnInfo, migrate.ConnInfo, string, string) error {
	e.note(false)
	return errRefusedDump
}

func (e *trustEngine) DumpGlobals(context.Context, migrate.ConnInfo, string) (migrate.GlobalsDump, error) {
	e.note(true) // only reached without the check above
	return migrate.GlobalsDump{}, core.ExecError("stop here")
}

func (e *trustEngine) ClusterID(context.Context, migrate.ConnInfo) (string, error) { return "7/1", nil }

func (e *trustEngine) DatabaseIdentity(context.Context, migrate.ConnInfo, string) (migrate.DBIdentity, error) {
	return migrate.DBIdentity{}, nil
}

func (e *trustEngine) CheckTarget(context.Context, migrate.ConnInfo) error       { return nil }
func (e *trustEngine) Version(context.Context, migrate.ConnInfo) (string, error) { return "17.2", nil }
func (e *trustEngine) ListDatabases(context.Context, migrate.ConnInfo) ([]migrate.DatabaseSize, error) {
	return []migrate.DatabaseSize{{Name: "appdb", SizeBytes: 1}}, nil
}
func (e *trustEngine) DatabaseExists(context.Context, migrate.ConnInfo, string) (bool, error) {
	return false, nil
}
func (e *trustEngine) DatabaseNonEmpty(context.Context, migrate.ConnInfo, string) (bool, error) {
	return false, nil
}
func (e *trustEngine) DatabaseSize(context.Context, migrate.ConnInfo, string) (int64, error) {
	return 1, nil
}
func (e *trustEngine) DataDirectory(context.Context, migrate.ConnInfo) (string, error) {
	return "", nil
}
func (e *trustEngine) ViewContent(context.Context, migrate.ConnInfo, string, bool) (map[string]migrate.MatView, error) {
	return nil, nil
}
func (e *trustEngine) DatabaseFacts(context.Context, migrate.ConnInfo, string) (*migrate.DatabaseInfo, error) {
	return &migrate.DatabaseInfo{}, nil
}
func (e *trustEngine) CheckLocale(context.Context, migrate.ConnInfo, migrate.ConnInfo, string, string) error {
	return nil
}
func (e *trustEngine) LeftOut(context.Context, migrate.ConnInfo) (contents, added, templates []string, err error) {
	return nil, nil, nil, nil
}
func (e *trustEngine) Details(context.Context, migrate.ConnInfo, string) (*migrate.Details, error) {
	return &migrate.Details{}, nil
}
func (e *trustEngine) CleanupRestores(context.Context, migrate.ConnInfo) error { return nil }
func (e *trustEngine) ExportSnapshot(context.Context, migrate.ConnInfo, string) (migrate.Snapshot, error) {
	return nil, core.ExecError("no snapshot in tests")
}
func (e *trustEngine) Dump(context.Context, migrate.ConnInfo, string, string, migrate.DumpOpts) (migrate.DumpInfo, error) {
	return migrate.DumpInfo{SizeBytes: 1}, nil
}
func (e *trustEngine) RowCounts(context.Context, migrate.ConnInfo, string) (map[string]int64, error) {
	return map[string]int64{}, nil
}

// trustedImports lists every way to start an import: each sends the option field
// as raw JSON (nothing when raw is empty) and returns the migration id.
var trustedImports = []struct {
	name        string
	auditAction string
	start       func(t *testing.T, srv *Server, token, raw string) int64
}{
	{"single database", "migrate_single_db", func(t *testing.T, srv *Server, token, raw string) int64 {
		return postImport(t, srv, token, "/api/migrate/single-db",
			`{"source":{"host":"db.example.com","port":"5432","user":"app","database":"appdb"},"target_database":"appdb"`+raw+`}`)
	}},
	{"whole cluster", "migrate_cluster", func(t *testing.T, srv *Server, token, raw string) int64 {
		return postImport(t, srv, token, "/api/migrate/cluster",
			`{"source":{"host":"db.example.com","port":"5432","user":"app","database":"appdb"}`+raw+`}`)
	}},
	{"session", "migrate_session_create", func(t *testing.T, srv *Server, token, raw string) int64 {
		svc, objects := withSessionService(t, srv)
		rec := authedRequest(t, srv, http.MethodPost, "/api/migrate/sessions", token, json.RawMessage(`{"database":"appdb"`+raw+`}`))
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var env struct {
			Data migrate.MigrationSession `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		row, err := srv.store.GetMigrationByCode(t.Context(), env.Data.Code)
		require.NoError(t, err)

		// What the sending panel does once its dump is uploaded.
		sess, err := svc.GetSession(t.Context(), env.Data.Code)
		require.NoError(t, err)
		dump := []byte("PGDMP-session")
		require.NoError(t, objects.PutObject(t.Context(), "dump-key", dump))
		sess.DumpKey, sess.DumpChecksum, sess.DumpSize = "dump-key", sha256Of(dump), int64(len(dump))
		sess.SourcePGVersion, sess.Status = "17.2", migrate.StatusExported
		require.NoError(t, svc.UpdateSession(t.Context(), sess))
		return row.ID
	}},
	{"drop-off link", "migrate_dropoff_start", func(t *testing.T, srv *Server, token, raw string) int64 {
		drops := newFakeServerDrop()
		srv.drops = drops
		rec := authedRequest(t, srv, http.MethodPost, "/api/migrate/drops", token, map[string]any{"target_database": "appdb"})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var env struct {
			Data createDropoffResponse `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		dump := []byte("PGDMP-drop")
		drops.put(migrate.DropDumpKey(env.Data.Code), dump)
		drops.put(migrate.DropMetaKey(env.Data.Code), fmt.Appendf(nil,
			`{"schema_version":1,"source_db":"appdb","pg_version":"17.2","sha256":%q,"byte_size":%d,"tables":[]}`,
			sha256Of(dump), len(dump)))
		return postImport(t, srv, token, "/api/migrate/drops/"+env.Data.Code+"/start", `{"confirm":""`+raw+`}`)
	}},
}

// newImportServer is a test server whose imports reach a trustEngine: the local
// Postgres "answers" with its port and the work files go to a test directory.
func newImportServer(t *testing.T) (*Server, *store.Store, *trustEngine) {
	t.Helper()
	srv, st := newTestServer(t)
	engine := &trustEngine{}
	srv.migrateEngine = engine
	srv.migrateWorkBase = filepath.Join(t.TempDir(), "migrate")
	srv.describeDatabase = noDatabase
	srv.pg = pg.New(pg.Options{Config: srv.cfg, Logger: core.Discard(),
		Runner: exec.NewFakeRunner().On("", exec.FakeResponse{Stdout: "5432\n"})})
	return srv, st, engine
}

func sha256Of(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func postImport(t *testing.T, srv *Server, token, path, body string) int64 {
	t.Helper()
	rec := authedRequest(t, srv, http.MethodPost, path, token, json.RawMessage(body))
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var env struct {
		Data migrateStartedResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	return env.Data.ID
}

func TestTrustedSource(t *testing.T) {
	fields := []struct {
		name, raw string
		trusted   bool
	}{
		{"missing", "", false},
		{"false", `,"trusted_source":false`, false},
		{"null", `,"trusted_source":null`, false},
		{"text true", `,"trusted_source":"true"`, false},
		{"number", `,"trusted_source":1`, false},
		{"object", `,"trusted_source":{"trusted":true}`, false},
		{"list", `,"trusted_source":[true]`, false},
		{"true", `,"trusted_source":true`, true},
	}
	for _, imp := range trustedImports {
		for _, field := range fields {
			t.Run(imp.name+"/"+field.name, func(t *testing.T) {
				t.Parallel()
				srv, st, engine := newImportServer(t)
				token := login(t, srv, testPassword)

				id := imp.start(t, srv, token, field.raw)
				require.Eventually(t, func() bool {
					m, err := st.GetMigration(t.Context(), id)
					return err == nil && m.Status == string(migrate.StatusFailed)
				}, 15*time.Second, 20*time.Millisecond, "the import must reach the fake engine and stop")
				require.Equal(t, []bool{field.trusted}, engine.asked())

				// History: the option is visible, and a refusal lists its reasons.
				var got struct {
					Data migrationResponse `json:"data"`
				}
				rec := authedRequest(t, srv, http.MethodGet, fmt.Sprintf("/api/migrate/%d", id), token, nil)
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
				require.Equal(t, field.trusted, strings.HasSuffix(got.Data.SourceSummary, " (trusted source)"), got.Data.SourceSummary)
				require.Equal(t, field.trusted, strings.Contains(strings.Join(got.Data.Notes, "\n"), "run as a trusted source"), got.Data.Notes)
				if !field.trusted {
					require.Contains(t, got.Data.Error, "\n- event trigger \"audit_ddl\"")
					require.Contains(t, got.Data.Error, "\n- extension \"dblink\"")
				}

				// Audit: one start entry, which names the option when it was used.
				// It is written after the answer's worker starts, so wait for it.
				require.Eventually(t, func() bool {
					entries, err := st.ListAudit(t.Context(), 50, 0)
					require.NoError(t, err)
					for _, e := range entries {
						if e.Action == imp.auditAction && e.Result == "success" {
							return strings.Contains(e.Summary+e.Detail, "(trusted source)") == field.trusted
						}
					}
					return false
				}, 5*time.Second, 20*time.Millisecond)
			})
		}
	}
}

// The option belongs to one import: the next one on the same panel starts
// without it, and retrying a drop-off does not inherit it.
func TestTrustedSourceIsNotRemembered(t *testing.T) {
	srv, st, engine := newImportServer(t)
	token := login(t, srv, testPassword)
	finished := func(id int64) {
		t.Helper()
		require.Eventually(t, func() bool {
			m, err := st.GetMigration(t.Context(), id)
			if err != nil || m.Status != string(migrate.StatusFailed) {
				return false
			}
			claimed := srv.claimImport(t.Context(), "appdb", "appdb")
			if claimed == nil {
				srv.releaseImportTarget("appdb")
			}
			return claimed == nil
		}, 15*time.Second, 20*time.Millisecond)
	}

	single := trustedImports[0].start
	finished(single(t, srv, token, `,"trusted_source":true`))
	finished(single(t, srv, token, ""))
	require.Equal(t, []bool{true, false}, engine.asked())

	id := trustedImports[3].start(t, srv, token, `,"trusted_source":true`)
	finished(id)
	first, err := st.GetMigration(t.Context(), id)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		d, err := st.GetDropoffByCode(t.Context(), first.Code)
		return err == nil && d.Status == string(migrate.DropFailed)
	}, 5*time.Second, 20*time.Millisecond)
	finished(postImport(t, srv, token, "/api/migrate/drops/"+first.Code+"/start", `{}`))
	require.Equal(t, []bool{true, false, true, false}, engine.asked())
}

// noDatabase is a describeDatabase for a server where the name is free.
func noDatabase(context.Context, string) (pg.DatabaseIdentity, error) {
	return pg.DatabaseIdentity{}, nil
}
