package dbadmin

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

const (
	appPassword   = "app-password-0123456789abcdef"
	readPassword  = "read-password-0123456789abcdef"
	otherPassword = "other-password-0123456789abcdef"
)

var errDown = core.ExecError("server closed the connection")

// fakeCluster is a small Postgres: it keeps databases and passwords, and lists
// every call that writes.
type fakeCluster struct {
	databases  []*dbmodel.Database
	passwords  map[string]string
	extra      []string // roles that belong to no database
	refused    map[string]string
	foreign    []string
	noExt      []string
	lost       error            // what InspectApp says about a finished app that lost a part
	fail       map[string]error // by method, before it has any effect
	failHalf   map[string]error // by method, after it had its effect
	writes     []string
	settled    []string // targets that were waited for
	leftover   func()   // what the server still does for an interrupted run
	unreadable int
	open       map[string]int      // connections by login, to any database
	kept       []dbmodel.KeptLogin // logins that stay whatever database goes
	marked     []string            // logins of a database that is gone
	ended      []string            // logins whose connections could be ended
	groups     map[string][]string // databases a login reaches through a group
	remade     uint32              // how often a database was made again
	halfReader string              // a read-only login that an earlier run did not finish
}

func (c *fakeCluster) find(name string) *dbmodel.Database {
	for _, d := range c.databases {
		if d.Name == name {
			return d
		}
	}
	return nil
}

// write notes a call. It fails with the error planned for it.
func (c *fakeCluster) write(method string, do func()) error {
	c.writes = append(c.writes, method)
	if err := c.fail[method]; err != nil {
		return err
	}
	do()
	return c.failHalf[method]
}

// Settle carries out what an interrupted run left behind.
func (c *fakeCluster) Settle(ctx context.Context, target string) (context.Context, error) {
	c.settled = append(c.settled, target)
	if err := c.fail["Settle"]; err != nil {
		return ctx, err
	}
	if c.leftover != nil {
		c.leftover()
		c.leftover = nil
	}
	return ctx, nil
}

func (c *fakeCluster) InspectApp(_ context.Context, s dbmodel.AppSpec, pw *dbmodel.AppPasswords) (dbmodel.AppStatus, error) {
	if len(c.foreign) > 0 {
		return dbmodel.AppStatus{State: dbmodel.StateForeign, Foreign: c.foreign}, nil
	}
	d := c.find(s.Database)
	if d == nil {
		return dbmodel.AppStatus{State: dbmodel.StateAbsent, Missing: []string{"owner_role", "database", "logins", "ready"}}, nil
	}
	status := dbmodel.AppStatus{State: d.State}
	if d.State == dbmodel.StatePartial {
		status.Missing = []string{"logins", "ready"}
	}
	if pw != nil {
		if c.passwords[s.App] != pw.App.Reveal() {
			status.Mismatch = append(status.Mismatch, s.App)
		}
		if c.passwords[s.Readonly] != pw.Readonly.Reveal() {
			status.Mismatch = append(status.Mismatch, s.Readonly)
		}
	}
	return status, c.lost
}

func (c *fakeCluster) EnsureApp(_ context.Context, s dbmodel.AppSpec, pw dbmodel.AppPasswords) ([]dbmodel.Step, error) {
	steps := []dbmodel.Step{{Name: "owner_role", Detail: s.Owner, Status: statusDone}}
	c.writes = append(c.writes, "EnsureApp")
	if err := c.fail["EnsureApp"]; err != nil {
		return []dbmodel.Step{{Name: "owner_role", Detail: s.Owner, Status: statusFailed}}, err
	}
	d := c.find(s.Database)
	if d == nil {
		d = &dbmodel.Database{Name: s.Database, Owner: s.Owner, State: dbmodel.StatePartial, ConnectionLimit: -1, AppSchemas: s.AppSchemas, Extensions: s.Extensions}
		c.databases = append(c.databases, d)
	}
	if err := c.failHalf["EnsureApp"]; err != nil {
		return append(steps, dbmodel.Step{Name: "database", Detail: s.Database, Status: statusFailed}), err
	}
	d.State = dbmodel.StateReady
	d.Logins = []dbmodel.Login{{Name: s.App, Kind: "app", Managed: true}, {Name: s.Readonly, Kind: "readonly", Managed: true}}
	c.passwords[s.App], c.passwords[s.Readonly] = pw.App.Reveal(), pw.Readonly.Reveal()
	return append(steps, dbmodel.Step{Name: "database", Detail: s.Database, Status: statusDone}), nil
}

func (c *fakeCluster) InspectLogin(_ context.Context, login string) (dbmodel.Login, error) {
	_, exists := c.passwords[login]
	return dbmodel.Login{Name: login, Exists: exists || slices.Contains(c.extra, login), ID: "1/" + login, Refused: c.refused[login]}, nil
}

func (c *fakeCluster) MayConnect(_ context.Context, logins, databases []string) (may, missing []string, err error) {
	may = slices.DeleteFunc(slices.Clone(logins), func(login string) bool {
		return !slices.ContainsFunc(databases, func(name string) bool {
			d := c.find(name)
			return d != nil && (d.PublicConnect || hasLogin(*d, login) || slices.Contains(c.groups[login], name))
		})
	})
	missing = slices.DeleteFunc(slices.Clone(databases), func(name string) bool { return c.find(name) != nil })
	return may, missing, nil
}

func (c *fakeCluster) InspectReadonly(_ context.Context, database, login string, pw *dbmodel.Password) (dbmodel.State, bool, error) {
	have, exists := c.passwords[login]
	if !exists {
		return dbmodel.StateAbsent, false, nil
	}
	if login == c.halfReader {
		return dbmodel.StatePartial, false, nil
	}
	for _, l := range c.find(database).Logins {
		if l.Name == login && l.Managed && l.Kind == "readonly" {
			return dbmodel.StateReady, pw != nil && pw.Reveal() == have, nil
		}
	}
	return dbmodel.StateForeign, false, nil
}

func (c *fakeCluster) EnsureReadonly(_ context.Context, database, login string, pw dbmodel.Password) ([]dbmodel.Step, error) {
	step := dbmodel.Step{Name: stepReadonlyLogin, Detail: login, Status: statusDone}
	err := c.write("EnsureReadonly", func() {
		d := c.find(database)
		d.Logins = append(d.Logins, dbmodel.Login{Name: login, Kind: "readonly", Managed: true})
		c.passwords[login] = pw.Reveal()
	})
	if err != nil {
		step.Status = statusFailed
	}
	return []dbmodel.Step{step}, err
}

func (c *fakeCluster) RepairReadAccess(_ context.Context, database string, dryRun bool, _ ...string) ([]dbmodel.Step, []dbmodel.ReadCoverage, error) {
	step := dbmodel.Step{Name: stepReadAccess, Detail: database + "_readonly", Status: statusUnchanged}
	d := c.find(database)
	if dryRun {
		if c.unreadable > 0 {
			step.Status = statusPlanned
		}
		return []dbmodel.Step{step}, d.ReadAccess, nil
	}
	err := c.write("RepairReadAccess", func() {
		if c.unreadable > 0 {
			step.Status, c.unreadable, d.ReadAccess = statusDone, 0, nil
		}
	})
	if err != nil {
		step.Status = statusFailed
	}
	return []dbmodel.Step{step}, d.ReadAccess, err
}

func (c *fakeCluster) AdoptReadonly(_ context.Context, database, login string, dryRun bool) (dbmodel.Step, error) {
	step := dbmodel.Step{Name: stepReadonlyLogin, Detail: login, Status: statusPlanned}
	d := c.find(database)
	for _, l := range d.Logins {
		if l.Name == login && l.Managed {
			step.Status = statusUnchanged
			return step, nil
		}
	}
	if dryRun {
		return step, nil
	}
	step.Status = statusDone
	return step, c.write("AdoptReadonly", func() {
		d.Logins = append(d.Logins, dbmodel.Login{Name: login, Kind: "readonly", Managed: true})
	})
}

func (c *fakeCluster) SetLoginPassword(_ context.Context, login string, pw dbmodel.Password) (changed bool, err error) {
	err = c.write("SetLoginPassword", func() {
		changed = c.passwords[login] != pw.Reveal()
		c.passwords[login] = pw.Reveal()
	})
	return changed, err
}

func (c *fakeCluster) HasPassword(_ context.Context, login string, pw dbmodel.Password) (bool, error) {
	return c.passwords[login] == pw.Reveal(), c.fail["HasPassword"]
}

func (c *fakeCluster) SetConnectionLimit(_ context.Context, database string, limit int) (changed bool, err error) {
	err = c.write("SetConnectionLimit", func() {
		d := c.find(database)
		changed, d.ConnectionLimit = d.ConnectionLimit != limit, limit
	})
	return changed, err
}

func (c *fakeCluster) SetAppSchemas(_ context.Context, database, _ string, on bool) (changed bool, err error) {
	err = c.write("SetAppSchemas", func() {
		d := c.find(database)
		changed, d.AppSchemas = d.AppSchemas != on, on
	})
	return changed, err
}

func (c *fakeCluster) SetDatabaseOwner(_ context.Context, database, role string) (changed bool, err error) {
	err = c.write("SetDatabaseOwner", func() {
		d := c.find(database)
		changed, d.Owner = d.Owner != role, role
	})
	return changed, err
}

func (c *fakeCluster) CheckExtension(_ context.Context, database, name string) (bool, error) {
	if slices.Contains(c.noExt, name) {
		return false, core.NewSafetyError("add extension", nil, "extension %q is not installed on this server", name)
	}
	d := c.find(database)
	return d != nil && slices.Contains(d.Extensions, name), nil
}

func (c *fakeCluster) AddExtension(_ context.Context, database, name string) (changed bool, err error) {
	err = c.write("AddExtension", func() {
		d := c.find(database)
		if changed = !slices.Contains(d.Extensions, name); changed {
			d.Extensions = append(d.Extensions, name)
		}
	})
	return changed, err
}

const firstOID = 16384

func (c *fakeCluster) PlanDeletion(_ context.Context, database string) (dbmodel.Deletion, error) {
	plan := dbmodel.Deletion{Database: database, KeepLogins: c.kept, DeleteLogins: slices.Clone(c.marked)}
	d := c.find(database)
	if d == nil {
		return plan, c.fail["PlanDeletion"]
	}
	plan.Exists, plan.OID, plan.Marked = true, firstOID+c.remade, slices.Clone(c.marked)
	for _, l := range d.Logins {
		plan.DeleteLogins = append(plan.DeleteLogins, l.Name)
		if n := c.open[l.Name]; n > 0 {
			plan.Connections = append(plan.Connections, dbmodel.LoginConnections{Login: l.Name, Count: n})
		}
	}
	return plan, c.fail["PlanDeletion"]
}

func (c *fakeCluster) DropPlanned(_ context.Context, d dbmodel.Deletion, _ string, end, logins []string) error {
	return c.write("DropPlanned", func() {
		c.databases = slices.DeleteFunc(c.databases, func(have *dbmodel.Database) bool { return have.Name == d.Database })
		c.ended, c.marked = end, slices.Clone(logins)
	})
}

func (c *fakeCluster) DropLeftLogins(_ context.Context, _ string, logins []string) error {
	return c.write("DropLeftLogins", func() {
		c.marked = slices.DeleteFunc(c.marked, func(l string) bool { return slices.Contains(logins, l) })
	})
}

func (c *fakeCluster) DatabaseDetail(_ context.Context, name string) (dbmodel.Database, error) {
	if d := c.find(name); d != nil {
		return *d, nil
	}
	return dbmodel.Database{}, core.NotFoundError("database %q does not exist", name)
}

func (c *fakeCluster) ListDatabaseDetails(context.Context) ([]dbmodel.Database, error) {
	var out []dbmodel.Database
	for _, d := range c.databases {
		out = append(out, *d)
	}
	return out, nil
}

// fakePooler keeps routes, and lists every call that writes.
type fakePooler struct {
	on        bool
	databases []string
	logins    []string
	refuse    error // by the checks before a change
	fail      error // by the change itself
	stale     bool  // the files are right, but not loaded
	writes    []string
	proofs    []pgbouncer.Proof
	unsaved   []string // in the installed files only
	// a pooler from before databases were chosen by name
	everyDatabase bool
}

func (p *fakePooler) Status(context.Context) (pgbouncer.RouteStatus, error) {
	s := pgbouncer.RouteStatus{Enabled: p.on, Port: 6432, Databases: p.databases, Logins: p.logins, Unsaved: p.unsaved, EveryDatabase: p.everyDatabase}
	if p.on {
		size := 20
		s.PoolSize = &size
	}
	return s, nil
}

func (p *fakePooler) PreviewRoute(_ context.Context, r pgbouncer.RouteParams) (pgbouncer.PoolPreview, error) {
	if !p.on {
		return pgbouncer.PoolPreview{}, core.NewSafetyError("pool the database", nil, "the pooler is off")
	}
	if p.refuse != nil {
		return pgbouncer.PoolPreview{}, p.refuse
	}
	now, next := 20, 10
	preview := pgbouncer.PoolPreview{Enabled: true, Port: 6432, LoginsAdded: []string{}, LoginsRemoved: []string{},
		Databases: []pgbouncer.PoolShare{{Name: r.Database, New: &next}, {Name: "shop", Now: &now, New: &next}}}
	for _, l := range r.Logins {
		if has := slices.Contains(p.logins, l); r.On && !has {
			preview.LoginsAdded = append(preview.LoginsAdded, l)
		} else if !r.On && has {
			preview.LoginsRemoved = append(preview.LoginsRemoved, l)
		}
	}
	preview.Changed = slices.Contains(p.databases, r.Database) != r.On || len(preview.LoginsAdded)+len(preview.LoginsRemoved) > 0
	return preview, nil
}

func (p *fakePooler) ApplyRoute(ctx context.Context, r pgbouncer.RouteParams) (pgbouncer.PoolPreview, error) {
	p.writes = append(p.writes, "ApplyRoute")
	preview, err := p.PreviewRoute(ctx, r)
	if err = errors.Join(err, p.fail); err != nil {
		return pgbouncer.PoolPreview{}, err
	}
	preview.Changed, p.stale = preview.Changed || p.stale, false
	p.proofs = r.Proofs
	gone := func(in []string, names ...string) []string {
		return slices.DeleteFunc(slices.Clone(in), func(n string) bool { return slices.Contains(names, n) })
	}
	p.databases, p.logins = gone(p.databases, r.Database), gone(p.logins, r.Logins...)
	if r.On {
		p.databases, p.logins = append(p.databases, r.Database), append(p.logins, r.Logins...)
	}
	return preview, nil
}

func (p *fakePooler) PreviewReapply(context.Context, ...string) ([]string, error) {
	return nil, p.refuse
}

func (p *fakePooler) Reapply(ctx context.Context, proofs ...pgbouncer.Proof) (bool, error) {
	p.writes = append(p.writes, "Reapply")
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if p.fail != nil {
		return false, p.fail
	}
	changed := p.stale
	p.proofs, p.stale = proofs, false
	return changed, nil
}

type fakeStore struct {
	audit    []store.AuditEntry
	auditErr error
	imports  []store.MigrationRecord
	backup   *store.BackupRecord
	made     []store.ImportObject
}

func (s *fakeStore) AppendAudit(ctx context.Context, e store.AuditEntry) (int64, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	s.audit = append(s.audit, e)
	return 1, s.auditErr
}

func (s *fakeStore) ListMigrations(context.Context, int) ([]store.MigrationRecord, error) {
	return s.imports, nil
}

func (s *fakeStore) ListImportObjects(context.Context) ([]store.ImportObject, error) {
	return s.made, nil
}

func (s *fakeStore) LatestSuccessfulBackup(context.Context) (*store.BackupRecord, error) {
	if s.backup == nil {
		return nil, core.NotFoundError("no backup")
	}
	return s.backup, nil
}

type rig struct {
	*Service
	pg     *fakeCluster
	pooler *fakePooler
	store  *fakeStore
	asked  []dbmodel.State // how often passwords were asked for, and in which state

	file      map[string]string // the credentials file of an unfinished run, by login
	fileFails error             // what replacing it says
	renewed   []string          // the logins that got new passwords in it
}

// newRig has one pooled database, shop.
func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{
		pg:     &fakeCluster{passwords: map[string]string{}, fail: map[string]error{}, failHalf: map[string]error{}},
		pooler: &fakePooler{on: true, databases: []string{"shop"}, logins: []string{"shop_app", "shop_readonly"}},
		store:  &fakeStore{},
	}
	r.addReady("shop")
	r.Service = New(Options{Cluster: r.pg, Pooler: r.pooler, Store: r.store, Actor: ActorCLI,
		LockPath: oplock.Path(filepath.Join(t.TempDir(), "state.db")), LockWait: 50 * time.Millisecond,
		Sessions: func(context.Context, string) (int, error) { return 4, nil }})
	return r
}

// addReady adds a finished app database.
func (r *rig) addReady(name string) *dbmodel.Database {
	d := &dbmodel.Database{Name: name, Owner: name + "_owner", State: dbmodel.StateReady, SizeBytes: 7_500_000, ConnectionLimit: -1,
		Connections: 7, AppSchemas: true, Logins: []dbmodel.Login{
			{Name: name + "_app", Kind: "app", Managed: true}, {Name: name + "_readonly", Kind: "readonly", Managed: true}}}
	r.pg.databases = append(r.pg.databases, d)
	r.pg.passwords[name+"_app"], r.pg.passwords[name+"_readonly"] = appPassword, readPassword
	return d
}

func (r *rig) app(app, readonly string) func(context.Context, dbmodel.State) (AppCredentials, error) {
	return func(_ context.Context, state dbmodel.State) (AppCredentials, error) {
		r.asked = append(r.asked, state)
		return AppCredentials{AppPasswords: dbmodel.AppPasswords{App: dbmodel.Password(app), Readonly: dbmodel.Password(readonly)}, File: "/root/myapp.json"}, nil
	}
}

// saved gives the passwords in r.file, as the command does for a run that did not
// finish.
func (r *rig) saved() func(context.Context, dbmodel.State) (AppCredentials, error) {
	read := func() AppCredentials {
		return AppCredentials{File: "/root/myapp.json", AppPasswords: dbmodel.AppPasswords{
			App: dbmodel.Password(r.file["myapp_app"]), Readonly: dbmodel.Password(r.file["myapp_readonly"])}}
	}
	return func(context.Context, dbmodel.State) (AppCredentials, error) {
		creds := read()
		creds.Renew = func(logins []string) (AppCredentials, error) {
			r.renewed = append(r.renewed, logins...)
			if r.fileFails != nil {
				return AppCredentials{}, r.fileFails
			}
			for _, login := range logins {
				r.file[login] = fmt.Sprintf("%s-%d-0123456789abcdef", login, len(r.renewed))
			}
			return read(), nil
		}
		return creds, nil
	}
}

func (r *rig) one(password string) func(context.Context, dbmodel.State) (Credential, error) {
	return func(_ context.Context, state dbmodel.State) (Credential, error) {
		r.asked = append(r.asked, state)
		return Credential{Password: dbmodel.Password(password)}, nil
	}
}

func (r *rig) writes() []string { return append(slices.Clone(r.pg.writes), r.pooler.writes...) }
