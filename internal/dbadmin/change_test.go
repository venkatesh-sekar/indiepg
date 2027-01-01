package dbadmin

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

func pooledRig(t *testing.T) *rig {
	r := newRig(t)
	r.addReady("myapp")
	r.pooler.databases = append(r.pooler.databases, "myapp")
	r.pooler.logins = append(r.pooler.logins, "myapp_app", "myapp_readonly")
	return r
}

// ---- update ----

func TestUpdate_Confirm(t *testing.T) {
	cases := map[string]struct {
		req   UpdateRequest
		needs bool
		write string
	}{
		"extension":                 {UpdateRequest{AddExtensions: []string{"pgcrypto"}}, false, "AddExtension"},
		"limit above the open ones": {UpdateRequest{ConnectionLimit: ptr(7)}, false, "SetConnectionLimit"},
		"limit below the open ones": {UpdateRequest{ConnectionLimit: ptr(6)}, true, "SetConnectionLimit"},
		"no limit":                  {UpdateRequest{ConnectionLimit: ptr(-1)}, false, "SetConnectionLimit"},
		"pool on":                   {UpdateRequest{Pool: ptr(true)}, false, "ApplyRoute"},
		"pool off":                  {UpdateRequest{Pool: ptr(false)}, true, "ApplyRoute"},
		"app schemas on":            {UpdateRequest{AppSchemas: ptr(true)}, false, "SetAppSchemas"},
		"app schemas off":           {UpdateRequest{AppSchemas: ptr(false)}, true, "SetAppSchemas"},
		"repair read access":        {UpdateRequest{RepairReadAccess: true}, false, "RepairReadAccess"},
		"owner":                     {UpdateRequest{Owner: "myapp_app"}, true, "SetDatabaseOwner"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := pooledRig(t)
			c.req.DryRun = true
			o := r.update(t, c.req)
			assert.True(t, o.ok)
			assert.Equal(t, c.needs, o.confirm != nil)

			c.req.DryRun = false
			o = r.update(t, c.req)
			if c.needs {
				assert.Equal(t, core.CodeSafety, o.code)
				require.NotNil(t, o.confirm, "the refusal says what to confirm")
				assert.Equal(t, "myapp", o.confirm.Value)
				assert.Contains(t, o.message, o.confirm.Reason)
				c.req.Confirm = "myapp_app"
				assert.Equal(t, core.CodeSafety, r.update(t, c.req).code, "another name does not count")
				assert.Empty(t, r.writes())
				c.req.Confirm = "myapp"
				o = r.update(t, c.req)
			}
			assert.True(t, o.ok, o.message)
			assert.Equal(t, []string{c.write}, r.writes())
		})
	}
}

func TestUpdate_OrderAndPartialFailure(t *testing.T) {
	all := UpdateRequest{AddExtensions: []string{"pgcrypto", "pgcrypto"}, ConnectionLimit: ptr(50), Pool: ptr(true),
		AppSchemas: ptr(false), RepairReadAccess: true, Owner: "myapp_owner", Confirm: "myapp"}
	order := []string{"AddExtension", "SetConnectionLimit", "ApplyRoute", "SetAppSchemas", "RepairReadAccess", "SetDatabaseOwner"}

	r := newRig(t)
	r.addReady("myapp")
	r.pg.extra = []string{"myapp_owner"}
	o := r.update(t, all)
	assert.True(t, o.ok, o.message)
	assert.Equal(t, []string{"AddExtension", "SetConnectionLimit", "SetAppSchemas", "RepairReadAccess", "SetDatabaseOwner"}, r.pg.writes)
	golden(t, "update", o)
	o = r.update(t, all)
	assert.True(t, o.ok)
	assert.False(t, o.changed, "a second run changes nothing")

	for i, method := range order {
		t.Run(method, func(t *testing.T) {
			r := newRig(t)
			r.addReady("myapp")
			r.pg.extra = []string{"myapp_owner"}
			r.pg.fail[method] = errDown
			if method == "ApplyRoute" {
				r.pooler.fail = errDown
			}
			o := r.update(t, all)
			want := core.CodePartial
			if i == 0 {
				want = core.CodeExec // nothing was changed before it
			}
			assert.Equal(t, want, o.code)
			assert.Equal(t, i > 0, o.changed)
			failed := []string{stepExtension, stepConnectionLimit, stepPool, stepAppSchemas, stepReadAccess, stepOwner}
			assert.Equal(t, statusFailed, o.steps[failed[i]])
			for _, later := range failed[i+1:] {
				assert.Equal(t, statusSkipped, o.steps[later])
			}
			if method == "ApplyRoute" {
				golden(t, "update_partial", o)
			}

			delete(r.pg.fail, method)
			r.pooler.fail = nil
			assert.True(t, r.update(t, all).ok, "running it again finishes it")
		})
	}
}

func TestUpdate_RefusedBeforeTheFirstChange(t *testing.T) {
	// Each comes with an extension, which would be the first change.
	cases := map[string]struct {
		prepare func(*rig)
		req     UpdateRequest
		code    core.Code
	}{
		"system database":               {nil, UpdateRequest{Database: "postgres"}, core.CodeSafety},
		"own database":                  {nil, UpdateRequest{Database: "indiepg_check_0123456789abcdef"}, core.CodeSafety},
		"no such database":              {nil, UpdateRequest{Database: "nope"}, core.CodeNotFound},
		"limit of zero":                 {nil, UpdateRequest{ConnectionLimit: ptr(0)}, core.CodeValidation},
		"no such owner":                 {nil, UpdateRequest{Owner: "nobody"}, core.CodeNotFound},
		"system owner":                  {nil, UpdateRequest{Owner: "postgres"}, core.CodeSafety},
		"pooler is off":                 {func(r *rig) { r.pooler.on = false }, UpdateRequest{Pool: ptr(true)}, core.CodeSafety},
		"last pooled database":          {func(r *rig) { r.pooler.refuse = core.NewSafetyError("x", nil, "last") }, UpdateRequest{Pool: ptr(false)}, core.CodeSafety},
		"schemas off for the new owner": {nil, UpdateRequest{AppSchemas: ptr(false), Owner: "myapp_app"}, core.CodeValidation},
		"no app login":                  {func(r *rig) { r.pg.find("myapp").Logins = nil }, UpdateRequest{AppSchemas: ptr(true)}, core.CodeNotFound},
		"nothing to pool":               {func(r *rig) { r.pg.find("myapp").Logins = nil }, UpdateRequest{Pool: ptr(true)}, core.CodeSafety},
		"running import": {func(r *rig) {
			r.store.imports = []store.MigrationRecord{{Status: "importing", TargetDatabase: "myapp"}}
		}, UpdateRequest{}, "busy"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.addReady("myapp")
			if c.prepare != nil {
				c.prepare(r)
			}
			c.req.AddExtensions, c.req.Confirm = []string{"pgcrypto"}, "myapp"
			assert.Equal(t, c.code, r.update(t, c.req).code)
			assert.Empty(t, r.writes())
		})
	}
	assert.Equal(t, core.CodeValidation, newRig(t).update(t, UpdateRequest{}).code, "nothing to change")
}

func TestUpdate_AdoptLogin(t *testing.T) {
	r := newRig(t)
	r.addReady("myapp").Logins = []dbmodel.Login{{Name: "myapp_app", Kind: "app"}, {Name: "reader", Kind: "other"}}
	o := r.update(t, UpdateRequest{AdoptLogin: "reader", DryRun: true})
	assert.Equal(t, statusPlanned, o.steps[stepReadonlyLogin])
	require.NotNil(t, o.confirm)
	assert.Equal(t, "myapp", o.confirm.Value)

	assert.Equal(t, core.CodeSafety, r.update(t, UpdateRequest{AdoptLogin: "reader"}).code)
	assert.Empty(t, r.writes())

	o = r.update(t, UpdateRequest{AdoptLogin: "reader", Confirm: "myapp"})
	assert.True(t, o.changed)
	assert.Equal(t, statusDone, o.steps[stepReadonlyLogin])
	assert.False(t, r.update(t, UpdateRequest{AdoptLogin: "reader", Confirm: "myapp"}).changed)
}

func TestUpdate_PoolLogins(t *testing.T) {
	t.Run("without markers the usual names", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp").Logins = []dbmodel.Login{{Name: "myapp_app", Kind: "app"}, {Name: "report", Kind: "other"}}
		assert.True(t, r.update(t, UpdateRequest{Pool: ptr(true)}).ok)
		assert.Equal(t, []string{"shop_app", "shop_readonly", "myapp_app"}, r.pooler.logins)
	})
	t.Run("a new reader does not push out an app login without a marker", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp").Logins = []dbmodel.Login{{Name: "myapp_app", Kind: "app"}, {Name: "myapp_reports", Kind: "readonly", Managed: true}}
		assert.True(t, r.update(t, UpdateRequest{Pool: ptr(true)}).ok)
		assert.Equal(t, []string{"shop_app", "shop_readonly", "myapp_app", "myapp_reports"}, r.pooler.logins)
	})
	t.Run("on also when the files are right but not loaded", func(t *testing.T) {
		r := pooledRig(t)
		r.pooler.stale = true
		assert.True(t, r.update(t, UpdateRequest{Pool: ptr(true)}).changed)
	})
	t.Run("off keeps what others use and what is not ours", func(t *testing.T) {
		r := pooledRig(t)
		d := r.pg.find("myapp")
		d.Logins = append(d.Logins, dbmodel.Login{Name: "report", Kind: "other"})
		r.pooler.logins = append(r.pooler.logins, "report")
		shop := r.pg.find("shop")
		shop.Logins = append(shop.Logins, dbmodel.Login{Name: "myapp_readonly", Kind: "other"})
		o := r.update(t, UpdateRequest{Pool: ptr(false), Confirm: "myapp"})
		assert.True(t, o.ok)
		assert.Equal(t, []string{"shop_app", "shop_readonly", "myapp_readonly", "report"}, r.pooler.logins)
		require.Len(t, o.warn, 1)
		assert.Contains(t, o.warn[0], "report")
	})
	t.Run("off keeps a login another pooled database uses", func(t *testing.T) {
		r := pooledRig(t)
		for _, name := range []string{"shop", "myapp"} {
			d := r.pg.find(name)
			d.Logins = append(d.Logins, dbmodel.Login{Name: "shared", Kind: "app", Managed: true})
		}
		r.pooler.logins = append(r.pooler.logins, "shared")
		o := r.update(t, UpdateRequest{Pool: ptr(false), Confirm: "myapp"})
		assert.True(t, o.ok)
		assert.Contains(t, r.pooler.logins, "shared")
		assert.NotContains(t, r.pooler.logins, "myapp_app")
	})
	t.Run("off keeps a login that reaches another pooled database through a group", func(t *testing.T) {
		r := pooledRig(t)
		r.pg.groups = map[string][]string{"myapp_app": {"shop"}}
		o := r.update(t, UpdateRequest{Pool: ptr(false), Confirm: "myapp"})
		assert.True(t, o.ok)
		assert.Equal(t, []string{"shop_app", "shop_readonly", "myapp_app"}, r.pooler.logins)
		require.Len(t, o.warn, 1)
		assert.Contains(t, o.warn[0], "still accepts myapp_app, which may connect to another pooled database")
	})
	t.Run("off keeps the logins while another pooled database has a different name", func(t *testing.T) {
		r := pooledRig(t)
		r.pg.groups = map[string][]string{"myapp_app": {"shop"}}
		r.pg.find("shop").Name = "indiepg_replaced_shop" // an import is swapping it
		o := r.update(t, UpdateRequest{Pool: ptr(false), Confirm: "myapp"})
		assert.True(t, o.ok)
		assert.Equal(t, []string{"shop"}, r.pooler.databases)
		assert.Equal(t, []string{"shop_app", "shop_readonly", "myapp_app", "myapp_readonly"}, r.pooler.logins)
		require.Len(t, o.warn, 1)
		assert.Contains(t, o.warn[0], "still accepts myapp_app, myapp_readonly")
		assert.Contains(t, o.warn[0], `there is no database "shop" now`)
	})
	t.Run("off does not count a group's database that is not pooled", func(t *testing.T) {
		r := pooledRig(t)
		r.addReady("side")
		r.pg.groups = map[string][]string{"myapp_app": {"side"}}
		o := r.update(t, UpdateRequest{Pool: ptr(false), Confirm: "myapp"})
		assert.True(t, o.ok)
		assert.NotContains(t, r.pooler.logins, "myapp_app")
	})
	t.Run("dry run", func(t *testing.T) {
		golden(t, "update_dry_run", pooledRig(t).update(t, UpdateRequest{Pool: ptr(false), DryRun: true}))
	})
}

// ---- add-readonly ----

func TestAddReadonly(t *testing.T) {
	t.Run("new", func(t *testing.T) {
		r := pooledRig(t)
		o := r.readonly(t, ReadonlyRequest{Login: "myapp_reports"})
		assert.True(t, o.changed)
		assert.Equal(t, []string{"EnsureReadonly"}, r.writes())
		require.Len(t, o.warn, 1)
		assert.Contains(t, o.warn[0], "--pool on")
		golden(t, "add_readonly", o)
	})
	t.Run("new, with functions that can write", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp").ReadAccess = []dbmodel.ReadCoverage{
			{Login: "myapp_reports", DefinerFunctions: []string{"public.archive()"}},
			{Login: "myapp_readonly", DefinerFunctions: []string{"public.archive()"}},
		}
		o := r.readonly(t, ReadonlyRequest{Login: "myapp_reports"})
		require.Len(t, o.warn, 1, "only about the new login")
		assert.Contains(t, o.warn[0], "myapp_reports may call functions")
		assert.Contains(t, o.warn[0], "public.archive()")
	})
	t.Run("new, but known to the pooler", func(t *testing.T) {
		r := pooledRig(t)
		r.pooler.logins, r.pooler.stale = append(r.pooler.logins, "myapp_reports"), true
		plan := r.readonly(t, ReadonlyRequest{Login: "myapp_reports", DryRun: true})
		assert.Equal(t, statusPlanned, plan.steps[stepPool])

		r.pooler.fail = errDown
		env, err := r.AddReadonly(ctx, ReadonlyRequest{Database: "myapp", Login: "myapp_reports", Password: r.one(otherPassword)})
		o := check(t, r, env, err)
		assert.Equal(t, core.CodePartial, o.code)
		assert.Equal(t, statusFailed, o.steps[stepPool])
		assert.True(t, env.Data.Usable, "its password must be handed out")

		// The same command again brings the pooler up to date.
		r.pooler.fail = nil
		o = r.readonly(t, ReadonlyRequest{Login: "myapp_reports"})
		assert.True(t, o.changed)
		assert.Equal(t, statusDone, o.steps[stepPool])
		require.Len(t, r.pooler.proofs, 1)
		assert.Equal(t, "myapp_reports", r.pooler.proofs[0].Login)
		assert.Equal(t, []string{"myapp"}, r.pooler.proofs[0].Databases)
	})
	t.Run("again, with grants missing", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp")
		r.pg.unreadable = 3
		o := r.readonly(t, ReadonlyRequest{Password: r.one(readPassword)})
		assert.Equal(t, statusDone, o.steps[stepReadAccess])
		assert.False(t, r.readonly(t, ReadonlyRequest{Password: r.one(readPassword)}).changed)
	})
	t.Run("again, other password", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp")
		o := r.readonly(t, ReadonlyRequest{})
		assert.Equal(t, core.CodeConflict, o.code)
		assert.Contains(t, o.hint, "rotate-password")
		assert.Empty(t, r.writes())
	})
	t.Run("not ours", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp").Logins = nil
		o := r.readonly(t, ReadonlyRequest{})
		assert.Equal(t, core.CodeConflict, o.code)
		assert.Contains(t, o.hint, "--adopt-login myapp_readonly")
		assert.Empty(t, r.asked)
	})
	t.Run("failure leaves nothing", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp")
		r.pg.fail["EnsureReadonly"] = errDown
		env, err := r.AddReadonly(ctx, ReadonlyRequest{Database: "myapp", Login: "myapp_reports", Password: r.one(otherPassword)})
		assert.Equal(t, core.CodeExec, core.CodeOf(err))
		assert.False(t, env.Data != nil && env.Data.Usable)
	})
	t.Run("bad names", func(t *testing.T) {
		for _, login := range []string{"myapp_app", "myapp_owner", "postgres", "Bad", "pg_x"} {
			assert.Equal(t, core.CodeValidation, newRig(t).readonly(t, ReadonlyRequest{Login: login}).code, login)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp")
		assert.Equal(t, statusPlanned, r.readonly(t, ReadonlyRequest{Login: "myapp_reports", DryRun: true}).steps[stepReadonlyLogin])
		o := r.readonly(t, ReadonlyRequest{DryRun: true})
		assert.Equal(t, statusUnchanged, o.steps[stepReadAccess])
		assert.Contains(t, o.warn[0], "not checked")
	})
}

// ---- rotate ----

func TestRotate(t *testing.T) {
	t.Run("pooled", func(t *testing.T) {
		r := pooledRig(t)
		r.pooler.stale = true
		o := r.rotate(t, RotateRequest{DryRun: true})
		require.NotNil(t, o.confirm)
		assert.Equal(t, "myapp_app", o.confirm.Value)
		assert.Contains(t, o.confirm.Reason, "open connections on port 6432 may drop")
		assert.Contains(t, o.confirm.Reason, "refused for a short time")
		golden(t, "rotate_dry_run", o)

		o = r.rotate(t, RotateRequest{})
		assert.Equal(t, core.CodeSafety, o.code)
		assert.Equal(t, core.CodeSafety, r.rotate(t, RotateRequest{Confirm: "myapp"}).code)
		assert.Empty(t, r.writes())
		assert.Empty(t, r.asked)

		o = r.rotate(t, RotateRequest{Confirm: "myapp_app"})
		assert.True(t, o.changed)
		assert.Equal(t, []string{"SetLoginPassword", "Reapply"}, r.writes())
		require.Len(t, r.pooler.proofs, 1)
		assert.Equal(t, otherPassword, r.pooler.proofs[0].Password.Reveal())
		assert.Equal(t, []string{"myapp"}, r.pooler.proofs[0].Databases)
		golden(t, "rotate", o)
	})
	t.Run("not pooled", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp")
		o := r.rotate(t, RotateRequest{Confirm: "myapp_app"})
		assert.True(t, o.ok)
		assert.NotContains(t, o.confirm.Reason, "pooled")
		assert.Empty(t, r.pooler.writes)
	})
	t.Run("pooler failed, then again", func(t *testing.T) {
		r := pooledRig(t)
		r.pooler.stale, r.pooler.fail = true, core.ExecError("RELOAD failed")
		o := r.rotate(t, RotateRequest{Confirm: "myapp_app"})
		assert.Equal(t, core.CodePartial, o.code)
		assert.Equal(t, otherPassword, r.pg.passwords["myapp_app"], "never put back")
		assert.Equal(t, []string{"SetLoginPassword", "Reapply"}, r.writes())
		golden(t, "rotate_partial", o)

		r.pooler.fail = nil
		o = r.rotate(t, RotateRequest{Confirm: "myapp_app"})
		assert.Equal(t, statusUnchanged, o.steps[stepPassword])
		assert.Equal(t, statusDone, o.steps[stepPool])
		o = r.rotate(t, RotateRequest{Confirm: "myapp_app"})
		assert.True(t, o.ok)
		assert.False(t, o.changed)
		assert.Len(t, r.pooler.proofs, 1, "even then the password is tried")
	})
	t.Run("the answer is lost after the change", func(t *testing.T) {
		r := pooledRig(t)
		r.pooler.stale = true
		r.pg.failHalf["SetLoginPassword"] = errDown
		o := r.rotate(t, RotateRequest{Confirm: "myapp_app"})
		assert.True(t, o.ok)
		assert.Equal(t, statusDone, o.steps[stepPassword])
		assert.Equal(t, statusDone, o.steps[stepPool], "the app gets in again")
	})
	t.Run("not changed", func(t *testing.T) {
		r := pooledRig(t)
		r.pg.fail["SetLoginPassword"] = errDown
		o := r.rotate(t, RotateRequest{Confirm: "myapp_app"})
		assert.Equal(t, core.CodeExec, o.code)
		assert.Empty(t, r.pooler.writes)
	})
	t.Run("nobody knows whether it changed", func(t *testing.T) {
		r := pooledRig(t)
		r.pg.failHalf["SetLoginPassword"], r.pg.fail["HasPassword"] = errDown, errDown
		o := r.rotate(t, RotateRequest{Confirm: "myapp_app"})
		assert.Equal(t, core.CodePartial, o.code)
		assert.Contains(t, o.message, "not known")
	})
	t.Run("half set up in the pooler", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp")
		r.pooler.unsaved = []string{"myapp_app"}
		o := r.rotate(t, RotateRequest{Confirm: "myapp_app"})
		assert.Equal(t, core.CodeConflict, o.code)
		assert.Contains(t, o.hint, "indiepg db update myapp --pool on")
		assert.Empty(t, r.writes())
	})
	t.Run("an app's login with a name like the panel's", func(t *testing.T) {
		r := pooledRig(t)
		r.pg.passwords["indiepg_shop"], r.pooler.logins = readPassword, append(r.pooler.logins, "indiepg_shop")
		assert.True(t, r.rotate(t, RotateRequest{Login: "indiepg_shop", Confirm: "indiepg_shop"}).ok)
		assert.Equal(t, []string{"SetLoginPassword", "Reapply"}, r.writes())
	})
	t.Run("a name only the panel may use", func(t *testing.T) {
		const own = "indiepg_restore_0123456789abcdef"
		r := pooledRig(t)
		r.pg.passwords[own], r.pooler.logins = readPassword, append(r.pooler.logins, own)
		req := RotateRequest{Login: own, Confirm: own}
		assert.Equal(t, core.CodeSafety, r.rotate(t, req).code)
		req.AnyName = true
		assert.True(t, r.rotate(t, req).ok)
		assert.Equal(t, []string{"SetLoginPassword", "Reapply"}, r.writes())
	})
	t.Run("the caller goes away after the change", func(t *testing.T) {
		r := pooledRig(t)
		gone, cancel := context.WithCancel(ctx)
		defer cancel()
		_, err := r.Rotate(gone, RotateRequest{Login: "myapp_app", Confirm: "myapp_app",
			Password: func(context.Context, dbmodel.State) (Credential, error) {
				cancel() // the fake cluster does not look at the context
				return Credential{Password: otherPassword}, nil
			}})
		require.NoError(t, err)
		assert.Equal(t, []string{"Reapply"}, r.pooler.writes, "the pooler still gets the password")
	})
	t.Run("a shared login is tried in every database of its own", func(t *testing.T) {
		r := pooledRig(t)
		d := r.pg.find("shop")
		d.Logins = append(d.Logins, dbmodel.Login{Name: "report", Kind: "other"})
		d = r.pg.find("myapp")
		d.Logins = append(d.Logins, dbmodel.Login{Name: "report", Kind: "other"})
		r.pg.passwords["report"], r.pooler.logins = readPassword, append(r.pooler.logins, "report")
		assert.True(t, r.rotate(t, RotateRequest{Login: "report", Confirm: "report"}).ok)
		assert.Equal(t, []string{"shop", "myapp"}, r.pooler.proofs[0].Databases)
	})
	t.Run("nowhere to try it", func(t *testing.T) {
		r := newRig(t)
		r.addReady("myapp")
		r.pooler.logins = append(r.pooler.logins, "myapp_app")
		o := r.rotate(t, RotateRequest{Confirm: "myapp_app"})
		assert.True(t, o.ok)
		require.Len(t, o.warn, 1)
		assert.Contains(t, o.warn[0], "not tried through the pooler")
	})
	t.Run("refused", func(t *testing.T) {
		r := pooledRig(t)
		r.pg.passwords["boss"], r.pg.refused = "", map[string]string{"boss": "it is a superuser"}
		for login, code := range map[string]core.Code{"boss": core.CodeSafety, "postgres": core.CodeSafety, "indiepg_admin": core.CodeSafety, "nobody": core.CodeNotFound} {
			assert.Equal(t, code, r.rotate(t, RotateRequest{Login: login, Confirm: login}).code, login)
		}
		r.pooler.refuse = core.NewSafetyError("x", nil, "foreign line")
		assert.Equal(t, core.CodeSafety, r.rotate(t, RotateRequest{Confirm: "myapp_app"}).code, "before Postgres is changed")
		assert.Empty(t, r.writes())
		assert.Empty(t, r.asked)
	})
	t.Run("Postgres failed", func(t *testing.T) {
		r := pooledRig(t)
		r.pg.fail["SetLoginPassword"] = errDown
		assert.Equal(t, core.CodeExec, r.rotate(t, RotateRequest{Confirm: "myapp_app"}).code)
		assert.Empty(t, r.pooler.writes)
	})
}
