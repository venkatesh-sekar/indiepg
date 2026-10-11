package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// Stopping a command whose context is done. Go's default (SIGKILL to the direct
// child only) is wrong for the panel's most common command shape, "sudo -u
// postgres psql": SIGKILL cannot be relayed, so sudo dies while psql lives on,
// still holding its server connection, its locks, and the stdout/stderr pipes —
// and cmd.Wait blocks until psql finishes on its own (a 1s timeout returned after
// minutes). So each command runs in its own process group, and cancellation:
//
//  1. sends SIGTERM to the whole group (sudo also relays it to the command it
//     runs, which reaches psql even when sudo put it in a new session),
//  2. sends SIGKILL to the group if it has not exited after killGrace (or as
//     soon as Run returns, for anything left in it),
//  3. stops waiting on the pipes after waitDelay regardless (exec.Cmd.WaitDelay),
//     so a descendant that escaped the group cannot hold Run open.
//
// The child never reads the terminal (stdin is the spec's string or /dev/null),
// so leaving the foreground process group changes nothing else for it.
const (
	killGrace = 2 * time.Second
	waitDelay = 5 * time.Second
)

// OSRunner is the real Runner backed by os/exec. When dryRun is true it records
// and logs commands without executing them, returning a successful RunResult.
type OSRunner struct {
	log    *core.Logger
	dryRun bool
}

// NewOSRunner builds an OSRunner. A nil logger is replaced with a discard
// logger.
func NewOSRunner(log *core.Logger, dryRun bool) *OSRunner {
	if log == nil {
		log = core.Discard()
	}
	return &OSRunner{log: log, dryRun: dryRun}
}

// DryRun reports whether the runner is in dry-run mode.
func (r *OSRunner) DryRun() bool { return r.dryRun }

// Run executes spec, honoring AsUser (sudo -u), Stdin, Env, Dir, and Timeout.
func (r *OSRunner) Run(ctx context.Context, spec RunSpec) (RunResult, error) {
	argv := resolveArgv(spec)

	display := "<sensitive>"
	if !spec.Sensitive {
		display = strings.Join(argv, " ")
	}

	if r.dryRun {
		r.log.Info("dry-run command", "cmd", display)
		return RunResult{Command: nonSensitiveCommand(spec, argv), DryRun: true}, nil
	}

	// parent is the caller's context, kept so a failure can be attributed to the
	// right cause: this command's own Timeout vs the caller's deadline or cancel.
	parent := ctx
	if spec.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}

	r.log.Debug("running command", "cmd", display)

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stopKill := make(chan struct{})
	var cancelled atomic.Bool
	cmd.Cancel = func() error {
		cancelled.Store(true)
		return cancelGroup(cmd.Process.Pid, stopKill)
	}
	defer func() {
		close(stopKill)
		// A cancelled command leaves nothing behind: whatever is still in its
		// group (a child that ignored SIGTERM after the leader exited) is killed
		// now rather than after the grace period.
		if cancelled.Load() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}()
	cmd.WaitDelay = waitDelay
	if spec.Dir != "" {
		cmd.Dir = spec.Dir
	}
	// Always build the child's environment from a filtered copy of the parent's,
	// even when spec.Env is empty (Go would otherwise inherit os.Environ()
	// verbatim). The panel reads its S3 credentials and the pgBackRest cipher
	// passphrase from INDIEPG_* env vars (the documented systemd Environment=
	// pattern), and none of the commands it spawns need them — pgBackRest gets its
	// secrets from a generated config file and the panel's own S3 IO is in-process.
	// Stripping INDIEPG_* keeps those secrets from leaking into, e.g., third-party
	// apt maintainer scripts run as root during install/upgrade.
	cmd.Env = append(filteredParentEnv(), spec.Env...)
	if spec.Stdin != "" {
		cmd.Stdin = strings.NewReader(spec.Stdin)
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	err := cmd.Run()
	dur := time.Since(start)

	// cmd.ProcessState is nil when the binary cannot be started (not found,
	// permission denied). Guard against a nil-pointer panic that would kill
	// the entire panel process — especially dangerous in the async StartBackup
	// goroutine which has no recover().
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}

	res := RunResult{
		Command:  nonSensitiveCommand(spec, argv),
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
		Duration: dur,
	}

	if err != nil {
		// Fold the command's own stderr into the message, not just a structured
		// detail: callers render the error string (e.g. backup_history.error), and
		// without this the operator sees only "exit status N" with no clue WHY
		// (pgBackRest, pg_dump, etc. print the actionable reason to stderr).
		tail := stderrTail(spec, res.Stderr)
		if reason := interruptReason(parent, ctx, spec.Timeout, dur); reason != "" {
			return res, core.ExecError("%s: %s%s", reason, display, tail).
				WithDetail("stderr", res.Stderr).Wrap(err)
		}
		return res, core.ExecError("command failed (exit %d): %s%s", res.ExitCode, display, tail).
			WithDetail("stderr", res.Stderr).Wrap(err)
	}
	return res, nil
}

// interruptReason explains why a failed command's context ended, or returns ""
// when it did not (an ordinary non-zero exit). It names the real cause: the
// caller cancelling, the caller's deadline expiring (which can be well before
// this command's own Timeout — reporting "timed out after <Timeout>" then would
// send the operator after the wrong limit), or the command's own Timeout. The
// caller's state is checked first because a parent deadline also ends the
// derived ctx. It never includes the command text, so it is safe for Sensitive
// commands.
func interruptReason(parent, ctx context.Context, timeout, ran time.Duration) string {
	ran = ran.Round(time.Millisecond)
	switch {
	case errors.Is(parent.Err(), context.Canceled):
		return fmt.Sprintf("command cancelled by the caller after %s", ran)
	case errors.Is(parent.Err(), context.DeadlineExceeded):
		if timeout > 0 {
			return fmt.Sprintf("command stopped after %s because the caller's deadline expired (before its own %s timeout)", ran, timeout)
		}
		return fmt.Sprintf("command stopped after %s because the caller's deadline expired", ran)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Sprintf("command timed out after %s", timeout)
	}
	return ""
}

// cancelGroup SIGTERMs the process group led by pid and schedules a SIGKILL of
// the group after killGrace, unless stop is closed first (Run has returned, so
// the group is gone and its id may be reused).
func cancelGroup(pid int, stop <-chan struct{}) error {
	err := syscall.Kill(-pid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	go func() {
		t := time.NewTimer(killGrace)
		defer t.Stop()
		select {
		case <-t.C:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		case <-stop:
		}
	}()
	return err
}

// stderrTail returns a compact, message-appendable form of a failed command's
// stderr, or "" when there is nothing useful to add. It is omitted for Sensitive
// commands (whose output may carry secrets) and capped to a sane length, keeping
// the TAIL because tools print the decisive error line last.
func stderrTail(spec RunSpec, stderr string) string {
	if spec.Sensitive {
		return ""
	}
	s := strings.TrimSpace(stderr)
	if s == "" {
		return ""
	}
	const max = 800
	if len(s) > max {
		s = "…" + s[len(s)-max:]
	}
	return ": " + s
}

// resolveArgv builds the full argv, prepending "sudo -u <user>" when AsUser is
// set.
func resolveArgv(spec RunSpec) []string {
	argv := make([]string, 0, len(spec.Args)+3)
	if spec.AsUser != "" {
		argv = append(argv, "sudo", "-u", spec.AsUser)
	}
	argv = append(argv, spec.Name)
	argv = append(argv, spec.Args...)
	return argv
}

// filteredParentEnv returns os.Environ() with the panel's own secret-bearing
// INDIEPG_* variables removed, so a spawned command never receives the S3
// credentials or backup cipher passphrase the panel holds. A command that
// legitimately needs a value still receives it explicitly via spec.Env (appended
// after this base by the caller).
func filteredParentEnv() []string {
	parent := os.Environ()
	out := make([]string, 0, len(parent))
	for _, kv := range parent {
		if strings.HasPrefix(kv, "INDIEPG_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func nonSensitiveCommand(spec RunSpec, argv []string) []string {
	if spec.Sensitive {
		return nil
	}
	return argv
}
