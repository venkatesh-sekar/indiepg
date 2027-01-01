package dbadmin

import (
	"context"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
)

// AppCredentials are the passwords of a new app and the file that keeps them, if
// any.
type AppCredentials struct {
	dbmodel.AppPasswords
	File string
	// Renew is set if a run that did not finish left these passwords in File. A login
	// that has its password already may be in use with it and keeps it: File is its
	// only copy. For the logins named here, Renew saves new passwords in File, and
	// returns all.
	Renew func(logins []string) (AppCredentials, error)
}

// CreateRequest asks for a database with its three roles: NAME_owner, NAME_app
// and NAME_readonly.
type CreateRequest struct {
	Database        string
	Pool            bool
	Extensions      []string
	ConnectionLimit *int
	// AppSchemas says whether the app may create schemas. Nil means yes for a new
	// database, and leaves a finished one as it is.
	AppSchemas *bool
	Confirm    string // only a finished database can ask for it, see Update
	DryRun     bool
	// Passwords is asked once everything has been checked, right before the first
	// change, and never in a dry run. state is what exists by then.
	Passwords func(ctx context.Context, state dbmodel.State) (AppCredentials, error)
}

func (r CreateRequest) check() error {
	if err := checkNewName("database", r.Database, maxDatabaseName); err != nil {
		return err
	}
	if err := checkLimit(r.ConnectionLimit); err != nil {
		return err
	}
	return checkExtensionNames(r.Extensions)
}

func (r CreateRequest) spec() dbmodel.AppSpec {
	return dbmodel.AppSpec{
		Database: r.Database, Owner: r.Database + "_owner", App: r.Database + "_app", Readonly: r.Database + "_readonly",
		AppSchemas:      r.AppSchemas == nil || *r.AppSchemas,
		ConnectionLimit: r.ConnectionLimit,
		Extensions:      unique(r.Extensions),
	}
}

// Create makes a database for an app, finishes one that an earlier run left half
// done, or applies what was asked for explicitly to a finished one.
func (s *Service) Create(ctx context.Context, r CreateRequest) (Envelope[CreateData], error) {
	c := &creation{s: s, r: r, spec: r.spec()}
	c.j = &job{command: "db create", action: "create_new_app", target: r.Database, dryRun: r.DryRun, invalid: r.check()}
	c.j.onBusy = func(ctx context.Context, err error) error {
		if status, lookErr := s.Cluster.InspectApp(ctx, c.spec, nil); lookErr == nil && status.State == dbmodel.StatePartial {
			return inProgress(r.Database)
		}
		return err
	}
	return run(ctx, s, c.j, func(ctx context.Context, env *Envelope[CreateData]) error {
		if err := s.checkImports(ctx, r.Database); err != nil {
			return err
		}
		status, err := s.Cluster.InspectApp(ctx, c.spec, nil)
		if err != nil {
			return err
		}
		switch status.State {
		case dbmodel.StateForeign:
			return foreign(r.Database, status.Foreign)
		case dbmodel.StateReady:
			return c.onReady(ctx, env)
		}
		return c.build(ctx, env, status)
	})
}

type creation struct {
	s    *Service
	r    CreateRequest
	spec dbmodel.AppSpec
	j    *job
}

func foreign(database string, names []string) error {
	return core.ConflictError("cannot create %q: already present and not created by this command: %s", database, strings.Join(names, ", ")).
		WithHint("drop what is listed or choose another name")
}

// passwords asks for the passwords and checks them.
func (c *creation) passwords(ctx context.Context, state dbmodel.State) (AppCredentials, error) {
	creds, err := c.r.Passwords(ctx, state)
	if err == nil && creds.Renew != nil {
		var renew []string
		if renew, err = c.s.withoutTheirs(ctx, c.proofs(creds)); err == nil && len(renew) > 0 {
			creds, err = creds.Renew(renew)
		}
	}
	if err != nil {
		return creds, err
	}
	if err := c.j.checkPassword("app", creds.App); err != nil {
		return creds, err
	}
	return creds, c.j.checkPassword("readonly", creds.Readonly)
}

func (c *creation) proofs(creds AppCredentials) []pgbouncer.Proof {
	in := []string{c.spec.Database}
	return []pgbouncer.Proof{
		{Login: c.spec.App, Password: creds.App, Databases: in},
		{Login: c.spec.Readonly, Password: creds.Readonly, Databases: in},
	}
}

// build creates the database or finishes it.
func (c *creation) build(ctx context.Context, env *Envelope[CreateData], status dbmodel.AppStatus) error {
	s := c.s
	for _, name := range c.spec.Extensions {
		if _, err := s.Cluster.CheckExtension(ctx, c.spec.Database, name); err != nil {
			return err
		}
	}
	pooler, err := s.Pooler.Status(ctx)
	if err != nil {
		return err
	}
	data := &CreateData{Database: c.outline(status.State), Connection: s.connection(pooler, c.spec.Database)}
	route := pgbouncer.RouteParams{Database: c.spec.Database, On: true, Logins: []string{c.spec.App, c.spec.Readonly}, Pending: true}
	if c.r.Pool {
		preview, err := s.Pooler.PreviewRoute(ctx, route)
		if err != nil {
			return err
		}
		data.Pool, env.Warnings = &preview, preview.Warnings
	}
	if c.r.DryRun {
		for _, name := range status.Missing {
			env.Steps = append(env.Steps, dbmodel.Step{Name: name, Status: statusPlanned})
		}
		if c.r.Pool {
			env.Steps = append(env.Steps, dbmodel.Step{Name: stepPool, Detail: "on", Status: statusPlanned})
		}
		env.Data = data
		return nil
	}

	creds, err := c.passwords(ctx, status.State)
	if err != nil {
		return err
	}
	data.CredentialsFile = optional(creds.File)
	env.Data = data // from here on the file matters, also after a failure

	env.Steps, err = s.Cluster.EnsureApp(ctx, c.spec, creds.AppPasswords)
	if err != nil {
		return c.explain(ctx, env, err)
	}
	c.j.summary = "created the database and its logins"
	data.Database.State = dbmodel.StateReady

	if err := c.pool(ctx, env, route, pooler, creds); err != nil {
		env.Steps = withFailure(env.Steps, stepPool, "")
		return partial(err, "database %q is ready, but the pooler was not brought up to date", c.spec.Database)
	}
	view, connection, warnings := s.lookAgain(ctx, data.Database.Database)
	data.Database, data.Connection = view, connection
	env.Warnings = append(env.Warnings, warnings...)
	return nil
}

// outline describes the database before it exists.
func (c *creation) outline(state dbmodel.State) DatabaseView {
	d := dbmodel.Database{Name: c.spec.Database, Owner: c.spec.Owner, State: state, ConnectionLimit: -1,
		AppSchemas: c.spec.AppSchemas, Extensions: c.spec.Extensions,
		Logins: []dbmodel.Login{
			{Name: c.spec.App, Kind: "app", Managed: true},
			{Name: c.spec.Readonly, Kind: "readonly", Managed: true},
		}}
	if c.spec.ConnectionLimit != nil {
		d.ConnectionLimit = *c.spec.ConnectionLimit
	}
	return DatabaseView{Database: normalize(d)}
}

// pool routes the new database if asked to. Otherwise the pooler only needs a
// look when it already knows one of the logins, whose password is new now.
func (c *creation) pool(ctx context.Context, env *Envelope[CreateData], route pgbouncer.RouteParams, before pgbouncer.RouteStatus, creds AppCredentials) error {
	if c.r.Pool {
		route.Pending, route.Proofs = false, c.proofs(creds)
		result, err := c.s.Pooler.ApplyRoute(ctx, route)
		if err != nil {
			return err
		}
		env.Data.Pool, env.Warnings = &result, result.Warnings
		env.Steps = append(env.Steps, dbmodel.Step{Name: stepPool, Detail: "on", Status: doneIf(result.Changed)})
		return nil
	}
	if !before.Enabled || !before.Accepts(c.spec.App) && !before.Accepts(c.spec.Readonly) {
		return nil
	}
	changed, err := c.s.Pooler.Reapply(ctx)
	if err == nil {
		env.Steps = append(env.Steps, dbmodel.Step{Name: stepPool, Detail: "passwords", Status: doneIf(changed)})
	}
	return err
}

// explain decides what a failed EnsureApp means: nothing was created, or a part
// of it was. If that cannot be found out either, the careful answer is a part,
// because the passwords must then be kept.
func (c *creation) explain(ctx context.Context, env *Envelope[CreateData], err error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	now, lookErr := c.s.Cluster.InspectApp(ctx, c.spec, nil)
	if lookErr == nil && now.State != dbmodel.StatePartial && len(doneSteps(env.Steps)) == 0 {
		return err
	}
	if lookErr == nil {
		env.Data.Database.State = now.State
	}
	return partial(err, "database %q is not finished", c.spec.Database)
}

// onReady handles a finished database: the passwords must be the ones it has,
// and only what the request names is changed, by the rules of Update.
func (c *creation) onReady(ctx context.Context, env *Envelope[CreateData]) error {
	s, r := c.s, c.r
	detail, err := s.Cluster.DatabaseDetail(ctx, r.Database)
	if err != nil {
		return err
	}
	update := UpdateRequest{Database: r.Database, AddExtensions: r.Extensions, ConnectionLimit: r.ConnectionLimit,
		AppSchemas: r.AppSchemas, Confirm: r.Confirm, DryRun: r.DryRun}
	if r.Pool {
		update.Pool = &r.Pool
	}
	p, err := s.planUpdate(ctx, update, detail)
	if err != nil {
		return err
	}
	env.Warnings, env.Confirm = p.warnings, p.confirm

	var file *string
	if r.DryRun {
		env.Steps = p.planned
		env.Warnings = append(env.Warnings, "the database exists already; whether the passwords are its own was not checked")
	} else {
		if err := p.confirmed(update); err != nil {
			return err
		}
		creds, err := c.passwords(ctx, dbmodel.StateReady)
		if err != nil {
			return err
		}
		status, err := s.Cluster.InspectApp(ctx, c.spec, &creds.AppPasswords)
		if err != nil {
			return err
		}
		if len(status.Mismatch) > 0 {
			return core.ConflictError("%q exists already with a different password for %s", r.Database, strings.Join(status.Mismatch, ", ")).
				WithHint("nothing was changed; use indiepg db rotate-password to change a password")
		}
		file = optional(creds.File)
		// The file matters also after a failure.
		env.Data = &CreateData{Database: DatabaseView{Database: normalize(detail)}, Connection: Connection{Port: s.PGPort}, CredentialsFile: file}
		p.proofs = c.proofs(creds)
		env.Steps, err = p.apply(ctx)
		env.Warnings = p.warnings
		if err == nil && !r.Pool {
			// The run that made the logins may have stopped before it came to the pooler.
			pooler, lookErr := s.Pooler.Status(ctx)
			if err = lookErr; err == nil {
				err = c.pool(ctx, env, pgbouncer.RouteParams{}, pooler, creds)
			}
			if err != nil {
				env.Steps = withFailure(env.Steps, stepPool, "")
				err = partial(err, "database %q is ready, but the pooler was not brought up to date", r.Database)
			}
		}
		c.j.summary = "database exists already; changed " + strings.Join(doneSteps(env.Steps), ", ")
		if err != nil {
			return err
		}
	}
	view, connection, warnings := s.lookAgain(ctx, detail)
	env.Warnings = append(env.Warnings, warnings...)
	env.Data = &CreateData{Database: view, Connection: connection, Pool: p.pool, CredentialsFile: file}
	return nil
}
