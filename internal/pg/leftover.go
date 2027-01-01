package pg

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
)

// A run that is killed does not stop the server: the statement it sent last is
// still carried out, and so is a script that psql has already read. The sessions
// that change a database or a login therefore carry a name of their own, by which
// the next run finds them and waits.

const (
	// defaultLeftoverWait is how long one command waits, in all, for what an
	// earlier one left running.
	defaultLeftoverWait = time.Minute
	leftoverPoll        = 250 * time.Millisecond

	// codeInProgress is the code for a target that is still being changed.
	codeInProgress core.Code = "in_progress"
)

type (
	sessionNameKey   struct{}
	leftoverLimitKey struct{}
)

// withSessionName makes the admin statements that run under the returned context
// use name as their application_name.
func withSessionName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, sessionNameKey{}, name)
}

func sessionName(ctx context.Context) string {
	name, _ := ctx.Value(sessionNameKey{}).(string)
	return name
}

// runSessionName is the name of the sessions that change target, a database or a
// login. It holds a hash, because PostgreSQL cuts an application_name off at 63
// bytes.
func runSessionName(target string) string {
	return fmt.Sprintf("indiepg-run-%x", sha256.Sum256([]byte(target)))[:44]
}

// withLeftoverLimit makes everything that runs under the returned context, one
// after another, share one limit for waiting. A limit that is there already stays.
func (m *Manager) withLeftoverLimit(ctx context.Context) (context.Context, *time.Duration) {
	if left, ok := ctx.Value(leftoverLimitKey{}).(*time.Duration); ok {
		return ctx, left
	}
	left := m.leftoverWait
	return context.WithValue(ctx, leftoverLimitKey{}, &left), &left
}

// Settle returns once the server has finished what an interrupted run on target,
// a database or a login, left behind. A command calls it before it looks at
// anything, and goes on with the context it returns: all its waits for earlier
// runs then share one limit.
func (m *Manager) Settle(ctx context.Context, target string) (context.Context, error) {
	ctx, _ = m.withLeftoverLimit(ctx)
	if err := m.awaitLeftover(ctx, target); err != nil {
		return ctx, err
	}
	if err := m.FinishDeletions(ctx, target); err != nil {
		m.log.Warn("an interrupted deletion is not finished", "target", target, "err", err)
	}
	return ctx, nil
}

// leftoverHint names the longest a command can have waited: first for its turn
// (oplock), then for the interrupted run.
func leftoverHint(wait time.Duration, session string) string {
	return fmt.Sprintf("one command waits at most %g seconds in all, %g for its turn and %g for this; "+
		"keep the passwords, wait a few minutes, then run the same command again; "+
		"pg_stat_activity shows what it is doing, as application_name %s",
		(oplock.DefaultWait + wait).Seconds(), oplock.DefaultWait.Seconds(), wait.Seconds(), session)
}

// awaitLeftover returns once nothing works on target any more, or with
// codeInProgress when that takes too long.
func (m *Manager) awaitLeftover(ctx context.Context, target string) error {
	name := runSessionName(target)
	// Anyone can choose an application_name, but not one of these two users.
	query := `SELECT count(*) FROM pg_stat_activity WHERE application_name = ` + core.QuoteLiteral(name) +
		` AND usename IN ('postgres', ` + core.QuoteLiteral(AdminRole) + `)`
	_, left := m.withLeftoverLimit(ctx)
	for {
		start := time.Now()
		var sessions int
		if err := m.queryJSON(ctx, defaultConnectDatabase, query, &sessions); err != nil {
			return err
		}
		if sessions == 0 {
			return nil
		}
		if *left <= 0 {
			return &core.Error{Code: codeInProgress,
				Message: fmt.Sprintf("the server is still busy with %q for an earlier run that was interrupted", target),
				Hint:    leftoverHint(m.leftoverWait, name)}
		}
		select {
		case <-ctx.Done():
			return core.ExecError("stopped waiting for an earlier run on %q", target).Wrap(ctx.Err())
		case <-time.After(min(leftoverPoll, *left)):
		}
		*left -= time.Since(start)
	}
}

// settled runs do when nothing is left over of an earlier run on target, under
// the session name by which a later run finds it. do looks at what exists, does
// what is missing, and names the step that failed. That step is tried once more,
// from a new look on: something else may have taken it in the meantime. An error
// without a step is a judgement, and final.
func (m *Manager) settled(ctx context.Context, target string, do func(ctx context.Context) (failed string, err error)) error {
	ctx, _ = m.withLeftoverLimit(ctx)
	var failure error
	retried := map[string]bool{}
	for {
		if err := m.awaitLeftover(ctx, target); err != nil {
			var busy *core.Error
			switch {
			case failure == nil:
				return err
			case errors.As(err, &busy) && busy.Code == codeInProgress:
				return busy.Wrap(failure)
			}
			return failure
		}
		failed, err := do(withSessionName(ctx, runSessionName(target)))
		if err == nil || failed == "" || retried[failed] || ctx.Err() != nil || core.CodeOf(err) == oplock.CodeBusy {
			return err // busy: that step has waited long enough itself
		}
		retried[failed], failure = true, err
		m.log.Warn("a step failed, looking again", "target", target, "step", failed, "err", err)
	}
}

// settledChange is settled for a single step. do reports whether it wrote, or
// tried to.
func (m *Manager) settledChange(ctx context.Context, target string, do func(ctx context.Context) (wrote bool, err error)) (bool, error) {
	changed := false
	err := m.settled(ctx, target, func(ctx context.Context) (failed string, err error) {
		if changed, err = do(ctx); changed && err != nil {
			failed = "change"
		}
		return failed, err
	})
	return changed && err == nil, err
}
