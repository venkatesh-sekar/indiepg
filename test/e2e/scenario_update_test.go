//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/test/e2e/harness"
)

// releaseServer is a stand-in for curl that serves the installer and the release from
// /root/release instead of GitHub.
const releaseServer = `#!/bin/sh
out=/dev/stdout
while [ $# -gt 0 ]; do
	case "$1" in
	-o) out="$2"; shift ;;
	https://*) url="$1" ;;
	esac
	shift
done
file="/root/release/$(basename "$url")"
[ -f "$file" ] || { echo "curl: (22) 404: $url" >&2; exit 22; }
cat "$file" > "$out"
`

// TestUpdateThatDoesNotStart runs `indiepg update` with real systemd:
//
//  1. to a version that crashes at its start: the command fails and says so, the old
//     version is back and serves;
//  2. to a version that does not run at all: the panel is not even restarted;
//  3. killed while it waits for the panel: the copy it named is the way back;
//  4. to a version that works: the command succeeds and leaves no copy behind.
//
// Files with similar names that are not the updater's stay as they are.
func TestUpdateThatDoesNotStart(t *testing.T) {
	t.Parallel()
	env := harness.Up(t, harness.Options{Image: harness.ImagePreinstalled})
	b := newDBBox(t, env)

	write := func(path, mode, content string) {
		t.Helper()
		_, stderr, exit := b.exec(content, "sh", "-c", "mkdir -p $(dirname "+path+") && cat > "+path+" && chmod "+mode+" "+path)
		require.Zero(t, exit, stderr)
	}
	release := func(version, serve string) {
		t.Helper()
		script := "#!/bin/sh\n[ \"$1\" = version ] && { echo " + version + "; exit 0; }\n" + serve + "\n"
		for _, arch := range []string{"amd64", "arm64"} {
			write("/root/release/indiepg_linux_"+arch, "0644", script)
		}
	}
	installer, err := os.ReadFile(filepath.Join("..", "..", "scripts", "install.sh"))
	require.NoError(t, err)
	write("/root/release/install.sh", "0644", string(installer))
	write("/usr/local/sbin/curl", "0755", releaseServer)
	b.sh("cp /usr/local/bin/indiepg /root/indiepg-real")
	b.sh("cd /usr/local/bin && echo mine > indiepg.previous && echo mine > indiepg.previous.tmp")
	requireNoCopies := func() {
		t.Helper()
		b.sh(`cd /usr/local/bin && test "$(echo indiepg.*)" = "indiepg.previous indiepg.previous.tmp"`)
		b.sh(`cd /usr/local/bin && test "$(cat indiepg.previous indiepg.previous.tmp)" = "$(printf 'mine\nmine')"`)
	}

	mainPID := func() string { return strings.TrimSpace(b.sh("systemctl show --value -p MainPID indiepg")) }
	requireOldPanel := func() {
		t.Helper()
		b.sh("cmp /usr/local/bin/indiepg /root/indiepg-real && test -x /usr/local/bin/indiepg")
		requireNoCopies()
		b.sh("cmp /proc/" + mainPID() + "/exe /root/indiepg-real")
		b.env.AwaitReady(10 * time.Second)
	}

	release("v99.0.0", `echo "cannot start" >&2; exit 1`)
	// As while the panel restores a backup.
	untouched := mainPID()
	stdout, stderr, exit := b.exec("", "flock", "--shared", "--nonblock", "/var/lib/indiepg/update.lock", "indiepg", "update", "--version", "v99.0.0")
	require.NotZero(t, exit, stdout)
	require.Contains(t, stderr, "indiepg cannot be updated now")
	require.Equal(t, untouched, mainPID(), "the panel must not be restarted")
	requireOldPanel()

	stdout, stderr, exit = b.exec("", "indiepg", "update", "--version", "v99.0.0")
	require.NotZero(t, exit, stdout)
	require.Contains(t, stderr, "indiepg v99.0.0 does not run")
	require.Contains(t, stderr, "was put back and is running")
	require.NotContains(t, stdout, "indiepg updated")
	require.Contains(t, b.sh("journalctl --no-pager -o cat -u indiepg"), "cannot start")
	requireOldPanel()

	pid := mainPID()
	release("v99.0.1", "exit 1")
	b.sh(`sed -i 's/^\[ "$1" = version \].*/exit 126/' /root/release/indiepg_linux_*`)
	stdout, stderr, exit = b.exec("", "indiepg", "update", "--version", "v99.0.1")
	require.NotZero(t, exit, stdout)
	require.Contains(t, stderr, "the previous binary was put back")
	require.Equal(t, pid, mainPID(), "the panel must not be restarted")
	requireOldPanel()

	release("v99.0.3", "exec sleep 1000")
	b.sh(`setsid indiepg update --version v99.0.3 >/root/killed.log 2>&1 &
		until pgrep -x sleep -P 1 >/dev/null; do kill -0 $! || exit 1; sleep 0.2; done
		pgrep -x sleep -P 1 && pkill -9 -f '^indiepg update'`)
	b.sh("! cmp -s /usr/local/bin/indiepg /root/indiepg-real")
	b.sh(`mv "$(sed -n 's/.*the previous one is kept as //p' /root/killed.log)" /usr/local/bin/indiepg && systemctl restart indiepg`)
	b.env.AwaitReady(90 * time.Second)
	requireOldPanel()

	release("v99.0.2", `exec /root/indiepg-real "$@"`)
	stdout, stderr, exit = b.exec("", "indiepg", "update", "--version", "v99.0.2")
	require.Zero(t, exit, stderr)
	require.Contains(t, stdout, "v99.0.2")
	require.Contains(t, stdout, "and the panel answers")
	require.Contains(t, b.sh("indiepg version"), "v99.0.2")
	requireNoCopies()
	b.env.AwaitReady(10 * time.Second)
}
