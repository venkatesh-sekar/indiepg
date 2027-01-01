package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbadmin"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
)

const (
	appPassword  = "app-password-0123456789abcdef"
	readPassword = "read-password-0123456789abcdef"
	bothOnStdin  = `{"app":"` + appPassword + `","readonly":"` + readPassword + `"}`
)

// fakeService answers every command with err, after asking for the passwords
// like the real one does.
type fakeService struct {
	until     time.Time // the deadline a create was given
	dbService           // panics for what a test does not expect

	state   dbmodel.State
	err     error
	confirm *dbadmin.Confirm

	calls     []string
	create    dbadmin.CreateRequest
	update    dbadmin.UpdateRequest
	readonly  dbadmin.ReadonlyRequest
	rotate    dbadmin.RotateRequest
	loginID   string           // dbmodel.Login.ID of the login to rotate
	present   dbmodel.Password // what Postgres stores of its password
	passwords []string
	working   []string // the logins that have the password an unfinished run saved
	resumed   bool
}

func answer[T any](f *fakeService, command string, dryRun bool, err error, data *T) (dbadmin.Envelope[T], error) {
	f.calls = append(f.calls, command)
	if err == nil && !dryRun {
		err = f.err
	}
	env := dbadmin.Envelope[T]{Schema: 1, OK: err == nil, Command: "db " + command, DryRun: dryRun}
	if err != nil {
		env.Error = dbadmin.Failure(env.Command, dryRun, err).Error
		env.Confirm = f.confirm
		return env, err
	}
	env.Data, env.Changed = data, !dryRun
	return env, nil
}

func (f *fakeService) got(c dbadmin.Credential, err error) error {
	if err == nil && c.Renew != nil && len(f.working) == 0 {
		c, err = c.Renew()
	}
	f.passwords = append(f.passwords, c.Password.Reveal())
	return err
}

func (f *fakeService) List(context.Context) (dbadmin.Envelope[dbadmin.ListData], error) {
	return answer(f, "list", false, nil, &dbadmin.ListData{})
}

func (f *fakeService) Show(_ context.Context, name string) (dbadmin.Envelope[dbadmin.ShowData], error) {
	return answer(f, "show", false, nil, &dbadmin.ShowData{Database: dbadmin.DatabaseView{Database: dbmodel.Database{Name: name}}})
}

func (f *fakeService) Create(ctx context.Context, r dbadmin.CreateRequest) (dbadmin.Envelope[dbadmin.CreateData], error) {
	f.create = r
	f.until, _ = ctx.Deadline()
	var err error
	data := &dbadmin.CreateData{}
	if !r.DryRun {
		var c dbadmin.AppCredentials
		c, err = r.Passwords(ctx, f.state)
		if err == nil && c.Renew != nil {
			f.resumed = true
			if renew := slices.DeleteFunc([]string{r.Database + "_app", r.Database + "_readonly"}, func(l string) bool { return slices.Contains(f.working, l) }); len(renew) > 0 {
				c, err = c.Renew(renew)
			}
		}
		f.passwords = append(f.passwords, c.App.Reveal(), c.Readonly.Reveal())
		if c.File != "" {
			data.CredentialsFile = &c.File
		}
	}
	return answer(f, "create", r.DryRun, err, data)
}

func (f *fakeService) Update(_ context.Context, r dbadmin.UpdateRequest) (dbadmin.Envelope[dbadmin.UpdateData], error) {
	f.update = r
	return answer(f, "update", r.DryRun, nil, &dbadmin.UpdateData{})
}

func (f *fakeService) AddReadonly(ctx context.Context, r dbadmin.ReadonlyRequest) (dbadmin.Envelope[dbadmin.ReadonlyData], error) {
	f.readonly = r
	var err error
	if !r.DryRun {
		err = f.got(r.Password(ctx, f.state))
	}
	return answer(f, "add-readonly", r.DryRun, err, &dbadmin.ReadonlyData{Database: r.Database, Login: r.Login})
}

func (f *fakeService) Rotate(ctx context.Context, r dbadmin.RotateRequest) (dbadmin.Envelope[dbadmin.RotateData], error) {
	f.rotate = r
	var err error
	if !r.DryRun {
		if r.Found != nil {
			r.Found(dbmodel.Login{Name: r.Login, ID: f.loginID, Verifier: f.present})
		}
		err = f.got(r.Password(ctx, f.state))
	}
	return answer(f, "rotate-password", r.DryRun, err, &dbadmin.RotateData{Login: r.Login})
}

type dbRig struct {
	t      *testing.T
	svc    *fakeService
	cli    *dbCLI
	state  string
	opened int
	panel  error
	locked func(context.Context) error // what the service was given
}

func newDBRig(t *testing.T) *dbRig {
	dir := t.TempDir()
	r := &dbRig{t: t, svc: &fakeService{state: dbmodel.StateAbsent}, state: filepath.Join(dir, "state.db")}
	require.NoError(t, os.WriteFile(r.state, nil, 0o600))
	r.cli = &dbCLI{
		euid: func() int { return 0 }, credentialsDir: dir,
		checkPanel: func(context.Context, string) error { return r.panel },
		open: func(_ context.Context, _, _ string, locked func(context.Context) error) (dbService, func(), error) {
			r.opened++
			r.locked = locked
			return r.svc, func() {}, nil
		},
	}
	return r
}

type outcome struct {
	code           int
	stdout, stderr string
}

// run runs "indiepg db args..." with stdin as its standard input.
func (r *dbRig) run(stdin string, args ...string) outcome {
	r.t.Helper()
	in, out, err := os.Pipe()
	require.NoError(r.t, err)
	defer func() { _ = in.Close() }()
	go func() { _, _ = io.WriteString(out, stdin); _ = out.Close() }()

	var stdout, stderr bytes.Buffer
	r.cli.stdin, r.cli.stdout, r.cli.stderr = in, &stdout, &stderr
	root := rootCmd()
	for _, c := range root.Commands() {
		if c.Name() == "db" {
			root.RemoveCommand(c)
		}
	}
	level := "error"
	r.cli.statePath, r.cli.logLevel = &r.state, &level
	root.AddCommand(r.cli.command())
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	code := execute(root, append([]string{"db"}, args...), &stdout, &stderr)
	return outcome{code, stdout.String(), stderr.String()}
}

// only decodes standard output, which must hold one JSON object and nothing else.
func (o outcome) only(t *testing.T) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(o.stdout))
	var got map[string]any
	require.NoError(t, dec.Decode(&got), "stdout: %q", o.stdout)
	require.ErrorIs(t, dec.Decode(new(any)), io.EOF, "more than one value on stdout: %q", o.stdout)
	for _, key := range []string{"schema", "ok", "command", "changed", "dry_run", "data", "steps", "warnings", "confirm", "error"} {
		assert.Contains(t, got, key)
	}
	assert.Equal(t, o.code == 0, got["ok"])
	return got
}

func (o outcome) errorCode(t *testing.T) any {
	t.Helper()
	problem, ok := o.only(t)["error"].(map[string]any)
	require.True(t, ok, "no error in %q", o.stdout)
	return problem["code"]
}

func TestDBExitCodes(t *testing.T) {
	for _, tt := range []struct {
		err  error
		code int
	}{
		{nil, 0},
		{core.InternalError("x"), 1},
		{core.ValidationError("x"), 3},
		{core.NewSafetyError("x", nil, "x"), 4},
		{core.ExecError("x"), 5},
		{core.NotFoundError("x"), 8},
		{core.ConflictError("x"), 9},
		{&core.Error{Code: core.CodePartial, Message: "x"}, 10},
		{oplock.Busy("x"), 11},
		{&core.Error{Code: dbadmin.CodeInProgress, Message: "x"}, 12},
	} {
		r := newDBRig(t)
		r.svc.err = tt.err
		o := r.run(bothOnStdin, "create", "myapp", "--passwords-stdin", "--json")
		assert.Equal(t, tt.code, o.code, "%v", tt.err)
		if tt.err != nil {
			assert.Equal(t, string(core.CodeOf(tt.err)), o.errorCode(t))
		} else {
			assert.Nil(t, o.only(t)["error"])
		}
		o = r.run(bothOnStdin, "create", "myapp", "--passwords-stdin")
		assert.Equal(t, tt.code, o.code, "as text: %v", tt.err)
	}
}

func TestDBMistakesOnTheCommandLine(t *testing.T) {
	for _, args := range [][]string{
		{"create"},
		{"create", "a", "b"},
		{"create", "myapp", "--nope"},
		{"create", "myapp", "--connection-limit", "0"},
		{"create", "myapp", "--connection-limit", "many"},
		{"create", "myapp", "--credentials-file", "x", "--passwords-stdin"},
		{"rotate-password", "myapp_app", "--resume", "--passwords-stdin"},
		{"update", "myapp", "--pool", "maybe"},
		{"update", "myapp", "--pool", ""},
		{"update", "myapp", "--owner", ""},
		{"add-readonly", "myapp", "--login", ""},
		{"list", "extra"},
		{"drop", "myapp"},
	} {
		r := newDBRig(t)
		o := r.run("", append(args, "--json")...)
		assert.Equal(t, 3, o.code, "%v", args)
		assert.Equal(t, "validation", o.errorCode(t), "%v", args)
		assert.Empty(t, r.svc.calls, "%v", args)

		o = r.run("", args...)
		assert.Equal(t, 3, o.code, "%v", args)
		assert.Empty(t, o.stdout, "%v", args)
		assert.NotEmpty(t, o.stderr, "%v", args)
	}
}

func TestDBRefusesToStart(t *testing.T) {
	t.Run("not root", func(t *testing.T) {
		r := newDBRig(t)
		r.cli.euid = func() int { return 1000 }
		o := r.run("", "list", "--json")
		assert.Equal(t, 3, o.code)
		assert.Equal(t, "validation", o.errorCode(t))
		assert.Zero(t, r.opened)
	})
	t.Run("no state file", func(t *testing.T) {
		r := newDBRig(t)
		r.state = filepath.Join(t.TempDir(), "sub", "other.db")
		o := r.run("", "list", "--json")
		assert.Equal(t, 3, o.code)
		assert.Contains(t, o.stdout, r.state)
		assert.NoFileExists(t, r.state)
		assert.NoDirExists(t, filepath.Dir(r.state))
		assert.Zero(t, r.opened)
	})
	t.Run("a panel that does not know the lock", func(t *testing.T) {
		r := newDBRig(t)
		r.panel = core.NewSafetyError("change databases", nil, "the running panel is older")
		o := r.run(bothOnStdin, "create", "myapp", "--passwords-stdin", "--json")
		assert.Equal(t, 4, o.code)
		assert.Zero(t, r.opened)

		o = r.run("", "create", "myapp", "--dry-run", "--json")
		assert.Equal(t, 0, o.code, "a dry run changes nothing")
		o.only(t)
		assert.Contains(t, o.stderr, "the running panel is older")

		assert.Equal(t, 0, r.run("", "list").code)
		assert.ErrorIs(t, r.locked(t.Context()), r.panel, "it is looked for again when the lock is held")
		r.panel = nil
		assert.NoError(t, r.locked(t.Context()))
	})
}

func TestAChangeHasATimeLimit(t *testing.T) {
	r := newDBRig(t)
	require.Equal(t, 0, r.run("", "create", "myapp", "--dry-run").code)
	assert.True(t, r.svc.until.IsZero())
	require.Equal(t, 0, r.run(bothOnStdin, "create", "myapp", "--passwords-stdin").code)
	assert.WithinDuration(t, time.Now().Add(changeLimit), r.svc.until, time.Minute)
}

func TestDBOptionsReachTheService(t *testing.T) {
	r := newDBRig(t)
	require.Equal(t, 0, r.run(bothOnStdin, "create", "myapp", "--passwords-stdin", "--pool", "--extension", "pgcrypto",
		"--extension", "citext", "--connection-limit", "50", "--no-app-schemas", "--confirm", "myapp").code)
	c := r.svc.create
	assert.Equal(t, "myapp", c.Database)
	assert.Equal(t, "myapp", c.Confirm)
	assert.True(t, c.Pool)
	assert.Equal(t, []string{"pgcrypto", "citext"}, c.Extensions)
	assert.Equal(t, 50, *c.ConnectionLimit)
	assert.False(t, *c.AppSchemas)
	assert.Equal(t, []string{appPassword, readPassword}, r.svc.passwords)

	require.Equal(t, 0, r.run("", "update", "myapp", "--pool", "off", "--app-schemas", "on", "--connection-limit", "none",
		"--add-extension", "citext", "--owner", "boss", "--repair-read-access").code)
	u := r.svc.update
	assert.False(t, *u.Pool)
	assert.True(t, *u.AppSchemas)
	assert.Equal(t, -1, *u.ConnectionLimit)
	assert.Equal(t, "boss", u.Owner)
	assert.True(t, u.RepairReadAccess)
	assert.Equal(t, []string{"citext"}, u.AddExtensions)

	require.Equal(t, 0, r.run("", "update", "myapp", "--repair-read-access").code)
	assert.Nil(t, r.svc.update.Pool)
	assert.Nil(t, r.svc.update.AppSchemas)
	assert.Nil(t, r.svc.update.ConnectionLimit)

	require.Equal(t, 0, r.run("", "update", "myapp", "--adopt-login", "reader", "--confirm", "myapp").code)
	assert.Equal(t, "reader", r.svc.update.AdoptLogin)
	assert.Equal(t, "myapp", r.svc.update.Confirm)
	assert.Equal(t, 3, r.run("", "update", "myapp", "--adopt-login", "").code)

	require.Equal(t, 0, r.run("", "add-readonly", "myapp").code)
	assert.Equal(t, "myapp_readonly", r.svc.readonly.Login)
	require.Equal(t, 0, r.run("", "rotate-password", "myapp_app", "--confirm", "myapp_app").code)
	assert.Equal(t, "myapp_app", r.svc.rotate.Login)
	assert.Equal(t, "myapp_app", r.svc.rotate.Confirm)
}

func TestDBPasswordsOnStdin(t *testing.T) {
	long := strings.Repeat("a", 129)
	for name, stdin := range map[string]string{
		"empty":         "",
		"not JSON":      "SECRET-not-to-be-shown",
		"not an object": `["SECRET-not-to-be-shown"]`,
		"one missing":   `{"app":"SECRET-not-to-be-shown"}`,
		"unknown key":   `{"app":"` + appPassword + `","readonly":"` + readPassword + `","SECRET-not-to-be-shown":"x"}`,
		"twice":         `{"app":"` + appPassword + `","app":"` + appPassword + `","readonly":"` + readPassword + `"}`,
		"more after it": bothOnStdin + `{"SECRET-not-to-be-shown":1}`,
		"not text":      `{"app":1,"readonly":"` + readPassword + `"}`,
		"too short":     `{"app":"SECRET-short","readonly":"` + readPassword + `"}`,
		"too long":      `{"app":"` + long + `","readonly":"` + readPassword + `"}`,
		"bad character": `{"app":"SECRET'not to be shown","readonly":"` + readPassword + `"}`,
		"over 4 KiB":    bothOnStdin + strings.Repeat(" ", 5000),
	} {
		t.Run(name, func(t *testing.T) {
			r := newDBRig(t)
			o := r.run(stdin, "create", "myapp", "--passwords-stdin", "--json")
			assert.Equal(t, 3, o.code)
			assert.Equal(t, "validation", o.errorCode(t))
			assert.Zero(t, r.opened, "it must fail before Postgres is touched")
			assert.NotContains(t, o.stdout+o.stderr, "SECRET")
			assert.NotContains(t, o.stdout+o.stderr, appPassword)
			assert.NotContains(t, o.stdout+o.stderr, long)
		})
	}
	t.Run("one password", func(t *testing.T) {
		r := newDBRig(t)
		require.Equal(t, 0, r.run(`{"password":"`+appPassword+`"}`+"\n", "rotate-password", "myapp_app", "--passwords-stdin").code)
		require.Equal(t, 0, r.run(`{"readonly":"`+readPassword+`"}`, "add-readonly", "myapp", "--passwords-stdin").code)
		assert.Equal(t, []string{appPassword, readPassword}, r.svc.passwords)
	})
	t.Run("never repeated", func(t *testing.T) {
		r := newDBRig(t)
		for _, args := range [][]string{{"--json"}, {}} {
			o := r.run(bothOnStdin, append([]string{"create", "myapp", "--passwords-stdin"}, args...)...)
			assert.NotContains(t, o.stdout+o.stderr, "0123456789abcdef")
		}
		entries, err := os.ReadDir(r.cli.credentialsDir)
		require.NoError(t, err)
		assert.Len(t, entries, 1, "only the state file, no credentials file")
	})
}

func TestDBCredentialsFile(t *testing.T) {
	const args = "create myapp --json"
	run := func(r *dbRig, more ...string) outcome { return r.run("", append(strings.Fields(args), more...)...) }

	t.Run("written before Postgres, and replaced by the next run", func(t *testing.T) {
		r := newDBRig(t)
		r.svc.err = oplock.Busy("x")
		o := run(r)
		assert.Equal(t, 11, o.code)
		file := filepath.Join(r.cli.credentialsDir, "indiepg-myapp-app-credentials.json")
		info, err := os.Stat(file)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		var saved struct {
			Database  string
			Passwords map[string]string
		}
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &saved))
		assert.Equal(t, "myapp", saved.Database)
		assert.Equal(t, r.svc.passwords, []string{saved.Passwords["myapp_app"], saved.Passwords["myapp_readonly"]})
		assert.NotContains(t, o.stdout+o.stderr, saved.Passwords["myapp_app"])

		r.svc.err, r.svc.passwords = nil, nil
		r.svc.state = dbmodel.StatePartial
		o = run(r)
		require.Equal(t, 0, o.code, o.stdout)
		// It may be from an earlier database of that name, so its passwords are not used.
		first := saved.Passwords
		saved.Passwords = nil
		raw, err = os.ReadFile(file)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &saved))
		assert.Equal(t, []string{saved.Passwords["myapp_app"], saved.Passwords["myapp_readonly"]}, r.svc.passwords)
		assert.NotEqual(t, first["myapp_app"], saved.Passwords["myapp_app"])
		assert.NotEqual(t, first["myapp_readonly"], saved.Passwords["myapp_readonly"])
		data, ok := o.only(t)["data"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, file, data["credentials_file"])
	})
	t.Run("the next run keeps the passwords that work", func(t *testing.T) {
		r := newDBRig(t)
		r.svc.err = oplock.Busy("x")
		require.Equal(t, 11, run(r).code)
		first := r.svc.passwords
		file := filepath.Join(r.cli.credentialsDir, "indiepg-myapp-app-credentials.json")
		before, err := os.ReadFile(file)
		require.NoError(t, err)

		// Whatever stops it, the file is as it was.
		r.svc.state, r.svc.working = dbmodel.StatePartial, []string{"myapp_app", "myapp_readonly"}
		r.svc.passwords = nil
		require.Equal(t, 11, run(r).code)
		after, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		assert.Equal(t, first, r.svc.passwords)

		// Only the login that does not have its password gets a new one.
		r.svc.err, r.svc.passwords, r.svc.working = nil, nil, []string{"myapp_app"}
		require.Equal(t, 0, run(r).code)
		c, err := readCredentials(file)
		require.NoError(t, err)
		assert.True(t, r.svc.resumed && c.Finished)
		assert.Equal(t, first[0], c.Passwords["myapp_app"])
		assert.NotEqual(t, first[1], c.Passwords["myapp_readonly"])
		assert.Equal(t, r.svc.passwords, []string{c.Passwords["myapp_app"], c.Passwords["myapp_readonly"]})
	})
	t.Run("a new database gets new passwords", func(t *testing.T) {
		r := newDBRig(t)
		r.svc.state = dbmodel.StateAbsent
		require.Equal(t, 0, run(r).code)
		first := r.svc.passwords
		file := filepath.Join(r.cli.credentialsDir, "indiepg-myapp-app-credentials.json")
		info, err := os.Stat(file)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		// Again while the database exists: the same passwords.
		r.svc.state, r.svc.passwords = dbmodel.StateReady, nil
		require.Equal(t, 0, run(r).code)
		assert.Equal(t, first, r.svc.passwords)

		// Deleted in between.
		r.svc.state, r.svc.passwords = dbmodel.StateAbsent, nil
		o := run(r)
		assert.Equal(t, 9, o.code)
		assert.Contains(t, o.stdout, "move the file away")
		require.NoError(t, os.Rename(file, file+".old"))
		r.svc.passwords = nil
		require.Equal(t, 0, run(r).code)
		assert.NotEqual(t, first, r.svc.passwords)
		assert.NoFileExists(t, file+".new")
	})
	t.Run("all done but the mark", func(t *testing.T) {
		r := newDBRig(t)
		r.svc.state, r.svc.err = dbmodel.StateAbsent, oplock.Busy("x")
		require.Equal(t, 11, run(r).code)
		first := r.svc.passwords
		r.svc.state, r.svc.err, r.svc.passwords = dbmodel.StateReady, nil, nil
		require.Equal(t, 0, run(r).code)
		assert.Equal(t, first, r.svc.passwords, "the logins have these")
	})
	t.Run("files next to it", func(t *testing.T) {
		r := newDBRig(t)
		r.svc.state = dbmodel.StateAbsent
		file := filepath.Join(r.cli.credentialsDir, "indiepg-myapp-app-credentials.json")
		elsewhere := filepath.Join(t.TempDir(), "kept")
		require.NoError(t, os.WriteFile(elsewhere, []byte("kept"), 0o600))
		mine := []string{file + ".new", file + ".0123456789abcdef.tmp", file + ".tmp"}
		for _, name := range mine {
			require.NoError(t, os.WriteFile(name, []byte("kept"), 0o600))
		}
		link := file + ".fedcba9876543210.tmp"
		require.NoError(t, os.Symlink(elsewhere, link))
		require.Equal(t, 0, run(r).code)
		for _, name := range append(mine, link, elsewhere) {
			raw, err := os.ReadFile(name)
			require.NoError(t, err)
			assert.Equal(t, "kept", string(raw), name)
		}

		// A crash between writing the new content and giving it its name.
		c, err := readCredentials(file)
		require.NoError(t, err)
		require.True(t, c.Finished)
		c.Finished = false
		require.NoError(t, os.Remove(file))
		require.NoError(t, writeCredentials(file, c))
		c.Finished = true
		ours := file + ".00112233445566ff.tmp"
		require.NoError(t, writeCredentials(ours, c))
		c.Passwords = map[string]string{"myapp_app": appPassword, "myapp_readonly": readPassword}
		others := file + ".00112233445566ee.tmp"
		require.NoError(t, writeCredentials(others, c))
		r.svc.state = dbmodel.StateReady
		require.Equal(t, 0, run(r).code)
		assert.NoFileExists(t, ours)
		assert.FileExists(t, others, "passwords that are nowhere else")
		c, err = readCredentials(file)
		require.NoError(t, err)
		assert.True(t, c.Finished)
	})
	t.Run("a rotation is resumed for the same login only", func(t *testing.T) {
		r := newDBRig(t)
		rotate := func(more ...string) outcome {
			return r.run("", append([]string{"rotate-password", "myapp_app", "--confirm", "myapp_app", "--json"}, more...)...)
		}
		r.svc.loginID, r.svc.err = "7/16390", oplock.Busy("x")
		require.Equal(t, 11, rotate().code)
		first := r.svc.passwords
		r.svc.err, r.svc.passwords = nil, nil
		require.Equal(t, 0, rotate("--resume").code)
		assert.Equal(t, first, r.svc.passwords)

		for _, id := range []string{"7/16400", "8/16390", ""} {
			r.svc.loginID, r.svc.passwords = id, nil
			o := rotate("--resume")
			assert.Equal(t, 9, o.code, id)
			assert.Contains(t, o.stdout, "not from a rotation of the present myapp_app", id)
			assert.Equal(t, []string{""}, r.svc.passwords, id)
		}
	})
	t.Run("a rotation is not resumed after a newer one", func(t *testing.T) {
		r := newDBRig(t)
		rotate := func(more ...string) outcome {
			return r.run("", append([]string{"rotate-password", "myapp_app", "--confirm", "myapp_app", "--json"}, more...)...)
		}
		verifier := func(pw string) dbmodel.Password {
			v, err := core.ScramVerifier(pw)
			require.NoError(t, err)
			return dbmodel.Password(v)
		}
		r.svc.loginID, r.svc.present, r.svc.err = "7/16390", verifier(appPassword), oplock.Busy("x")
		require.Equal(t, 11, rotate().code)
		saved := r.svc.passwords[0]

		r.svc.err, r.svc.passwords = nil, nil
		require.Equal(t, 0, rotate("--resume").code, "Postgres still has the password from before")
		r.svc.present = verifier(saved)
		require.Equal(t, 0, rotate("--resume").code, "only the pooler is missing")
		require.Equal(t, []string{saved, saved}, r.svc.passwords)

		r.svc.present, r.svc.passwords = verifier("the-password-of-a-newer-rotation"), nil
		o := rotate("--resume")
		assert.Equal(t, 9, o.code)
		assert.Contains(t, o.stdout, "was changed again after the credentials file")
		assert.NotContains(t, o.stdout, "SCRAM")
		assert.Equal(t, []string{""}, r.svc.passwords)
	})
	t.Run("resume without a file", func(t *testing.T) {
		o := newDBRig(t).run("", "rotate-password", "myapp_app", "--resume", "--json")
		assert.Equal(t, 3, o.code)
		assert.Contains(t, o.stdout, "no credentials file")
	})
	t.Run("a finished database has passwords already", func(t *testing.T) {
		r := newDBRig(t)
		r.svc.state = dbmodel.StateReady
		assert.Equal(t, 9, run(r).code)
	})
	t.Run("unsafe files", func(t *testing.T) {
		good := `{"database":"myapp","passwords":{"myapp_app":"` + appPassword + `","myapp_readonly":"` + readPassword + `"}}`
		for name, prepare := range map[string]func(path string) error{
			"others can read it": func(p string) error { return os.WriteFile(p, []byte(good), 0o644) },
			"a link": func(p string) error {
				if err := os.WriteFile(p+".real", []byte(good), 0o600); err != nil {
					return err
				}
				return os.Symlink(p+".real", p)
			},
			"a directory": func(p string) error { return os.Mkdir(p, 0o700) },
			"another database": func(p string) error {
				return os.WriteFile(p, []byte(strings.ReplaceAll(good, "myapp", "shop")), 0o600)
			},
			"not JSON": func(p string) error { return os.WriteFile(p, []byte("x"), 0o600) },
		} {
			r := newDBRig(t)
			file := filepath.Join(r.cli.credentialsDir, "c.json")
			require.NoError(t, prepare(file), name)
			o := run(r, "--credentials-file", file)
			assert.Contains(t, []int{3, 9}, o.code, name)
			assert.Contains(t, o.stdout, "c.json", name)
			assert.NotContains(t, o.stdout+o.stderr, appPassword, name)
		}
	})
	t.Run("rotation never overwrites one", func(t *testing.T) {
		r := newDBRig(t)
		file := filepath.Join(r.cli.credentialsDir, "indiepg-myapp_app-credentials.json")
		require.NoError(t, os.WriteFile(file, []byte("kept"), 0o600))
		assert.Equal(t, 9, r.run("", "rotate-password", "myapp_app", "--confirm", "myapp_app", "--json").code)
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.Equal(t, "kept", string(raw))
	})
}

func TestDBDryRunAndConfirm(t *testing.T) {
	r := newDBRig(t)
	o := r.run("not read", "create", "myapp", "--passwords-stdin", "--dry-run", "--json")
	require.Equal(t, 0, o.code)
	assert.Equal(t, true, o.only(t)["dry_run"])
	require.Equal(t, 0, r.run("", "create", "myapp", "--dry-run").code)
	assert.Empty(t, r.svc.passwords)
	entries, err := os.ReadDir(r.cli.credentialsDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "a dry run writes no credentials file")

	r.svc.calls = nil
	r.svc.err = core.NewSafetyError("update", []string{"--confirm myapp"}, "this can disturb the app")
	r.svc.confirm = &dbadmin.Confirm{Value: "myapp", Reason: "this can disturb the app"}
	o = r.run("", "update", "myapp", "--pool", "off")
	assert.Equal(t, 4, o.code)
	assert.Equal(t, []string{"update", "update"}, r.svc.calls, "the preview is shown")
	assert.True(t, r.svc.update.DryRun, "the second call is the preview")
	assert.Contains(t, o.stderr, "this can disturb the app")

	r.svc.calls = nil
	o = r.run("", "update", "myapp", "--pool", "off", "--json")
	assert.Equal(t, 4, o.code)
	o.only(t)
	assert.Equal(t, []string{"update"}, r.svc.calls)
}

func TestDBHelp(t *testing.T) {
	r := newDBRig(t)
	for command, wants := range map[string][]string{
		"":                {"Exit codes", "11 busy", "--state", "Examples:"},
		"list":            {"foreign", "Examples:"},
		"show":            {"cannot write to tables", "may change", "Examples:"},
		"create":          {"transaction pooling", "superusers", "never printed", "row level security", "Examples:"},
		"update":          {"--repair-read-access", "never created anything", "--confirm myapp", "Examples:"},
		"add-readonly":    {"may change", "--passwords-stdin", "Examples:"},
		"rotate-password": {"--confirm myapp_app", "through the pooler may drop", "Examples:"},
	} {
		args := append(strings.Fields(command), "--help")
		o := r.run("", args...)
		assert.Equal(t, 0, o.code, command)
		for _, want := range wants {
			assert.Contains(t, strings.Join(strings.Fields(o.stdout), " "), want, "help of %q", command)
		}
	}
}
