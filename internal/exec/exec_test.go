package exec

import (
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/core"
)

func TestOSRunnerEcho(t *testing.T) {
	r := NewOSRunner(core.Discard(), false)
	res, err := r.Run(context.Background(), RunSpec{Name: "echo", Args: []string{"hi"}})
	require.NoError(t, err)
	require.True(t, res.Success())
	require.Equal(t, "hi\n", res.Stdout)
}

func TestOSRunnerStdin(t *testing.T) {
	r := NewOSRunner(core.Discard(), false)
	res, err := r.Run(context.Background(), RunSpec{Name: "cat", Stdin: "payload"})
	require.NoError(t, err)
	require.Equal(t, "payload", res.Stdout)
}

func TestOSRunnerNonZeroExit(t *testing.T) {
	r := NewOSRunner(core.Discard(), false)
	res, err := r.Run(context.Background(), RunSpec{Name: "false"})
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	require.NotEqual(t, 0, res.ExitCode)
}

func TestOSRunnerFoldsStderrIntoError(t *testing.T) {
	r := NewOSRunner(core.Discard(), false)
	// A failing command that prints a diagnostic to stderr — like pgbackrest does.
	res, err := r.Run(context.Background(), RunSpec{
		Name: "sh",
		Args: []string{"-c", "echo 'ERROR: unable to find a valid repository' >&2; exit 1"},
	})
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))
	// The actual reason must be in the rendered error string, not just a detail,
	// because callers persist err.Error() (e.g. backup_history.error).
	require.Contains(t, err.Error(), "unable to find a valid repository")
	// And it remains available as a structured detail.
	pe, ok := core.AsError(err)
	require.True(t, ok)
	require.Contains(t, pe.Details["stderr"], "unable to find a valid repository")
	require.Equal(t, 1, res.ExitCode)
}

func TestOSRunnerOmitsStderrForSensitive(t *testing.T) {
	r := NewOSRunner(core.Discard(), false)
	res, err := r.Run(context.Background(), RunSpec{
		Name:      "sh",
		Args:      []string{"-c", "echo 'super-secret-token' >&2; exit 1"},
		Sensitive: true,
	})
	require.Error(t, err)
	// A sensitive command's stderr may carry secrets, so it must NOT be folded
	// into the (logged/persisted) error message.
	require.NotContains(t, err.Error(), "super-secret-token")
	require.Equal(t, 1, res.ExitCode)
}

func TestOSRunnerDryRun(t *testing.T) {
	r := NewOSRunner(core.Discard(), true)
	require.True(t, r.DryRun())
	res, err := r.Run(context.Background(), RunSpec{Name: "rm", Args: []string{"-rf", "/"}})
	require.NoError(t, err)
	require.True(t, res.DryRun)
}

func TestOSRunnerTimeout(t *testing.T) {
	r := NewOSRunner(core.Discard(), false)
	_, err := r.Run(context.Background(), RunSpec{Name: "sleep", Args: []string{"5"}, Timeout: 50 * time.Millisecond})
	require.Error(t, err)
}

func TestOSRunnerMissingBinaryDoesNotPanic(t *testing.T) {
	r := NewOSRunner(core.Discard(), false)
	res, err := r.Run(context.Background(), RunSpec{Name: "/nonexistent-binary-that-does-not-exist"})
	require.Error(t, err)
	require.Equal(t, -1, res.ExitCode)
}

func TestFakeRunnerMatch(t *testing.T) {
	f := NewFakeRunner().
		On("systemctl is-active", FakeResponse{Stdout: "active\n"}).
		On("pgbackrest", FakeResponse{ExitCode: 1, Err: errors.New("no stanza")})

	res, err := f.Run(context.Background(), RunSpec{Name: "systemctl", Args: []string{"is-active", "postgresql"}})
	require.NoError(t, err)
	require.Equal(t, "active\n", res.Stdout)

	_, err = f.Run(context.Background(), RunSpec{Name: "pgbackrest", Args: []string{"info"}})
	require.Error(t, err)
	require.Equal(t, core.CodeExec, core.CodeOf(err))

	require.Equal(t, 2, f.CallCount())
	require.Equal(t, "systemctl", f.Calls()[0].Name)
}

func TestFakeRunnerAsUserPrefix(t *testing.T) {
	f := NewFakeRunner().On("sudo -u postgres", FakeResponse{Stdout: "ok"})
	res, err := f.Run(context.Background(), RunSpec{Name: "psql", AsUser: "postgres"})
	require.NoError(t, err)
	require.Equal(t, "ok", res.Stdout)
	require.Equal(t, []string{"sudo", "-u", "postgres", "psql"}, res.Command)
}

// readPid waits for a helper script to record a descendant's pid in path.
func readPid(t *testing.T, path string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 0
	}, 5*time.Second, 10*time.Millisecond)
	return pid
}

// gone reports whether pid has exited (and been reaped).
func gone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// Each command leads its own process group, so cancellation can reach every
// process it started (sudo's child included), not just the direct child.
func TestOSRunnerRunsInOwnProcessGroup(t *testing.T) {
	r := NewOSRunner(core.Discard(), false)
	res, err := r.Run(context.Background(), RunSpec{
		Name: "sh", Args: []string{"-c", `echo "$$ $(cut -d' ' -f5 /proc/$$/stat)"`},
	})
	require.NoError(t, err)
	var pid, pgid int
	_, err = fmt.Sscan(res.Stdout, &pid, &pgid)
	require.NoError(t, err)
	require.Equal(t, pid, pgid, "the child must lead its own process group")
	require.NotEqual(t, syscall.Getpgrp(), pgid)
}

// The "sudo -u postgres psql" shape: the direct child is killed but a
// descendant keeps the output pipes open. Before, Run blocked until that
// descendant finished on its own; now the whole group is signalled and the
// timeout is honoured.
func TestOSRunnerTimeoutKillsDescendants(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	r := NewOSRunner(core.Discard(), false)
	start := time.Now()
	_, err := r.Run(context.Background(), RunSpec{
		Name:    "sh",
		Args:    []string{"-c", `sleep 30 & echo $! > "$1"; wait`, "sh", pidFile},
		Timeout: 300 * time.Millisecond,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "timed out")
	require.Less(t, time.Since(start), killGrace, "SIGTERM to the group ends it promptly")
	pid := readPid(t, pidFile)
	require.Eventually(t, func() bool { return gone(pid) }, 3*time.Second, 20*time.Millisecond,
		"the descendant must not outlive the cancelled command")
}

// A group that ignores SIGTERM is SIGKILLed after the grace period.
func TestOSRunnerTimeoutEscalatesToSIGKILL(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	r := NewOSRunner(core.Discard(), false)
	start := time.Now()
	_, err := r.Run(context.Background(), RunSpec{
		Name:    "sh",
		Args:    []string{"-c", `trap '' TERM; sleep 30 & echo $! > "$1"; wait`, "sh", pidFile},
		Timeout: 200 * time.Millisecond,
	})
	require.Error(t, err)
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, killGrace)
	require.Less(t, elapsed, waitDelay)
	pid := readPid(t, pidFile)
	require.Eventually(t, func() bool { return gone(pid) }, 3*time.Second, 20*time.Millisecond)
}

// A descendant that left the group (its own session, like a psql that sudo
// started under a pty) and keeps the pipes open cannot hold Run open past
// WaitDelay.
func TestOSRunnerTimeoutBoundedWhenDescendantEscapesGroup(t *testing.T) {
	if _, err := osexec.LookPath("setsid"); err != nil {
		t.Skip("setsid not available")
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	r := NewOSRunner(core.Discard(), false)
	start := time.Now()
	_, err := r.Run(context.Background(), RunSpec{
		Name:    "sh",
		Args:    []string{"-c", `setsid sleep 30 & echo $! > "$1"; wait`, "sh", pidFile},
		Timeout: 200 * time.Millisecond,
	})
	require.Error(t, err)
	require.Less(t, time.Since(start), waitDelay+2*time.Second)
	pid := readPid(t, pidFile)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

// A failure must name the limit that actually stopped the command: its own
// Timeout, the caller's (shorter) deadline, or the caller cancelling. Reporting
// "timed out after <Timeout>" for a parent deadline sent operators after the
// wrong limit.
func TestOSRunnerInterruptReason(t *testing.T) {
	r := NewOSRunner(core.Discard(), false)

	t.Run("own timeout", func(t *testing.T) {
		_, err := r.Run(context.Background(), RunSpec{Name: "sleep", Args: []string{"5"}, Timeout: 50 * time.Millisecond})
		require.Error(t, err)
		require.Contains(t, err.Error(), "command timed out after 50ms")
	})

	t.Run("parent deadline before own timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := r.Run(ctx, RunSpec{Name: "sleep", Args: []string{"5"}, Timeout: 10 * time.Minute})
		require.Error(t, err)
		require.Contains(t, err.Error(), "caller's deadline expired (before its own 10m0s timeout)")
		require.NotContains(t, err.Error(), "timed out after 10m0s")
	})

	t.Run("parent deadline without own timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := r.Run(ctx, RunSpec{Name: "sleep", Args: []string{"5"}})
		require.Error(t, err)
		require.Contains(t, err.Error(), "caller's deadline expired")
		require.NotContains(t, err.Error(), "0s timeout")
	})

	t.Run("parent cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)
		_, err := r.Run(ctx, RunSpec{Name: "sleep", Args: []string{"5"}, Timeout: time.Minute})
		require.Error(t, err)
		require.Contains(t, err.Error(), "command cancelled by the caller")
		require.NotContains(t, err.Error(), "timed out")
	})

	t.Run("sensitive command text stays out of the message", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := r.Run(ctx, RunSpec{
			Name: "sh", Args: []string{"-c", "echo s3cr3t-token >&2; sleep 5"},
			Timeout: time.Minute, Sensitive: true,
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "<sensitive>")
		require.NotContains(t, err.Error(), "s3cr3t-token")
	})

	t.Run("ordinary failure is not reported as an interruption", func(t *testing.T) {
		_, err := r.Run(context.Background(), RunSpec{Name: "false", Timeout: time.Minute})
		require.Error(t, err)
		require.Contains(t, err.Error(), "command failed (exit 1)")
	})
}
