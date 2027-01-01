// Package oplock is the one lock that keeps the panel daemon and the command
// line from changing databases, logins or the pooler at the same time. They are
// separate processes, so an in-process mutex cannot do it.
//
// It is an advisory flock(2) on a file next to the state database. The lock
// belongs to the open file, not to the process: two calls inside one process
// exclude each other as well, and the kernel releases it when a process dies,
// however it dies. The file itself carries no meaning and is never removed
// (removing a file others may be waiting on would hand out the lock twice).
//
// A second lock file, see StopsPostgres, keeps an update of indiepg and the jobs
// that stop Postgres apart.
//
// Never take it twice in one call chain: the second call would wait for the
// first. Take it before any in-process mutex.
package oplock

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// FileName is the name of the lock file inside the state directory.
const FileName = "dbadmin.lock"

// UpdateFileName is the name of the lock file between an update of indiepg and the
// jobs that stop Postgres. It is not FileName: an update ends when the new panel
// answers, and that panel needs FileName to start.
const UpdateFileName = "update.lock"

// DefaultWait is how long a caller waits for the lock before it reports busy.
const DefaultWait = 30 * time.Second

// pollInterval is how often a waiting caller tries again. flock has no way to
// wait with a time limit, so waiting means retrying.
const pollInterval = 50 * time.Millisecond

const fileMode os.FileMode = 0o600

// CodeBusy means that another operation holds the server and nothing was
// changed. It has its own code because the answer to it is always the same: wait
// and try again, and forget nothing (a password made for this attempt, say).
const CodeBusy core.Code = "busy"

// Busy builds an error with CodeBusy.
func Busy(format string, args ...any) *core.Error {
	return &core.Error{Code: CodeBusy, Message: fmt.Sprintf(format, args...), Hint: "nothing was changed; wait for it to finish, then try again"}
}

// Path returns the lock file that belongs to the state database at statePath.
func Path(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), FileName)
}

// Updating takes the lock for an update of indiepg, which restarts the panel. It
// fails while a job that stops Postgres runs: the restart would end the job half
// way. It waits up to wait first, because a panel that has just started holds the
// lock for a moment, while it applies its backup settings. Without the state
// directory there is no panel to protect.
func Updating(ctx context.Context, statePath string, wait time.Duration) (release func(), err error) {
	dir := filepath.Dir(statePath)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	release, err = Exclusive(ctx, filepath.Join(dir, UpdateFileName), wait)
	if core.CodeOf(err) == CodeBusy && ctx.Err() == nil {
		return nil, Busy("indiepg cannot be updated now: the panel is running a job that stops Postgres or replaces what is in it (such as a restore, a version upgrade or an import), or is making a password")
	}
	return release, err
}

// StopsPostgres takes the lock for a job that stops Postgres or replaces what is in
// it, or whose answer has the only copy of a new password. Such jobs do not exclude
// each other here. While indiepg is being updated it waits up to wait (0 tries
// once), and then fails.
func StopsPostgres(ctx context.Context, statePath string, wait time.Duration) (release func(), err error) {
	release, err = Shared(ctx, filepath.Join(filepath.Dir(statePath), UpdateFileName), wait)
	if core.CodeOf(err) == CodeBusy && ctx.Err() == nil {
		return nil, Busy("indiepg is being updated, which restarts the panel")
	}
	return release, err
}

// Exclusive takes the lock for one short change. It excludes every other holder.
// It waits up to wait (0 tries once) and then fails with CodeBusy. The
// returned release function is safe to call more than once.
func Exclusive(ctx context.Context, path string, wait time.Duration) (release func(), err error) {
	return acquire(ctx, path, wait, syscall.LOCK_EX)
}

// Shared takes the lock for a long job on the whole server. Such jobs do not
// exclude each other here (they have their own gates), but they keep Exclusive
// callers out until they finish. Waiting works as in Exclusive.
func Shared(ctx context.Context, path string, wait time.Duration) (release func(), err error) {
	return acquire(ctx, path, wait, syscall.LOCK_SH)
}

type callerKey struct{}

// WithCaller makes waiting for the lock end when caller does. It is for a change
// that must finish once it has begun, and so runs with a ctx that outlives
// whoever asked for it: a change that has not begun must not run after they left.
func WithCaller(ctx, caller context.Context) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

func acquire(ctx context.Context, path string, wait time.Duration, how int) (func(), error) {
	caller, ok := ctx.Value(callerKey{}).(context.Context)
	if !ok {
		caller = ctx
	}
	if err := cmp.Or(ctx.Err(), caller.Err()); err != nil {
		return nil, gaveUp(err)
	}
	// os.OpenFile sets O_CLOEXEC, so a command started while the lock is held
	// cannot inherit it and keep it alive.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, fileMode)
	if err != nil {
		return nil, core.InternalError("open the lock file %q", path).Wrap(err)
	}

	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			var once sync.Once
			// Closing the only descriptor of this open file releases the lock.
			return func() { once.Do(func() { _ = f.Close() }) }, nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, core.InternalError("lock %q", path).Wrap(err)
		}
		left := time.Until(deadline)
		if left <= 0 {
			_ = f.Close()
			return nil, Busy("the server is busy: another change to its databases is still running")
		}
		timer := time.NewTimer(min(pollInterval, left))
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, gaveUp(ctx.Err())
		case <-caller.Done():
			timer.Stop()
			_ = f.Close()
			return nil, gaveUp(caller.Err())
		case <-timer.C:
		}
	}
}

func gaveUp(cause error) error {
	return Busy("stopped waiting for another change to the databases to finish").Wrap(cause)
}
