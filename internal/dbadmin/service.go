// Package dbadmin holds the rules for managing app databases: what is checked,
// in which order things happen, what needs a typed confirmation, and what a
// failure halfway means. The command line and the panel both go through it. SQL
// lives in internal/pg, pooler files in internal/pgbouncer.
//
// Every writing operation follows the same pattern: check everything, ask for
// passwords, then change things in an order in which running it again finishes
// whatever an earlier run left undone.
package dbadmin

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// Cluster is the SQL layer, implemented by *pg.Manager. Methods that return
// steps return the ones done so far together with an error.
type Cluster interface {
	// Settle waits until the server has finished what an interrupted run on
	// target, a database or a login, left behind; CodeInProgress says that this
	// took too long. What runs under the context it returns shares one limit for
	// such waits.
	Settle(ctx context.Context, target string) (context.Context, error)
	InspectApp(ctx context.Context, s dbmodel.AppSpec, pw *dbmodel.AppPasswords) (dbmodel.AppStatus, error)
	EnsureApp(ctx context.Context, s dbmodel.AppSpec, pw dbmodel.AppPasswords) ([]dbmodel.Step, error)
	InspectLogin(ctx context.Context, login string) (dbmodel.Login, error)
	// InspectReadonly also reports whether the password matches.
	InspectReadonly(ctx context.Context, database, login string, pw *dbmodel.Password) (dbmodel.State, bool, error)
	EnsureReadonly(ctx context.Context, database, login string, pw dbmodel.Password) ([]dbmodel.Step, error)
	RepairReadAccess(ctx context.Context, database string, dryRun bool, only ...string) ([]dbmodel.Step, []dbmodel.ReadCoverage, error)
	// AdoptReadonly makes an existing login the reader of database, or says that
	// a dry run would.
	AdoptReadonly(ctx context.Context, database, login string, dryRun bool) (dbmodel.Step, error)
	SetLoginPassword(ctx context.Context, login string, pw dbmodel.Password) (changed bool, err error)
	HasPassword(ctx context.Context, login string, pw dbmodel.Password) (bool, error)
	SetConnectionLimit(ctx context.Context, database string, limit int) (changed bool, err error)
	SetAppSchemas(ctx context.Context, database, login string, on bool) (changed bool, err error)
	SetDatabaseOwner(ctx context.Context, database, role string) (changed bool, err error)
	// CheckExtension fails if the extension is not on disk or needs a preload.
	CheckExtension(ctx context.Context, database, name string) (installed bool, err error)
	AddExtension(ctx context.Context, database, name string) (changed bool, err error)
	// PlanDeletion changes nothing. The other two carry out a plan: they drop the
	// database, and then the roles that went with it.
	PlanDeletion(ctx context.Context, database string) (dbmodel.Deletion, error)
	DropPlanned(ctx context.Context, d dbmodel.Deletion, confirm string, end, logins []string) error
	DropLeftLogins(ctx context.Context, database string, logins []string) error
	DatabaseDetail(ctx context.Context, name string) (dbmodel.Database, error)
	ListDatabaseDetails(ctx context.Context) ([]dbmodel.Database, error)
	// MayConnect returns those of logins that Postgres lets into any of databases,
	// by whatever right: their own, a group's or everybody's. Missing are those of
	// databases that Postgres does not have; nothing is known about them.
	MayConnect(ctx context.Context, logins, databases []string) (may, missing []string, err error)
}

// Store is the part of the state database the service uses.
type Store interface {
	AppendAudit(ctx context.Context, e store.AuditEntry) (int64, error)
	ListMigrations(ctx context.Context, limit int) ([]store.MigrationRecord, error)
	LatestSuccessfulBackup(ctx context.Context) (*store.BackupRecord, error)
	ListImportObjects(ctx context.Context) ([]store.ImportObject, error)
}

// Who is acting, for the audit log.
const (
	ActorPanel = "admin"
	ActorCLI   = "cli"
)

// Options configures a Service. Cluster, Pooler, Store, Actor and LockPath are
// required.
type Options struct {
	Cluster  Cluster
	Pooler   Pooler
	Store    Store
	Actor    string
	LockPath string        // see oplock.Path
	LockWait time.Duration // 0 means oplock.DefaultWait
	// Locked is asked right after the lock was taken for a change, if it is set. An
	// error ends the change before anything was looked up.
	Locked func(ctx context.Context) error
	PGPort int // 0 means 5432
	// Sessions counts a login's open connections. Without it Rotate reports none.
	Sessions func(ctx context.Context, login string) (int, error)
	Logger   *core.Logger
}

// Service runs the operations.
type Service struct{ Options }

// New builds a Service.
func New(o Options) *Service {
	if o.LockWait == 0 {
		o.LockWait = oplock.DefaultWait
	}
	if o.PGPort == 0 {
		o.PGPort = 5432
	}
	if o.Logger == nil {
		o.Logger = core.Discard()
	}
	return &Service{o}
}

// job is one run of an operation.
type job struct {
	command string // "db create"
	action  string // name in the audit log; empty for a read
	target  string
	changes string // the database or login that is changed, if not target
	dryRun  bool
	invalid error    // found wrong before anything was looked up
	summary string   // for the audit log
	secrets []string // plaintext passwords, to keep them out of every output
	// onBusy may replace the error when the lock was not free.
	onBusy func(ctx context.Context, err error) error
}

const auditTimeout = 5 * time.Second

// run wraps an operation in what all of them share: the lock, the audit row, and
// an answer that holds no secret.
func run[T any](ctx context.Context, s *Service, j *job, work func(ctx context.Context, env *Envelope[T]) error) (Envelope[T], error) {
	env := Envelope[T]{Schema: Schema, Command: j.command, DryRun: j.dryRun}
	writes := j.action != "" && !j.dryRun
	err := j.invalid
	if err == nil {
		err = func() error {
			if writes {
				release, err := oplock.Exclusive(ctx, s.LockPath, s.LockWait)
				if err != nil && j.onBusy != nil {
					err = j.onBusy(ctx, err)
				}
				if err != nil {
					return err
				}
				defer release()
				if s.Locked != nil {
					if err := s.Locked(ctx); err != nil {
						return err
					}
				}
				// An interrupted run no longer holds the lock, but the server may still
				// be working for it. Nothing is judged before that is over.
				if ctx, err = s.Cluster.Settle(ctx, cmp.Or(j.changes, j.target)); err != nil {
					return err
				}
			}
			return work(ctx, &env)
		}()
	}

	for i := range env.Steps {
		env.Steps[i].Detail = scrub(env.Steps[i].Detail, j.secrets)
	}
	if err != nil {
		err = scrubError(err, j.secrets)
		env.Error = problem(err)
	}
	env.OK = err == nil
	env.Changed = writes && len(doneSteps(env.Steps)) > 0
	if writes {
		if auditErr := s.audit(ctx, j, env.Steps, err); auditErr != nil {
			s.Logger.Warn("audit append failed", "action", j.action, "err", auditErr)
			env.Warnings = append(env.Warnings, "the audit log could not be written")
		}
	}
	for i := range env.Warnings {
		env.Warnings[i] = scrub(env.Warnings[i], j.secrets)
	}
	return env, err
}

// audit records a real run. Only names go in, never the text of an error. It
// still writes when the caller has gone away in the meantime.
func (s *Service) audit(ctx context.Context, j *job, steps []dbmodel.Step, err error) error {
	entry := store.AuditEntry{Actor: s.Actor, Action: j.action, Target: j.target, Summary: j.summary, Result: "success"}
	if len(entry.Target) > 128 {
		entry.Target = entry.Target[:128]
	}
	if err != nil {
		entry.Result, entry.Detail = "failure", string(core.CodeOf(err))
		entry.Summary = j.command + " failed"
		if done := doneSteps(steps); len(done) > 0 {
			entry.Summary += " after: " + strings.Join(done, ", ")
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditTimeout)
	defer cancel()
	_, appendErr := s.Store.AppendAudit(ctx, entry)
	return appendErr
}

// Step statuses.
const (
	statusDone      = "done"
	statusUnchanged = "unchanged"
	statusPlanned   = "planned"
	statusFailed    = "failed"
	statusSkipped   = "skipped"
)

func doneSteps(steps []dbmodel.Step) []string {
	var names []string
	for _, step := range steps {
		if step.Status == statusDone {
			names = append(names, step.Name)
		}
	}
	return names
}

// withFailure marks the step that failed, unless the layer below already did.
func withFailure(steps []dbmodel.Step, name, detail string) []dbmodel.Step {
	if n := len(steps); n > 0 && steps[n-1].Status == statusFailed {
		return steps
	}
	return append(steps, dbmodel.Step{Name: name, Detail: detail, Status: statusFailed})
}

// partial says that a part is done, and that running it again does the rest. An
// error that says the server is still at work already means just that.
func partial(err error, format string, args ...any) error {
	if core.CodeOf(err) == CodeInProgress {
		return err
	}
	hint := "run the same command again to finish it"
	if cause := hintOf(err); cause != "" {
		hint += "; " + cause
	}
	return core.PartialError(format, args...).WithHint(hint).Wrap(err)
}

// List returns every database apps can use.
func (s *Service) List(ctx context.Context) (Envelope[ListData], error) {
	return run(ctx, s, &job{command: "db list"}, func(ctx context.Context, env *Envelope[ListData]) error {
		databases, err := s.Cluster.ListDatabaseDetails(ctx)
		if err != nil {
			return err
		}
		pooler, err := s.Pooler.Status(ctx)
		if err != nil {
			return err
		}
		env.Data = &ListData{
			Databases: []ListItem{},
			Pooler:    PoolerInfo{Enabled: pooler.Enabled, Port: pooler.Port},
		}
		for _, d := range databases {
			env.Data.Databases = append(env.Data.Databases, ListItem{Database: normalize(d), Pooled: pooler.Pooled(d.Name)})
		}
		return nil
	})
}

// Show returns the detail of one database.
func (s *Service) Show(ctx context.Context, name string) (Envelope[ShowData], error) {
	j := &job{command: "db show", target: name}
	if name == "" {
		j.invalid = core.ValidationError("a database name is required")
	}
	return run(ctx, s, j, func(ctx context.Context, env *Envelope[ShowData]) error {
		view, connection, err := s.look(ctx, name)
		if err != nil {
			return err
		}
		env.Data = &ShowData{Database: view, Connection: connection, Backup: Backup{Scope: "server"}}
		env.Warnings = readWarnings(name, view.ReadAccess, true)

		backup, err := s.Store.LatestSuccessfulBackup(ctx)
		switch {
		case err == nil && backup != nil:
			at := backup.StartedAt
			if backup.StoppedAt != nil {
				at = *backup.StoppedAt
			}
			at = at.UTC().Truncate(time.Second)
			env.Data.Backup.LastSuccessAt, env.Data.Backup.LastType = &at, optional(backup.BackupType)
		case err != nil && core.CodeOf(err) != core.CodeNotFound:
			env.Warnings = append(env.Warnings, "the backup history could not be read")
		}
		return nil
	})
}

// look reads one database and how to reach it.
func (s *Service) look(ctx context.Context, name string) (DatabaseView, Connection, error) {
	detail, err := s.Cluster.DatabaseDetail(ctx, name)
	if err != nil {
		return DatabaseView{}, Connection{}, err
	}
	pooler, err := s.Pooler.Status(ctx)
	if err != nil {
		return DatabaseView{}, Connection{}, err
	}
	view := DatabaseView{Database: normalize(detail), Pooled: pooler.Pooled(name)}
	return view, s.connection(pooler, name), nil
}

func (s *Service) connection(p pgbouncer.RouteStatus, name string) Connection {
	c := Connection{Port: s.PGPort}
	if p.Enabled {
		c.PoolerPort = &p.Port
	}
	if p.Pooled(name) {
		c.PoolSize = p.PoolSize
	}
	return c
}

func normalize(d dbmodel.Database) dbmodel.Database {
	d.Extensions, d.Logins, d.ReadAccess = list(d.Extensions), list(d.Logins), list(d.ReadAccess)
	d.ReadAccess = slices.Clone(d.ReadAccess)
	for i := range d.ReadAccess {
		r := &d.ReadAccess[i]
		r.Schemas, r.CreatorsMissing, r.DefinerFunctions = list(r.Schemas), list(r.CreatorsMissing), list(r.DefinerFunctions)
	}
	return d
}

// readWarnings names the read-only logins that cannot read everything, with the
// command that repairs it unless that has just been tried, and those that may do
// more than read.
func readWarnings(database string, coverage []dbmodel.ReadCoverage, suggest bool) []string {
	var out []string
	for _, c := range coverage {
		if len(c.More) > 0 {
			out = append(out, fmt.Sprintf("%s is meant to read only, but it %s", c.Login, strings.Join(c.More, ", ")))
		}
		if len(c.DefinerFunctions) > 0 {
			out = append(out, fmt.Sprintf("%s may call functions that run with the rights of their owner, and so could change data: %s",
				c.Login, strings.Join(c.DefinerFunctions, ", ")))
		}
		var text string
		switch {
		case c.Unreadable > 0:
			text = fmt.Sprintf("%s cannot read %s", c.Login, count(c.Unreadable, "relation"))
			if len(c.Schemas) > 0 {
				text += fmt.Sprintf(" (%s %s)", plural(len(c.Schemas), "schema"), strings.Join(c.Schemas, ", "))
			}
		case len(c.CreatorsMissing) > 0:
			text = fmt.Sprintf("%s will not be able to read what %s creates later", c.Login, strings.Join(c.CreatorsMissing, ", "))
		default:
			continue
		}
		if suggest {
			text += ": indiepg db update " + database + " --repair-read-access"
		}
		out = append(out, text)
	}
	return out
}

func count(n int, noun string) string { return fmt.Sprintf("%d %s", n, plural(n, noun)) }

func plural(n int, noun string) string {
	if n == 1 {
		return noun
	}
	return noun + "s"
}

// CheckImports is checkImports for a change that the panel makes itself. It must
// hold the lock already.
func (s *Service) CheckImports(ctx context.Context, databases ...string) error {
	return s.checkImports(ctx, databases...)
}

// checkImports refuses while an import is writing to one of the databases.
// Imports into a single database do not hold the lock.
func (s *Service) checkImports(ctx context.Context, databases ...string) error {
	const hint = "nothing was changed; wait until it has finished, or cancel it in the panel"
	records, err := s.Store.ListMigrations(ctx, 1000)
	if err != nil {
		return err
	}
	for _, r := range records {
		if r.Status != string(migrate.StatusImporting) || r.Role == "source" {
			continue
		}
		if r.Mode == string(migrate.ModeCluster) {
			return oplock.Busy("an import of the whole server is running").WithHint(hint)
		}
		if slices.Contains(databases, r.TargetDatabase) {
			return oplock.Busy("an import into database %q is running", r.TargetDatabase).WithHint(hint)
		}
	}
	return nil
}
