package dbadmin

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
)

// UpdateRequest changes a database, whoever created it. Fields left at their
// zero value change nothing.
type UpdateRequest struct {
	Database         string
	AddExtensions    []string
	ConnectionLimit  *int // -1 removes the limit
	Pool             *bool
	AppSchemas       *bool
	RepairReadAccess bool
	Owner            string
	// AdoptLogin makes an existing login the database's read-only login.
	AdoptLogin string
	Confirm    string // the database name, for the changes that ask for it
	DryRun     bool
}

func (r UpdateRequest) empty() bool {
	return len(r.AddExtensions) == 0 && r.ConnectionLimit == nil && r.Pool == nil &&
		r.AppSchemas == nil && !r.RepairReadAccess && r.Owner == "" && r.AdoptLogin == ""
}

// check finds what is wrong with the request itself.
func (r UpdateRequest) check() error {
	if err := checkExisting(r.Database); err != nil {
		return err
	}
	if err := checkLimit(r.ConnectionLimit); err != nil {
		return err
	}
	if admin.ReservedRole(r.Owner) {
		return core.NewSafetyError("change the owner", nil, "role %q belongs to Postgres or indiepg", r.Owner)
	}
	if admin.ReservedRole(r.AdoptLogin) {
		return core.NewSafetyError("adopt the login", nil, "role %q belongs to Postgres or indiepg", r.AdoptLogin)
	}
	if r.AppSchemas != nil && !*r.AppSchemas && r.Owner == r.Database+"_app" {
		return core.ValidationError("--app-schemas off does not go with --owner %s: the owner of a database can always create schemas", r.Owner)
	}
	return checkExtensionNames(r.AddExtensions)
}

// Step names of changes that the layers below do not name themselves.
const (
	stepExtension       = "extension"
	stepConnectionLimit = "connection_limit"
	stepPool            = "pool"
	stepAppSchemas      = "app_schemas"
	stepReadAccess      = "read_access"
	stepOwner           = "owner"
	stepReadonlyLogin   = "readonly_login"
	stepPassword        = "password"
)

// Update applies the requested changes in a fixed order. Everything that can be
// refused is refused before the first change; if a later one still fails, the
// answer is CodePartial and running the same request again finishes it.
func (s *Service) Update(ctx context.Context, r UpdateRequest) (Envelope[UpdateData], error) {
	j := &job{command: "db update", action: "update_database", target: r.Database, dryRun: r.DryRun, invalid: r.check()}
	if j.invalid == nil && r.empty() {
		j.invalid = core.ValidationError("nothing to change: give at least one change")
	}
	return run(ctx, s, j, func(ctx context.Context, env *Envelope[UpdateData]) error {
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
		p, err := s.planUpdate(ctx, r, detail)
		if err != nil {
			return err
		}
		env.Warnings, env.Confirm = p.warnings, p.confirm
		if r.DryRun {
			env.Steps = p.planned
		} else {
			if err := p.confirmed(r); err != nil {
				return err
			}
			env.Steps, err = p.apply(ctx)
			env.Warnings = p.warnings
			j.summary = "changed " + strings.Join(doneSteps(env.Steps), ", ")
			if err != nil {
				return err
			}
		}
		view, connection, warnings := s.lookAgain(ctx, detail)
		env.Warnings = append(env.Warnings, warnings...)
		env.Data = &UpdateData{Database: view, Connection: connection, Pool: p.pool}
		return nil
	})
}

// lookAgain reads the database after a change. The change is done by then, so
// not being able to read it is only worth a warning.
func (s *Service) lookAgain(ctx context.Context, before dbmodel.Database) (DatabaseView, Connection, []string) {
	view, connection, err := s.look(ctx, before.Name)
	if err != nil {
		return DatabaseView{Database: normalize(before)}, Connection{Port: s.PGPort},
			[]string{"the current state could not be read: indiepg db show " + before.Name}
	}
	return view, connection, nil
}

// updatePlan is a checked request.
type updatePlan struct {
	changes  []change
	planned  []dbmodel.Step // for a dry run
	warnings []string
	confirm  *Confirm
	pool     *pgbouncer.PoolPreview
	proofs   []pgbouncer.Proof // passwords to try through the pooler, if known
}

// change is one thing to do. apply reports what it did, with an error too.
type change struct {
	name, detail string
	apply        func(ctx context.Context) ([]dbmodel.Step, error)
}

// once adapts a call that reports whether it changed anything.
func once(name, detail string, do func(ctx context.Context) (bool, error)) change {
	return change{name, detail, func(ctx context.Context) ([]dbmodel.Step, error) {
		changed, err := do(ctx)
		if err != nil {
			return nil, err
		}
		return []dbmodel.Step{{Name: name, Detail: detail, Status: doneIf(changed)}}, nil
	}}
}

func doneIf(changed bool) string {
	if changed {
		return statusDone
	}
	return statusUnchanged
}

// planUpdate checks the request against the database and lists the changes. It
// changes nothing.
func (s *Service) planUpdate(ctx context.Context, r UpdateRequest, d dbmodel.Database) (*updatePlan, error) {
	p := &updatePlan{}
	var reasons []string
	add := func(c change, needed bool) {
		p.changes = append(p.changes, c)
		status := statusUnchanged
		if needed {
			status = statusPlanned
		}
		p.planned = append(p.planned, dbmodel.Step{Name: c.name, Detail: c.detail, Status: status})
	}

	for _, name := range unique(r.AddExtensions) {
		installed, err := s.Cluster.CheckExtension(ctx, d.Name, name)
		if err != nil {
			return nil, err
		}
		add(once(stepExtension, name, func(ctx context.Context) (bool, error) {
			return s.Cluster.AddExtension(ctx, d.Name, name)
		}), !installed)
	}
	if r.ConnectionLimit != nil {
		limit, text := *r.ConnectionLimit, "none"
		if limit > 0 {
			text = strconv.Itoa(limit)
			if limit < d.Connections {
				reasons = append(reasons, fmt.Sprintf("%s has %s open, more than the new limit of %d: new ones are refused until enough have closed",
					d.Name, count(d.Connections, "connection"), limit))
			}
		}
		add(once(stepConnectionLimit, text, func(ctx context.Context) (bool, error) {
			return s.Cluster.SetConnectionLimit(ctx, d.Name, limit)
		}), limit != d.ConnectionLimit)
	}
	if r.Pool != nil {
		route, warnings, err := s.route(ctx, d, *r.Pool)
		if err != nil {
			return nil, err
		}
		preview, err := s.Pooler.PreviewRoute(ctx, route)
		if err != nil {
			return nil, err
		}
		if !*r.Pool {
			reasons = append(reasons, fmt.Sprintf("apps that reach %s through port %d lose access", d.Name, preview.Port))
		}
		p.pool, p.warnings = &preview, append(warnings, preview.Warnings...)
		add(s.poolChange(p, route, len(warnings)), preview.Changed)
	}
	if r.AppSchemas != nil {
		on, login := *r.AppSchemas, d.Name+"_app"
		if !hasAppLogin(d, login) {
			return nil, core.NotFoundError("%q has no app login %q", d.Name, login)
		}
		if !on {
			reasons = append(reasons, fmt.Sprintf("%s can no longer create schemas, which its migrations may need", login))
		}
		add(once(stepAppSchemas, onOff(on), func(ctx context.Context) (bool, error) {
			return s.Cluster.SetAppSchemas(ctx, d.Name, login, on)
		}), d.AppSchemas != on)
	}
	if r.AdoptLogin != "" {
		planned, err := s.Cluster.AdoptReadonly(ctx, d.Name, r.AdoptLogin, true)
		if err != nil {
			return nil, err
		}
		needed := planned.Status == statusPlanned
		if needed {
			reasons = append(reasons, fmt.Sprintf("whoever has the password of %s can then read everything in %s; its comment is replaced",
				r.AdoptLogin, d.Name))
		}
		p.changes = append(p.changes, change{stepReadonlyLogin, r.AdoptLogin, func(ctx context.Context) ([]dbmodel.Step, error) {
			step, err := s.Cluster.AdoptReadonly(ctx, d.Name, r.AdoptLogin, false)
			if err != nil {
				return nil, err
			}
			return []dbmodel.Step{step}, nil
		}})
		p.planned = append(p.planned, planned)
	}
	if r.RepairReadAccess {
		if err := s.planRepair(ctx, p, d.Name, r.DryRun); err != nil {
			return nil, err
		}
	}
	if r.Owner != "" {
		role, err := s.Cluster.InspectLogin(ctx, r.Owner)
		if err != nil {
			return nil, err
		}
		if !role.Exists {
			return nil, core.NotFoundError("role %q does not exist", r.Owner)
		}
		reasons = append(reasons, fmt.Sprintf("%s and everything in it that belongs to the superuser is handed to %s", d.Name, r.Owner))
		add(once(stepOwner, r.Owner, func(ctx context.Context) (bool, error) {
			return s.Cluster.SetDatabaseOwner(ctx, d.Name, r.Owner)
		}), true) // objects may be left to hand over even if the owner is right
	}
	if len(reasons) > 0 {
		p.confirm = &Confirm{Value: d.Name, Reason: strings.Join(reasons, "; ")}
	}
	return p, nil
}

// poolChange applies a route. It always runs, because an earlier run may have
// written the files without getting the pooler to load them. The first own
// warnings of the plan stay; the others are repeated by the pooler.
func (s *Service) poolChange(p *updatePlan, route pgbouncer.RouteParams, own int) change {
	return once(stepPool, onOff(route.On), func(ctx context.Context) (bool, error) {
		route.Proofs = p.proofs
		result, err := s.Pooler.ApplyRoute(ctx, route)
		if err != nil {
			return false, err
		}
		p.pool, p.warnings = &result, append(p.warnings[:own:own], result.Warnings...)
		return result.Changed, nil
	})
}

func (s *Service) planRepair(ctx context.Context, p *updatePlan, database string, dryRun bool) error {
	if dryRun {
		steps, _, err := s.Cluster.RepairReadAccess(ctx, database, true)
		p.planned = append(p.planned, steps...)
		return err
	}
	p.changes = append(p.changes, change{stepReadAccess, database, func(ctx context.Context) ([]dbmodel.Step, error) {
		steps, coverage, err := s.Cluster.RepairReadAccess(ctx, database, false)
		if err == nil {
			p.warnings = append(p.warnings, readWarnings(database, coverage, false)...)
		}
		return steps, err
	}})
	return nil
}

func (p *updatePlan) confirmed(r UpdateRequest) error {
	if p.confirm == nil || r.Confirm == p.confirm.Value {
		return nil
	}
	return needsConfirm("change the database", p.confirm)
}

func needsConfirm(what string, c *Confirm) error {
	e := core.NewSafetyError(what, []string{"confirm=" + c.Value}, "to %s, confirm it with %q: %s", what, c.Value, c.Reason)
	e.Expected = c.Value
	e.Err = e.Err.WithHint("nothing was changed; confirm with " + c.Value)
	return e
}

// apply runs the changes and stops at the first that fails.
func (p *updatePlan) apply(ctx context.Context) ([]dbmodel.Step, error) {
	var steps []dbmodel.Step
	for i, c := range p.changes {
		did, err := c.apply(ctx)
		steps = append(steps, did...)
		if err == nil {
			continue
		}
		steps = withFailure(steps, c.name, c.detail)
		for _, rest := range p.changes[i+1:] {
			steps = append(steps, dbmodel.Step{Name: rest.name, Detail: rest.detail, Status: statusSkipped})
		}
		if done := doneSteps(steps); len(done) > 0 {
			err = partial(err, "%s failed after %s", c.name, strings.Join(done, ", "))
		}
		return steps, err
	}
	return steps, nil
}

// route decides which logins come with a database into the pooler, or leave it.
func (s *Service) route(ctx context.Context, d dbmodel.Database, on bool) (pgbouncer.RouteParams, []string, error) {
	r := pgbouncer.RouteParams{Database: d.Name, On: on}
	if on {
		r.Logins = poolLogins(d)
		if len(r.Logins) == 0 {
			e := core.NewSafetyError("pool the database", nil,
				"%q has no login that indiepg created, nor %s_app or %s_readonly", d.Name, d.Name, d.Name)
			e.Err = e.Err.WithHint("choose its logins on the Pooler page of the panel")
			return r, nil, e
		}
		return r, nil, nil
	}

	pooler, err := s.Pooler.Status(ctx)
	if err != nil {
		return r, nil, err
	}
	all, err := s.Cluster.ListDatabaseDetails(ctx)
	if err != nil {
		return r, nil, err
	}
	// A login may use another database without being listed there: as a member of a
	// group, or because it lets everybody in.
	var candidates, others []string
	for _, l := range d.Logins {
		if l.Managed && pooler.Accepts(l.Name) {
			candidates = append(candidates, l.Name)
		}
	}
	// By the names the pooler uses. The list from Postgres leaves some databases out,
	// and has a database that is being renamed under a name the pooler does not know.
	if pooler.EveryDatabase {
		for _, other := range all {
			others = append(others, other.Name)
		}
	} else {
		others = slices.Clone(pooler.Databases)
	}
	others = slices.DeleteFunc(others, func(name string) bool { return name == d.Name })
	elsewhere, unknown, err := s.Cluster.MayConnect(ctx, candidates, others)
	if err != nil {
		return r, nil, err
	}
	var kept, maybe []string
	for _, l := range d.Logins {
		shared := slices.ContainsFunc(all, func(other dbmodel.Database) bool {
			return other.Name != d.Name && pooler.Pooled(other.Name) && hasLogin(other, l.Name)
		})
		switch {
		case !pooler.Accepts(l.Name) || shared:
		case l.Managed && (len(unknown) > 0 || slices.Contains(elsewhere, l.Name)):
			maybe = append(maybe, l.Name)
		case l.Managed:
			r.Logins = append(r.Logins, l.Name)
		default:
			kept = append(kept, l.Name)
		}
	}
	var warnings []string
	if len(maybe) > 0 && len(unknown) > 0 {
		warnings = append(warnings, fmt.Sprintf("the pooler still accepts %s: it also routes %s, and there is no database %s now, so it is not known who needs it (it may be being renamed); remove them on the Pooler page of the panel if nothing needs them",
			strings.Join(maybe, ", "), quoted(unknown), quoted(unknown)))
	} else if len(maybe) > 0 {
		warnings = append(warnings, fmt.Sprintf("the pooler still accepts %s, which may connect to another pooled database; remove it on the Pooler page of the panel if nothing needs it",
			strings.Join(maybe, ", ")))
	}
	if len(kept) > 0 {
		warnings = append(warnings, fmt.Sprintf("the pooler still accepts %s, which indiepg did not create; remove it on the Pooler page of the panel if nothing needs it",
			strings.Join(kept, ", ")))
	}
	return r, warnings, nil
}

func quoted(names []string) string {
	q := make([]string, len(names))
	for i, name := range names {
		q[i] = strconv.Quote(name)
	}
	return strings.Join(q, ", ")
}

// poolLogins returns the logins that indiepg made for the database: the marked
// ones, and those from before there were markers, which have the usual names. A
// reader added later must not push the app's own login out.
func poolLogins(d dbmodel.Database) []string {
	var logins []string
	for _, l := range d.Logins {
		if l.Managed || l.Kind == admin.LoginApp || l.Kind == admin.LoginReadonly {
			logins = append(logins, l.Name)
		}
	}
	return logins
}

func hasAppLogin(d dbmodel.Database, name string) bool {
	return slices.ContainsFunc(d.Logins, func(l dbmodel.Login) bool { return l.Name == name && l.Kind == admin.LoginApp })
}

func hasLogin(d dbmodel.Database, name string) bool {
	return slices.ContainsFunc(d.Logins, func(l dbmodel.Login) bool { return l.Name == name })
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
