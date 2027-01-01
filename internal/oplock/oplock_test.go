package oplock

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

const (
	helperEnv = "OPLOCK_TEST_HELPER"
	pathEnv   = "OPLOCK_TEST_PATH"
	logEnv    = "OPLOCK_TEST_LOG"
)

// TestMain doubles as the second process: started again with helperEnv set, the
// test binary does what the variable says instead of running tests.
func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "":
		os.Exit(m.Run())
	case "hold":
		if _, err := Exclusive(context.Background(), os.Getenv(pathEnv), 0); err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}
		fmt.Println("held")
		select {} // until killed
	case "sections":
		if err := writeSections(os.Getenv(pathEnv), os.Getenv(logEnv)); err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// writeSections enters the locked section many times and leaves a begin and an
// end line with its process ID each time.
func writeSections(path, logPath string) error {
	for range 25 {
		release, err := Exclusive(context.Background(), path, 20*time.Second)
		if err != nil {
			return err
		}
		if err := appendLine(logPath, fmt.Sprintf("begin %d", os.Getpid())); err != nil {
			return err
		}
		time.Sleep(2 * time.Millisecond)
		if err := appendLine(logPath, fmt.Sprintf("end %d", os.Getpid())); err != nil {
			return err
		}
		release()
	}
	return nil
}

func appendLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = f.WriteString(line + "\n")
	return err
}

func helper(t *testing.T, mode, path, logPath string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"="+mode, pathEnv+"="+path, logEnv+"="+logPath)
	return cmd
}

func startHolder(t *testing.T, path string) *exec.Cmd {
	t.Helper()
	cmd := helper(t, "hold", path, "")
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "held\n", line)
	return cmd
}

func TestExclusive_ExcludesInsideOneProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	release, err := Exclusive(context.Background(), path, 0)
	require.NoError(t, err)

	_, err = Exclusive(context.Background(), path, 0)
	require.Equal(t, CodeBusy, core.CodeOf(err))
	_, err = Shared(context.Background(), path, 0)
	require.Equal(t, CodeBusy, core.CodeOf(err))

	release()
	release() // a second call must not disturb the next holder
	next, err := Exclusive(context.Background(), path, 0)
	require.NoError(t, err)
	release()
	_, err = Exclusive(context.Background(), path, 0)
	require.Error(t, err, "an old release must not free the lock of the new holder")
	next()
}

func TestShared_AllowsSharedAndBlocksExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	first, err := Shared(context.Background(), path, 0)
	require.NoError(t, err)
	second, err := Shared(context.Background(), path, 0)
	require.NoError(t, err)

	first()
	_, err = Exclusive(context.Background(), path, 0)
	require.Equal(t, CodeBusy, core.CodeOf(err), "one shared holder is left")
	second()
	release, err := Exclusive(context.Background(), path, 0)
	require.NoError(t, err)
	release()
}

func TestExclusive_WaitsForTheHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	release, err := Exclusive(context.Background(), path, 0)
	require.NoError(t, err)
	time.AfterFunc(150*time.Millisecond, release)

	start := time.Now()
	next, err := Exclusive(context.Background(), path, 10*time.Second)
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
	next()
}

func TestExclusive_StopsWaitingInTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	release, err := Exclusive(context.Background(), path, 0)
	require.NoError(t, err)
	defer release()

	start := time.Now()
	_, err = Exclusive(context.Background(), path, 200*time.Millisecond)
	require.Equal(t, CodeBusy, core.CodeOf(err))
	require.GreaterOrEqual(t, time.Since(start), 200*time.Millisecond)
	require.Less(t, time.Since(start), 5*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = Exclusive(ctx, path, time.Minute)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// A change outlives whoever asked for it, but only once it has begun.
func TestWithCaller(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	caller, leave := context.WithCancel(context.Background())
	ctx := WithCaller(context.Background(), caller)
	release, err := Exclusive(ctx, path, 0)
	require.NoError(t, err)

	time.AfterFunc(100*time.Millisecond, leave)
	_, err = Exclusive(ctx, path, time.Minute)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, CodeBusy, core.CodeOf(err))
	require.NoError(t, ctx.Err(), "what has begun goes on")

	release()
	_, err = Exclusive(ctx, path, time.Minute)
	require.ErrorIs(t, err, context.Canceled, "the lock is free, but nobody asks any more")
	release, err = Exclusive(context.Background(), path, 0)
	require.NoError(t, err, "giving up holds nothing")
	release()
}

func TestExclusive_FileIsPrivateAndNotASymlink(t *testing.T) {
	dir := t.TempDir()
	path := Path(filepath.Join(dir, "state.db"))
	require.Equal(t, filepath.Join(dir, FileName), path)
	release, err := Exclusive(context.Background(), path, 0)
	require.NoError(t, err)
	release()
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, fileMode, info.Mode().Perm())

	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(path, link))
	_, err = Exclusive(context.Background(), link, 0)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
	_, err = Exclusive(context.Background(), filepath.Join(dir, "missing", FileName), 0)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

func TestExclusive_TwoProcessesNeverInterleave(t *testing.T) {
	dir := t.TempDir()
	path, logPath := filepath.Join(dir, FileName), filepath.Join(dir, "log")
	a, b := helper(t, "sections", path, logPath), helper(t, "sections", path, logPath)
	require.NoError(t, a.Start())
	require.NoError(t, b.Start())
	require.NoError(t, a.Wait())
	require.NoError(t, b.Wait())

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.Len(t, lines, 100)
	seen := map[string]int{}
	for i := 0; i < len(lines); i += 2 {
		pid, ok := strings.CutPrefix(lines[i], "begin ")
		require.True(t, ok, "line %d: %q", i, lines[i])
		require.Equal(t, "end "+pid, lines[i+1], "another process got into the section")
		seen[pid]++
	}
	require.Len(t, seen, 2, "both processes must have taken part")
}

func TestExclusive_FreeAfterTheHolderIsKilled(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	holder := startHolder(t, path)
	_, err := Exclusive(context.Background(), path, 0)
	require.Equal(t, CodeBusy, core.CodeOf(err))

	require.NoError(t, holder.Process.Signal(syscall.SIGKILL))
	release, err := Exclusive(context.Background(), path, 5*time.Second)
	require.NoError(t, err)
	release()
}

func TestExclusive_ChildProcessDoesNotKeepTheLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	release, err := Exclusive(context.Background(), path, 0)
	require.NoError(t, err)
	child := exec.Command("sleep", "30")
	require.NoError(t, child.Start())
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()

	release()
	next, err := Exclusive(context.Background(), path, 0)
	require.NoError(t, err, "a command started under the lock must not hold it")
	next()
}
