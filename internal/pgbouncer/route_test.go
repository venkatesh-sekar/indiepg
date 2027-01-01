package pgbouncer

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const otherVerifier = "SCRAM-SHA-256$4096:c2FsdHNhbHQ=$bmV3c3RvcmVk:bmV3c2VydmVy"

// fakeUnit plays systemd and the running PgBouncer: it records every command,
// loads the files on RELOAD, and answers the admin console from what it loaded.
type fakeUnit struct {
	m          *Manager
	state      string // what `systemctl is-active` prints
	reloadErrs int    // the next n reloads are rejected
	ignores    int    // the next n reloads report success but change nothing
	diesOn     int    // the nth reload stops the unit
	startErr   bool
	unknown    bool // systemctl does not answer
	reloads    int
	calls      []string

	config layout
	users  map[string]string
	retry  string
	pools  string            // rows of SHOW POOLS: database,user,waiting,active
	stuck  map[string]bool   // databases whose cached login failure still counts
	logins []string          // successful proofs
	wrong  map[string]string // logins Postgres refuses
}

func (u *fakeUnit) DryRun() bool { return false }

func (u *fakeUnit) load() {
	raw, _ := os.ReadFile(u.m.ConfigPath())
	u.config = parseLayout(string(raw), routeSuffix(0))
	raw, _ = os.ReadFile(u.m.UserlistPath())
	if u.users == nil {
		u.users = map[string]string{}
	}
	for name := range u.users { // PgBouncer forgets the password, not the name
		u.users[name] = ""
	}
	for line := range strings.Lines(string(raw)) {
		name, verifier, _ := strings.Cut(strings.Trim(line, "\"\n"), `" "`)
		u.users[name] = verifier
	}
	u.retry = "15"
}

func (u *fakeUnit) Run(_ context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if spec.Name == "psql" {
		return u.console(spec)
	}
	call := argvOf(spec)
	u.calls = append(u.calls, call)
	switch call {
	case "systemctl daemon-reload":
		return exec.RunResult{}, nil
	case "systemctl is-active pgbouncer":
		if u.unknown {
			return exec.RunResult{ExitCode: 1}, core.ExecError("no answer")
		}
		return exec.RunResult{Stdout: u.state + "\n"}, nil
	case "systemctl start pgbouncer", "systemctl enable --now pgbouncer":
		if u.state == "active" {
			return exec.RunResult{}, nil
		}
		if u.startErr {
			return exec.RunResult{ExitCode: 1}, core.ExecError("injected start failure")
		}
		u.state = "active"
		u.load()
		return exec.RunResult{}, nil
	}
	if strings.HasPrefix(call, "install -d ") {
		return exec.RunResult{}, nil
	}
	return exec.RunResult{}, core.InternalError("unexpected command %q", call)
}

func (u *fakeUnit) console(spec exec.RunSpec) (exec.RunResult, error) {
	command := spec.Args[3]
	u.calls = append(u.calls, command)
	if spec.AsUser != "postgres" || u.state != "active" {
		return exec.RunResult{ExitCode: 2}, core.ExecError("connection refused")
	}
	var out strings.Builder
	switch command {
	case "RELOAD":
		u.reloads++
		switch {
		case u.reloadErrs > 0:
			u.reloadErrs--
			return exec.RunResult{ExitCode: 1}, core.ExecError("ERROR:  RELOAD failed, see logs for additional details")
		case u.reloads == u.diesOn:
			u.state = "failed"
			return exec.RunResult{ExitCode: 2}, core.ExecError("server closed the connection")
		case u.ignores > 0:
			u.ignores--
		default:
			u.load()
		}
	case "SHOW DATABASES":
		out.WriteString("name,host\npgbouncer,\n")
		for _, r := range u.config.routes {
			if r != "*" {
				out.WriteString(r + ",127.0.0.1\n")
			}
		}
	case "SHOW CONFIG":
		out.WriteString("key,value,default,changeable\nserver_login_retry," + u.retry + ",15,yes\n")
		for k, v := range u.config.sizes {
			fmt.Fprintf(&out, "%s,%d,,yes\n", k, v)
		}
	case "SHOW USERS":
		out.WriteString("name\npgbouncer\n")
		for name := range u.users {
			out.WriteString(name + "\n")
		}
	case "SHOW POOLS":
		out.WriteString("database,user,cl_waiting,sv_active,sv_active_cancel,sv_being_canceled,sv_idle,sv_used,sv_tested,sv_login\n")
		for line := range strings.Lines(u.pools) {
			out.WriteString(strings.TrimSpace(line) + ",0,0,0,0,0,0\n")
		}
	default:
		value, ok := strings.CutPrefix(command, "SET server_login_retry = ")
		if !ok {
			return exec.RunResult{ExitCode: 1}, core.InternalError("unexpected console command %q", command)
		}
		u.retry = value
	}
	return exec.RunResult{Stdout: out.String()}, nil
}

// login plays loginThroughPooler against the loaded user list.
func (u *fakeUnit) login(_ context.Context, _ Settings, p Proof, database string) error {
	if u.state != "active" || !core.ScramMatches(u.users[p.Login], p.Password.Reveal()) {
		return core.ExecError("SASL authentication failed")
	}
	if !slices.Contains(u.config.routes, database) && !slices.Contains(u.config.routes, "*") {
		return core.ExecError("no such database")
	}
	if u.stuck[database] {
		if u.retry == "0" {
			delete(u.stuck, database)
		}
		return core.ExecError("server login has been failing, cached error")
	}
	u.logins = append(u.logins, p.Login+"@"+database)
	return nil
}

// writes returns the commands that changed something.
func (u *fakeUnit) writes() []string {
	return slices.DeleteFunc(slices.Clone(u.calls), func(c string) bool {
		return strings.Contains(c, "is-active") || strings.HasPrefix(c, "SHOW ")
	})
}

// changes is writes without the preparation of the runtime directory.
func (u *fakeUnit) changes() []string {
	return slices.DeleteFunc(u.writes(), func(c string) bool {
		return c == "systemctl daemon-reload" || strings.HasPrefix(c, "install -d ")
	})
}

type fakeRouteSource struct {
	roles       map[string]string
	databases   []string
	maxConns    int
	unreachable bool
}

func (f *fakeRouteSource) RoleVerifiers(_ context.Context, names []string) ([]pg.RoleVerifier, error) {
	var out []pg.RoleVerifier
	for _, n := range names {
		v, ok := f.roles[n]
		if !ok {
			return nil, core.NotFoundError("role %q does not exist", n)
		}
		out = append(out, pg.RoleVerifier{Name: n, Verifier: v})
	}
	return out, nil
}

func (f *fakeRouteSource) CurrentTuning(context.Context) (pg.TuningStatus, error) {
	if f.unreachable {
		return pg.TuningStatus{}, nil
	}
	return pg.TuningStatus{Applied: &pg.AppliedTuning{MaxConnections: f.maxConns}}, nil
}

func (f *fakeRouteSource) ListDatabases(context.Context) ([]pg.DatabaseInfo, error) {
	var out []pg.DatabaseInfo
	for _, n := range f.databases {
		out = append(out, pg.DatabaseInfo{Name: n})
	}
	return out, nil
}

type routeRig struct {
	m     *Manager
	unit  *fakeUnit
	src   *fakeRouteSource
	state *fakeState
}

// newRouteRig is a running pooler that serves "other" to other_app.
func newRouteRig(t *testing.T) *routeRig {
	t.Helper()
	enable, _ := newEnableManager(t)
	rig := &routeRig{
		unit:  &fakeUnit{state: "active"},
		state: newFakeState(),
		src: &fakeRouteSource{maxConns: 100, databases: []string{"myapp", "other", "third"}, roles: map[string]string{
			"other_app": testVerifier, "myapp_app": testVerifier, "myapp_readonly": testVerifier,
		}},
	}
	_, err := enable.Enable(context.Background(), rig.src, rig.state, EnableParams{
		RoleNames: []string{"other_app"}, Databases: []string{"other"}, PGMaxConnections: 100, Profile: pg.ProfileMixed,
	})
	require.NoError(t, err)
	enable.runner, enable.login, enable.proofWait = rig.unit, rig.unit.login, 100*time.Millisecond
	rig.m, rig.unit.m = enable, enable
	rig.unit.load()
	rig.state.setKeys = nil
	return rig
}

type routeFiles struct{ config, users, settings string }

func (r *routeRig) files(t *testing.T) routeFiles {
	t.Helper()
	config, err := os.ReadFile(r.m.ConfigPath())
	require.NoError(t, err)
	users, err := os.ReadFile(r.m.UserlistPath())
	require.NoError(t, err)
	return routeFiles{string(config), string(users), r.state.kv[SettingsConfigKey]}
}

func (r *routeRig) edit(t *testing.T, old, new string) {
	t.Helper()
	raw := r.files(t).config
	require.Contains(t, raw, old)
	require.NoError(t, os.WriteFile(r.m.ConfigPath(), []byte(strings.Replace(raw, old, new, 1)), 0o600))
	r.unit.load()
}

func (r *routeRig) add(t *testing.T) (PoolPreview, error) {
	t.Helper()
	return r.m.ApplyRoute(context.Background(), r.src, r.state, addMyapp)
}

var (
	addMyapp    = RouteParams{Database: "myapp", On: true, Logins: []string{"myapp_app", "myapp_readonly"}}
	removeMyapp = RouteParams{Database: "myapp", Logins: []string{"myapp_app", "myapp_readonly"}}
)

func requireCode(t *testing.T, err error, want core.Code) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, want, core.CodeOf(err), "%v", err)
}

// The new code depends on RenderConfig staying as it was: an existing file that
// no longer matched would be refused as edited by hand.
func TestRenderConfig_Golden(t *testing.T) {
	pool, err := RecommendPoolForDatabases(100, pg.ProfileMixed, 2)
	require.NoError(t, err)
	got, err := RenderConfig(ConfigParams{
		Pool: pool, ListenPort: 6432, ListenAddr: "127.0.0.1,10.0.0.5",
		Databases: []string{"other", "myapp"}, AuthFile: "/etc/pgbouncer/userlist.txt",
	})
	require.NoError(t, err)
	const path = "testdata/pgbouncer.ini.golden"
	if *update {
		require.NoError(t, os.WriteFile(path, []byte(got), 0o600))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), got)
}

func TestPreviewRoute_ShowsEveryPoolAndWritesNothing(t *testing.T) {
	rig := newRouteRig(t)
	before := rig.files(t)
	delete(rig.src.roles, "myapp_app") // not created yet
	delete(rig.src.roles, "myapp_readonly")

	p := addMyapp
	_, err := rig.m.PreviewRoute(context.Background(), rig.src, rig.state, p)
	requireCode(t, err, core.CodeNotFound)

	p.Pending = true
	got, err := rig.m.PreviewRoute(context.Background(), rig.src, rig.state, p)
	require.NoError(t, err)
	require.True(t, got.Changed)
	require.Empty(t, got.Warnings)
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	require.JSONEq(t, `{"enabled":true,"port":6432,"databases":[
		{"name":"myapp","pool_size_now":null,"pool_size_new":33},
		{"name":"other","pool_size_now":66,"pool_size_new":33}],
		"logins_added":["myapp_app","myapp_readonly"],"logins_removed":[]}`, string(raw))

	require.Equal(t, before, rig.files(t))
	require.Empty(t, rig.unit.writes())
	require.Empty(t, rig.state.setKeys)
}

func TestApplyRoute_AddAndRemoveOnlyReload(t *testing.T) {
	rig := newRouteRig(t)
	before := rig.files(t)

	res, err := rig.add(t)
	require.NoError(t, err)
	require.True(t, res.Changed)
	added := rig.files(t)
	require.Contains(t, added.config, "\nmyapp = host=127.0.0.1 port=5432\n")
	require.Contains(t, added.config, "\nother = host=127.0.0.1 port=5432\n")
	require.Contains(t, added.users, `"myapp_app" "`+testVerifier+`"`)
	settings, err := LoadSettings(context.Background(), rig.state)
	require.NoError(t, err)
	require.Equal(t, []string{"myapp", "other"}, settings.Databases)
	require.Equal(t, []string{"myapp_app", "myapp_readonly", "other_app"}, settings.Roles)

	again, err := rig.add(t)
	require.NoError(t, err)
	require.False(t, again.Changed)
	require.Equal(t, added, rig.files(t))

	res, err = rig.m.ApplyRoute(context.Background(), rig.src, rig.state, removeMyapp)
	require.NoError(t, err)
	require.True(t, res.Changed)
	require.Equal(t, before, rig.files(t))
	reloads := len(rig.unit.writes())

	res, err = rig.m.ApplyRoute(context.Background(), rig.src, rig.state, removeMyapp)
	require.NoError(t, err)
	require.False(t, res.Changed)
	require.Len(t, rig.unit.writes(), reloads, "nothing to take out")

	for _, call := range rig.unit.writes() {
		require.Equal(t, "RELOAD", call)
	}
}

func TestApplyRoute_RefusesBeforeWriting(t *testing.T) {
	tests := map[string]struct {
		arrange func(*testing.T, *routeRig)
		change  RouteParams
		code    core.Code
		says    string
	}{
		"pooler off":          {func(_ *testing.T, r *routeRig) { r.state.kv[EnabledConfigKey] = "false" }, addMyapp, core.CodeSafety, "is off"},
		"pooler never set up": {func(_ *testing.T, r *routeRig) { r.state.kv = map[string]string{} }, addMyapp, core.CodeSafety, "is off"},
		"pooler not running":  {func(_ *testing.T, r *routeRig) { r.unit.state = "failed" }, addMyapp, core.CodeSafety, "not running"},
		"last database":       {nil, RouteParams{Database: "other"}, core.CodeSafety, "only pooled database"},
		"no login left": {func(t *testing.T, r *routeRig) {
			_, err := r.m.ApplyRoute(context.Background(), r.src, r.state, RouteParams{Database: "myapp", On: true})
			require.NoError(t, err)
			r.unit.calls, r.state.setKeys = nil, nil
		}, RouteParams{Database: "myapp", Logins: []string{"other_app"}}, core.CodeSafety, "no login"},
		"postgres down": {func(_ *testing.T, r *routeRig) { r.src.unreachable = true }, addMyapp, core.CodeExec, "unreachable"},
		"login missing": {func(_ *testing.T, r *routeRig) { delete(r.src.roles, "myapp_app") }, addMyapp, core.CodeNotFound, "myapp_app"},
		"catch-all only": {func(t *testing.T, r *routeRig) {
			r.edit(t, "other = ", "* = ")
			r.state.kv[SettingsConfigKey] = strings.Replace(r.state.kv[SettingsConfigKey], `["other"]`, `[]`, 1)
		}, addMyapp, core.CodeSafety, "catch-all"},
		"console SET":             {func(_ *testing.T, r *routeRig) { r.unit.config.sizes["default_pool_size"] = 40 }, addMyapp, core.CodeSafety, "default_pool_size is 40"},
		"max_connections changed": {func(_ *testing.T, r *routeRig) { r.src.maxConns = 200 }, addMyapp, core.CodeSafety, "max_connections"},
		"busy pool":               {func(_ *testing.T, r *routeRig) { r.unit.pools = "other,other_app,1,26\n" }, addMyapp, core.CodeSafety, "needs 34"},
		"busy database":           {func(_ *testing.T, r *routeRig) { r.unit.pools = "other,a,0,20\nother,b,0,20\n" }, addMyapp, core.CodeSafety, "needs 50"},
		"small server": {func(t *testing.T, r *routeRig) {
			r.edit(t, "default_pool_size = 66", "default_pool_size = 7")
		}, addMyapp, core.CodeSafety, "edited by hand"},
		"md5 password": {func(_ *testing.T, r *routeRig) { r.src.roles["other_app"] = "md5abc" }, addMyapp, core.CodeOf(md5Error()), "other_app"},
		"bad name":     {nil, RouteParams{Database: "my app", On: true}, core.CodeValidation, "my app"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rig := newRouteRig(t)
			if tc.arrange != nil {
				tc.arrange(t, rig)
			}
			before := rig.files(t)
			_, err := rig.m.ApplyRoute(context.Background(), rig.src, rig.state, tc.change)
			requireCode(t, err, tc.code)
			require.ErrorContains(t, err, tc.says)
			require.Equal(t, before, rig.files(t))
			require.Empty(t, rig.unit.writes())
			require.Empty(t, rig.state.setKeys)
		})
	}
}

func md5Error() error {
	_, err := RenderUserlist([]UserlistEntry{{Username: "other_app", Verifier: "md5abc"}})
	return err
}

// A reload loads whatever is in the files, and installing them drops whatever
// indiepg did not write. Both are refused, naming the line but not its value.
func TestRouteChanges_RefuseEditedFiles(t *testing.T) {
	const secret = "hunter2hunter2"
	config, users := (*Manager).ConfigPath, (*Manager).UserlistPath
	edit := func(old, new string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, new, 1) }
	}
	tests := map[string]struct {
		file func(*Manager) string
		edit func(string) string
		says string
	}{
		"added setting":   {config, func(s string) string { return s + "auth_query = " + secret + "\n" }, "auth_query"},
		"changed setting": {config, edit("pool_mode = transaction", "pool_mode = session"), "pool_mode"},
		"removed setting": {config, edit("pool_mode = transaction\n", ""), `"pool_mode" is missing`},
		"added comment":   {config, func(s string) string { return s + "# " + secret + "\n" }, "a comment"},
		"other route":     {config, edit("[databases]\n", "[databases]\nlegacy = host=127.0.0.1 port=5432\n"), `"legacy"`},
		"other host":      {config, edit("[databases]\n", "[databases]\nmyapp = host=10.0.0.9 password="+secret+"\n"), "myapp"},
		"catch-all":       {config, edit("[databases]\n", "[databases]\n* = host=127.0.0.1 port=5432\n"), `"*"`},
		"route missing":   {config, edit("other = host=127.0.0.1 port=5432\n", ""), `"other" is missing`},
		"size twice":      {config, func(s string) string { return s + "default_pool_size = 5\n" }, "default_pool_size"},
		"no marker":       {config, edit(ConfigMarker, "# mine"), "not written by indiepg"},
		"other login":     {users, func(s string) string { return s + `"legacy" "` + secret + "\"\n" }, `"legacy"`},
		"odd user line":   {users, func(s string) string { return s + secret + "\n" }, "line"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rig := newRouteRig(t)
			path := tc.file(rig.m)
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			edited := tc.edit(string(raw))
			require.NotEqual(t, string(raw), edited)
			require.NoError(t, os.WriteFile(path, []byte(edited), 0o600))
			before := rig.files(t)

			_, preview := rig.m.PreviewRoute(context.Background(), rig.src, rig.state, addMyapp)
			_, apply := rig.add(t)
			_, reapply := rig.m.Reapply(context.Background(), rig.src, rig.state)
			for _, err := range []error{preview, apply, reapply} {
				requireCode(t, err, core.CodeSafety)
				require.ErrorContains(t, err, tc.says)
				require.NotContains(t, err.Error(), secret)
			}
			require.Equal(t, before, rig.files(t))
			require.Empty(t, rig.unit.writes())
		})
	}

	for name, file := range map[string]func(*Manager) string{"config": config, "users": users} {
		t.Run("missing "+name, func(t *testing.T) {
			rig := newRouteRig(t)
			require.NoError(t, os.Remove(file(rig.m)))
			_, err := rig.add(t)
			requireCode(t, err, core.CodeSafety)
		})
		t.Run("symlinked "+name, func(t *testing.T) {
			rig := newRouteRig(t)
			require.NoError(t, os.Rename(file(rig.m), file(rig.m)+".real"))
			require.NoError(t, os.Symlink(file(rig.m)+".real", file(rig.m)))
			_, err := rig.add(t)
			requireCode(t, err, core.CodeSafety)
			require.ErrorContains(t, err, "symlink")
		})
	}
}

func TestApplyRoute_FailuresAreUndoneWithoutRestart(t *testing.T) {
	const reload, start = "RELOAD", "systemctl start pgbouncer"
	tests := map[string]struct {
		arrange func(*routeRig)
		code    core.Code
		says    string
		calls   []string
	}{
		"rejected":        {func(r *routeRig) { r.unit.reloadErrs = 1 }, core.CodeExec, "undone", []string{reload, reload}},
		"rejected twice":  {func(r *routeRig) { r.unit.reloadErrs = 2 }, core.CodeExec, "does not use them yet", []string{reload, reload}},
		"silently not in": {func(r *routeRig) { r.unit.ignores = 1 }, core.CodeExec, `does not route "myapp"`, []string{reload, reload}},
		"pgbouncer dies":  {func(r *routeRig) { r.unit.diesOn = 1 }, core.CodeExec, "started again", []string{reload, start}},
		"pgbouncer stays down": {func(r *routeRig) { r.unit.diesOn, r.unit.startErr = 1, true }, core.CodeInternal, "it is down",
			[]string{reload, start}},
		"settings not saved": {func(r *routeRig) { r.state.setErr = core.InternalError("disk full") }, core.CodeExec, "undone",
			[]string{reload, reload}},
		"login does not work": {func(r *routeRig) { r.src.roles["myapp_app"] = otherVerifier }, core.CodeExec, `"myapp_app" does not work`,
			[]string{reload, "SET server_login_retry = 0", "SET server_login_retry = 15", reload}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rig := newRouteRig(t)
			good, err := core.ScramVerifier("myapp password")
			require.NoError(t, err)
			rig.src.roles["myapp_app"] = good
			before := rig.files(t)
			tc.arrange(rig)
			change := addMyapp
			change.Proofs = []Proof{{Login: "myapp_app", Password: "myapp password", Databases: []string{"myapp"}}}
			_, err = rig.m.ApplyRoute(context.Background(), rig.src, rig.state, change)
			requireCode(t, err, tc.code)
			require.ErrorContains(t, err, tc.says)
			require.NotContains(t, fmt.Sprintf("%+v", err), "myapp password")
			require.Equal(t, before, rig.files(t))
			require.Equal(t, tc.calls, rig.unit.writes())

			rig.unit.state, rig.unit.reloadErrs, rig.unit.diesOn, rig.state.setErr = "active", 0, 0, nil
			rig.src.roles["myapp_app"] = good
			_, err = rig.m.ApplyRoute(context.Background(), rig.src, rig.state, change)
			require.NoError(t, err, "running it again finishes the job")
			require.Contains(t, rig.files(t).config, "\nmyapp = ")
			require.Contains(t, rig.unit.logins, "myapp_app@myapp")
		})
	}
}

// Undoing a route must not bring back a password that Postgres has replaced.
func TestApplyRoute_UndoKeepsCurrentPasswords(t *testing.T) {
	rig := newRouteRig(t)
	rig.src.roles["other_app"] = otherVerifier
	rig.unit.reloadErrs = 1
	_, err := rig.add(t)
	requireCode(t, err, core.CodeExec)
	require.Equal(t, `"other_app" "`+otherVerifier+"\"\n", rig.files(t).users)
	require.Equal(t, otherVerifier, rig.unit.users["other_app"])
}

// Deleting a database or login in the panel leaves it in the pooler settings.
// A database that is absent for a moment, for example while an import swaps it
// in, must not lose its route because another app was added.
func TestRouteChanges_KeepOtherRoutes(t *testing.T) {
	rig := newRouteRig(t)
	_, err := rig.add(t)
	require.NoError(t, err)
	rig.src.databases = []string{"myapp", "third"}
	delete(rig.src.roles, "other_app")

	warnings, err := rig.m.PreviewReapply(context.Background(), rig.src, rig.state)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], `"other_app"`)
	_, err = rig.m.Reapply(context.Background(), rig.src, rig.state)
	require.NoError(t, err)
	require.NotContains(t, rig.files(t).users, "other_app")

	rig.src.roles["third_app"] = testVerifier
	third := RouteParams{Database: "third", On: true, Logins: []string{"third_app"}}
	preview, err := rig.m.PreviewRoute(context.Background(), rig.src, rig.state, third)
	require.NoError(t, err)
	require.Len(t, preview.Warnings, 2)
	require.Equal(t, []string{"other_app"}, preview.LoginsRemoved)
	require.Equal(t, "other", preview.Databases[1].Name)
	require.NotNil(t, preview.Databases[1].New)
	_, err = rig.m.ApplyRoute(context.Background(), rig.src, rig.state, third)
	require.NoError(t, err)
	require.Equal(t, []string{"myapp", "other", "third"}, rig.unit.config.routes)
}

// A process killed between two writes leaves any mix of old and new files and
// settings. Running the same change again must finish it, and must reload even
// if the files are already right.
func TestApplyRoute_RepairsAKilledRun(t *testing.T) {
	for _, change := range []RouteParams{addMyapp, removeMyapp} {
		for _, steps := range []int{1, 2} {
			rig := newRouteRig(t)
			if !change.On {
				_, err := rig.add(t)
				require.NoError(t, err)
			}
			before := rig.files(t)
			_, err := rig.m.ApplyRoute(context.Background(), rig.src, rig.state, change)
			require.NoError(t, err)
			after := rig.files(t)

			// Back to a run killed after writing `steps` of the two files.
			if steps < 2 {
				require.NoError(t, os.WriteFile(rig.m.UserlistPath(), []byte(before.users), 0o600))
			}
			rig.state.kv[SettingsConfigKey] = before.settings

			status, err := rig.m.Routes(context.Background(), rig.state)
			require.NoError(t, err)
			if change.On && steps == 2 {
				require.Equal(t, change.Logins, status.Unsaved)
			} else {
				require.Empty(t, status.Unsaved)
			}

			// A repair that cannot save the settings fails, but can be repeated.
			rig.state.setErr = core.InternalError("database is locked")
			_, err = rig.m.ApplyRoute(context.Background(), rig.src, rig.state, change)
			require.Error(t, err)
			rig.state.setErr = nil
			rig.unit.calls = nil

			res, err := rig.m.ApplyRoute(context.Background(), rig.src, rig.state, change)
			require.NoError(t, err)
			require.True(t, res.Changed)
			require.Equal(t, after, rig.files(t))
			require.Equal(t, []string{"RELOAD"}, rig.unit.writes())
		}
	}
}

// A deletion killed after the pooler's files were written and before the settings
// were saved must not stand in the way of every other database until it is run again.
func TestAnUnfinishedRemovalDoesNotBlockOthers(t *testing.T) {
	killed := func(t *testing.T) *routeRig {
		rig := newRouteRig(t)
		_, err := rig.add(t)
		require.NoError(t, err)
		before := rig.files(t)
		_, err = rig.m.ApplyRoute(context.Background(), rig.src, rig.state, removeMyapp)
		require.NoError(t, err)
		rig.state.kv[SettingsConfigKey] = before.settings
		rig.src.databases = []string{"other", "third"}
		return rig
	}
	t.Run("another route", func(t *testing.T) {
		rig := killed(t)
		_, err := rig.m.ApplyRoute(context.Background(), rig.src, rig.state,
			RouteParams{Database: "third", On: true, Logins: []string{"other_app"}})
		require.NoError(t, err)
		settings, err := LoadSettings(context.Background(), rig.state)
		require.NoError(t, err)
		require.Equal(t, []string{"other", "third"}, settings.Databases)
		require.Equal(t, settings.Databases, rig.unit.config.routes)
	})
	t.Run("a password", func(t *testing.T) {
		rig := killed(t)
		_, err := rig.m.PreviewReapply(context.Background(), rig.src, rig.state)
		require.NoError(t, err)
		_, err = rig.m.Reapply(context.Background(), rig.src, rig.state)
		require.NoError(t, err)
	})
	t.Run("the same removal, and its logins stay", func(t *testing.T) {
		rig := killed(t)
		res, err := rig.m.ApplyRoute(context.Background(), rig.src, rig.state, RouteParams{Database: "myapp"})
		require.NoError(t, err)
		require.True(t, res.Changed)
		settings, err := LoadSettings(context.Background(), rig.state)
		require.NoError(t, err)
		require.Equal(t, []string{"other"}, settings.Databases)
	})
	// Without any database the settings would mean all of them.
	t.Run("no database is left", func(t *testing.T) {
		rig := killed(t)
		rig.src.databases = []string{"third"}
		settings := rig.state.kv[SettingsConfigKey]
		rig.state.kv[SettingsConfigKey] = strings.Replace(settings, `["myapp","other"]`, `["myapp"]`, 1)
		require.NotEqual(t, settings, rig.state.kv[SettingsConfigKey])
		_, err := rig.m.PreviewReapply(context.Background(), rig.src, rig.state)
		requireCode(t, err, core.CodeSafety)
		require.ErrorContains(t, err, `the route of "myapp" is missing`)
	})
	// A route that somebody took out of the file by hand is still reported.
	t.Run("a database that is there", func(t *testing.T) {
		rig := killed(t)
		rig.src.databases = append(rig.src.databases, "myapp")
		_, err := rig.m.PreviewReapply(context.Background(), rig.src, rig.state)
		requireCode(t, err, core.CodeSafety)
		require.ErrorContains(t, err, `the route of "myapp" is missing`)
	})
}

func TestReapply_RefreshesOnlyTheUserList(t *testing.T) {
	const oldPassword, newPassword = "old password 1", "new password 2"
	rig := newRouteRig(t)
	before := rig.files(t)
	_, err := rig.m.PreviewReapply(context.Background(), rig.src, rig.state, "other_app")
	require.NoError(t, err)
	require.Equal(t, before, rig.files(t))
	require.Empty(t, rig.unit.writes())

	rig.src.roles["other_app"], err = core.ScramVerifier(newPassword)
	require.NoError(t, err)
	rig.src.unreachable = true // the pool sizes are not needed
	proof := Proof{Login: "other_app", Password: newPassword, Databases: []string{"other"}}
	changed, err := rig.m.Reapply(context.Background(), rig.src, rig.state, proof)
	require.NoError(t, err)
	require.True(t, changed)
	after := rig.files(t)
	require.Equal(t, before.config, after.config)
	require.Contains(t, after.users, rig.src.roles["other_app"])
	require.Empty(t, rig.state.setKeys)
	require.Equal(t, []string{"RELOAD"}, rig.unit.writes())
	require.Equal(t, []string{"other_app@other"}, rig.unit.logins)

	// The old password is not what Postgres has: never report success.
	proof.Password = oldPassword
	_, err = rig.m.Reapply(context.Background(), rig.src, rig.state, proof)
	requireCode(t, err, core.CodeExec)
	require.Equal(t, after, rig.files(t))
}

// An app that reconnected during the rotation makes PgBouncer refuse the login
// for server_login_retry. The proof switches that wait off and on again.
func TestReapply_EndsTheRefusalWindow(t *testing.T) {
	const password = "new password 2"
	rig := newRouteRig(t)
	var err error
	rig.src.roles["other_app"], err = core.ScramVerifier(password)
	require.NoError(t, err)
	rig.unit.stuck = map[string]bool{"other": true}
	_, err = rig.m.Reapply(context.Background(), rig.src, rig.state,
		Proof{Login: "other_app", Password: password, Databases: []string{"other"}})
	require.NoError(t, err)
	require.Equal(t, []string{"RELOAD", "SET server_login_retry = 0", "SET server_login_retry = 15"}, rig.unit.writes())
	require.Equal(t, "15", rig.unit.retry)
}

// A run killed between writing the list and reloading leaves files that are
// already right. Running it again must reload all the same.
func TestReapply_RepairsAKilledRun(t *testing.T) {
	const password = "new password 2"
	rig := newRouteRig(t)
	verifier, err := core.ScramVerifier(password)
	require.NoError(t, err)
	rig.src.roles["other_app"] = verifier
	_, err = rig.m.EnsureUserlist(context.Background(), []UserlistEntry{{Username: "other_app", Verifier: verifier}})
	require.NoError(t, err)
	require.Equal(t, testVerifier, rig.unit.users["other_app"], "PgBouncer has not seen it")

	proof := Proof{Login: "other_app", Password: password, Databases: []string{"other"}}
	changed, err := rig.m.Reapply(context.Background(), rig.src, rig.state, proof)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, []string{"RELOAD"}, rig.unit.writes())
	require.Equal(t, []string{"other_app@other"}, rig.unit.logins)
}

// Postgres has the new password by then; the old list would lock the login out.
func TestReapply_NeverPutsTheOldListBack(t *testing.T) {
	rig := newRouteRig(t)
	rig.src.roles["other_app"], rig.unit.reloadErrs = otherVerifier, 1
	_, err := rig.m.Reapply(context.Background(), rig.src, rig.state)
	requireCode(t, err, core.CodeExec)
	require.Contains(t, rig.files(t).users, otherVerifier)
	_, err = rig.m.Reapply(context.Background(), rig.src, rig.state)
	require.NoError(t, err)
	require.Equal(t, otherVerifier, rig.unit.users["other_app"])
}

func TestReapply_CatchAllAndUnloadedFiles(t *testing.T) {
	rig := newRouteRig(t)
	rig.edit(t, "other = ", "* = ")
	rig.state.kv[SettingsConfigKey] = strings.Replace(rig.state.kv[SettingsConfigKey], `["other"]`, `[]`, 1)
	_, err := rig.m.PreviewReapply(context.Background(), rig.src, rig.state)
	require.NoError(t, err)
	_, err = rig.m.Reapply(context.Background(), rig.src, rig.state)
	require.NoError(t, err)

	rig = newRouteRig(t)
	rig.unit.config.sizes["min_pool_size"] = 3 // a SET, or an edit nobody loaded
	_, err = rig.m.PreviewReapply(context.Background(), rig.src, rig.state, "other_app")
	requireCode(t, err, core.CodeSafety)
	require.ErrorContains(t, err, "min_pool_size")
}

func TestPoolerHost(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1": "127.0.0.1", "*": "127.0.0.1", "10.0.0.5,127.0.0.1": "127.0.0.1", "10.0.0.5": "10.0.0.5", "::1": "::1",
	} {
		require.Equal(t, want, poolerHost(addr))
	}
}

func TestRoutes(t *testing.T) {
	rig := newRouteRig(t)
	got, err := rig.m.Routes(context.Background(), rig.state)
	require.NoError(t, err)
	require.True(t, got.Pooled("other"))
	require.False(t, got.Pooled("myapp"))
	require.True(t, got.Accepts("other_app"))
	require.Equal(t, 66, *got.PoolSize)
	require.Empty(t, rig.unit.calls)

	settings, err := LoadSettings(context.Background(), rig.state)
	require.NoError(t, err)
	settings.Databases = nil
	require.NoError(t, saveSettings(context.Background(), rig.state, settings))
	got, err = rig.m.Routes(context.Background(), rig.state)
	require.NoError(t, err)
	require.True(t, got.Pooled("other"))
	require.True(t, got.Pooled("myapp"), "a pooler without chosen databases routes all of them")

	rig.state.kv[EnabledConfigKey] = "false"
	got, err = rig.m.Routes(context.Background(), rig.state)
	require.NoError(t, err)
	require.False(t, got.Enabled)
	require.False(t, got.Pooled("myapp"))
	require.False(t, got.Pooled("other"))
	require.Nil(t, got.PoolSize)
}
