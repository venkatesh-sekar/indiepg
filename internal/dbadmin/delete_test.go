package dbadmin

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

func (r *rig) delete(t *testing.T, req DeleteRequest) (DeleteData, outcome) {
	t.Helper()
	req.Database, req.Confirm = "myapp", "myapp"
	env, err := r.Delete(ctx, req)
	var data DeleteData
	if env.Data != nil {
		data = *env.Data
	}
	return data, check(t, r, env, err)
}

// pooled is a rig with the database to delete behind the pooler, in use.
func pooled(t *testing.T) *rig {
	r := newRig(t)
	r.addReady("myapp")
	r.pooler.databases = append(r.pooler.databases, "myapp")
	r.pooler.logins = append(r.pooler.logins, "myapp_app")
	r.pg.open = map[string]int{"myapp_app": 3}
	return r
}

// shown is the id of the database the page showed.
var shown = ptr(uint32(firstOID))

var agreed = DeleteRequest{OID: shown, EndConnections: []string{"myapp_app"}, DeleteLogins: []string{"myapp_app", "myapp_readonly"}}

func TestDelete(t *testing.T) {
	r := pooled(t)
	r.pg.kept = []dbmodel.KeptLogin{{Name: "reports", Reason: "owns something outside this database"}}
	plan, err := r.PlanDelete(ctx, "myapp")
	require.NoError(t, err)
	assert.True(t, plan.Exists)
	assert.True(t, plan.Pooled)
	assert.Equal(t, []dbmodel.LoginConnections{{Login: "myapp_app", Count: 3}}, plan.Connections)
	assert.Equal(t, agreed.DeleteLogins, plan.DeleteLogins)
	assert.Equal(t, r.pg.kept, plan.KeepLogins)
	assert.Empty(t, r.writes(), "a plan changes nothing")

	data, o := r.delete(t, agreed)
	require.True(t, o.ok, o.message)
	assert.Equal(t, agreed.DeleteLogins, data.LoginsDeleted)
	assert.Equal(t, r.pg.kept, data.LoginsKept)
	assert.Equal(t, []string{"DropPlanned", "DropLeftLogins"}, r.pg.writes)
	assert.Equal(t, []string{"myapp_app"}, r.pg.ended)
	assert.Equal(t, []string{"shop"}, r.pooler.databases)
	assert.Equal(t, []string{"shop_app", "shop_readonly"}, r.pooler.logins)
	assert.Nil(t, r.pg.find("myapp"))
	require.Len(t, r.store.audit, 1)
	assert.Equal(t, "drop_database", r.store.audit[0].Action)
	assert.Equal(t, "myapp", r.store.audit[0].Target)

	_, err = r.PlanDelete(ctx, "myapp")
	require.Error(t, err)
	assert.Equal(t, core.CodeNotFound, core.CodeOf(err), "kept logins alone are not something to delete")
}

func TestDelete_RefusedBeforeTheFirstChange(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*rig)
		req     DeleteRequest
		code    core.Code
		says    string
	}{
		"in use":                    {nil, DeleteRequest{OID: shown}, core.CodeConflict, "myapp_app (3)"},
		"another login is in use":   {func(r *rig) { r.pg.open["myapp_readonly"] = 2 }, agreed, core.CodeConflict, "2 open connections, from myapp_readonly (2)"},
		"a login of something else": {nil, DeleteRequest{OID: shown, EndConnections: agreed.EndConnections, DeleteLogins: []string{"shop_app"}}, core.CodeConflict, "shop_app"},
		"a login that stays": {func(r *rig) {
			r.pg.kept = []dbmodel.KeptLogin{{Name: "reports", Reason: "owns something outside this database"}}
		},
			DeleteRequest{OID: shown, EndConnections: agreed.EndConnections, DeleteLogins: []string{"reports"}}, core.CodeConflict, "it owns something outside this database"},
		"the last pooled database": {func(r *rig) { r.pooler.refuse = core.NewSafetyError("x", nil, "turn the pooler off first") }, agreed, core.CodeSafety, "turn the pooler off first"},
		"no such database":         {func(r *rig) { r.pg.databases, r.pooler.databases = nil, nil }, agreed, core.CodeNotFound, "myapp"},
		"running import": {func(r *rig) {
			r.store.imports = []store.MigrationRecord{{Status: "importing", TargetDatabase: "myapp"}}
		}, agreed, "busy", "myapp"},
	} {
		t.Run(name, func(t *testing.T) {
			r := pooled(t)
			if c.prepare != nil {
				c.prepare(r)
			}
			_, o := r.delete(t, c.req)
			assert.Equal(t, c.code, o.code)
			assert.Contains(t, o.message, c.says)
			assert.Empty(t, r.writes())
		})
	}
	env, err := pooled(t).Delete(ctx, DeleteRequest{Database: "myapp", Confirm: "shop"})
	require.Error(t, err)
	assert.False(t, env.OK)
	assert.Equal(t, core.CodeSafety, core.CodeOf(err))
}

// A deletion that does not happen takes nothing from the app: its login and its
// way through the pooler are touched only once the database is gone.
func TestDelete_AFailedDropLeavesTheAppAlone(t *testing.T) {
	r := pooled(t)
	r.pg.fail["DropPlanned"] = errDown
	_, o := r.delete(t, agreed)
	assert.False(t, o.ok)
	assert.False(t, o.changed)
	assert.NotEqual(t, core.CodePartial, o.code)
	assert.Equal(t, statusFailed, o.steps["database"])
	assert.Equal(t, []string{"DropPlanned"}, r.writes())
	assert.Equal(t, []string{"shop", "myapp"}, r.pooler.databases)
	assert.Contains(t, r.pooler.logins, "myapp_app")
}

// What is left after the database is gone is said, and the same request finishes it.
func TestDelete_IsFinishedByTheNextRun(t *testing.T) {
	for name, c := range map[string]struct {
		breakIt func(*rig)
		step    string
		says    string
	}{
		"pooler": {func(r *rig) { r.pooler.fail = errDown }, "pooler", "its pooler entry and the logins myapp_app, myapp_readonly"},
		"logins": {func(r *rig) { r.pg.fail["DropLeftLogins"] = errDown }, "logins", "the logins myapp_app, myapp_readonly"},
		"answer": {func(r *rig) { r.pg.failHalf["DropLeftLogins"] = errDown }, "logins", "the logins myapp_app, myapp_readonly"},
	} {
		t.Run(name, func(t *testing.T) {
			r := pooled(t)
			c.breakIt(r)
			_, o := r.delete(t, agreed)
			assert.Equal(t, core.CodePartial, o.code)
			assert.True(t, o.changed)
			assert.Contains(t, o.message, c.says)
			assert.NotEmpty(t, o.hint)
			assert.Equal(t, statusDone, o.steps["database"])
			assert.Equal(t, statusFailed, o.steps[c.step])

			r.pooler.fail, r.pg.fail, r.pg.failHalf = nil, nil, nil
			data, o := r.delete(t, agreed)
			if name == "answer" {
				assert.Equal(t, core.CodeNotFound, o.code, "nothing was left")
			} else {
				require.True(t, o.ok, o.message)
				assert.Equal(t, agreed.DeleteLogins, data.LoginsDeleted)
			}
			assert.Empty(t, r.pg.marked)
			assert.Equal(t, []string{"shop"}, r.pooler.databases)
			assert.NotContains(t, r.pooler.logins, "myapp_app")
		})
	}
}

// A client that knows nothing of the lists deletes no login, and hears which stay.
func TestDelete_LoginsAreChosen(t *testing.T) {
	r := newRig(t)
	r.addReady("myapp")
	data, o := r.delete(t, DeleteRequest{OID: shown})
	require.True(t, o.ok, o.message)
	assert.Empty(t, data.LoginsDeleted)
	assert.Equal(t, []dbmodel.KeptLogin{{Name: "myapp_app", Reason: "was not chosen"}, {Name: "myapp_readonly", Reason: "was not chosen"}}, data.LoginsKept)
	assert.Equal(t, []string{"DropPlanned"}, r.writes(), "the pooler has no part in it")
}

// A login can be in the pooler without its database.
func TestDelete_TakesTheLoginsOutOfThePooler(t *testing.T) {
	r := newRig(t)
	r.addReady("myapp")
	r.pooler.logins = append(r.pooler.logins, "myapp_app")
	_, o := r.delete(t, DeleteRequest{OID: shown, DeleteLogins: agreed.DeleteLogins})
	require.True(t, o.ok, o.message)
	assert.Equal(t, []string{"shop_app", "shop_readonly"}, r.pooler.logins)
	assert.Equal(t, []string{"shop"}, r.pooler.databases)

	r = newRig(t)
	r.addReady("myapp")
	r.pooler.on = false
	_, o = r.delete(t, DeleteRequest{OID: shown, DeleteLogins: agreed.DeleteLogins})
	require.True(t, o.ok, o.message)
	assert.Empty(t, r.pooler.writes)
}

// A deletion is for the database that was shown. One that got its name later is
// never touched, whatever is left of the first.
func TestDelete_OnlyTheDatabaseThatWasShown(t *testing.T) {
	const later = uint32(firstOID + 1)
	for name, c := range map[string]struct {
		oid    *uint32
		again  bool // the database was made again after a deletion that did not finish
		finish bool
	}{
		"the one that was shown":             {ptr(uint32(firstOID)), false, true},
		"made again":                         {ptr(uint32(firstOID)), true, false},
		"made again, shown as gone":          {ptr(uint32(0)), true, false},
		"a caller without an id":             {nil, false, false},
		"made again, a caller without an id": {nil, true, false},
		"made again, and then shown":         {ptr(later), true, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := pooled(t)
			req := agreed
			if c.again {
				req.OID = ptr(uint32(firstOID))
				r.pg.fail["DropLeftLogins"] = errDown
				_, o := r.delete(t, req)
				require.Equal(t, core.CodePartial, o.code)
				r.pg.fail = map[string]error{}
				r.pg.databases, r.pg.remade = append(r.pg.databases, &dbmodel.Database{Name: "myapp"}), 1
				r.pooler.databases = append(r.pooler.databases, "myapp")
			}
			r.pg.writes, r.pooler.writes = nil, nil
			req.OID = c.oid
			_, o := r.delete(t, req)
			if c.finish {
				require.True(t, o.ok, o.message)
				assert.Nil(t, r.pg.find("myapp"))
				return
			}
			if c.oid == nil {
				assert.Equal(t, core.CodeValidation, o.code)
				assert.Contains(t, o.message, "reload the page")
			} else {
				assert.Equal(t, core.CodeConflict, o.code)
				assert.Contains(t, o.message, "was made again")
			}
			assert.Empty(t, r.writes())
			assert.NotNil(t, r.pg.find("myapp"))
			assert.Contains(t, r.pooler.databases, "myapp")
		})
	}
	t.Run("gone since it was shown", func(t *testing.T) {
		r := pooled(t)
		req := agreed
		req.OID = ptr(uint32(firstOID))
		r.pooler.fail = errDown
		_, o := r.delete(t, req)
		require.Equal(t, core.CodePartial, o.code)
		r.pooler.fail = nil
		data, o := r.delete(t, req)
		require.True(t, o.ok, o.message)
		assert.Equal(t, agreed.DeleteLogins, data.LoginsDeleted)
	})
}

// A database that an import made, and that has no name of its own yet or is being
// removed, is not for this command. Only the list of the imports tells: an app may have a
// database with such a name.
func TestDelete_CopyOfAnImport(t *testing.T) {
	const name = "indiepg_import_0123456789abcdef"
	for _, c := range []struct {
		what    string
		made    store.ImportObject
		refused bool
	}{
		{"on record, without its ID yet", store.ImportObject{Kind: migrate.MadeDatabase, Token: "0123456789abcdef", Name: "shop"}, true},
		{"on record", store.ImportObject{Kind: migrate.MadeDatabase, Token: "fedcba9876543210", Name: "shop", OID: firstOID}, true},
		{"another one is on record", store.ImportObject{Kind: migrate.MadeDatabase, Token: "fedcba9876543210", Name: "shop", OID: firstOID + 7}, false},
		{"an app's, imported under this name", store.ImportObject{Kind: migrate.MadeDatabase, Token: "fedcba9876543210", Name: name, OID: firstOID}, false},
	} {
		t.Run(c.what, func(t *testing.T) {
			r := newRig(t)
			r.addReady(name)
			r.store.made = []store.ImportObject{c.made}
			_, err := r.PlanDelete(ctx, name)
			if !c.refused {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "belongs to an import, which may still need it")
			_, err = r.Delete(ctx, DeleteRequest{OID: shown, Database: name, Confirm: name})
			require.ErrorContains(t, err, "belongs to an import, which may still need it")
			require.Empty(t, r.pg.writes)
		})
	}
}
