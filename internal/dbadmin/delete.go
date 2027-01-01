package dbadmin

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
)

// DeletePlan is what a deletion would do, to be shown before it is confirmed.
type DeletePlan struct {
	dbmodel.Deletion
	// Pooled is set if PgBouncer has an entry for the database, which goes with it.
	// Its connections count like any other: it keeps some open even when no app
	// uses them.
	Pooled bool `json:"pooled"`
}

// DeleteRequest repeats what the plan showed and what was agreed to.
type DeleteRequest struct {
	Database string
	Confirm  string // the name, typed
	// OID is the object id of the database that was shown, 0 if it was gone
	// already. A request without it (from a page of an older version) is refused:
	// the name alone does not tell which database was shown.
	OID *uint32
	// EndConnections are the logins whose connections may be ended. A connected
	// login that is not listed stops the deletion.
	EndConnections []string
	// DeleteLogins are the logins to delete. One that is not listed stays.
	DeleteLogins []string
}

// DeleteData is the outcome.
type DeleteData struct {
	LoginsDeleted []string
	LoginsKept    []dbmodel.KeptLogin
}

// PlanDelete says what Delete would do.
func (s *Service) PlanDelete(ctx context.Context, database string) (DeletePlan, error) {
	plan, _, err := s.planDelete(ctx, database)
	return plan, err
}

func (s *Service) planDelete(ctx context.Context, database string) (DeletePlan, pgbouncer.RouteStatus, error) {
	d, err := s.Cluster.PlanDeletion(ctx, database)
	if err != nil {
		return DeletePlan{}, pgbouncer.RouteStatus{}, err
	}
	made, err := s.Store.ListImportObjects(ctx)
	if err != nil {
		return DeletePlan{}, pgbouncer.RouteStatus{}, err
	}
	if migrate.Temporary(migrate.MadeObjects(made), database, d.OID) {
		return DeletePlan{}, pgbouncer.RouteStatus{}, core.ValidationError("database %q belongs to an import, which may still need it; it was not deleted", database).
			WithHint(admin.KeptForImport)
	}
	status, err := s.Pooler.Status(ctx)
	if err != nil {
		return DeletePlan{}, pgbouncer.RouteStatus{}, err
	}
	d.Connections, d.DeleteLogins, d.KeepLogins = list(d.Connections), list(d.DeleteLogins), list(d.KeepLogins)
	plan := DeletePlan{Deletion: d, Pooled: status.Enabled && slices.Contains(status.Databases, database)}
	if !plan.Exists && !plan.Pooled && len(plan.DeleteLogins) == 0 {
		return plan, status, core.NotFoundError("there is no database %q", database)
	}
	return plan, status, nil
}

// Delete drops a database, takes its entry out of the pooler and removes the
// logins that were made for it, in this order: until the database is gone, an app
// that uses it keeps its login and its way through the pooler, so a deletion that
// fails takes nothing from it. Everything that could stop the later steps is
// checked first. What an interrupted run left is finished by the next one.
func (s *Service) Delete(ctx context.Context, r DeleteRequest) (Envelope[DeleteData], error) {
	j := &job{command: "db delete", action: "drop_database", target: r.Database, summary: "database dropped"}
	if serr := core.RequireConfirmation("drop database", r.Database, r.Confirm); serr != nil {
		j.invalid = serr
	} else if r.OID == nil {
		j.invalid = core.ValidationError("nothing was deleted: the request does not say which database %q was shown; reload the page, then delete it again", r.Database)
	} else {
		// Answered before anything waits for an import. It is asked again below, under the lock.
		j.invalid = s.checkImports(ctx, r.Database)
	}
	return run(ctx, s, j, func(ctx context.Context, env *Envelope[DeleteData]) error {
		if err := s.checkImports(ctx, r.Database); err != nil {
			return err
		}
		plan, status, err := s.planDelete(ctx, r.Database)
		if err != nil {
			return err
		}
		if err := r.agrees(plan); err != nil {
			return err
		}
		// A login that an earlier run removed already is no longer in the plan.
		r.DeleteLogins = slices.DeleteFunc(slices.Clone(r.DeleteLogins), func(login string) bool { return !slices.Contains(plan.DeleteLogins, login) })
		data := &DeleteData{LoginsKept: plan.KeepLogins}
		for _, login := range plan.DeleteLogins {
			if !slices.Contains(r.DeleteLogins, login) {
				data.LoginsKept = append(data.LoginsKept, dbmodel.KeptLogin{Name: login, Reason: "was not chosen"})
			}
		}

		// The pooler knows logins of its own accord: one that is about to go must not
		// stay in its user list.
		route := pgbouncer.RouteParams{Database: r.Database, Logins: slices.DeleteFunc(slices.Clone(r.DeleteLogins),
			func(login string) bool { return !status.Accepts(login) })}
		pooled := plan.Pooled || (len(route.Logins) > 0 && !status.EveryDatabase)
		if pooled {
			if _, err := s.Pooler.PreviewRoute(ctx, route); err != nil {
				return err
			}
		}

		if plan.Exists {
			if err := s.Cluster.DropPlanned(ctx, plan.Deletion, r.Confirm, r.EndConnections, r.DeleteLogins); err != nil {
				env.Steps = withFailure(env.Steps, "database", r.Database)
				return err
			}
			env.Steps = append(env.Steps, dbmodel.Step{Name: "database", Detail: r.Database, Status: statusDone})
		}
		if pooled {
			if _, err := s.Pooler.ApplyRoute(ctx, route); err != nil {
				env.Steps = withFailure(env.Steps, "pooler", r.Database)
				return unfinished(err, r.Database, "its pooler entry", r.DeleteLogins)
			}
			env.Steps = append(env.Steps, dbmodel.Step{Name: "pooler", Detail: r.Database, Status: statusDone})
		}
		if len(r.DeleteLogins) > 0 {
			names := strings.Join(r.DeleteLogins, ", ")
			if err := s.Cluster.DropLeftLogins(ctx, r.Database, r.DeleteLogins); err != nil {
				env.Steps = withFailure(env.Steps, "logins", names)
				return unfinished(err, r.Database, "", r.DeleteLogins)
			}
			env.Steps = append(env.Steps, dbmodel.Step{Name: "logins", Detail: names, Status: statusDone})
			data.LoginsDeleted = r.DeleteLogins
		}
		env.Data = data
		return nil
	})
}

// agrees compares what was agreed to with what is the case now.
func (r DeleteRequest) agrees(plan DeletePlan) error {
	const hint = "nothing was deleted; look at it again and decide"
	if plan.Exists && *r.OID != plan.OID {
		return core.ConflictError("a database named %q was made again since; it was not touched", r.Database).
			WithHint("nothing was deleted; to delete the new database, start again from the list of databases")
	}
	var open []string
	total := 0
	for _, c := range plan.Connections {
		if !slices.Contains(r.EndConnections, c.Login) {
			open = append(open, fmt.Sprintf("%s (%d)", c.Login, c.Count))
			total += c.Count
		}
	}
	if total > 0 {
		return core.ConflictError("database %q is in use: %s, from %s", r.Database, count(total, "open connection"), strings.Join(open, ", ")).
			WithHint("nothing was deleted; stop the apps, or choose to end these connections")
	}
	for _, login := range r.DeleteLogins {
		if slices.Contains(plan.DeleteLogins, login) {
			continue
		}
		for _, kept := range plan.KeepLogins {
			if kept.Name == login {
				return core.ConflictError("the login %q cannot be deleted: it %s", login, kept.Reason).WithHint(hint)
			}
		}
		if plan.Exists {
			return core.ConflictError("the login %q does not belong to database %q", login, r.Database).WithHint(hint)
		}
	}
	return nil
}

// unfinished says that the database is gone and what of it is not.
func unfinished(err error, database, entry string, logins []string) error {
	left := make([]string, 0, 2)
	if entry != "" {
		left = append(left, entry)
	}
	if len(logins) > 0 {
		left = append(left, "the logins "+strings.Join(logins, ", "))
	}
	return partial(err, "database %q is deleted, but not yet %s: %v", database, strings.Join(left, " and "), err)
}
