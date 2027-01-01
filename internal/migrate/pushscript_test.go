package migrate

import (
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// runPushScript pipes migrate-push.sh into a shell, the way `curl … | sh -s --`
// does, with stand-ins for docker and curl. It returns the script's output, the
// uploaded files in order and the docker commands. meta is what the last query
// answers; oldPsql makes psql refuse \gexec.
func runPushScript(t *testing.T, meta string, oldPsql bool) (out string, uploads, docker []string, err error) {
	t.Helper()
	path := os.Getenv("INDIEPG_TEST_PUSH_SCRIPT")
	if path == "" {
		path = "../../scripts/migrate-push.sh"
	}
	script, err := os.Open(path)
	require.NoError(t, err)
	defer script.Close()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "answer"), []byte(meta), 0o600))
	if oldPsql {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "old"), nil, 0o600))
	}
	fakes := map[string]string{
		"docker": `#!/bin/sh
D="$(dirname "$0")"
echo "$*" >> "$D/docker.log"
in=""
case " $* " in *" -i "*) in="$(cat)" ;; esac
case "$*" in *pg_dump*) printf 'the dump'; exit 0 ;; esac
case "$in" in
	*json_build_object*) cat "$D/answer" ;;
	*'\gexec'*) [ ! -e "$D/old" ] || { echo 'invalid command \gexec' >&2; exit 3; }
		printf '%s\n' '\. 7' row row '\. end' ;;
esac
`,
		"curl": `#!/bin/sh
D="$(dirname "$0")"
for f; do :; done
cp "$f" "$D/upload.$(ls "$D" | grep -c '^upload')"
`,
	}
	for name, body := range fakes {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700))
	}
	cmd := osexec.Command("sh", "-s", "--", "--db", `a=b 'c`, "--docker", "pg",
		"--dump-url", "https://example.com/dump", "--meta-url", "https://example.com/meta")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "PGPASSWORD=", "INDIEPG_TMPDIR="+t.TempDir())
	cmd.Stdin = script
	raw, err := cmd.CombinedOutput()
	for _, name := range []string{"upload.0", "upload.1"} {
		if b, rerr := os.ReadFile(filepath.Join(dir, name)); rerr == nil {
			uploads = append(uploads, string(b))
		}
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "docker.log"))
	return string(raw), uploads, strings.Split(strings.TrimSpace(string(calls)), "\n"), err
}

func TestPushScript_runsToTheEndWhenPipedIntoAShell(t *testing.T) {
	out, uploads, docker, err := runPushScript(t, `{"schema_version":1,"tables":[]}`, false)
	require.NoError(t, err, out)
	require.Len(t, uploads, 2, out)
	require.Equal(t, "the dump", uploads[0])
	require.Contains(t, uploads[1], `"byte_size":8`)
	for _, call := range docker {
		require.Contains(t, call, `-d dbname='a=b \'c'`)
	}
}

// "sales" and "sales" with a line break after it are two databases.
func TestPushScript_keepsEveryCharacterOfTheName(t *testing.T) {
	script, err := os.ReadFile("../../scripts/migrate-push.sh")
	require.NoError(t, err)
	lines := regexp.MustCompile(`(?m)^DB_ARG=.*$`).FindAllString(string(script), -1)
	require.NotEmpty(t, lines)
	for name, want := range map[string]string{"sales": "sales", "sales\n\n": "sales\n\n", "a\nb ": "a\nb ", `x'\x`: `x\'\\x`} {
		out, err := osexec.Command("sh", "-c", "DB=$1\n"+strings.Join(lines, "\n")+"\nprintf %s \"$DB_ARG\"", "sh", name).Output()
		require.NoError(t, err)
		require.Equal(t, "dbname='"+want+"'", string(out))
	}
}

func TestPushScript_stopsBeforeTheUploadThePanelWouldRefuse(t *testing.T) {
	big := `{"schema_version":1,"pg_version":"` + strings.Repeat("x", int(MaxDropMetaBytes)) + `"}`
	out, uploads, _, err := runPushScript(t, big, false)
	require.Error(t, err)
	require.Empty(t, uploads)
	require.Contains(t, out, "1 MiB")
}

func TestPushScript_checksPsqlBeforeTheDump(t *testing.T) {
	out, uploads, docker, err := runPushScript(t, `{}`, true)
	require.Error(t, err)
	require.Empty(t, uploads)
	require.Contains(t, out, "psql 9.6")
	require.NotContains(t, strings.Join(docker, "\n"), "pg_dump")
}
