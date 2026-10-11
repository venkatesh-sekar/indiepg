package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

func TestGrantAndRevokeRequireFutureObjectCreator(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)
	body := map[string]any{
		"level": "readonly", "role": "reader",
		"database": "appdb", "schema": "public",
	}

	grant := authedRequest(t, srv, http.MethodPost, "/api/grants", token, body)
	require.Equal(t, http.StatusBadRequest, grant.Code, "body: %s", grant.Body.String())
	require.Contains(t, grant.Body.String(), "object creator role")

	revoke := authedRequest(t, srv, http.MethodDelete, "/api/grants", token, body)
	require.Equal(t, http.StatusBadRequest, revoke.Code, "body: %s", revoke.Body.String())
	require.Contains(t, revoke.Body.String(), "object creator role")
}

func TestCreateReadonlyUserRequiresFutureObjectCreator(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)
	rec := authedRequest(t, srv, http.MethodPost, "/api/roles/readonly", token, map[string]any{
		"username": "reader", "database": "appdb", "schema": "public",
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "object creator role")
}

// The repair action is an audited ACL change. A refused target (a template, or
// a name that is not a legal catalog name) never reaches Postgres and is
// recorded as a failure.
func TestRepairPanelReadValidatesAndAudits(t *testing.T) {
	srv, st := newTestServer(t)
	token := login(t, srv, testPassword)

	for _, path := range []string{
		"/api/databases/template1/panel-read",
		"/api/databases/bad%0Aname/panel-read",
	} {
		rec := authedRequest(t, srv, http.MethodPost, path, token, nil)
		require.Equal(t, http.StatusBadRequest, rec.Code, "%s body: %s", path, rec.Body.String())
	}

	entries, err := st.ListAudit(context.Background(), 50, 0)
	require.NoError(t, err)
	var failures int
	for _, e := range entries {
		if e.Action == "repair_panel_read" {
			require.Equal(t, "failure", e.Result)
			failures++
		}
	}
	require.Equal(t, 2, failures)
}

func TestRepairPanelReadRequiresAuth(t *testing.T) {
	srv, _ := newTestServer(t)
	rec := authedRequest(t, srv, http.MethodPost, "/api/databases/appdb/panel-read", "", nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

// The startup/post-restore self-heal is best-effort: with Postgres unreachable
// it must log and return, never panic or block serving.
func TestHealPanelReadIsBestEffortWhenDisconnected(t *testing.T) {
	srv, _ := newTestServer(t)
	require.NotPanics(t, func() { srv.healPanelRead(context.Background(), "test") })
}

// The heal never runs on the caller's goroutine (startup, the restore
// response): goHealPanelRead returns at once, the work is tracked so
// ListenAndServe can wait for it, and it runs on the server-lifetime context,
// which ends with the server.
func TestGoHealPanelReadRunsDetachedAndStopsWithServer(t *testing.T) {
	srv, _ := newTestServer(t)
	done := make(chan struct{})
	go func() {
		srv.goHealPanelRead("test")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("goHealPanelRead must not block its caller")
	}

	waited := make(chan struct{})
	go func() {
		srv.bgCancel()
		srv.healWG.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("background heal must stop once the server's context ends")
	}
	require.Error(t, srv.bgCtx.Err())
}

// Startup must not run the heal inline: it would share (and exhaust) the
// connect budget the later startup steps use, and delay serving.
func TestNewDoesNotHealInline(t *testing.T) {
	src, err := os.ReadFile("server.go")
	require.NoError(t, err)
	body := string(src)
	start := strings.Index(body, "func New(opts Options)")
	end := strings.Index(body, "func (s *Server) ensureBackupConfigured")
	require.True(t, start >= 0 && end > start)
	require.NotContains(t, body[start:end], "healPanelRead", "New must leave the heal to ListenAndServe")
	require.Contains(t, body, `s.goHealPanelRead("startup")`)
}

// fakePanelRead fails its first `failures` calls with err (or, when perDB is
// set, with that error on one database), then succeeds.
type fakePanelRead struct {
	failures int
	err      error
	perDB    bool
	calls    int
}

func (f *fakePanelRead) ensure(ctx context.Context) ([]string, map[string]error, error) {
	f.calls++
	if f.calls <= f.failures {
		if f.perDB {
			return []string{"postgres"}, map[string]error{"appdb": f.err}, nil
		}
		return nil, nil, f.err
	}
	return []string{"postgres", "appdb"}, map[string]error{}, nil
}

// After a restore the heal races WAL replay: while Postgres says it is starting
// up (or is still read-only in recovery) the heal must keep retrying, then
// apply the grants once it is up — not give up after the first attempt.
func TestHealPanelReadRetriesUntilPostgresIsUp(t *testing.T) {
	cases := map[string]*fakePanelRead{
		"starting up (psql)": {failures: 3, err: errors.New(`exec: command failed (exit 2): sudo -u postgres psql: psql: error: connection to server on socket "/var/run/postgresql/.s.PGSQL.5432" failed: FATAL:  the database system is starting up`)},
		"socket gone":        {failures: 2, err: errors.New(`connection to server on socket "/var/run/postgresql/.s.PGSQL.5432" failed: No such file or directory`)},
		"pgx cannot connect": {failures: 2, err: core.InternalError("pg: listing databases").Wrap(&pgconn.PgError{Code: "57P03", Message: "the database system is starting up"})},
		"hot standby per db": {failures: 2, perDB: true, err: errors.New("ERROR:  cannot execute GRANT in a read-only transaction")},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			healPanelReadRetry(ctx, core.Discard(), "test", f.ensure, time.Millisecond, 4*time.Millisecond)
			require.Equal(t, f.failures+1, f.calls, "must retry each not-ready failure, then stop after the success")
		})
	}
}

// A failure retrying cannot fix (a panel that never connected, a bad grant) is
// reported once — the heal does not spin on it.
func TestHealPanelReadDoesNotRetryPermanentFailures(t *testing.T) {
	for name, f := range map[string]*fakePanelRead{
		"not connected": {failures: 5, err: core.InternalError("pg: not connected")},
		"syntax error":  {failures: 5, err: &pgconn.PgError{Code: "42601", Message: "syntax error"}},
		"per-db denied": {failures: 5, perDB: true, err: errors.New("ERROR:  permission denied for schema app")},
	} {
		t.Run(name, func(t *testing.T) {
			healPanelReadRetry(context.Background(), core.Discard(), "test", f.ensure, time.Millisecond, time.Millisecond)
			require.Equal(t, 1, f.calls)
		})
	}
}

// The retries are bounded by the context (panelReadHealTimeout / server
// shutdown): once it ends, the heal stops even if Postgres never came up.
func TestHealPanelReadStopsWhenContextEnds(t *testing.T) {
	f := &fakePanelRead{failures: 1 << 30, err: errors.New("FATAL:  the database system is starting up")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		healPanelReadRetry(ctx, core.Discard(), "test", f.ensure, time.Millisecond, 5*time.Millisecond)
		close(done)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the heal must stop retrying once its context ends")
	}
	require.Greater(t, f.calls, 1, "it must have retried while the context was live")
}

func TestPanelReadHealBoundCoversSlowRecovery(t *testing.T) {
	// A post-restore WAL replay on a slow disk takes minutes; the background
	// heal's bound must outlast it.
	require.GreaterOrEqual(t, panelReadHealTimeout, 10*time.Minute)
}
