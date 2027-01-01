package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
)

// The panel and the "indiepg db" commands share a lock file (package oplock). A
// panel from before it existed takes no notice of it, and so does one that uses
// another state directory. So a panel that takes part keeps the file open for as
// long as it runs, and a command that is about to change something looks for
// running panels that do not have it open.

// openLockFile opens the lock file without locking it.
func openLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
}

// panelStartWait is how long a panel that was just started may take to open the
// lock file.
const panelStartWait = 3 * time.Second

// CheckPanelSharesLock fails with a safety error if a panel runs on this machine
// that does not use the lock next to statePath. No panel at all is fine.
func CheckPanelSharesLock(ctx context.Context, statePath string) error {
	return checkPanels(ctx, "/proc", statePath, panelStartWait)
}

func checkPanels(ctx context.Context, proc, statePath string, wait time.Duration) error {
	lock := oplock.Path(statePath)
	deadline := time.Now().Add(wait)
	for {
		pid, err := panelWithoutLock(proc, statePath, lock)
		if err != nil {
			return core.InternalError("look for a running panel").Wrap(err)
		}
		if pid == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return refused(fmt.Sprintf("the running panel (process %d) does not use the lock %s, so the two could change the same thing at once; nothing was changed", pid, lock),
				"it was started from an older version of indiepg, or with another --state file; restart it (systemctl restart indiepg, PostgreSQL and the pooler keep running) and try again")
		}
		select {
		case <-ctx.Done():
			return refused("interrupted; nothing was changed", "")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func refused(message, hint string) error {
	return &core.Error{Code: core.CodeSafety, Message: message, Hint: hint}
}

// panelWithoutLock returns the process id of a panel that does not have the lock
// file open, or 0. Panels inside containers have their own Postgres and their
// own process ids; they do not count.
func panelWithoutLock(proc, statePath, lock string) (int, error) {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return 0, err
	}
	stateInfo, err := os.Stat(statePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	lockInfo, err := os.Stat(lock)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	home, err := os.Readlink(filepath.Join(proc, "self", "ns", "pid"))
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		dir := filepath.Join(proc, e.Name())
		cmdline, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil {
			continue // gone
		}
		// A panel whose binary was renamed is known by the state file it has open.
		program, command := programAndCommand(cmdline)
		if command != "serve" || !strings.HasPrefix(program, "indiepg") && (stateInfo == nil || !hasOpen(filepath.Join(dir, "fd"), stateInfo)) {
			continue
		}
		if ns, err := os.Readlink(filepath.Join(dir, "ns", "pid")); err != nil || ns != home {
			if errors.Is(err, os.ErrNotExist) || err == nil {
				continue
			}
			return 0, err
		}
		if lockInfo == nil || !hasOpen(filepath.Join(dir, "fd"), lockInfo) {
			if _, err := os.Stat(dir); err != nil {
				continue // it ended meanwhile
			}
			return pid, nil
		}
	}
	return 0, nil
}

// programAndCommand splits a process's command line into the name of the program
// and its subcommand. The flags that can stand before the subcommand are those of
// the root command, and each takes a value.
func programAndCommand(cmdline []byte) (program, command string) {
	args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
	program = filepath.Base(args[0])
	for args = args[1:]; len(args) > 0; args = args[1:] {
		if !strings.HasPrefix(args[0], "-") {
			return program, args[0]
		}
		if !strings.Contains(args[0], "=") && len(args) > 1 {
			args = args[1:]
		}
	}
	return program, ""
}

func hasOpen(fdDir string, want os.FileInfo) bool {
	fds, err := os.ReadDir(fdDir)
	if err != nil {
		return false
	}
	for _, fd := range fds {
		// Stat follows the link to the open file itself, not to its name.
		if info, err := os.Stat(filepath.Join(fdDir, fd.Name())); err == nil && os.SameFile(info, want) {
			return true
		}
	}
	return false
}
