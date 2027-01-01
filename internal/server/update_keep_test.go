package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

func newBinary(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "indiepg")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o755))
	return path
}

func requireContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, string(got))
}

// Files that the updater did not make stay as they are, whatever their name.
func TestKeepBinaryLeavesForeignFiles(t *testing.T) {
	binary := newBinary(t, "v1")
	for _, suffix := range []string{".previous", ".previous.tmp", ".previous-0123456789abcdef", ".previous-0123456789abcdef.tmp"} {
		require.NoError(t, os.WriteFile(binary+suffix, []byte("mine"), 0o600))
	}
	k, err := keepBinary(binary)
	require.NoError(t, err)
	requireContent(t, k.path, "v1")
	k.discardAll(binary)
	require.NoFileExists(t, k.path)
	requireContent(t, binary, "v1")
	for _, suffix := range []string{".previous", ".previous.tmp", ".previous-0123456789abcdef", ".previous-0123456789abcdef.tmp"} {
		requireContent(t, binary+suffix, "mine")
	}
}

// Even at the exact names that the updater wants, a foreign file or a link stops
// the update and keeps what it has.
func TestKeepBinaryStopsAtForeignFileInTheWay(t *testing.T) {
	probe := newBinary(t, "v1")
	k, err := keepBinary(probe)
	require.NoError(t, err)
	name := filepath.Base(k.path)

	for _, suffix := range []string{"", ".tmp"} {
		for _, link := range []bool{false, true} {
			binary := newBinary(t, "v1")
			at := filepath.Join(filepath.Dir(binary), name+suffix)
			mine := at
			if link {
				mine = filepath.Join(t.TempDir(), "mine")
				require.NoError(t, os.Symlink(mine, at))
			}
			require.NoError(t, os.WriteFile(mine, []byte("mine"), 0o600))

			_, err := keepBinary(binary)
			require.ErrorContains(t, err, "is in the way; nothing was changed")
			requireContent(t, mine, "mine")
			requireContent(t, binary, "v1")
			_, err = os.Lstat(at)
			require.NoError(t, err)
		}
	}
}

func TestOneUpdateAtATime(t *testing.T) {
	binary := newBinary(t, "the installed version")
	release, err := lockUpdates(binary)
	require.NoError(t, err)
	_, err = lockUpdates(binary)
	require.ErrorContains(t, err, "another update is running; nothing was changed")
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	release()
	release, err = lockUpdates(binary)
	require.NoError(t, err)
	release()
}

// Wherever an update was cut off, the next one has a complete way back.
func TestKeepBinaryAfterCrash(t *testing.T) {
	const content = "the installed version"
	probe := newBinary(t, content)
	k, err := keepBinary(probe)
	require.NoError(t, err)
	name := filepath.Base(k.path)

	for _, tc := range []struct {
		label string
		left  func(t *testing.T, kept string)
	}{
		{"copy just begun", func(t *testing.T, kept string) { require.NoError(t, os.WriteFile(kept+".tmp", nil, 0o755)) }},
		{"half a copy", func(t *testing.T, kept string) {
			require.NoError(t, os.WriteFile(kept+".tmp", []byte(content[:7]), 0o755))
		}},
		{"named, not tidied", func(t *testing.T, kept string) {
			require.NoError(t, os.WriteFile(kept+".tmp", []byte(content), 0o755))
			require.NoError(t, os.Link(kept+".tmp", kept))
		}},
		{"complete copy", func(t *testing.T, kept string) { require.NoError(t, os.WriteFile(kept, []byte(content), 0o755)) }},
	} {
		t.Run(tc.label, func(t *testing.T) {
			binary := newBinary(t, content)
			tc.left(t, filepath.Join(filepath.Dir(binary), name))
			k, err := keepBinary(binary)
			require.NoError(t, err)
			requireContent(t, k.path, content)

			require.NoError(t, os.WriteFile(binary, []byte("broken"), 0o755))
			require.NoError(t, k.putBack(binary))
			requireContent(t, binary, content)
		})
	}
}

// The copies of interrupted updates go once a version runs, and only those.
func TestDiscardAllRemovesEarlierCopies(t *testing.T) {
	binary := newBinary(t, "v1")
	first, err := keepBinary(binary)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(binary, []byte("v2"), 0o755))
	second, err := keepBinary(binary)
	require.NoError(t, err)
	require.NotEqual(t, first.path, second.path)
	requireContent(t, first.path, "v1") // still a way back until something runs

	second.discardAll(binary)
	require.NoFileExists(t, first.path)
	require.NoFileExists(t, second.path)
	requireContent(t, binary, "v2")
}

// The installer can stop after it removed the binary or wrote half of it.
func TestAfterFailedInstall(t *testing.T) {
	for _, tc := range []struct {
		label   string
		spoil   func(binary string) error
		putBack bool
	}{
		{"untouched", func(string) error { return nil }, false},
		{"half written", func(b string) error { return os.WriteFile(b, []byte("v"), 0o755) }, true},
		{"removed", os.Remove, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			binary := newBinary(t, "v1")
			k, err := keepBinary(binary)
			require.NoError(t, err)
			require.NoError(t, tc.spoil(binary))
			putBack, err := k.afterFailedInstall(binary)
			require.NoError(t, err)
			require.Equal(t, tc.putBack, putBack)
			requireContent(t, binary, "v1")
			require.NoFileExists(t, k.path)
		})
	}
}

// A copy that somebody changed is not started.
func TestPutBackRefusesChangedCopy(t *testing.T) {
	binary := newBinary(t, "v1")
	k, err := keepBinary(binary)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(k.path, []byte("other"), 0o755))
	require.Error(t, k.putBack(binary))
	requireContent(t, binary, "v1")
	k.discardAll(binary)
	requireContent(t, k.path, "other")
}
