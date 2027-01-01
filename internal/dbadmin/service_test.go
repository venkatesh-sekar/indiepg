package dbadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

var (
	ctx    = context.Background()
	update = flag.Bool("update", false, "rewrite the golden files")
)

func ptr[T any](v T) *T { return &v }

// outcome is an answer without its data type.
type outcome struct {
	raw     []byte
	ok      bool
	changed bool
	code    core.Code
	message string
	hint    string
	steps   map[string]string // name to status
	warn    []string
	confirm *Confirm
	err     error
}

// check turns an answer into an outcome, and asserts what holds for every one.
func check[T any](t *testing.T, r *rig, env Envelope[T], err error) outcome {
	t.Helper()
	raw, jsonErr := json.Marshal(env)
	require.NoError(t, jsonErr)
	o := outcome{raw: raw, ok: env.OK, changed: env.Changed, warn: env.Warnings, confirm: env.Confirm, err: err, steps: map[string]string{}}
	for _, step := range env.Steps {
		o.steps[step.Name] = step.Status
	}
	assert.Equal(t, err == nil, env.OK)
	assert.Equal(t, err == nil, env.Error == nil)
	if env.Error != nil {
		o.code, o.message, o.hint = env.Error.Code, env.Error.Message, env.Error.Hint
		assert.Equal(t, core.CodeOf(err), env.Error.Code)
	}
	everything := string(raw) + fmt.Sprintf("%+v %#v %v %+v", env, env, err, r.store.audit)
	for _, secret := range []string{appPassword, readPassword, otherPassword, "SCRAM-SHA-256$4096"} {
		assert.NotContains(t, everything, secret)
	}
	if env.DryRun {
		assert.False(t, env.Changed)
		assert.Empty(t, r.writes(), "a dry run must not write")
		assert.Empty(t, r.store.audit, "a dry run must not be logged")
		assert.Empty(t, r.asked, "a dry run must not ask for passwords")
	}
	return o
}

func (r *rig) create(t *testing.T, req CreateRequest) outcome {
	t.Helper()
	req.Database = "myapp"
	if req.Passwords == nil {
		req.Passwords = r.app(appPassword, readPassword)
	}
	env, err := r.Create(ctx, req)
	return check(t, r, env, err)
}

func (r *rig) update(t *testing.T, req UpdateRequest) outcome {
	t.Helper()
	if req.Database == "" {
		req.Database = "myapp"
	}
	env, err := r.Update(ctx, req)
	return check(t, r, env, err)
}

func (r *rig) readonly(t *testing.T, req ReadonlyRequest) outcome {
	t.Helper()
	if req.Database == "" {
		req.Database = "myapp"
	}
	if req.Password == nil {
		req.Password = r.one(otherPassword)
	}
	env, err := r.AddReadonly(ctx, req)
	return check(t, r, env, err)
}

func (r *rig) rotate(t *testing.T, req RotateRequest) outcome {
	t.Helper()
	if req.Login == "" {
		req.Login = "myapp_app"
	}
	if req.Password == nil {
		req.Password = r.one(otherPassword)
	}
	env, err := r.Rotate(ctx, req)
	return check(t, r, env, err)
}

func golden(t *testing.T, name string, o outcome) {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, json.Indent(&out, o.raw, "", "  "))
	out.WriteByte('\n')
	path := filepath.Join("testdata", name+".json")
	if *update {
		require.NoError(t, os.WriteFile(path, out.Bytes(), 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), out.String())
}

// ---- create ----

func TestCreate_Rerun(t *testing.T) {
	half := func(r *rig) {
		r.addReady("myapp").State = dbmodel.StatePartial
	}
	ready := func(r *rig) { r.addReady("myapp") }

	t.Run("nothing there", func(t *testing.T) {
		r := newRig(t)
		o := r.create(t, CreateRequest{})
		assert.True(t, o.changed)
		assert.Equal(t, []string{"EnsureApp"}, r.writes())
		assert.Equal(t, []dbmodel.State{dbmodel.StateAbsent}, r.asked)
		require.Len(t, r.store.audit, 1)
		assert.Equal(t, store.AuditEntry{Actor: "cli", Action: "create_new_app", Target: "myapp",
			Summary: "created the database and its logins", Result: "success"}, r.store.audit[0])
		golden(t, "create", o)
	})
	t.Run("half made", func(t *testing.T) {
		r := newRig(t)
		half(r)
		o := r.create(t, CreateRequest{Passwords: r.app(otherPassword, readPassword)})
		assert.True(t, o.ok)
		assert.Equal(t, otherPassword, r.pg.passwords["myapp_app"], "the given passwords are set")
		assert.Equal(t, []dbmodel.State{dbmodel.StatePartial}, r.asked)
	})
	t.Run("half made, but the pooler knows its login already", func(t *testing.T) {
		r := newRig(t)
		half(r)
		r.pooler.logins = append(r.pooler.logins, "myapp_app")
		assert.True(t, r.create(t, CreateRequest{Passwords: r.app(otherPassword, readPassword)}).ok)
		assert.Equal(t, []string{"Reapply"}, r.pooler.writes)
	})
	t.Run("finished, same passwords", func(t *testing.T) {
		r := newRig(t)
		ready(r)
		o := r.create(t, CreateRequest{})
		assert.True(t, o.ok)
		assert.False(t, o.changed)
		assert.Empty(t, r.writes())
	})
	t.Run("finished, same passwords, new flags", func(t *testing.T) {
		r := newRig(t)
		ready(r)
		o := r.create(t, CreateRequest{Pool: true, Extensions: []string{"pgcrypto"}, ConnectionLimit: ptr(50)})
		assert.True(t, o.changed)
		assert.Equal(t, []string{"AddExtension", "SetConnectionLimit", "ApplyRoute"}, r.writes())
		assert.Len(t, r.pooler.proofs, 2, "the passwords are known, so they are tried")
	})
	t.Run("finished, other passwords", func(t *testing.T) {
		r := newRig(t)
		ready(r)
		o := r.create(t, CreateRequest{Pool: true, Passwords: r.app(otherPassword, readPassword)})
		assert.Equal(t, core.CodeConflict, o.code)
		assert.Contains(t, o.message, "myapp_app")
		assert.Contains(t, o.hint, "rotate-password")
		assert.Empty(t, r.writes())
	})
	t.Run("finished, but a login is gone", func(t *testing.T) {
		r := newRig(t)
		ready(r)
		r.pg.lost = core.ConflictError("%q was created before, but is missing now: role myapp_app", "myapp")
		assert.Equal(t, core.CodeConflict, r.create(t, CreateRequest{}).code)
		assert.Empty(t, r.writes())
	})
	t.Run("a name is taken", func(t *testing.T) {
		r := newRig(t)
		r.pg.foreign = []string{"role myapp_app", "database myapp"}
		o := r.create(t, CreateRequest{})
		assert.Equal(t, core.CodeConflict, o.code)
		assert.Empty(t, r.writes())
		assert.Empty(t, r.asked)
		golden(t, "create_conflict", o)
	})
}

func TestCreate_ReadyFollowsTheRulesOfUpdate(t *testing.T) {
	for name, req := range map[string]CreateRequest{
		"limit below the open connections": {ConnectionLimit: ptr(5)},
		"no app schemas":                   {AppSchemas: ptr(false)},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.addReady("myapp")
			o := r.create(t, req)
			assert.Equal(t, core.CodeSafety, o.code)
			require.NotNil(t, o.confirm)
			assert.Equal(t, "myapp", o.confirm.Value)
			assert.Empty(t, r.writes())
			assert.Empty(t, r.asked)

			req.Confirm = "myapp"
			assert.True(t, r.create(t, req).changed)
		})
	}
	t.Run("app schemas stay as they are when not named", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp").AppSchemas = false
		assert.True(t, r.create(t, CreateRequest{Pool: true}).ok)
		assert.False(t, r.pg.find("myapp").AppSchemas)
	})
}

func TestCreate_Pool(t *testing.T) {
	r := newRig(t)
	o := r.create(t, CreateRequest{Pool: true, Extensions: []string{"pgcrypto"}})
	assert.True(t, o.ok)
	assert.Equal(t, []string{"EnsureApp", "ApplyRoute"}, r.writes())
	require.Len(t, r.pooler.proofs, 2)
	assert.Equal(t, "myapp_app", r.pooler.proofs[0].Login)
	assert.Equal(t, []string{"myapp"}, r.pooler.proofs[0].Databases)
	golden(t, "create_pooled", o)
}

func TestCreate_RefusedBeforeTheFirstChange(t *testing.T) {
	cases := map[string]struct {
		prepare func(*rig)
		req     CreateRequest
		code    core.Code
	}{
		"pooler is off":         {func(r *rig) { r.pooler.on = false }, CreateRequest{Pool: true}, core.CodeSafety},
		"pooler file edited":    {func(r *rig) { r.pooler.refuse = core.NewSafetyError("x", nil, "foreign line") }, CreateRequest{Pool: true}, core.CodeSafety},
		"extension not on disk": {func(r *rig) { r.pg.noExt = []string{"postgis"} }, CreateRequest{Extensions: []string{"postgis"}}, core.CodeSafety},
		"limit of zero":         {nil, CreateRequest{ConnectionLimit: ptr(0)}, core.CodeValidation},
		"empty extension":       {nil, CreateRequest{Extensions: []string{""}}, core.CodeValidation},
		"import of this database": {func(r *rig) {
			r.store.imports = []store.MigrationRecord{{Status: "importing", TargetDatabase: "myapp"}}
		}, CreateRequest{}, oplock.CodeBusy},
		"import of the whole server": {func(r *rig) {
			r.store.imports = []store.MigrationRecord{{Status: "importing", Mode: "cluster"}}
		}, CreateRequest{}, oplock.CodeBusy},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			if c.prepare != nil {
				c.prepare(r)
			}
			assert.Equal(t, c.code, r.create(t, c.req).code)
			assert.Empty(t, r.writes())
			assert.Empty(t, r.asked, "nobody may have been asked for a password")
			require.Len(t, r.store.audit, 1, "a failed attempt is logged")
			assert.Equal(t, "failure", r.store.audit[0].Result)
		})
	}
	t.Run("weak password", func(t *testing.T) {
		r := newRig(t)
		o := r.create(t, CreateRequest{Passwords: r.app(appPassword, "short'pw")})
		assert.Equal(t, core.CodeValidation, o.code)
		assert.Contains(t, o.message, `"readonly"`)
		assert.NotContains(t, string(o.raw), "short'pw")
		assert.Empty(t, r.writes())
	})
	t.Run("imports elsewhere or finished do not matter", func(t *testing.T) {
		r := newRig(t)
		r.store.imports = []store.MigrationRecord{{Status: "importing", TargetDatabase: "shop"}, {Status: "completed", TargetDatabase: "myapp"},
			{Status: "importing", Role: "source", TargetDatabase: "myapp"}}
		assert.True(t, r.create(t, CreateRequest{}).ok)
	})
	for _, name := range []string{"", "My", "1a", "a-b", "postgres", "template1", "indiepg", "indiepg_x", "pg_x", string(bytes.Repeat([]byte("a"), 55))} {
		env, err := newRig(t).Create(ctx, CreateRequest{Database: name})
		assert.Equal(t, core.CodeValidation, core.CodeOf(err), "%q: %+v", name, env.Error)
	}
}

func TestCreate_Failures(t *testing.T) {
	t.Run("nothing was created", func(t *testing.T) {
		r := newRig(t)
		r.pg.fail["EnsureApp"] = errDown
		o := r.create(t, CreateRequest{})
		assert.Equal(t, core.CodeExec, o.code)
		assert.False(t, o.changed)
	})
	t.Run("a part was created", func(t *testing.T) {
		r := newRig(t)
		r.pg.failHalf["EnsureApp"] = errDown
		o := r.create(t, CreateRequest{Pool: true})
		assert.Equal(t, core.CodePartial, o.code)
		assert.Empty(t, r.pooler.writes)
		assert.Equal(t, "db create failed after: owner_role", r.store.audit[0].Summary)
		assert.Contains(t, string(o.raw), `"state":"partial"`)
		golden(t, "create_partial", o)

		delete(r.pg.failHalf, "EnsureApp")
		assert.True(t, r.create(t, CreateRequest{Pool: true}).ok, "the same command finishes it")
	})
	t.Run("an interrupted run is still being worked off", func(t *testing.T) {
		r := newRig(t)
		r.pg.failHalf["EnsureApp"] = &core.Error{Code: CodeInProgress, Message: "still busy", Hint: "wait"}
		o := r.create(t, CreateRequest{})
		assert.Equal(t, CodeInProgress, o.code)
		assert.Contains(t, string(o.raw), `"state":"partial"`)
		assert.Contains(t, string(o.raw), `"hint":"wait"`)
	})
	t.Run("the pooler failed", func(t *testing.T) {
		r := newRig(t)
		r.pooler.fail = core.ExecError("RELOAD failed")
		o := r.create(t, CreateRequest{Pool: true})
		assert.Equal(t, core.CodePartial, o.code)
		assert.Contains(t, o.message, "is ready")
		assert.Equal(t, statusFailed, o.steps[stepPool])
		assert.Contains(t, string(o.raw), `"state":"ready"`)

		r.pooler.fail = nil
		assert.True(t, r.create(t, CreateRequest{Pool: true}).ok)
		assert.Contains(t, r.pooler.databases, "myapp")
	})
}

func TestCreate_DryRun(t *testing.T) {
	r := newRig(t)
	o := r.create(t, CreateRequest{Pool: true, DryRun: true})
	assert.True(t, o.ok)
	golden(t, "create_dry_run", o)

	r = newRig(t)
	r.addReady("myapp")
	o = r.create(t, CreateRequest{ConnectionLimit: ptr(5), DryRun: true})
	assert.True(t, o.ok)
	require.NotNil(t, o.confirm)
	assert.Contains(t, o.warn[len(o.warn)-1], "not checked")

	r = newRig(t)
	r.pooler.on = false
	assert.Equal(t, core.CodeSafety, r.create(t, CreateRequest{Pool: true, DryRun: true}).code)
}

// ---- lock, audit, secrets ----

func TestLock(t *testing.T) {
	r := newRig(t)
	r.addReady("myapp")
	release, err := oplock.Exclusive(ctx, r.LockPath, time.Second)
	require.NoError(t, err)
	defer release()

	o := r.create(t, CreateRequest{})
	assert.Equal(t, oplock.CodeBusy, o.code)
	golden(t, "create_busy", o)
	assert.Equal(t, oplock.CodeBusy, r.update(t, UpdateRequest{RepairReadAccess: true}).code)
	assert.Equal(t, oplock.CodeBusy, r.readonly(t, ReadonlyRequest{}).code)
	assert.Equal(t, oplock.CodeBusy, r.rotate(t, RotateRequest{Confirm: "myapp_app"}).code)
	assert.Empty(t, r.writes())
	assert.Empty(t, r.asked)

	r.store.audit = nil
	assert.True(t, r.create(t, CreateRequest{DryRun: true}).ok, "a dry run needs no lock")
	assert.True(t, r.update(t, UpdateRequest{RepairReadAccess: true, DryRun: true}).ok)
	assert.True(t, r.readonly(t, ReadonlyRequest{DryRun: true}).ok)
	assert.True(t, r.rotate(t, RotateRequest{DryRun: true}).ok)
	_, err = r.List(ctx)
	require.NoError(t, err)

	r.pg.find("myapp").State = dbmodel.StatePartial
	o = r.create(t, CreateRequest{})
	assert.Equal(t, CodeInProgress, o.code)
	golden(t, "create_in_progress", o)
}

// What the caller checks under the lock decides before anything is looked up.
func TestLockedIsAskedUnderTheLock(t *testing.T) {
	r := newRig(t)
	r.addReady("myapp")
	asked := 0
	r.Locked = func(ctx context.Context) error {
		asked++
		_, err := oplock.Exclusive(ctx, r.LockPath, time.Millisecond)
		assert.Equal(t, oplock.CodeBusy, core.CodeOf(err), "the lock is held")
		return core.NewSafetyError("change databases", nil, "another panel runs")
	}
	assert.Equal(t, core.CodeSafety, r.create(t, CreateRequest{}).code)
	assert.Equal(t, core.CodeSafety, r.update(t, UpdateRequest{RepairReadAccess: true}).code)
	assert.Equal(t, core.CodeSafety, r.readonly(t, ReadonlyRequest{}).code)
	assert.Equal(t, core.CodeSafety, r.rotate(t, RotateRequest{Confirm: "myapp_app"}).code)
	assert.Equal(t, 4, asked)
	assert.Empty(t, r.writes())
	r.store.audit = nil
	assert.True(t, r.create(t, CreateRequest{DryRun: true}).ok)
	assert.Equal(t, 4, asked, "a dry run takes no lock")
}

func TestInProgress(t *testing.T) {
	r := newRig(t)
	r.addReady("myapp").State = dbmodel.StatePartial
	assert.Equal(t, CodeInProgress, r.update(t, UpdateRequest{RepairReadAccess: true}).code)
	assert.Equal(t, CodeInProgress, r.readonly(t, ReadonlyRequest{Login: "myapp_reports"}).code)
	assert.Equal(t, CodeInProgress, r.rotate(t, RotateRequest{Confirm: "myapp_app"}).code)
	assert.Empty(t, r.writes())
}

func TestInterruptedRun(t *testing.T) {
	busy := &core.Error{Code: CodeInProgress, Message: "still busy", Hint: "wait"}
	commands := map[string]struct {
		target string
		run    func(t *testing.T, r *rig, dryRun bool) outcome
	}{
		"create": {"myapp", func(t *testing.T, r *rig, dryRun bool) outcome {
			return r.create(t, CreateRequest{DryRun: dryRun})
		}},
		"update": {"shop", func(t *testing.T, r *rig, dryRun bool) outcome {
			return r.update(t, UpdateRequest{Database: "shop", ConnectionLimit: ptr(20), DryRun: dryRun})
		}},
		"add-readonly": {"shop", func(t *testing.T, r *rig, dryRun bool) outcome {
			return r.readonly(t, ReadonlyRequest{Database: "shop", Login: "shop_reports", DryRun: dryRun})
		}},
		"rotate": {"shop_app", func(t *testing.T, r *rig, dryRun bool) outcome {
			return r.rotate(t, RotateRequest{Login: "shop_app", Confirm: "shop_app", DryRun: dryRun})
		}},
	}
	for name, c := range commands {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			assert.True(t, c.run(t, r, true).ok)
			assert.Empty(t, r.pg.settled, "a dry run waits for nothing")

			r.pg.fail["Settle"] = busy
			o := c.run(t, r, false)
			assert.Equal(t, CodeInProgress, o.code)
			assert.Contains(t, string(o.raw), `"hint":"wait"`)
			assert.Empty(t, r.asked)
			assert.Empty(t, r.writes())

			delete(r.pg.fail, "Settle")
			assert.True(t, c.run(t, r, false).ok, "the same command, once the server is done")
			assert.Equal(t, []string{c.target, c.target}, r.pg.settled)
		})
	}
	t.Run("nothing is judged before the server is done", func(t *testing.T) {
		r := newRig(t)
		r.pg.leftover = func() {
			d := r.pg.find("shop")
			d.Logins = append(d.Logins, dbmodel.Login{Name: "shop_reports", Kind: "readonly", Managed: true})
			r.pg.passwords["shop_reports"] = readPassword
		}
		o := r.readonly(t, ReadonlyRequest{Database: "shop", Login: "shop_reports", Password: r.one(readPassword)})
		assert.True(t, o.ok, o.message)
		assert.Equal(t, []dbmodel.State{dbmodel.StateReady}, r.asked)
	})
	t.Run("after a step that is done", func(t *testing.T) {
		r := newRig(t)
		r.pg.fail["SetConnectionLimit"] = busy
		o := r.update(t, UpdateRequest{Database: "shop", AddExtensions: []string{"citext"}, ConnectionLimit: ptr(20)})
		assert.Equal(t, CodeInProgress, o.code)
		assert.True(t, o.changed)
		assert.Contains(t, string(o.raw), `"hint":"wait"`)
		assert.Equal(t, statusFailed, o.steps[stepConnectionLimit])
	})
	t.Run("while the password is changed", func(t *testing.T) {
		r := newRig(t)
		r.pg.fail["SetLoginPassword"] = busy
		o := r.rotate(t, RotateRequest{Login: "shop_app", Confirm: "shop_app"})
		assert.Equal(t, CodeInProgress, o.code)
		assert.Empty(t, r.pooler.writes)
	})
}

// A database that was removed by hand and is made again is still in the pooler,
// with the passwords of the old logins.
func TestCreateAgainBringsThePoolerUpToDate(t *testing.T) {
	r := newRig(t)
	r.pooler.databases = append(r.pooler.databases, "myapp")
	r.pooler.logins = append(r.pooler.logins, "myapp_app", "myapp_readonly")
	r.pooler.stale, r.pooler.fail = true, core.ExecError("RELOAD failed")
	for range 2 { // the second run finds the database ready
		o := r.create(t, CreateRequest{})
		assert.Equal(t, core.CodePartial, o.code)
		assert.Equal(t, statusFailed, o.steps[stepPool])
	}
	r.pooler.fail = nil
	o := r.create(t, CreateRequest{})
	assert.True(t, o.ok)
	assert.Equal(t, statusDone, o.steps[stepPool])
	assert.False(t, r.pooler.stale)
	assert.False(t, r.create(t, CreateRequest{}).changed)

	r = newRig(t)
	r.addReady("myapp")
	require.True(t, r.create(t, CreateRequest{}).ok)
	assert.Empty(t, r.pooler.writes, "a database that is not pooled")
}

func TestSecretsAreScrubbed(t *testing.T) {
	r := newRig(t)
	leak := core.ExecError("psql: ALTER ROLE x PASSWORD '%s' / 'SCRAM-SHA-256$4096:abc$def:ghi'", appPassword).WithHint("try " + readPassword)
	r.pg.fail["EnsureApp"] = leak
	o := r.create(t, CreateRequest{})
	assert.Equal(t, core.CodeExec, o.code)
	assert.Contains(t, o.message, "[redacted]")
	assert.Contains(t, o.hint, "[redacted]")
	assert.NotContains(t, fmt.Sprintf("%+v", errors.Unwrap(o.err)), appPassword)
}

func TestAudit(t *testing.T) {
	r := newRig(t)
	r.store.auditErr = errDown
	o := r.create(t, CreateRequest{})
	assert.True(t, o.ok, "the change was made, so it is not a failure")
	assert.Contains(t, o.warn, "the audit log could not be written")

	r = newRig(t)
	gone, cancel := context.WithCancel(ctx)
	cancel()
	_, err := r.Create(gone, CreateRequest{Database: "myapp", Passwords: r.app(appPassword, readPassword)})
	require.Error(t, err)
	assert.Len(t, r.store.audit, 1, "logged even though the caller is gone")
}

// ---- reading ----

func TestAPoolerForEveryDatabaseIsShown(t *testing.T) {
	r := newRig(t)
	r.addReady("myapp")
	r.pooler.on, r.pooler.everyDatabase, r.pooler.logins = true, true, []string{"myapp_app"}
	list, err := r.List(ctx)
	require.NoError(t, err)
	assert.True(t, list.Data.Databases[0].Pooled)
	show, err := r.Show(ctx, "myapp")
	require.NoError(t, err)
	assert.True(t, show.Data.Database.Pooled)
	o := r.readonly(t, ReadonlyRequest{Login: "myapp_reports"})
	assert.Contains(t, o.warn, "myapp_reports cannot use the pooler yet: add it on the panel's Pooler page")
}

func TestListAndShow(t *testing.T) {
	r := newRig(t)
	stopped := time.Date(2026, 1, 2, 3, 4, 5, 600, time.UTC)
	r.store.backup = &store.BackupRecord{BackupType: "incr", StartedAt: stopped.Add(-time.Hour), StoppedAt: &stopped}
	r.pg.databases = append(r.pg.databases, &dbmodel.Database{
		Name: "myapp", Owner: "myapp_app", State: dbmodel.StateForeign, SizeBytes: 123456789, ConnectionLimit: -1, Connections: 7,
		PublicConnect: true, AppSchemas: true, Extensions: []string{"pgcrypto"},
		Logins: []dbmodel.Login{{Name: "myapp_app", Kind: "app"}, {Name: "myapp_readonly", Kind: "readonly"}},
		ReadAccess: []dbmodel.ReadCoverage{{Login: "myapp_readonly", Relations: 61, Unreadable: 14,
			Schemas: []string{"jobs"}, CreatorsMissing: []string{"myapp_app"}}},
	})
	list, err := r.List(ctx)
	golden(t, "list", check(t, r, list, err))
	show, err := r.Show(ctx, "myapp")
	o := check(t, r, show, err)
	assert.Equal(t, []string{"myapp_readonly cannot read 14 relations (schema jobs): indiepg db update myapp --repair-read-access"}, o.warn)
	golden(t, "show", o)
	r.pg.find("myapp").ReadAccess = []dbmodel.ReadCoverage{{Login: "myapp_readonly", DefinerFunctions: []string{"public.purge()"}}}
	show, err = r.Show(ctx, "myapp")
	assert.Contains(t, check(t, r, show, err).warn[0], "could change data: public.purge()")
	assert.Empty(t, r.store.audit)

	show, err = r.Show(ctx, "nope")
	golden(t, "show_not_found", check(t, r, show, err))

	r.pooler.on, r.pooler.databases, r.store.backup = false, nil, nil
	show, err = r.Show(ctx, "shop")
	o = check(t, r, show, err)
	assert.Contains(t, string(o.raw), `"pooler_port":null,"pool_size":null},"backup":{"scope":"server","last_success_at":null,"last_type":null}`)
}

// The credentials file is the only copy of a password that an app may use already.
// Whatever stops a repeated creation, and wherever, the file still has it.
func TestCreate_RerunKeepsAWorkingPassword(t *testing.T) {
	const logins = "myapp_app myapp_readonly"
	for name, c := range map[string]struct {
		live  string // the logins that have the password in the file
		stop  func(*rig)
		renew string
		code  core.Code
	}{
		"both work":                         {live: logins},
		"only the app's works":              {live: "myapp_app", renew: "myapp_readonly"},
		"none works":                        {renew: logins},
		"stopped before Postgres":           {live: "myapp_app", renew: "myapp_readonly", stop: func(r *rig) { r.pg.fail["EnsureApp"] = errDown }, code: core.CodePartial},
		"stopped in Postgres":               {live: "myapp_app", renew: "myapp_readonly", stop: func(r *rig) { r.pg.failHalf["EnsureApp"] = errDown }, code: core.CodePartial},
		"it cannot be found out what works": {live: "myapp_app", stop: func(r *rig) { r.pg.fail["HasPassword"] = errDown }, code: core.CodeOf(errDown)},
		"the file cannot be replaced":       {live: "myapp_app", renew: "myapp_readonly", stop: func(r *rig) { r.fileFails = errDown }, code: core.CodeOf(errDown)},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.addReady("myapp").State = dbmodel.StatePartial
			r.file = map[string]string{"myapp_app": appPassword, "myapp_readonly": readPassword}
			for _, login := range strings.Fields(logins) {
				r.pg.passwords[login] = "of-an-earlier-login"
				if strings.Contains(c.live, login) {
					r.pg.passwords[login] = r.file[login]
				}
			}
			working := func() {
				t.Helper()
				for _, login := range strings.Fields(c.live) {
					require.Equal(t, r.pg.passwords[login], r.file[login], "the only copy of a password that works")
				}
			}
			if c.stop != nil {
				c.stop(r)
			}
			o := r.create(t, CreateRequest{Passwords: r.saved()})
			assert.Equal(t, c.code, o.code, o.message)
			assert.Equal(t, strings.Fields(c.renew), append([]string{}, r.renewed...))
			working()

			// The next run finishes it, with what the file says.
			r.pg.fail, r.pg.failHalf, r.fileFails = map[string]error{}, map[string]error{}, nil
			o = r.create(t, CreateRequest{Passwords: r.saved()})
			require.True(t, o.ok, o.message)
			assert.Equal(t, r.file, map[string]string{"myapp_app": r.pg.passwords["myapp_app"], "myapp_readonly": r.pg.passwords["myapp_readonly"]})
			if strings.Contains(c.live, "myapp_app") {
				assert.Equal(t, appPassword, r.file["myapp_app"])
			} else {
				assert.NotEqual(t, appPassword, r.file["myapp_app"])
			}
		})
	}
}

func TestAddReadonly_RerunKeepsAWorkingPassword(t *testing.T) {
	for name, live := range map[string]bool{"works": true, "does not work": false} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.addReady("myapp")
			r.pg.halfReader = "reports"
			r.pg.passwords["reports"] = "of-an-earlier-login"
			if live {
				r.pg.passwords["reports"] = readPassword
			}
			env, err := r.AddReadonly(ctx, ReadonlyRequest{Database: "myapp", Login: "reports", Password: func(context.Context, dbmodel.State) (Credential, error) {
				return Credential{Password: readPassword, File: "/root/reports.json", Renew: func() (Credential, error) {
					return Credential{Password: otherPassword, File: "/root/reports.json"}, nil
				}}, nil
			}})
			require.NoError(t, err)
			require.True(t, env.OK)
			assert.Equal(t, live, r.pg.passwords["reports"] == readPassword)
			assert.Equal(t, !live, r.pg.passwords["reports"] == otherPassword)
		})
	}
}
