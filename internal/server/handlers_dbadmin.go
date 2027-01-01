package server

import (
	"context"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/auth"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbadmin"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// This file is where the panel meets package dbadmin, the operations it shares
// with the "indiepg db" commands. A handler that uses the service must neither
// take the change lock nor write an audit row: the service does both.

// How long a change may take, waiting for the lock included.
const (
	// changeTimeout stays below the server's write timeout, so the answer still
	// gets out.
	changeTimeout = 110 * time.Second
	// databaseTimeout is for creating and dropping a whole database, which copies
	// or removes its files and waits for a checkpoint. Reaching it is no better
	// than a closed browser tab: a DROP DATABASE that is cancelled leaves an
	// invalid database. So it is only there to end a change that hangs.
	databaseTimeout = 15 * time.Minute
	// packageTimeout is for changes that install packages or restart Postgres.
	packageTimeout = 30 * time.Minute
)

// changeContext returns the context for a change. It outlives the request: a
// closed browser tab must not stop a change half way, nor keep it out of the
// audit log. A change that still waits for its turn is dropped instead. A limit
// above changeTimeout also lifts the write timeout, so that whoever still waits
// gets the answer.
func (s *Server) changeContext(w http.ResponseWriter, r *http.Request, limit time.Duration) (context.Context, context.CancelFunc) {
	if limit > changeTimeout {
		s.extendForLongOperation(w)
	}
	ctx := oplock.WithCaller(context.WithoutCancel(r.Context()), r.Context())
	return context.WithTimeout(ctx, limit)
}

func (s *Server) dbService(cluster dbadmin.Cluster) *dbadmin.Service {
	return dbadmin.New(dbadmin.Options{
		Cluster: cluster, Pooler: dbadmin.NewPooler(s.pooler, s.pg, s.store), Store: s.store,
		Actor: dbadmin.ActorPanel, LockPath: s.lockPath, LockWait: s.lockWait, Logger: s.log,
	})
}

// locked runs a short change under the lock the panel shares with the command
// line. It waits for a running change and then fails with "busy" (HTTP 409).
func locked[T any](ctx context.Context, s *Server, change func() (T, error)) (T, error) {
	release, err := oplock.Exclusive(ctx, s.lockPath, s.lockWait)
	if err != nil {
		var none T
		return none, err
	}
	defer release()
	return change()
}

// lockedDatabase is locked for a change that creates or deletes a database. It
// also refuses while an import is writing to that database: the import would
// carry on in a database that is not the one it checked.
func lockedDatabase(ctx context.Context, s *Server, name string, change func() (core.Result, error)) (core.Result, error) {
	return locked(ctx, s, func() (core.Result, error) {
		if err := s.dbService(s.pg).CheckImports(ctx, name); err != nil {
			return core.Result{}, err
		}
		return change()
	})
}

// lockWholeServer takes the lock for a long job on the whole server (a version
// upgrade, a restore, a whole-server import, a backup configuration that may
// restart Postgres). Such jobs have their own gates against each other; this
// keeps changes to databases, logins and the pooler out until release is called.
func (s *Server) lockWholeServer(ctx context.Context) (release func(), err error) {
	return s.lockAgainstUpdates(ctx, oplock.Shared)
}

// lockAgainstUpdates takes the lock with take, and the one that keeps an update of
// indiepg out: the update restarts the panel, and with it the job.
func (s *Server) lockAgainstUpdates(ctx context.Context, take func(context.Context, string, time.Duration) (func(), error)) (release func(), err error) {
	allowUpdates, err := oplock.StopsPostgres(ctx, s.lockPath, 0)
	if err != nil {
		return nil, err
	}
	unlock, err := take(ctx, s.lockPath, s.lockWait)
	if err != nil {
		allowUpdates()
		return nil, err
	}
	return func() {
		unlock()
		allowUpdates()
	}, nil
}

// lockPostgresSettings takes the lock for a change of Postgres' own settings. Such a
// change reads them, writes them and puts the old ones back if Postgres does not
// start with the new ones, so nobody else may write them meanwhile.
func (s *Server) lockPostgresSettings(ctx context.Context) (release func(), err error) {
	return s.lockAgainstUpdates(ctx, oplock.Exclusive)
}

// holdLockFile opens the lock file for as long as the panel runs. That is how a
// command sees that this panel takes part, see CheckPanelSharesLock.
func (s *Server) holdLockFile() {
	f, err := openLockFile(s.lockPath)
	if err != nil {
		s.log.Warn("cannot open the lock file; changes to databases will fail", "path", s.lockPath, "err", err)
		return
	}
	s.lockFile = f
}

func closeQuietly(f *os.File) {
	if f != nil {
		_ = f.Close()
	}
}

// oldStyleName reports a name the shared service refuses for something new, but
// the panel has always accepted: with capital letters, or starting like
// indiepg's own. Those keep going the old way, under the same lock.
func oldStyleName(name string) bool {
	return strings.ToLower(name) != name || strings.HasPrefix(name, "indiepg")
}

// newApp creates a database with its logins through the shared service.
func (s *Server) newApp(ctx context.Context, database string, pooled bool) (credentialResult, error) {
	app, readonly := auth.GeneratePassword(), auth.GeneratePassword()
	exists := core.ValidationError("cannot provision app %q: already present: database %q", database, database).
		WithHint("drop the listed object(s) or choose a different database name, then retry")

	env, err := s.dbService(s.pg).Create(ctx, dbadmin.CreateRequest{
		Database: database, Pool: pooled,
		Passwords: func(_ context.Context, state dbmodel.State) (dbadmin.AppCredentials, error) {
			if state == dbmodel.StateReady {
				return dbadmin.AppCredentials{}, exists
			}
			return dbadmin.AppCredentials{AppPasswords: dbmodel.AppPasswords{
				App: dbmodel.Password(app), Readonly: dbmodel.Password(readonly)}}, nil
		},
	})
	usable := env.Data != nil && env.Data.Database.State == dbmodel.StateReady
	switch {
	case err == nil:
	case core.CodeOf(err) == core.CodeConflict && env.Data == nil:
		// The panel has always answered this with 400 and this hint.
		return credentialResult{}, core.ValidationError("%s", env.Error.Message).WithHint(exists.Hint)
	case core.CodeOf(err) == core.CodePartial && usable:
		// Only the pooler is left to do, and these passwords exist nowhere else.
	default:
		return credentialResult{}, err
	}
	rw, ro := database+"_app", database+"_readonly"
	return credentialResult{
		Result:  core.Ok(withProblem("app "+quote(database)+" provisioned", env.Error)).WithStatements(stepLines(env.Steps)...),
		Secrets: map[string]string{rw: app, ro: readonly},
		ConnectionURLs: map[string]string{
			rw: appConnectionURL(rw, app, database),
			ro: appConnectionURL(ro, readonly, database),
		},
	}, nil
}

// newReader creates a login that can read a whole database.
func (s *Server) newReader(ctx context.Context, login, database string) (credentialResult, error) {
	password := auth.GeneratePassword()
	env, err := s.dbService(s.pg).AddReadonly(ctx, dbadmin.ReadonlyRequest{
		Database: database, Login: login,
		Password: func(_ context.Context, state dbmodel.State) (dbadmin.Credential, error) {
			if state == dbmodel.StateReady {
				return dbadmin.Credential{}, core.ConflictError("role %q exists already", login).
					WithHint("choose another name, or set a new password for it")
			}
			return dbadmin.Credential{Password: dbmodel.Password(password)}, nil
		},
	})
	// Only the pooler may be left to do, and this password exists nowhere else.
	usable := env.Data != nil && env.Data.Usable
	if err != nil && (core.CodeOf(err) != core.CodePartial || !usable) {
		return credentialResult{}, err
	}
	message := withProblem("read-only user "+quote(login)+" can read all of "+quote(database), env.Error)
	for _, w := range env.Warnings {
		message += "; " + w
	}
	return credentialResult{
		Result:         core.Ok(message).WithStatements(stepLines(env.Steps)...),
		Secrets:        map[string]string{login: password},
		ConnectionURLs: map[string]string{login: appConnectionURL(login, password, database)},
	}, nil
}

// rotationTail is kept free for what follows the change of a password: the
// pooler's reload and the logins through it, which may take proofWait (30 s).
const rotationTail = 45 * time.Second

// mayRotate is asked right before a password is changed. After that only the
// answer has it, so somebody must still be there, and the rest must fit into the
// time that is left of ctx.
func mayRotate(ctx, caller context.Context, role string) error {
	if err := caller.Err(); err != nil {
		return core.ConflictError("the page was closed before the password of %q was changed", role).
			WithHint("nothing was changed; try again").Wrap(err)
	}
	if end, ok := ctx.Deadline(); ok && time.Until(end) < rotationTail {
		return oplock.Busy("the password of %q was not changed: other work on the server took too long", role).
			WithHint("nothing was changed; try again")
	}
	return nil
}

// newPassword gives a role a fresh password in Postgres and in the pooler. It
// does not start once the caller is gone: nobody would learn the password, and
// the old one would stop working.
func (s *Server) newPassword(ctx, caller context.Context, role string) (credentialResult, error) {
	password := auth.GeneratePassword()
	cluster := &panelRotation{Manager: s.pg}
	env, err := s.dbService(cluster).Rotate(ctx, dbadmin.RotateRequest{
		Login: role, Confirm: role, AnyName: true, // the panel asks before it sends the request
		Password: func(context.Context, dbmodel.State) (dbadmin.Credential, error) {
			if err := mayRotate(ctx, caller, role); err != nil {
				return dbadmin.Credential{}, err
			}
			return dbadmin.Credential{Password: dbmodel.Password(password)}, nil
		},
	})
	// After a partial failure Postgres may have the password already, and it
	// exists nowhere else: hand it out, and say what is left to do.
	if err != nil && core.CodeOf(err) != core.CodePartial {
		return credentialResult{}, err
	}
	res := cluster.result
	if res.Message == "" {
		res = core.Ok("this may be the new password for " + quote(role))
	}
	res.Message = withProblem(res.Message, env.Error)
	return credentialResult{Result: res, Secrets: map[string]string{role: password}}, nil
}

// panelRotation lets the panel rotate every role it always could. The command
// line is limited to ordinary logins.
type panelRotation struct {
	*pg.Manager
	result core.Result
}

func (p *panelRotation) InspectLogin(ctx context.Context, login string) (dbmodel.Login, error) {
	l, err := p.Manager.InspectLogin(ctx, login)
	l.Refused = ""
	return l, err
}

func (p *panelRotation) SetLoginPassword(ctx context.Context, login string, pw dbmodel.Password) (bool, error) {
	var err error
	p.result, err = p.AdminRotatePassword(ctx, login, pw.Reveal())
	return err == nil, err
}

func (p *panelRotation) HasPassword(ctx context.Context, login string, pw dbmodel.Password) (bool, error) {
	has, err := p.Manager.HasPassword(ctx, login, pw)
	if has {
		p.result = core.Ok("password rotated for " + quote(login))
	}
	return has, err
}

func quote(name string) string { return `"` + name + `"` }

func withProblem(message string, p *dbadmin.Problem) string {
	if p == nil {
		return message
	}
	message += ", but not everything is done: " + p.Message
	if p.Hint != "" {
		message += " (" + p.Hint + ")"
	}
	return message
}

func stepLines(steps []dbmodel.Step) []string {
	var lines []string
	for _, st := range steps {
		if st.Status == "done" {
			lines = append(lines, strings.TrimSpace(st.Name+" "+st.Detail))
		}
	}
	return lines
}
