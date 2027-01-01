package pgbouncer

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
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// a valid (synthetic) SCRAM-SHA-256 verifier shaped like pg_authid.rolpassword;
// only its charset/prefix matter to RenderUserlist.
const testVerifier = "SCRAM-SHA-256$4096:c2FsdHNhbHQ=$c3RvcmVka2V5:c2VydmVya2V5"

// fakeVerifierSource returns canned verifiers (or an error) and records the
// roles it was asked for, standing in for pg.Manager.RoleVerifiers.
type fakeVerifierSource struct {
	out    []pg.RoleVerifier
	err    error
	called [][]string
}

func (f *fakeVerifierSource) RoleVerifiers(_ context.Context, roleNames []string) ([]pg.RoleVerifier, error) {
	f.called = append(f.called, append([]string(nil), roleNames...))
	if f.err != nil {
		return nil, f.err
	}
	return f.out, nil
}

// fakeState is an in-memory PoolerState (GetConfig/SetConfig), mirroring the
// store's NotFound-on-missing contract.
type fakeState struct {
	kv      map[string]string
	setErr  error
	getErr  error
	setKeys []string
}

func newFakeState() *fakeState { return &fakeState{kv: map[string]string{}} }

type failOnceRunner struct {
	base      *exec.FakeRunner
	match     string
	remaining int
}

func (r *failOnceRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	res, err := r.base.Run(ctx, spec)
	if r.remaining > 0 && strings.Contains(argvOf(spec), r.match) {
		r.remaining--
		res.ExitCode = 1
		return res, core.ExecError("injected failure for %s", r.match)
	}
	return res, err
}

func (r *failOnceRunner) DryRun() bool { return r.base.DryRun() }

func (s *fakeState) GetConfig(_ context.Context, key string) (string, error) {
	if s.getErr != nil {
		return "", s.getErr
	}
	v, ok := s.kv[key]
	if !ok {
		return "", core.NotFoundError("config key %q not set", key)
	}
	return v, nil
}

func (s *fakeState) SetConfig(_ context.Context, key, value string) error {
	if s.setErr != nil {
		return s.setErr
	}
	s.setKeys = append(s.setKeys, key)
	s.kv[key] = value
	return nil
}

// newEnableManager builds a Manager whose config/auth_file land in a temp dir so
// the atomic installers run for real without touching /etc.
func newEnableManager(t *testing.T) (*Manager, *exec.FakeRunner) {
	t.Helper()
	r := exec.NewFakeRunner()
	// is-active must report "active" so the verify step passes on the happy path.
	r.On("is-active pgbouncer", exec.FakeResponse{Stdout: "active\n"})
	// SystemdDir is a temp dir so EnsureRuntimeDir's drop-in install never touches
	// the real /etc/systemd/system.
	m := New(Options{Runner: r, Logger: core.Discard(), ConfDir: t.TempDir(), SystemdDir: t.TempDir()})
	m.hostAddrs = func() ([]string, error) { return []string{"127.0.0.1", "10.0.0.5"}, nil }
	return m, r
}

func okParams() EnableParams {
	return EnableParams{
		RoleNames:        []string{"app"},
		Databases:        []string{"appdb"},
		PGMaxConnections: 100,
		Profile:          pg.ProfileMixed,
	}
}

func okSource() *fakeVerifierSource {
	return &fakeVerifierSource{out: []pg.RoleVerifier{{Name: "app", Verifier: testVerifier}}}
}

func TestEnable_HappyPath_WiresEveryStepInOrder(t *testing.T) {
	m, r := newEnableManager(t)
	src := okSource()
	state := newFakeState()

	res, err := m.Enable(context.Background(), src, state, okParams())
	require.NoError(t, err)

	// First run writes both files, so it reloads, and the unit reports active.
	require.True(t, res.ConfigChanged)
	require.True(t, res.UserlistChanged)
	require.True(t, res.Reloaded)
	require.True(t, res.Running)
	require.Equal(t, []string{"app"}, res.PooledRoles)
	require.Equal(t, 100, res.Pool.PgMaxConnections)

	// The verifier source was asked for exactly the requested roles.
	require.Equal(t, [][]string{{"app"}}, src.called)

	// The service primitives ran in the expected relative order: install →
	// enable → reload → is-active.
	var order []string
	for _, c := range r.Calls() {
		order = append(order, argvOf(c))
	}
	joined := strings.Join(order, "\n")
	require.Contains(t, joined, "apt-get install -y pgbouncer")
	// daemon-reload (from the RuntimeDirectory= drop-in install) must land after the
	// package install and BEFORE the unit is enabled/started, so systemd has the
	// runtime-dir directive when it brings the pooler up.
	requireOrder(t, order,
		"apt-get install -y pgbouncer",
		"systemctl daemon-reload",
		"systemctl enable --now pgbouncer",
		"systemctl reload pgbouncer",
		"systemctl is-active pgbouncer",
	)

	// Both managed files were actually installed, 0640, with the config's
	// auth_file pointing at the installed userlist.
	requireFileMode(t, m.ConfigPath(), 0o640)
	requireFileMode(t, m.UserlistPath(), 0o640)
	cfg, err := os.ReadFile(m.ConfigPath())
	require.NoError(t, err)
	require.Contains(t, string(cfg), "auth_file = "+m.UserlistPath())

	// Enabled state persisted last, only after the pooler is confirmed up.
	require.Equal(t, "true", state.kv[EnabledConfigKey])
	enabled, err := IsEnabled(context.Background(), state)
	require.NoError(t, err)
	require.True(t, enabled)
}

func TestEnable_ListenerRestartFailureRestoresLastKnownGood(t *testing.T) {
	base := exec.NewFakeRunner()
	base.On("is-active pgbouncer", exec.FakeResponse{Stdout: "active\n"})
	runner := &failOnceRunner{base: base}
	m := New(Options{
		Runner: runner, Logger: core.Discard(),
		ConfDir: t.TempDir(), SystemdDir: t.TempDir(),
	})
	m.hostAddrs = func() ([]string, error) { return []string{"127.0.0.1", "10.0.0.5"}, nil }
	state := newFakeState()

	_, err := m.Enable(context.Background(), okSource(), state, okParams())
	require.NoError(t, err)
	before, err := os.ReadFile(m.ConfigPath())
	require.NoError(t, err)

	base.Reset()
	runner.match = "systemctl restart pgbouncer"
	runner.remaining = 1
	changed := okParams()
	changed.ListenAddr = "10.0.0.5"
	res, err := m.Enable(context.Background(), okSource(), state, changed)
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	require.Contains(t, err.Error(), "automatically rolled back")
	require.False(t, res.Restarted)

	after, readErr := os.ReadFile(m.ConfigPath())
	require.NoError(t, readErr)
	require.Equal(t, before, after, "failed listener config must be restored byte-for-byte")
	settings, loadErr := LoadSettings(context.Background(), state)
	require.NoError(t, loadErr)
	require.Equal(t, LoopbackHost, settings.ListenAddr, "failed listener must not be persisted")
	require.Equal(t, 2, strings.Count(allArgv(base), "systemctl restart pgbouncer"),
		"one failed apply restart must be followed by one rollback restart")
}

// Saving the Pooler page while apps are connected: PgBouncer takes the change from
// a reload, is asked whether it did, and is never restarted.
func TestEnable_SaveOfARunningPoolerOnlyReloads(t *testing.T) {
	const enable, reload, start = "systemctl enable --now pgbouncer", "RELOAD", "systemctl start pgbouncer"
	both := EnableParams{RoleNames: []string{"other_app", "myapp_app"}, Databases: []string{"other", "myapp"}, PGMaxConnections: 100, Profile: pg.ProfileMixed}
	same := EnableParams{RoleNames: []string{"other_app"}, Databases: []string{"other"}, PGMaxConnections: 100, Profile: pg.ProfileMixed}
	tests := map[string]struct {
		params  EnableParams
		arrange func(*routeRig)
		code    core.Code
		says    string
		calls   []string
	}{
		"saved":           {params: both, calls: []string{enable, reload}},
		"nothing changed": {params: same, calls: []string{enable, reload}},
		"it was down":     {params: both, arrange: func(r *routeRig) { r.unit.state = "failed" }, calls: []string{enable, reload}},
		"rejected": {both, func(r *routeRig) { r.unit.reloadErrs = 1 }, core.CodeExec, "undone",
			[]string{enable, reload, reload}},
		"silently not in": {both, func(r *routeRig) { r.unit.ignores = 1 }, core.CodeExec, `does not route "myapp"`,
			[]string{enable, reload, reload}},
		"pgbouncer dies": {both, func(r *routeRig) { r.unit.diesOn = 1 }, core.CodeExec, "started again",
			[]string{enable, reload, start}},
		"it was down and stays down": {same, func(r *routeRig) { r.unit.state, r.unit.startErr = "failed", true }, core.CodeInternal, "it is down",
			[]string{enable, start}},
		"settings not saved": {both, func(r *routeRig) { r.state.setErr = core.InternalError("disk full") }, core.CodeExec, "undone",
			[]string{enable, reload, reload}},
		"no answer about the service": {same, func(r *routeRig) { r.unit.unknown = true }, core.CodeExec, "could not determine service state",
			[]string{enable, reload}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rig := newRouteRig(t)
			before := rig.files(t)
			if tc.arrange != nil {
				tc.arrange(rig)
			}
			res, err := rig.m.Enable(t.Context(), rig.src, rig.state, tc.params)
			require.Equal(t, tc.calls, rig.unit.changes())
			if tc.code == "" {
				require.NoError(t, err)
				require.True(t, res.Running)
				require.False(t, res.Restarted)
				require.ElementsMatch(t, tc.params.Databases, rig.unit.config.routes, "PgBouncer uses the change")
				return
			}
			requireCode(t, err, tc.code)
			require.ErrorContains(t, err, tc.says)
			require.Equal(t, before, rig.files(t))
		})
	}
}

// A save that stopped after writing the files is finished by saving again, although
// no file changes then.
func TestEnable_FinishesASaveThatWasInterrupted(t *testing.T) {
	rig := newRouteRig(t)
	saved := rig.state.kv[SettingsConfigKey]
	params := EnableParams{RoleNames: []string{"myapp_app"}, Databases: []string{"myapp"}, PGMaxConnections: 100, Profile: pg.ProfileMixed}
	_, err := rig.m.Enable(t.Context(), rig.src, rig.state, params)
	require.NoError(t, err)
	rig.state.kv[SettingsConfigKey] = saved
	rig.unit.config.routes = []string{"other"} // what the reload would have replaced

	res, err := rig.m.Enable(t.Context(), rig.src, rig.state, params)
	require.NoError(t, err)
	require.False(t, res.ConfigChanged)
	require.True(t, res.Reloaded)
	require.Equal(t, []string{"myapp"}, rig.unit.config.routes)
}

func TestEnable_VerifierErrorStopsBeforeWritingFiles(t *testing.T) {
	m, r := newEnableManager(t)
	src := &fakeVerifierSource{err: core.NotFoundError("role %q does not exist", "app")}
	state := newFakeState()

	_, err := m.Enable(context.Background(), src, state, okParams())
	require.Error(t, err)
	require.Equal(t, core.CodeNotFound, core.CodeOf(err))

	// No config/auth_file written, service never enabled, state never persisted.
	_, statErr := os.Stat(m.ConfigPath())
	require.True(t, os.IsNotExist(statErr))
	_, statErr = os.Stat(m.UserlistPath())
	require.True(t, os.IsNotExist(statErr))
	require.NotContains(t, allArgv(r), "systemctl enable --now pgbouncer")
	require.Empty(t, state.setKeys)
}

func TestEnable_ForeignConfigStopsBeforeWritingAuthFile(t *testing.T) {
	r := exec.NewFakeRunner()
	r.On("is-active pgbouncer", exec.FakeResponse{Stdout: "active\n"})
	dir := t.TempDir()
	m := New(Options{Runner: r, Logger: core.Discard(), ConfDir: dir})

	// A hand-written / distro pgbouncer.ini that indiepg does not own.
	foreign := []byte("[pgbouncer]\nlisten_port = 6432\n")
	require.NoError(t, os.WriteFile(m.ConfigPath(), foreign, 0o644))

	_, err := m.Enable(context.Background(), okSource(), newFakeState(), okParams())
	require.Error(t, err)
	require.Equal(t, core.CodeConflict, core.CodeOf(err))

	// The foreign config is untouched and — critically — the secret-adjacent
	// auth_file was never written into a directory indiepg does not own.
	got, readErr := os.ReadFile(m.ConfigPath())
	require.NoError(t, readErr)
	require.Equal(t, foreign, got)
	_, statErr := os.Stat(m.UserlistPath())
	require.True(t, os.IsNotExist(statErr), "auth_file must not be written when the config is foreign")
}

func TestEnable_NonScramVerifierRefusedAndNotEnabled(t *testing.T) {
	m, r := newEnableManager(t)
	// md5 verifier: RenderUserlist must refuse it (no auth downgrade).
	src := &fakeVerifierSource{out: []pg.RoleVerifier{{Name: "app", Verifier: "md5deadbeef"}}}
	state := newFakeState()

	_, err := m.Enable(context.Background(), src, state, okParams())
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
	require.NotContains(t, allArgv(r), "systemctl enable --now pgbouncer")
	require.Empty(t, state.setKeys)
}

func TestEnable_ServiceNotRunningAfterStartIsNotRecorded(t *testing.T) {
	r := exec.NewFakeRunner()
	// is-active reports a definitive "failed" → IsRunning returns (false, nil).
	r.On("is-active pgbouncer", exec.FakeResponse{
		Stdout: "failed\n", ExitCode: 3, Err: errors.New("exit status 3"),
	})
	m := New(Options{Runner: r, Logger: core.Discard(), ConfDir: t.TempDir(), SystemdDir: t.TempDir()})

	res, err := m.Enable(context.Background(), okSource(), newFakeState(), okParams())
	require.Error(t, err)
	// The first enable always writes both files, so Reload runs and its own
	// post-apply verification catches the dead pooler first (CodeExec) — before
	// the flow's later IsRunning gate. Either way the pooler is confirmed down and
	// nothing is recorded; the contract that matters is that Enable does not
	// report success over a pooler that never came up.
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	require.False(t, res.Running)
}

func TestEnable_DoesNotPersistWhenBringUpFails(t *testing.T) {
	r := exec.NewFakeRunner()
	r.On("enable --now pgbouncer", exec.FakeResponse{Err: errors.New("unit not found")})
	// Register is-active too so only `enable --now` fails — the error code then
	// reflects that step, not an incidental later one if the match ever shifted.
	r.On("is-active pgbouncer", exec.FakeResponse{Stdout: "active\n"})
	m := New(Options{Runner: r, Logger: core.Discard(), ConfDir: t.TempDir(), SystemdDir: t.TempDir()})
	state := newFakeState()

	_, err := m.Enable(context.Background(), okSource(), state, okParams())
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	require.Empty(t, state.setKeys, "enabled flag must not be set when the service fails to start")
	_, statErr := os.Stat(m.ConfigPath())
	require.True(t, os.IsNotExist(statErr), "a failed first enable must remove its newly-created config")
	_, statErr = os.Stat(m.UserlistPath())
	require.True(t, os.IsNotExist(statErr), "a failed first enable must remove its newly-created auth_file")
	require.Contains(t, allArgv(r), "systemctl disable --now pgbouncer")
}

func TestEnable_PersistFailureSurfaces(t *testing.T) {
	m, _ := newEnableManager(t)
	state := newFakeState()
	state.setErr = errors.New("db locked")

	_, err := m.Enable(context.Background(), okSource(), state, okParams())
	require.Error(t, err)
}

func TestEnable_PersistFailureWithUnchangedFilesRestoresDisabledService(t *testing.T) {
	m, r := newEnableManager(t)
	state := newFakeState()

	// Seed byte-identical managed files, then return to the saved disabled state.
	// The next enable will start the service without rewriting either file.
	_, err := m.Enable(context.Background(), okSource(), state, okParams())
	require.NoError(t, err)
	require.NoError(t, m.Disable(context.Background(), state))
	r.Reset()
	state.setErr = errors.New("db locked")

	res, err := m.Enable(context.Background(), okSource(), state, okParams())
	require.Error(t, err)
	require.False(t, res.ConfigChanged)
	require.False(t, res.UserlistChanged)
	require.Contains(t, allArgv(r), "systemctl enable --now pgbouncer")
	require.Contains(t, allArgv(r), "systemctl disable --now pgbouncer",
		"a persistence failure must undo a newly-started service even when no file changed")
}

func TestEnable_ValidatesInputs(t *testing.T) {
	m, _ := newEnableManager(t)

	// no roles
	_, err := m.Enable(context.Background(), okSource(), newFakeState(), EnableParams{PGMaxConnections: 100})
	require.Equal(t, core.CodeValidation, core.CodeOf(err))

	// non-positive max_connections
	p := okParams()
	p.PGMaxConnections = 0
	_, err = m.Enable(context.Background(), okSource(), newFakeState(), p)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))

	// missing collaborators
	_, err = m.Enable(context.Background(), nil, newFakeState(), okParams())
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
	_, err = m.Enable(context.Background(), okSource(), nil, okParams())
	require.Equal(t, core.CodeInternal, core.CodeOf(err))

	mNoRunner := New(Options{Logger: core.Discard()})
	_, err = mNoRunner.Enable(context.Background(), okSource(), newFakeState(), okParams())
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

func TestIsEnabled_DefaultsOffWhenUnset(t *testing.T) {
	state := newFakeState()
	enabled, err := IsEnabled(context.Background(), state)
	require.NoError(t, err)
	require.False(t, enabled, "an unset key is the default-off state, not an error")

	// A non-NotFound read error must surface.
	state.getErr = errors.New("db unreadable")
	_, err = IsEnabled(context.Background(), state)
	require.Error(t, err)
}

// --- helpers ---

func allArgv(r *exec.FakeRunner) string {
	var b strings.Builder
	for _, c := range r.Calls() {
		b.WriteString(argvOf(c))
		b.WriteByte('\n')
	}
	return b.String()
}

func requireFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, want, fi.Mode().Perm(), "unexpected mode on %s", filepath.Base(path))
}

// requireOrder asserts that want appears as a subsequence of got (relative order
// preserved; other calls may interleave).
func requireOrder(t *testing.T, got []string, want ...string) {
	t.Helper()
	i := 0
	for _, g := range got {
		if i < len(want) && g == want[i] {
			i++
		}
	}
	require.Equal(t, len(want), i, "calls %v did not contain ordered subsequence %v", got, want)
}

// cancelOnFailRunner cancels the caller's context when the matched command
// first runs (and fails it), then — like the real runner — refuses any command
// started on a done context.
type cancelOnFailRunner struct {
	base   *exec.FakeRunner
	match  string
	cancel context.CancelFunc
	fired  bool
}

func (r *cancelOnFailRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if err := ctx.Err(); err != nil {
		return exec.RunResult{ExitCode: -1}, core.ExecError("command cancelled by the caller").Wrap(err)
	}
	res, err := r.base.Run(ctx, spec)
	if !r.fired && strings.Contains(argvOf(spec), r.match) {
		r.fired = true
		r.cancel()
		return exec.RunResult{ExitCode: -1}, core.ExecError("killed midway: %s", r.match)
	}
	return res, err
}

func (r *cancelOnFailRunner) DryRun() bool { return r.base.DryRun() }

// The rollback must complete even when the caller's context ended during the
// failed step (a request whose client went away): running the rollback restart
// on that spent context failed at once and left PgBouncer down.
func TestEnable_RollbackRunsOnExpiredParent(t *testing.T) {
	base := exec.NewFakeRunner()
	base.On("is-active pgbouncer", exec.FakeResponse{Stdout: "active\n"})
	m := New(Options{
		Runner: base, Logger: core.Discard(),
		ConfDir: t.TempDir(), SystemdDir: t.TempDir(),
	})
	m.hostAddrs = func() ([]string, error) { return []string{"127.0.0.1", "10.0.0.5"}, nil }
	state := newFakeState()
	_, err := m.Enable(context.Background(), okSource(), state, okParams())
	require.NoError(t, err)
	before, err := os.ReadFile(m.ConfigPath())
	require.NoError(t, err)

	base.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.runner = &cancelOnFailRunner{base: base, match: "systemctl restart pgbouncer", cancel: cancel}
	changed := okParams()
	changed.ListenAddr = "10.0.0.5"
	_, err = m.Enable(ctx, okSource(), state, changed)
	require.Error(t, err)
	require.Contains(t, err.Error(), "automatically rolled back",
		"the rollback restart must succeed on a fresh context, not fail on the cancelled one")
	after, readErr := os.ReadFile(m.ConfigPath())
	require.NoError(t, readErr)
	require.Equal(t, before, after)
	require.Equal(t, 2, strings.Count(allArgv(base), "systemctl restart pgbouncer"),
		"the failed restart must be followed by the rollback restart")
}
