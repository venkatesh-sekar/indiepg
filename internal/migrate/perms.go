package migrate

import (
	"os"
	"os/user"
	"strconv"
)

// localRestoreOSUser is the OS user pg_restore/psql run as for a LOCAL restore
// (see the engine's asUser handling). A staged dump on disk must be readable by
// it for the restore to succeed.
const localRestoreOSUser = "postgres"

// restrictDumpToRestoreUser hardens a staged database dump so no unrelated local
// OS account can read it. A dump is the full plaintext contents of a database —
// every table, including any secrets/PII/credentials stored in the data — so it
// must never be world-readable, yet the LOCAL restore runs pg_restore as the
// "postgres" OS user and still has to read it.
//
// So hand the file to that user (chown) and restrict it to the owner only
// (0600): the postgres restore user can read it, root can always read it (so the
// panel's own checksum/stat still work), and every other local account is shut
// out. If the panel lacks the privilege to chown (an unprivileged deployment),
// fall back to the previous world-readable mode so a restore never breaks — the
// dump still lives in a 0711, non-listable per-job dir and is removed when the
// job ends. Best-effort hardening, never a hard failure.
func restrictDumpToRestoreUser(path string) error {
	if u, err := user.Lookup(localRestoreOSUser); err == nil {
		if uid, convErr := strconv.Atoi(u.Uid); convErr == nil {
			gid, _ := strconv.Atoi(u.Gid)
			if chErr := os.Chown(path, uid, gid); chErr == nil {
				return os.Chmod(path, 0o600)
			}
		}
	}
	return os.Chmod(path, 0o644)
}
