package dbadmin

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
)

// Credential is the password of one login and the file that keeps it, if any.
type Credential struct {
	Password dbmodel.Password
	File     string
	Renew    func() (Credential, error) // as in AppCredentials
}

// ReadonlyRequest asks for a login that can read a whole database.
type ReadonlyRequest struct {
	Database string
	Login    string // empty means NAME_readonly
	DryRun   bool
	// Password is asked once everything has been checked, right before the first
	// change, and never in a dry run. state says whether the login exists.
	Password func(ctx context.Context, state dbmodel.State) (Credential, error)
}

// AddReadonly creates a read-only login. If indiepg created it before, with the
// same password, it gets the read grants it may lack by now.
func (s *Service) AddReadonly(ctx context.Context, r ReadonlyRequest) (Envelope[ReadonlyData], error) {
	if r.Login == "" && r.Database != "" {
		r.Login = r.Database + "_readonly"
	}
	j := &job{command: "db add-readonly", action: "create_readonly_user", target: r.Login, changes: r.Database, dryRun: r.DryRun,
		invalid: checkExisting(r.Database)}
	if j.invalid == nil && (r.Login == r.Database+"_app" || r.Login == r.Database+"_owner") {
		j.invalid = core.ValidationError("login name %q is the name of the app's own role", r.Login)
	}
	if j.invalid == nil {
		j.invalid = checkNewName("login", r.Login, 63)
	}
	return run(ctx, s, j, func(ctx context.Context, env *Envelope[ReadonlyData]) error {
		if err := s.checkImports(ctx, r.Database); err != nil {
			return err
		}
		detail, err := s.Cluster.DatabaseDetail(ctx, r.Database)
		if err != nil {
			return err
		}
		if detail.State == dbmodel.StatePartial {
			return inProgress(r.Database)
		}
		state, _, err := s.Cluster.InspectReadonly(ctx, r.Database, r.Login, nil)
		if err != nil {
			return err
		}
		if state == dbmodel.StateForeign {
			return core.ConflictError("role %q exists already and was not created to read %q", r.Login, r.Database).
				WithHint("choose another login name, or let this one read the database too: indiepg db update " + r.Database + " --adopt-login " + r.Login)
		}
		pooler, err := s.Pooler.Status(ctx)
		if err != nil {
			return err
		}
		data := &ReadonlyData{Database: r.Database, Login: r.Login, Pooled: pooler.Pooled(r.Database) && pooler.Accepts(r.Login)}
		if pooler.Pooled(r.Database) && !data.Pooled {
			how := fmt.Sprintf("indiepg db update %s --pool on", r.Database)
			if pooler.EveryDatabase {
				how = "add it on the panel's Pooler page"
			}
			env.Warnings = append(env.Warnings, fmt.Sprintf("%s cannot use the pooler yet: %s", r.Login, how))
		}

		exists := state == dbmodel.StateReady
		if r.DryRun {
			env.Data = data
			if !exists {
				env.Steps = []dbmodel.Step{{Name: stepReadonlyLogin, Detail: r.Login, Status: statusPlanned}}
				if pooler.Accepts(r.Login) {
					env.Steps = append(env.Steps, dbmodel.Step{Name: stepPool, Detail: "password", Status: statusPlanned})
				}
				return nil
			}
			env.Warnings = append(env.Warnings, "the login exists already; whether the password is its own was not checked")
			env.Steps, _, err = s.Cluster.RepairReadAccess(ctx, r.Database, true, r.Login)
			return err
		}

		cred, err := r.Password(ctx, state)
		if err == nil && cred.Renew != nil {
			var renew []string
			if renew, err = s.withoutTheirs(ctx, []pgbouncer.Proof{{Login: r.Login, Password: cred.Password}}); err == nil && len(renew) > 0 {
				cred, err = cred.Renew()
			}
		}
		if err != nil {
			return err
		}
		if err := j.checkPassword("readonly", cred.Password); err != nil {
			return err
		}
		data.CredentialsFile = optional(cred.File)
		// A pooler that knew a login of this name still has its old password.
		pool := func() error {
			if !pooler.Accepts(r.Login) {
				return nil
			}
			var proofs []pgbouncer.Proof
			if data.Pooled {
				proofs = []pgbouncer.Proof{{Login: r.Login, Password: cred.Password, Databases: []string{r.Database}}}
			}
			changed, err := s.Pooler.Reapply(context.WithoutCancel(ctx), proofs...)
			if err != nil {
				env.Steps = withFailure(env.Steps, stepPool, "password")
				return partial(err, "login %q is ready in Postgres, but the pooler was not brought up to date", r.Login)
			}
			env.Steps = append(env.Steps, dbmodel.Step{Name: stepPool, Detail: "password", Status: doneIf(changed)})
			return nil
		}
		if !exists {
			env.Data = data
			j.summary = "created a read-only login for " + r.Database
			env.Steps, err = s.Cluster.EnsureReadonly(ctx, r.Database, r.Login, cred.Password)
			if err != nil {
				return err
			}
			data.Usable = true
			if err := pool(); err != nil {
				return err
			}
			// The login works; what is left is to say where it can do more than read.
			detail, err := s.Cluster.DatabaseDetail(ctx, r.Database)
			if err != nil {
				env.Warnings = append(env.Warnings, "could not check which functions "+r.Login+" may call: "+err.Error())
				return nil
			}
			for _, c := range detail.ReadAccess {
				if c.Login == r.Login {
					env.Warnings = append(env.Warnings, readWarnings(r.Database, []dbmodel.ReadCoverage{c}, false)...)
				}
			}
			return nil
		}
		_, matches, err := s.Cluster.InspectReadonly(ctx, r.Database, r.Login, &cred.Password)
		if err != nil {
			return err
		}
		if !matches {
			return core.ConflictError("login %q exists already with a different password", r.Login).
				WithHint("nothing was changed; use indiepg db rotate-password to change it")
		}
		env.Data = data
		j.summary = "read-only login exists already; checked its grants in " + r.Database
		steps, coverage, err := s.Cluster.RepairReadAccess(ctx, r.Database, false, r.Login)
		env.Steps = steps
		env.Warnings = append(env.Warnings, readWarnings(r.Database, coverage, false)...)
		if err != nil && len(doneSteps(steps)) > 0 {
			return partial(err, "not every read grant could be added")
		}
		if err != nil {
			return err
		}
		return pool()
	})
}

// RotateRequest asks for a new password for a login.
type RotateRequest struct {
	Login   string
	Confirm string // the login name
	DryRun  bool
	// AnyName leaves it to the cluster to refuse indiepg's own roles and those of
	// Postgres, as the panel always did.
	AnyName bool
	// Found, if set, is told about the login before Password is asked: a password
	// that was made for an earlier login of that name, or to replace an earlier
	// password, is not for it.
	Found func(dbmodel.Login)
	// Password is asked once everything has been checked, right before the first
	// change, and never in a dry run.
	Password func(ctx context.Context, state dbmodel.State) (Credential, error)
}

// Rotate gives a login a new password, in Postgres and in the pooler. Once
// Postgres has it there is no way back: every later failure is CodePartial, and
// the same request with the same password finishes the job.
func (s *Service) Rotate(ctx context.Context, r RotateRequest) (Envelope[RotateData], error) {
	j := &job{command: "db rotate-password", action: "rotate_password", target: r.Login, dryRun: r.DryRun}
	switch {
	case r.Login == "":
		j.invalid = core.ValidationError("a login name is required")
	case admin.ReservedRole(r.Login) && !r.AnyName:
		j.invalid = core.NewSafetyError("change the password", nil, "role %q belongs to Postgres or indiepg", r.Login)
	}
	return run(ctx, s, j, func(ctx context.Context, env *Envelope[RotateData]) error {
		login, err := s.Cluster.InspectLogin(ctx, r.Login)
		if err != nil {
			return err
		}
		if !login.Exists {
			return core.NotFoundError("login %q does not exist", r.Login)
		}
		if login.Refused != "" {
			return core.NewSafetyError("change the password", nil, "the password of %q may not be changed here: %s", r.Login, login.Refused)
		}
		own, reachable, err := s.databasesOf(ctx, r.Login)
		if err != nil {
			return err
		}
		if err := s.checkImports(ctx, names(own)...); err != nil {
			return err
		}
		for _, d := range own {
			if d.State == dbmodel.StatePartial {
				return inProgress(d.Name)
			}
		}
		pooler, err := s.Pooler.Status(ctx)
		if err != nil {
			return err
		}
		if pooler.Enabled && slices.Contains(pooler.Unsaved, r.Login) {
			// Its settings do not name the login, so it would keep the old password.
			hint := "nothing was changed; save the settings on the panel's Pooler page"
			if len(own) > 0 {
				hint = "nothing was changed; finish it first: indiepg db update " + own[0].Name + " --pool on"
			}
			return core.ConflictError("an interrupted change of the pooler left %q half set up", r.Login).WithHint(hint)
		}
		data := &RotateData{Login: r.Login, Pooled: pooler.Enabled && pooler.Accepts(r.Login), Databases: list(names(own))}
		env.Confirm = &Confirm{Value: r.Login, Reason: "whatever uses " + r.Login + " needs the new password for new connections"}
		if data.Pooled {
			env.Confirm.Reason += fmt.Sprintf("; it is pooled, so open connections on port %d may drop and new ones may be refused for a short time", pooler.Port)
			if env.Warnings, err = s.Pooler.PreviewReapply(ctx, r.Login); err != nil {
				return err
			}
		}
		if s.Sessions != nil {
			if n, err := s.Sessions(ctx, r.Login); err == nil {
				data.Sessions = &n
			} else {
				env.Warnings = append(env.Warnings, "the open connections could not be counted")
			}
		}
		if r.DryRun {
			env.Data = data
			env.Steps = []dbmodel.Step{{Name: stepPassword, Detail: r.Login, Status: statusPlanned}}
			if data.Pooled {
				env.Steps = append(env.Steps, dbmodel.Step{Name: stepPool, Detail: "password", Status: statusPlanned})
			}
			return nil
		}
		if r.Confirm != r.Login {
			return needsConfirm("change the password", env.Confirm)
		}

		if r.Found != nil {
			r.Found(login)
		}
		cred, err := r.Password(ctx, dbmodel.StateReady)
		if err != nil {
			return err
		}
		if err := j.checkPassword("password", cred.Password); err != nil {
			return err
		}
		data.CredentialsFile = optional(cred.File)
		env.Data = data
		j.summary = "changed the password"
		changed, err := s.Cluster.SetLoginPassword(ctx, r.Login, cred.Password)
		if err != nil {
			// The answer can be lost after the change was made. Only Postgres knows.
			has, lookErr := s.hasPassword(ctx, r.Login, cred.Password)
			if lookErr != nil || !has {
				env.Steps = withFailure(nil, stepPassword, r.Login)
			}
			if lookErr != nil {
				return partial(err, "it is not known whether %q has the new password: it may be the new one already", r.Login)
			}
			if !has {
				return err
			}
			changed = true
		}
		env.Steps = []dbmodel.Step{{Name: stepPassword, Detail: r.Login, Status: doneIf(changed)}}
		if !data.Pooled {
			return nil
		}

		// Postgres has the new password, so the pooler gets it even if the caller
		// has gone away: until then it refuses new connections.
		var proofs []pgbouncer.Proof
		if in := proofDatabases(pooler, own, reachable); len(in) > 0 {
			proofs = []pgbouncer.Proof{{Login: r.Login, Password: cred.Password, Databases: in}}
		} else {
			env.Warnings = append(env.Warnings, fmt.Sprintf("the new password was not tried through the pooler: %s has no pooled database", r.Login))
		}
		reloaded, err := s.Pooler.Reapply(context.WithoutCancel(ctx), proofs...)
		if err != nil {
			env.Steps = withFailure(env.Steps, stepPool, "password")
			return partial(err, "Postgres has the new password of %q, but the pooler was not brought up to date", r.Login)
		}
		env.Steps = append(env.Steps, dbmodel.Step{Name: stepPool, Detail: "password", Status: doneIf(reloaded)})
		return nil
	})
}

// hasPassword asks for the password a login has, also when ctx has ended.
func (s *Service) hasPassword(ctx context.Context, login string, pw dbmodel.Password) (bool, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return s.Cluster.HasPassword(ctx, login, pw)
}

// databasesOf returns the databases a login belongs to, and those it merely may
// connect to. A login that belongs to none belongs to all it may connect to.
func (s *Service) databasesOf(ctx context.Context, login string) (own, reachable []dbmodel.Database, err error) {
	all, err := s.Cluster.ListDatabaseDetails(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, d := range all {
		for _, l := range d.Logins {
			switch {
			case l.Name != login:
			case l.Kind == "other":
				reachable = append(reachable, d)
			default:
				own = append(own, d)
			}
		}
	}
	if len(own) == 0 {
		own = reachable
	}
	return own, reachable, nil
}

// proofDatabases picks where a login can be tried through the pooler. Each
// database has its own connections there, so all the login belongs to are tried.
func proofDatabases(p pgbouncer.RouteStatus, own, reachable []dbmodel.Database) []string {
	for _, candidates := range [][]dbmodel.Database{own, reachable} {
		var in []string
		for _, d := range candidates {
			if p.Pooled(d.Name) {
				in = append(in, d.Name)
			}
		}
		if len(in) > 0 {
			return in
		}
	}
	return nil
}

func names(databases []dbmodel.Database) []string {
	var out []string
	for _, d := range databases {
		out = append(out, d.Name)
	}
	return out
}

// withoutTheirs returns the logins that do not have the password in their proof.
func (s *Service) withoutTheirs(ctx context.Context, proofs []pgbouncer.Proof) ([]string, error) {
	var without []string
	for _, p := range proofs {
		has, err := s.Cluster.HasPassword(ctx, p.Login, p.Password)
		if err != nil {
			return nil, err
		}
		if !has {
			without = append(without, p.Login)
		}
	}
	return without, nil
}
