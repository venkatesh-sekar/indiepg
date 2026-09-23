package backup

import (
	"context"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

const (
	// defaultConfDir is where pgBackRest looks for its config by default. indiepg
	// writes a single managed file here.
	defaultConfDir = "/etc/pgbackrest"
	// confFileName is the managed config file name within confDir.
	confFileName = "pgbackrest.conf"
	// confFileMode is owner read/write only: the file carries the S3 secret (and,
	// when enabled, the repo cipher passphrase), so no group/other access.
	confFileMode os.FileMode = 0o600
	// confDirMode is the managed directory mode (no secrets in the dir itself).
	confDirMode os.FileMode = 0o755
	// localRepoDirMode is the mode for a local (posix) pgBackRest repository
	// directory. It holds backup data, so it is owner-only (the postgres user):
	// no group/other access.
	localRepoDirMode os.FileMode = 0o700
	// backupSuffix names the copy of the previous managed config kept on every
	// rewrite. pgBackRest only reads pgbackrest.conf and conf.d/*.conf, so the
	// .bak is inert.
	backupSuffix = ".bak"
	// repoProbeTimeout bounds RepoHoldsStanza's S3 existence check.
	repoProbeTimeout = 30 * time.Second
	// stanzaCreateTimeout bounds the stanza-create call, which reaches the repo.
	stanzaCreateTimeout = 2 * time.Minute
	// stanzaCheckTimeout bounds `pgbackrest check`, which forces a WAL switch and
	// waits for the segment to be archived.
	stanzaCheckTimeout = 5 * time.Minute
)

// ConfigPath is the absolute path to the managed pgBackRest config file.
func (m *Manager) ConfigPath() string {
	return filepath.Join(m.confDir, confFileName)
}

// EnsureConfigured renders the pgBackRest config from p, writes it to the
// managed config file (0600, owned by the pgBackRest OS user), and — when the
// file actually changed — runs `pgbackrest stanza-create` so the repository is
// initialized. It returns whether the config changed.
//
// Safety properties:
//   - It NEVER overwrites a config file that lacks indiepg's managed marker, so
//     an operator's hand-written /etc/pgbackrest/pgbackrest.conf is preserved and
//     surfaced as a conflict rather than clobbered.
//   - The file is written atomically (temp + rename) at 0600 and chown'd to the
//     pgBackRest user; under root a failed chown is fatal (a root-owned 0600 file
//     the postgres process cannot read would silently break every backup).
//   - The rendered text is deterministic, so an unchanged config is a no-op and
//     does not re-run stanza-create.
func (m *Manager) EnsureConfigured(ctx context.Context, p ConfigParams) (bool, error) {
	changed, err := m.EnsureConfig(ctx, p)
	if err != nil {
		return false, err
	}
	if changed {
		if err := m.StanzaCreate(ctx, p.Stanza); err != nil {
			return false, err
		}
	}
	return changed, nil
}

// EnsureConfig renders and installs the managed pgBackRest config (and the local
// repo dir) from p, WITHOUT running stanza-create. It returns whether the file
// changed. It is split from stanza-create so the server can enable Postgres WAL
// archiving (and restart Postgres) BETWEEN writing the config and initializing
// the repository — the order pgBackRest requires (a stanza/backup fails with
// "archive_mode must be enabled" if archiving is not yet on).
//
// Safety properties are unchanged: a config file lacking indiepg's marker is
// never clobbered, the write is atomic at 0600 owned by the pgBackRest user, and
// an unchanged (deterministic) render is a no-op.
func (m *Manager) EnsureConfig(ctx context.Context, p ConfigParams) (bool, error) {
	if m.runner == nil {
		return false, core.InternalError("backup: EnsureConfig requires a Runner")
	}

	desired, err := RenderConfig(p)
	if err != nil {
		return false, err
	}

	path := m.ConfigPath()
	existing, err := readNoFollow(path)
	switch {
	case err == nil:
		// A file we did not write is sacrosanct: do not clobber operator config.
		if !HasManagedMarker(string(existing)) {
			return false, core.ConflictError(
				"refusing to overwrite existing pgBackRest config %q that indiepg did not create", path,
			).WithHint("move or remove the hand-written config (or its repo settings into /etc/pgbackrest/conf.d/) so indiepg can manage it")
		}
		if string(existing) == desired {
			return false, nil // already current; no rewrite.
		}
	case os.IsNotExist(err):
		// First write; fall through.
	default:
		return false, core.InternalError("backup: read pgBackRest config %q", path).Wrap(err)
	}

	// Keep the config being replaced as a .bak (same 0600 mode and owner, written
	// atomically) so a bad change can be rolled back by hand. It is also the only
	// remaining copy of the old repo's cipher passphrase once the repo moves on.
	if existing != nil {
		if err := m.writeConfigFile(path+backupSuffix, existing); err != nil {
			return false, err
		}
	}
	if err := m.writeConfigFile(path, []byte(desired)); err != nil {
		return false, err
	}

	// A local (posix) repo lives under a directory the postgres user must own and
	// write. The Debian pgBackRest package does not create /var/lib/pgbackrest, and
	// its parent (/var/lib) is root-owned, so without this stanza-create/backup —
	// which run as the postgres user — fail to create the repo. No-op for S3.
	if err := m.ensureLocalRepoDir(p); err != nil {
		return false, err
	}

	m.log.InfoCtx(ctx, "wrote pgBackRest config", "stanza", p.Stanza, "path", path, "remote", p.RemoteConfigured())
	return true, nil
}

// StanzaCreate initializes the pgBackRest repository for the stanza using the
// managed config. It is idempotent in pgBackRest (a no-op when the stanza already
// exists with matching settings), so it is safe to call on every provisioning
// pass.
func (m *Manager) StanzaCreate(ctx context.Context, stanza string) error {
	if m.runner == nil {
		return core.InternalError("backup: StanzaCreate requires a Runner")
	}
	return m.stanzaCreate(ctx, stanza, m.ConfigPath())
}

// ConfigInstalled reports whether indiepg's managed pgBackRest config is on
// disk. The server writes it immediately before enabling WAL archiving and
// running stanza-create, so its presence means the current repo may already
// hold archive/backup metadata written with the current cipher settings. A
// missing file (or one indiepg did not write) reports false.
func (m *Manager) ConfigInstalled() (bool, error) {
	data, err := readNoFollow(m.ConfigPath())
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, core.InternalError("backup: read pgBackRest config %q", m.ConfigPath()).Wrap(err)
	}
	return HasManagedMarker(string(data)), nil
}

// RepoHoldsStanza reports whether the repository p points at (S3 when a remote
// target is set, otherwise the local repo path) already holds metadata for
// p.Stanza, i.e. stanza-create has run there and its info files are encrypted
// (or not) with whatever cipher was in force at the time. It looks for the
// stanza's archive.info or backup.info. Any failure to find out (network,
// permissions) is returned as an error so callers can fail closed; only a
// definite absence reports false. No secret is logged.
func (m *Manager) RepoHoldsStanza(ctx context.Context, p ConfigParams) (bool, error) {
	if err := validateStanza(p.Stanza); err != nil {
		return false, err
	}
	rels := []string{"archive/" + p.Stanza + "/archive.info", "backup/" + p.Stanza + "/backup.info"}

	if !p.RemoteConfigured() {
		root := p.localRepoPath()
		for _, rel := range rels {
			_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
			if err == nil {
				return true, nil
			}
			if !os.IsNotExist(err) {
				return false, core.InternalError("backup: check local repo %q for an existing stanza", root).Wrap(err)
			}
		}
		return false, nil
	}

	store, err := NewS3ObjectStore(S3StoreParams{
		Endpoint:  p.Endpoint,
		Region:    p.Region,
		Bucket:    p.Bucket,
		AccessKey: p.AccessKey,
		SecretKey: p.SecretKey,
		UseSSL:    p.UseSSL,
		PathStyle: normalizeURIStyle(p.URIStyle) == "path",
	})
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, repoProbeTimeout)
	defer cancel()
	base := strings.TrimPrefix(normalizeRepoPath(p.Prefix), "/")
	for _, rel := range rels {
		key := rel
		if base != "" {
			key = base + "/" + rel
		}
		_, exists, err := store.StatObject(ctx, key)
		if err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}
	return false, nil
}

// readNoFollow reads the config file refusing to traverse a symlink at the
// final path component (O_NOFOLLOW). A symlink planted at the config path —
// pointing at, say, /etc/shadow — therefore errors loudly instead of being read
// (and potentially mis-classified by the managed-marker guard). A missing file
// returns an os.IsNotExist error, which the caller treats as a first write.
func readNoFollow(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

// writeConfigFile creates confDir if needed and atomically replaces the config
// file with data at confFileMode, owned by the pgBackRest user.
func (m *Manager) writeConfigFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, confDirMode); err != nil {
		return core.InternalError("backup: create config dir %q", dir).Wrap(err)
	}

	tmp, err := os.CreateTemp(dir, ".indiepg-pgbackrest-*.tmp")
	if err != nil {
		return core.InternalError("backup: create temp config in %q", dir).Wrap(err)
	}
	tmpName := tmp.Name()
	// Best-effort cleanup if we bail before the rename (no-op once renamed).
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return core.InternalError("backup: write temp config").Wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return core.InternalError("backup: close temp config").Wrap(err)
	}

	// Tighten perms BEFORE the secret-bearing file is linked into place. CreateTemp
	// already makes it 0600, but we set it explicitly so the invariant is local.
	if err := os.Chmod(tmpName, confFileMode); err != nil {
		return core.InternalError("backup: chmod temp config").Wrap(err)
	}
	if err := chownToPGUser(tmpName); err != nil {
		return err
	}

	if err := os.Rename(tmpName, path); err != nil {
		return core.InternalError("backup: install config %q", path).Wrap(err)
	}
	return nil
}

// ensureLocalRepoDir creates the local (posix) repository directory and hands it
// to the pgBackRest OS user so the non-root backup process can write the repo. It
// is a no-op for a remote (S3) repo, which has no on-disk repository. Under root a
// failed chown is fatal (a root-owned dir the postgres user cannot write would
// silently break every local backup); off-root the chown is best-effort, matching
// chownToPGUser.
func (m *Manager) ensureLocalRepoDir(p ConfigParams) error {
	if p.RemoteConfigured() {
		return nil
	}
	dir := p.localRepoPath()
	if err := os.MkdirAll(dir, localRepoDirMode); err != nil {
		return core.InternalError("backup: create local repo dir %q", dir).Wrap(err)
	}
	// Tighten the mode explicitly: MkdirAll honors umask, so the created dir may be
	// looser than intended. The repo holds backup data — keep it owner-only.
	if err := os.Chmod(dir, localRepoDirMode); err != nil {
		return core.InternalError("backup: chmod local repo dir %q", dir).Wrap(err)
	}
	return chownToPGUser(dir)
}

// chownToPGUser hands the file to the pgBackRest OS user so the (non-root)
// postgres process can read it. Under root a failure is fatal: a root-owned 0600
// config the postgres user cannot read would break every backup silently. When
// not running as root (tests, hands-on dev) the chown is best-effort — the
// process likely already owns the file — and a failure is logged, not fatal.
func chownToPGUser(path string) error {
	uid, gid, lookupErr := pgUserIDs()
	if lookupErr == nil {
		if err := os.Chown(path, uid, gid); err != nil {
			if os.Geteuid() == 0 {
				return core.InternalError("backup: chown config to %s", pgUser).Wrap(err)
			}
			// Non-root: cannot chown to another user; rely on existing ownership.
			return nil
		}
		return nil
	}
	if os.Geteuid() == 0 {
		return core.InternalError("backup: resolve %s OS user for config ownership", pgUser).Wrap(lookupErr)
	}
	return nil
}

// pgUserIDs resolves the numeric uid/gid of the pgBackRest OS user.
func pgUserIDs() (int, int, error) {
	u, err := user.Lookup(pgUser)
	if err != nil {
		return 0, 0, err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}

// stanzaCreate initializes the repository for the stanza. It is idempotent in
// pgBackRest (a no-op when the stanza already exists with matching settings) and
// is pointed explicitly at the managed config file so it never picks up a
// different one. The argv carries no secret (those live in the 0600 file), so it
// is not marked Sensitive.
func (m *Manager) stanzaCreate(ctx context.Context, stanza, configPath string) error {
	return m.runStanzaCommand(ctx, stanza, configPath, "stanza-create", stanzaCreateTimeout,
		func(stderr string) string { return stanzaCreateHint(stanza, stderr) })
}

// StanzaUpgrade updates the repository's stanza metadata to the running cluster
// after a PostgreSQL major upgrade (new version and system id), or back to the
// old cluster after that upgrade is rolled back. Without it every
// archive-push fails with a mismatch, WAL piles up in pg_wal and backups
// silently stop. Like StanzaCreate it uses the managed config, whose pg1-path
// must already point at the new cluster.
func (m *Manager) StanzaUpgrade(ctx context.Context, stanza string) error {
	if m.runner == nil {
		return core.InternalError("backup: StanzaUpgrade requires a Runner")
	}
	return m.runStanzaCommand(ctx, stanza, m.ConfigPath(), "stanza-upgrade", stanzaCreateTimeout, staticHint(
		"verify Postgres is running and the managed pgBackRest config points at its data directory, "+
			"then run `pgbackrest --stanza="+stanza+" stanza-upgrade`"))
}

// Check runs `pgbackrest check`, which confirms the stanza matches the running
// cluster and that WAL archiving actually reaches the repo.
func (m *Manager) Check(ctx context.Context, stanza string) error {
	if m.runner == nil {
		return core.InternalError("backup: Check requires a Runner")
	}
	return m.runStanzaCommand(ctx, stanza, m.ConfigPath(), "check", stanzaCheckTimeout, staticHint(
		"WAL archiving is not reaching the backup repo; check archive_command and the repo, "+
			"then run `pgbackrest --stanza="+stanza+" check`"))
}

// runStanzaCommand runs `pgbackrest --config=<path> --stanza=<stanza> <command>`
// as the postgres user. The argv carries no secret (those live in the 0600
// file), so it is not marked Sensitive. hint builds the operator guidance from
// the command's stderr, so a hint can depend on the precise failure.
func (m *Manager) runStanzaCommand(ctx context.Context, stanza, configPath, command string, timeout time.Duration, hint func(stderr string) string) error {
	if err := validateStanza(stanza); err != nil {
		return err
	}
	_, err := m.runner.Run(ctx, exec.RunSpec{
		Name:    pgbackrestBin,
		Args:    []string{"--config=" + configPath, "--stanza=" + stanza, command},
		AsUser:  pgUser,
		Timeout: timeout,
	})
	if err != nil {
		stderr := ""
		if inner, ok := core.AsError(err); ok {
			stderr, _ = inner.Details["stderr"].(string)
		}
		out := core.ExecError("backup: %s for %q failed", command, stanza).WithHint(hint(stderr))
		// Lift the underlying command's stderr (the precise reason) onto this error
		// so it reaches the operator at the point of configuration (the settings
		// save doubles as a connection test), not only the backup-history row.
		if stderr != "" {
			out = out.WithDetail("stderr", stderr)
		}
		return out.Wrap(err)
	}
	return nil
}

// staticHint is a runStanzaCommand hint that ignores stderr.
func staticHint(h string) func(string) string { return func(string) string { return h } }

// stanzaCreateHint is the operator guidance for a failed stanza-create. Most
// failures are harmless and transient (a running backup holds the stanza lock, a
// wrong or rotated S3 key, an unreachable endpoint), so the default hint is
// neutral. stanza-delete permanently deletes every backup and WAL archive in the
// repo, so it is mentioned only when pgBackRest reports a partially initialized
// repo (an info file missing, error [055]), and then with an explicit warning.
func stanzaCreateHint(stanza, stderr string) string {
	hint := "verify Postgres is running and the S3 endpoint, bucket and credentials are correct; " +
		"if a running backup holds the lock, wait for it to finish and retry"
	if strings.Contains(stderr, "[055]") && strings.Contains(stderr, ".info") {
		hint += ". The repo looks partially initialized (an info file is missing). Only if this repo holds " +
			"no backups you need, `pgbackrest --stanza=" + stanza + " stanza-delete` resets it: " +
			"WARNING, stanza-delete permanently deletes ALL backups and WAL archives in this repo"
	}
	return hint
}
