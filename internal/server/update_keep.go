package server

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// keptBinary is a copy of the installed binary next to it, the way back of an
// update. Its name says what is in it: a file of that name with that content is
// the updater's own, whenever it was made, and any other file is left alone.
type keptBinary struct {
	path string // <binary>.previous-<start of the SHA-256>
	sum  [sha256.Size]byte
}

var keptName = regexp.MustCompile(`\.previous-([0-9a-f]{16})$`)

// lockUpdates lets one update at a time work on the installed binary, from the copy
// until the new version runs. The lock is on the binary's directory, so it needs no
// file, and it ends with the process.
func lockUpdates(binary string) (release func(), err error) {
	dir, err := os.Open(filepath.Dir(binary))
	if err != nil {
		return nil, core.ExecError("update: cannot open the directory of the installed binary; nothing was changed").Wrap(err)
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = dir.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, core.ExecError("update: cannot lock the directory of the installed binary; nothing was changed").Wrap(err)
		}
		return nil, core.ConflictError("update: another update is running; nothing was changed").Wrap(err)
	}
	return func() { _ = dir.Close() }, nil
}

// keepBinary makes the copy, or takes the one an interrupted update left. It is
// complete once it has its name. Until then it is <name>.tmp.
func keepBinary(binary string) (keptBinary, error) {
	fail := func(err error) (keptBinary, error) {
		return keptBinary{}, core.ExecError("update: cannot keep a copy of the installed binary; nothing was changed").
			WithHint("it needs free disk space next to " + binary).Wrap(err)
	}
	inTheWay := func(path string) (keptBinary, error) {
		return keptBinary{}, core.ConflictError("update: the file %s is in the way; nothing was changed", path).
			WithHint("the updater did not make it like this; move it away")
	}
	content, err := os.ReadFile(binary)
	if err != nil {
		return keptBinary{}, core.ExecError("update: cannot read the installed binary").Wrap(err)
	}
	k := keptBinary{sum: sha256.Sum256(content)}
	k.path = fmt.Sprintf("%s.previous-%x", binary, k.sum[:8])
	if _, err := os.Lstat(k.path); err == nil {
		if !k.intact() {
			return inTheWay(k.path)
		}
		return k, nil
	}

	partial := k.path + ".tmp"
	f, err := os.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0o755)
	if errors.Is(err, fs.ErrExist) {
		// What an interrupted update left is the beginning of the same content.
		if f, err = os.OpenFile(partial, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0); err != nil {
			return inTheWay(partial)
		}
		info, statErr := f.Stat()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > int64(len(content)) {
			_ = f.Close()
			return inTheWay(partial)
		}
		if there, readErr := io.ReadAll(f); readErr != nil || !bytes.HasPrefix(content, there) {
			_ = f.Close()
			return inTheWay(partial)
		}
	} else if err != nil {
		return fail(err)
	}
	defer func() { _ = f.Close() }()
	_, err = f.WriteAt(content, 0)
	if err = errors.Join(err, f.Chmod(0o755), f.Sync()); err == nil {
		// Unlike a rename, a link never replaces a file.
		err = os.Link(partial, k.path)
	}
	if rmErr := os.Remove(partial); err == nil {
		err = rmErr
	}
	if err == nil {
		err = syncDir(filepath.Dir(binary))
	}
	if err != nil {
		return fail(err)
	}
	return k, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// sumOf hashes a regular file, and no file behind a link.
func sumOf(path string) (sum [sha256.Size]byte, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return sum, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return sum, errors.Join(err, core.ConflictError("%s is not a regular file", path))
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	return [sha256.Size]byte(h.Sum(nil)), nil
}

func (k keptBinary) intact() bool {
	sum, err := sumOf(k.path)
	return err == nil && sum == k.sum
}

// putBack makes the copy the installed binary again.
func (k keptBinary) putBack(binary string) error {
	if !k.intact() {
		return core.ExecError("the copy %s is gone or was changed", k.path)
	}
	if err := os.Rename(k.path, binary); err != nil {
		return err
	}
	return syncDir(filepath.Dir(binary))
}

// afterFailedInstall leaves the binary as it was: the installer may have stopped
// before it touched it, or half way. It reports whether the copy was needed.
func (k keptBinary) afterFailedInstall(binary string) (putBack bool, err error) {
	if sum, err := sumOf(binary); err == nil && sum == k.sum {
		k.discard()
		return false, nil
	}
	return true, k.putBack(binary)
}

// discard removes the copy once nobody needs it.
func (k keptBinary) discard() {
	if k.intact() {
		_ = os.Remove(k.path)
	}
}

// discardAll also removes the copies that interrupted updates left. A copy is
// told by its name and its content together.
func (k keptBinary) discardAll(binary string) {
	k.discard()
	entries, err := os.ReadDir(filepath.Dir(binary))
	if err != nil {
		return
	}
	for _, e := range entries {
		m := keptName.FindStringSubmatch(e.Name())
		if m == nil || e.Name() != filepath.Base(binary)+m[0] {
			continue
		}
		path := filepath.Join(filepath.Dir(binary), e.Name())
		if sum, err := sumOf(path); err == nil && fmt.Sprintf("%x", sum[:8]) == m[1] {
			_ = os.Remove(path)
		}
	}
}
