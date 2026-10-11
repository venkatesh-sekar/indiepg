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
// fall back to a world-readable mode so a restore as postgres never breaks; the
// dump then still lives in the per-job work dir (see the server's jobWorkDir) and
// is removed when the job ends. Best-effort hardening, never a hard failure.
func restrictDumpToRestoreUser(path string) error {
	if uid, gid, ok := restoreUserIDs(); ok {
		if chErr := os.Chown(path, uid, gid); chErr == nil {
			return os.Chmod(path, 0o600)
		}
	}
	return os.Chmod(path, 0o644)
}

// restoreUserIDs returns the uid/gid of the local restore user, or ok=false when
// it does not exist (an unprivileged dev box).
func restoreUserIDs() (uid, gid int, ok bool) {
	u, err := user.Lookup(localRestoreOSUser)
	if err != nil {
		return 0, 0, false
	}
	uid, uerr := strconv.Atoi(u.Uid)
	gid, gerr := strconv.Atoi(u.Gid)
	if uerr != nil || gerr != nil {
		return 0, 0, false
	}
	return uid, gid, true
}

// createPrivateFile creates (or truncates) path as an owner-only 0600 file BEFORE
// a tool writes a dump or role script into it. pg_dump, pg_dumpall and the S3
// download all keep the mode of an existing file, so pre-creating it means the
// contents are never readable by other local accounts, not even for the moment
// between the tool creating the file under the default umask and a later chmod.
// The file is handed to the postgres OS user when possible, so a tool running as
// postgres (a dump of a local source) can open it; root can always write it.
func createPrivateFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// O_CREATE's mode only applies to a new file; force it for a pre-existing one.
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	if uid, gid, ok := restoreUserIDs(); ok {
		_ = os.Chown(path, uid, gid) // best-effort: an unprivileged panel cannot chown
	}
	return nil
}
