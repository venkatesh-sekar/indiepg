package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

type change struct {
	method, path string
	body         map[string]any
}

func (c change) String() string { return c.method + " " + c.path }

// databaseChanges are the panel's changes to databases, logins and the pooler.
var databaseChanges = []change{
	{"POST", "/api/databases", map[string]any{"name": "myapp"}},
	{"POST", "/api/databases/new-app", map[string]any{"database": "myapp"}},
	{"POST", "/api/databases/myapp/schemas", map[string]any{"name": "sales", "owner": "myapp_owner"}},
	{"POST", "/api/databases/myapp/panel-read", nil},
	{"DELETE", "/api/databases/myapp", map[string]any{"confirm": "myapp", "oid": 16384}},
	{"POST", "/api/extensions/citext/update?database=myapp", nil},
	{"DELETE", "/api/extensions/citext?database=myapp", map[string]any{"confirm": "citext"}},
	{"POST", "/api/roles", map[string]any{"username": "myapp_job", "can_login": true, "generate_password": true}},
	{"POST", "/api/roles/readonly", map[string]any{"username": "reader", "database": "myapp", "creator": "myapp_owner"}},
	{"POST", "/api/roles/myapp_app/rotate", nil},
	{"DELETE", "/api/roles/myapp_app", map[string]any{"confirm": "myapp_app"}},
	{"POST", "/api/grants", map[string]any{"level": "readonly", "role": "reader", "database": "myapp", "schema": "public", "creator": "myapp_owner"}},
	{"DELETE", "/api/grants", map[string]any{"level": "readonly", "role": "reader", "database": "myapp", "schema": "public", "creator": "myapp_owner"}},
	{"POST", "/api/pooler/enable", map[string]any{"roles": []string{"a_app"}, "databases": []string{"a"}}},
	{"POST", "/api/pooler/disable", nil},
}

// serverChanges are the panel's jobs that may restart Postgres or replace what
// is in it.
var serverChanges = []change{
	{"POST", "/api/extensions", map[string]any{"database": "myapp", "name": "citext"}},
	{"POST", "/api/tuning/apply", map[string]any{"profile": "mixed"}},
	{"PUT", "/api/network", map[string]any{"mode": "local"}},
	{"POST", "/api/pg/upgrade/finalize", map[string]any{"confirm_version": 16}},
	{"POST", "/api/pg/upgrade/rollback", map[string]any{"confirm_version": 17}},
	{"POST", "/api/backups/restore", map[string]any{"confirm": "main"}},
}

// send makes an authenticated request with a context of its own.
func send(t *testing.T, ctx context.Context, srv *Server, token string, c change) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, request(t, ctx, token, c))
	return rec
}

func request(t *testing.T, ctx context.Context, token string, c change) *http.Request {
	t.Helper()
	raw, err := json.Marshal(c.body)
	require.NoError(t, err)
	r := httptest.NewRequestWithContext(ctx, c.method, c.path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

// A browser tab that is closed while its change waits for another one drops the
// change. Nobody would see the result, a new password least of all.
func TestAClosedTabDropsAWaitingChange(t *testing.T) {
	for _, c := range append(databaseChanges, serverChanges[:3]...) {
		t.Run(c.String(), func(t *testing.T) {
			t.Parallel()
			srv, _ := newTestServer(t)
			token := login(t, srv, testPassword)
			release, err := oplock.Exclusive(t.Context(), srv.lockPath, 0)
			require.NoError(t, err)
			defer release()

			ctx, closeTab := context.WithCancel(t.Context())
			answer := make(chan *httptest.ResponseRecorder)
			go func() { answer <- send(t, ctx, srv, token, c) }()
			select {
			case rec := <-answer:
				t.Fatalf("the change did not wait for the lock: %d %s", rec.Code, rec.Body)
			case <-time.After(200 * time.Millisecond):
			}
			closeTab()
			rec := <-answer
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body)
			require.Contains(t, rec.Body.String(), "nothing was changed")
		})
	}
}

// Every role goes the same way, so that the pooler learns each new password.
func TestRotateTreatsEveryNameAlike(t *testing.T) {
	var actions []string
	for _, role := range []string{"myapp_app", "MyApp-App", "indiepgfan"} {
		srv, st := newTestServer(t)
		rec := send(t, t.Context(), srv, login(t, srv, testPassword), change{"POST", "/api/roles/" + role + "/rotate", nil})
		require.NotEqual(t, http.StatusOK, rec.Code)
		entry := lastAudit(t, st)
		require.Equal(t, role, entry.Target)
		actions = append(actions, entry.Action)
	}
	require.Equal(t, []string{actions[0], actions[0], actions[0]}, actions)
	require.NotEqual(t, "login", actions[0])
}

func lastAudit(t *testing.T, st *store.Store) store.AuditEntry {
	t.Helper()
	entries, err := st.ListAudit(t.Context(), 1, 0)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	return entries[0]
}

func TestChangeContext(t *testing.T) {
	srv, _ := newTestServer(t)
	parent, cancelParent := context.WithCancel(t.Context())
	r := httptest.NewRequestWithContext(parent, http.MethodDelete, "/", nil)
	ctx, cancel := srv.changeContext(httptest.NewRecorder(), r, databaseTimeout)
	defer cancel()
	cancelParent()
	require.NoError(t, ctx.Err())
	until, ok := ctx.Deadline()
	require.True(t, ok, "a change must not run for ever")
	require.WithinDuration(t, time.Now().Add(databaseTimeout), until, time.Minute)
	require.Less(t, changeTimeout, 2*time.Minute, "the answer to a short change must fit in the server's write timeout")
}

// While somebody else holds the lock, every change answers "busy" and does
// nothing.
func TestChangesAnswerBusy(t *testing.T) {
	check := func(t *testing.T, c change, hold func(context.Context, string, time.Duration) (func(), error)) {
		t.Parallel()
		srv, st := newTestServer(t)
		srv.lockWait = 100 * time.Millisecond
		token := login(t, srv, testPassword)
		release, err := hold(t.Context(), srv.lockPath, 0)
		require.NoError(t, err)
		defer release()

		rec := send(t, t.Context(), srv, token, c)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body)
		var body apiError
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, oplock.CodeBusy, body.Code)
		assert.NotEmpty(t, body.Message)
		assert.Contains(t, body.Hint, "try again")
		entries, err := st.ListAudit(t.Context(), 50, 0)
		require.NoError(t, err)
		for _, e := range entries {
			assert.False(t, e.Action != "login" && e.Result == "success", "%+v", e)
		}
	}
	for _, c := range databaseChanges {
		// Also while a whole-server job runs, which holds the lock shared.
		t.Run(c.String(), func(t *testing.T) { check(t, c, oplock.Shared) })
	}
	for _, c := range serverChanges {
		t.Run(c.String(), func(t *testing.T) { check(t, c, oplock.Exclusive) })
	}
}

func TestImportWaitsForADatabaseChange(t *testing.T) {
	srv, st := newTestServer(t)
	srv.lockWait = 50 * time.Millisecond
	release, err := oplock.Exclusive(t.Context(), srv.lockPath, 0)
	require.NoError(t, err)
	_, err = srv.startDirectJob(t.Context(), migrate.Job{Mode: migrate.ModeSingleDB}, false)
	require.Equal(t, oplock.CodeBusy, core.CodeOf(err))
	records, err := st.ListMigrations(t.Context(), 10)
	require.NoError(t, err)
	require.Empty(t, records)
	require.True(t, srv.databaseChangeRunning())

	// A backup that would have to apply its settings (and may restart Postgres
	// for that) is told "not now".
	_, ok := srv.tryBackupConfigGate()
	require.False(t, ok)
	release()
	require.False(t, srv.databaseChangeRunning())
	done, ok := srv.tryBackupConfigGate()
	require.True(t, ok)
	_, err = oplock.Exclusive(t.Context(), srv.lockPath, 0)
	require.Equal(t, oplock.CodeBusy, core.CodeOf(err), "the gate must keep database changes out")
	done()
	free, err := oplock.Exclusive(t.Context(), srv.lockPath, 0)
	require.NoError(t, err)
	free()
}

func TestPoolerRefusesAnOutdatedPage(t *testing.T) {
	saved := pgbouncer.DefaultSettings()
	saved.Roles, saved.Databases = []string{"b_app", "a_app"}, []string{"a", "b"}
	stale := poolerEnableRequest{LoadedRoles: &[]string{"a_app"}, LoadedDatabases: &[]string{"a"}}.checkStillCurrent(saved)
	require.Equal(t, core.CodeConflict, core.CodeOf(stale))
	current := poolerEnableRequest{LoadedRoles: &[]string{"a_app", "b_app"}, LoadedDatabases: &[]string{"b", "a"}}
	require.NoError(t, current.checkStillCurrent(saved), "the order does not matter")
	require.Equal(t, core.CodeConflict, core.CodeOf(poolerEnableRequest{}.checkStillCurrent(saved)), "an older page does not say what it loaded")
	require.NoError(t, poolerEnableRequest{}.checkStillCurrent(pgbouncer.DefaultSettings()), "nothing is saved yet")
}

func TestStatePathIsRequired(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	defer st.Close()
	_, err = New(Options{Store: st})
	require.ErrorContains(t, err, "StatePath")
}

// fakeProc is a /proc with this process's namespace and the given processes.
type fakeProc struct {
	t   *testing.T
	dir string
}

func newFakeProc(t *testing.T) fakeProc {
	p := fakeProc{t, t.TempDir()}
	p.link("pid:[1]", "self", "ns", "pid")
	return p
}

func (p fakeProc) link(target string, name ...string) {
	path := filepath.Join(append([]string{p.dir}, name...)...)
	require.NoError(p.t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(p.t, os.Symlink(target, path))
}

func (p fakeProc) process(pid int, namespace, cmdline string, open ...string) {
	id := strconv.Itoa(pid)
	p.link(namespace, id, "ns", "pid")
	require.NoError(p.t, os.WriteFile(filepath.Join(p.dir, id, "cmdline"), []byte(cmdline), 0o644))
	require.NoError(p.t, os.Mkdir(filepath.Join(p.dir, id, "fd"), 0o755))
	for i, f := range open {
		p.link(f, id, "fd", strconv.Itoa(i))
	}
}

func TestCheckPanelSharesLock(t *testing.T) {
	const serve = "/usr/local/bin/indiepg\x00serve\x00--port\x008443\x00"
	dir := t.TempDir()
	state := filepath.Join(dir, "state.db")
	lock, other := oplock.Path(state), filepath.Join(dir, "other.lock")
	require.NoError(t, os.WriteFile(state, nil, 0o600))
	require.NoError(t, os.WriteFile(lock, nil, 0o600))
	require.NoError(t, os.WriteFile(other, nil, 0o600))

	for name, tc := range map[string]struct {
		processes func(fakeProc)
		refused   bool
	}{
		"no panel": {func(p fakeProc) {
			p.process(100, "pid:[1]", "/usr/bin/vim\x00indiepg\x00serve\x00")
			p.process(101, "pid:[1]", "indiepg\x00db\x00list\x00")
			p.process(102, "pid:[1]", "")
			p.process(103, "pid:[1]", "/usr/local/bin/indiepg\x00--state\x00serve\x00--log-level=info\x00db\x00create\x00serve\x00", state)
			p.process(104, "pid:[1]", "/usr/bin/another\x00serve\x00", other)
		}, false},
		"a panel with the lock": {func(p fakeProc) { p.process(100, "pid:[1]", serve, other, lock) }, false},
		"an old panel":          {func(p fakeProc) { p.process(100, "pid:[1]", serve) }, true},
		"an old panel, flags first": {func(p fakeProc) {
			p.process(100, "pid:[1]", "/usr/local/bin/indiepg\x00--log-level\x00debug\x00--state=/srv/state.db\x00serve\x00")
		}, true},
		"an old panel, binary renamed": {func(p fakeProc) { p.process(100, "pid:[1]", "/opt/bin/panel\x00serve\x00", state) }, true},
		"a panel with another state":   {func(p fakeProc) { p.process(100, "pid:[1]", serve, other) }, true},
		"an old panel in a container":  {func(p fakeProc) { p.process(100, "pid:[2]", serve) }, false},
		"a new panel and an old panel": {func(p fakeProc) { p.process(100, "pid:[1]", serve, lock); p.process(101, "pid:[1]", serve) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newFakeProc(t)
			tc.processes(p)
			err := checkPanels(t.Context(), p.dir, state, 0)
			if !tc.refused {
				require.NoError(t, err)
				return
			}
			var refused *core.Error
			require.ErrorAs(t, err, &refused)
			require.Equal(t, core.CodeSafety, refused.Code)
			require.Contains(t, refused.Hint, "systemctl restart indiepg")
		})
	}

	t.Run("a panel that is just starting", func(t *testing.T) {
		p := newFakeProc(t)
		p.process(100, "pid:[1]", serve)
		time.AfterFunc(300*time.Millisecond, func() { _ = os.Symlink(lock, filepath.Join(p.dir, "100", "fd", "9")) })
		require.NoError(t, checkPanels(t.Context(), p.dir, state, 10*time.Second))
	})
	t.Run("no lock file yet", func(t *testing.T) {
		p := newFakeProc(t)
		p.process(100, "pid:[1]", serve, other)
		require.Error(t, checkPanels(t.Context(), p.dir, filepath.Join(dir, "absent", "state.db"), 0))
	})
}

// The real thing: this process is not a panel, and the lock file it holds open
// is found through the real /proc.
func TestHoldLockFileIsVisible(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.holdLockFile()
	defer closeQuietly(srv.lockFile)
	info, err := os.Stat(srv.lockPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.True(t, hasOpen("/proc/self/fd", info))
}

// Changes of Postgres' own settings each put the old settings back when Postgres
// does not start with the new ones, so they run one at a time.
func TestPostgresSettingsChangeOneAtATime(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.lockWait = 0
	token := login(t, srv, testPassword)
	release, err := srv.lockWholeServer(t.Context()) // for example a backup setup
	require.NoError(t, err)
	defer release()
	for path, req := range map[string]struct{ method, body string }{
		"/api/extensions":   {http.MethodPost, `{"database":"appdb","name":"pg_stat_statements"}`},
		"/api/network":      {http.MethodPut, `{"mode":"private","confirm":"NETWORK"}`},
		"/api/tuning/apply": {http.MethodPost, `{"profile":"mixed"}`},
	} {
		rec := rawRequest(t, srv, req.method, path, token, req.body)
		require.Equal(t, http.StatusConflict, rec.Code, "%s: %s", path, rec.Body)
		require.Contains(t, rec.Body.String(), oplock.CodeBusy, path)
	}
}

// An update restarts the panel, which would end a job that stops Postgres half way.
func TestUpdatesAndJobsThatStopPostgresExcludeEachOther(t *testing.T) {
	srv, st := newTestServer(t)
	srv.lockWait = 0
	token := login(t, srv, testPassword)
	unit := filepath.Join(t.TempDir(), "indiepg.service")
	require.NoError(t, os.WriteFile(unit, []byte("[Service]\nExecStart=/usr/local/bin/indiepg serve --state \""+srv.lockPath+"\"\n"), 0o600))
	relative := filepath.Join(t.TempDir(), "relative.service")
	require.NoError(t, os.WriteFile(relative, []byte("[Service]\nExecStart=/usr/local/bin/indiepg serve --state \""+srv.lockPath[1:]+"\"\n"), 0o600))
	require.Equal(t, srv.lockPath, serviceStatePath(relative, ""), "systemd starts the service in /")
	update := func() (func(), error) {
		return oplock.Updating(t.Context(), serviceStatePath(unit, "/nonexistent/indiepg.db"), 0)
	}

	for name, take := range map[string]func(context.Context) (func(), error){
		"whole server": srv.lockWholeServer,
		"settings":     srv.lockPostgresSettings,
		"backup setup": func(context.Context) (func(), error) {
			release, ok := srv.tryBackupConfigGate()
			require.True(t, ok)
			return release, nil
		},
	} {
		release, err := take(t.Context())
		require.NoError(t, err, name)
		_, err = update()
		require.Equal(t, oplock.CodeBusy, core.CodeOf(err), name)
		require.ErrorContains(t, err, "cannot be updated now", name)
		release()
	}

	done, err := update()
	require.NoError(t, err)
	_, err = update()
	require.Equal(t, oplock.CodeBusy, core.CodeOf(err))
	for _, c := range serverChanges {
		rec := send(t, t.Context(), srv, token, c)
		require.Equal(t, http.StatusConflict, rec.Code, "%s: %s", c, rec.Body)
		require.Contains(t, rec.Body.String(), "indiepg is being updated", c)
	}
	_, err = srv.startDirectJob(t.Context(), migrate.Job{Mode: migrate.ModeSingleDB}, false)
	require.ErrorContains(t, err, "indiepg is being updated")
	_, ok := srv.tryBackupConfigGate()
	require.False(t, ok)
	require.False(t, srv.databaseChangeRunning(), "the new panel needs this lock to start")
	records, err := st.ListMigrations(t.Context(), 10)
	require.NoError(t, err)
	require.Empty(t, records)
	done()

	free, ok := srv.tryBackupConfigGate()
	require.True(t, ok)
	free()
	noPanel, err := oplock.Updating(t.Context(), "/nonexistent/indiepg.db", 0)
	require.NoError(t, err)
	noPanel()
}

// A new password is in one answer and nowhere else, so the restart of an update must
// not come before that answer.
func TestUpdatesAndNewPasswordsExcludeEachOther(t *testing.T) {
	for _, c := range []change{
		{"POST", "/api/databases/new-app", map[string]any{"database": "myapp"}},
		{"POST", "/api/roles", map[string]any{"username": "myapp_job", "can_login": true, "generate_password": true}},
		{"POST", "/api/roles/readonly", map[string]any{"username": "reader", "database": "myapp"}},
		{"POST", "/api/roles/myapp_app/rotate", nil},
	} {
		t.Run(c.String(), func(t *testing.T) {
			srv, _ := newTestServer(t)
			token := login(t, srv, testPassword)
			update := func() (func(), error) { return oplock.Updating(t.Context(), srv.lockPath, 0) }

			done, err := update()
			require.NoError(t, err)
			rec := send(t, t.Context(), srv, token, c)
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body)
			require.Contains(t, rec.Body.String(), "indiepg is being updated")
			done()

			// Held, so that the change is under way for as long as the test needs.
			release, err := oplock.Exclusive(t.Context(), srv.lockPath, 0)
			require.NoError(t, err)
			defer release()
			ctx, closeTab := context.WithCancel(t.Context())
			defer closeTab()
			answered := make(chan struct{})
			go func() { send(t, ctx, srv, token, c); close(answered) }()
			require.Eventually(t, func() bool {
				done, err := update()
				if err == nil {
					done()
				}
				return core.CodeOf(err) == oplock.CodeBusy
			}, 5*time.Second, time.Millisecond)
			closeTab()
			<-answered
			done, err = update()
			require.NoError(t, err)
			done()
		})
	}
}

// A panel that has just started applies its backup settings, which takes a moment. An
// update started then waits for it: the operator did nothing wrong.
func TestUpdateWaitsForAShortJob(t *testing.T) {
	srv, _ := newTestServer(t)
	release, ok := srv.tryBackupConfigGate()
	require.True(t, ok)
	defer release()
	released := make(chan struct{})
	time.AfterFunc(200*time.Millisecond, func() {
		close(released)
		release()
	})
	done, err := oplock.Updating(t.Context(), srv.lockPath, time.Minute)
	require.NoError(t, err)
	defer done()
	select {
	case <-released:
	default:
		t.Fatal("the update did not wait for the job")
	}
}

// heldEngine stops every import at its first look at the target.
type heldEngine struct {
	*trustEngine
	reached, goOn chan struct{}
	once          sync.Once
}

func (e *heldEngine) hold() {
	e.once.Do(func() {
		close(e.reached)
		<-e.goOn
	})
}

func (e *heldEngine) CleanupRestores(context.Context, migrate.ConnInfo) error {
	e.hold()
	return nil
}

func (e *heldEngine) CheckTarget(context.Context, migrate.ConnInfo) error {
	e.hold()
	return nil
}

// An update restarts the panel, which would end an import half way: with Replace that
// leaves the database away until the new panel has put it back. So no import, of one
// database or of all, lets one in before it has ended.
func TestUpdatesWaitForTheEndOfAnyImport(t *testing.T) {
	for _, imp := range trustedImports {
		t.Run(imp.name, func(t *testing.T) {
			srv, st, engine := newImportServer(t)
			held := &heldEngine{trustEngine: engine, reached: make(chan struct{}), goOn: make(chan struct{})}
			srv.migrateEngine = held
			update := func() (func(), error) { return oplock.Updating(t.Context(), srv.lockPath, 0) }

			id := imp.start(t, srv, login(t, srv, testPassword), "")
			select {
			case <-held.reached:
			case <-time.After(30 * time.Second):
				t.Fatal("the import never looked at the target")
			}
			_, err := update()
			require.Equal(t, oplock.CodeBusy, core.CodeOf(err))
			require.ErrorContains(t, err, "cannot be updated now")
			close(held.goOn)
			failedImport(t, st, id)

			require.Eventually(t, func() bool {
				done, err := update()
				if err == nil {
					done()
				}
				return err == nil
			}, 10*time.Second, 10*time.Millisecond, "the lock must be free again after the import")
		})
	}
}
