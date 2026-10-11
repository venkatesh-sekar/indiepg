package pg

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// pg_hba.conf / pg_ident.conf authentication for the panel's dedicated roles.
//
// The panel connects to its managed Postgres over the LOCAL unix socket as two
// dedicated, non-superuser roles (ReadOnlyRole, AdminRole). Those roles have no
// matching OS user and no password, by design. The panel runs as root (the
// systemd unit has no User= line), so it authenticates with peer auth plus a
// user-name map: pg_ident.conf maps ONLY the OS user root to the two panel
// roles, and pg_hba.conf routes those two roles on the local socket through
// that map. Any other local OS user (e.g. a compromised web app) is rejected
// when it asks for a panel role. Nothing here ever emits trust.
//
// Both files carry an indiepg managed marker block. Older releases wrote a
// trust block between the same pg_hba.conf markers; EnsureSocketAuth rewrites
// the content between the markers, so an existing install is migrated in place.

const (
	hbaMarkerBegin = "# >>> indiepg managed (socket auth for panel roles) — do not edit >>>"
	hbaMarkerEnd   = "# <<< indiepg managed <<<"

	identMarkerBegin = "# >>> indiepg managed (panel role ident map) — do not edit >>>"
	identMarkerEnd   = "# <<< indiepg managed ident map <<<"

	// identMapName is the pg_ident.conf map the managed pg_hba rules reference.
	identMapName = "indiepg"
	// panelOSUser is the only OS user allowed to log in as the panel roles: the
	// root-run indiepg service.
	panelOSUser = "root"

	// socketAuthParseErrorsSQL lists, one per line, the errors PostgreSQL reports
	// for the on-disk pg_hba.conf and pg_ident.conf. Both views re-read the
	// files, so this validates an edit before it is loaded. It is run before and
	// after the write and only errors the write added count (see
	// newSocketAuthParseErrors). pg_ident_file_mappings exists from PostgreSQL
	// 15, the oldest supported major.
	socketAuthParseErrorsSQL = "SELECT 'pg_hba.conf: ' || error FROM pg_hba_file_rules WHERE error IS NOT NULL" +
		" UNION ALL SELECT 'pg_ident.conf: ' || error FROM pg_ident_file_mappings WHERE error IS NOT NULL"
)

// newSocketAuthParseErrors returns the parse errors in after (the
// socketAuthParseErrorsSQL output once the managed blocks are written) that
// were not already in before (its output for the untouched files). Errors are
// compared as a multiset of messages, not by line number, because inserting
// the managed block shifts the line numbers of every pre-existing error. A
// pre-existing error — even a benign one such as "hostssl record cannot match
// because SSL is disabled" — is the operator's and never blocks the change;
// only an error the change introduced does.
func newSocketAuthParseErrors(before, after string) []string {
	seen := map[string]int{}
	for _, line := range strings.Split(before, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			seen[line]++
		}
	}
	var added []string
	for _, line := range strings.Split(after, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if seen[line] > 0 {
			seen[line]--
			continue
		}
		added = append(added, line)
	}
	return added
}

// hbaManagedBlock is the pg_hba.conf block routing the two panel roles through
// peer auth with the indiepg ident map, over the local unix socket only.
func hbaManagedBlock() string {
	lines := []string{
		hbaMarkerBegin,
		"# indiepg connects as these dedicated roles over the local unix socket.",
		"# Peer auth via the " + identMapName + " map in pg_ident.conf: only OS user " + panelOSUser + " may use them.",
		"local   all   " + ReadOnlyRole + "   peer map=" + identMapName,
		"local   all   " + AdminRole + "   peer map=" + identMapName,
		hbaMarkerEnd,
		"",
	}
	return strings.Join(lines, "\n")
}

// identManagedBlock is the pg_ident.conf block mapping the root-run panel to
// its two dedicated roles, and nothing else.
func identManagedBlock() string {
	lines := []string{
		identMarkerBegin,
		"# The root-run indiepg panel may log in as its two dedicated roles only.",
		identMapName + "   " + panelOSUser + "   " + ReadOnlyRole,
		identMapName + "   " + panelOSUser + "   " + AdminRole,
		identMarkerEnd,
		"",
	}
	return strings.Join(lines, "\n")
}

// upsertManagedBlock makes existing carry exactly one copy of block between
// begin/end markers. A single existing block is replaced in place (keeping its
// position relative to other managed blocks, so repeated applies never churn);
// no block, or duplicates, yields one block prepended to the remaining content.
// Ambiguous marker damage is refused rather than guessed across operator rules.
func upsertManagedBlock(existing, begin, end, block, file string) (string, bool, error) {
	spans, reason := findMarkedSpans(existing, begin, end)
	if reason != "" {
		return "", false, core.ConflictError("pg: indiepg's managed %s block is malformed: %s", file, reason).
			WithHint("repair or remove only the indiepg socket-auth marker block in " + file + ", then restart the panel")
	}
	var updated string
	if len(spans) == 1 {
		updated = existing[:spans[0].start] + block + existing[spans[0].blockEnd:]
	} else {
		var rest strings.Builder
		cursor := 0
		for _, span := range spans {
			rest.WriteString(existing[cursor:span.start])
			cursor = span.removeEnd
		}
		rest.WriteString(existing[cursor:])
		updated = block
		if rest.Len() > 0 {
			updated += "\n" + rest.String()
		}
	}
	return updated, updated != existing, nil
}

// injectHBARules ensures pg_hba.conf carries the current managed block ahead of
// the default rules (first match wins), migrating a legacy trust block in
// place. It is pure and idempotent.
func injectHBARules(existing string) (string, bool, error) {
	return upsertManagedBlock(existing, hbaMarkerBegin, hbaMarkerEnd, hbaManagedBlock(), "pg_hba.conf")
}

// injectIdentMap ensures pg_ident.conf carries the managed panel map. It is
// pure and idempotent.
func injectIdentMap(existing string) (string, bool, error) {
	return upsertManagedBlock(existing, identMarkerBegin, identMarkerEnd, identManagedBlock(), "pg_ident.conf")
}

// serverConfFile is one PostgreSQL auth file as read before an edit.
type serverConfFile struct {
	path     string
	info     os.FileInfo
	original string
	updated  string
}

// readServerFile locates a server file through its SHOW setting (hba_file,
// ident_file) and reads it with its metadata.
func (m *Manager) readServerFile(ctx context.Context, setting, label string) (string, os.FileInfo, string, error) {
	out, err := m.runPsql(ctx, defaultConnectDatabase, "SHOW "+setting)
	if err != nil {
		return "", nil, "", err
	}
	path := strings.TrimSpace(out)
	if path == "" {
		return "", nil, "", core.InternalError("pg: could not determine %s path", label)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, "", core.InternalError("pg: stat %s %q", label, path).Wrap(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", nil, "", core.InternalError("pg: read %s %q", label, path).Wrap(err)
	}
	return string(data), info, path, nil
}

// EnsureSocketAuth makes the panel's roles connectable over the local socket by
// writing the managed peer-map blocks into pg_ident.conf and pg_hba.conf
// (idempotently, migrating a legacy trust block) and reloading Postgres. Both
// files are located via SHOW ident_file / SHOW hba_file. Each changed file is
// first backed up to <file>.indiepg.bak; writes are atomic and keep ownership
// and mode. The edited files are checked with pg_hba_file_rules /
// pg_ident_file_mappings BEFORE the reload, and any failure after the first
// write restores the originals, so Postgres never loads a broken config. It
// requires root + a peer-authenticated postgres connection (the posture
// Provision and the root-run serve process already have).
//
// It is called during Provision, after a major upgrade, and best-effort at
// serve startup, so an existing install is self-healed (and migrated off
// trust) by a binary upgrade + restart. It returns whether a file changed; a
// no-op is not an error.
func (m *Manager) EnsureSocketAuth(ctx context.Context) (bool, error) {
	if m.runner == nil {
		return false, core.InternalError("pg: ensureSocketAuth requires a Runner")
	}

	// pg_ident.conf first: the hba rule references the map, so the map must be
	// in place by the time the new hba rule can be matched.
	var files []serverConfFile
	for _, f := range []struct {
		setting, label string
		inject         func(string) (string, bool, error)
	}{
		{"ident_file", "pg_ident.conf", injectIdentMap},
		{"hba_file", "pg_hba.conf", injectHBARules},
	} {
		data, info, path, err := m.readServerFile(ctx, f.setting, f.label)
		if err != nil {
			return false, err
		}
		updated, changed, err := f.inject(data)
		if err != nil {
			return false, err
		}
		if changed {
			files = append(files, serverConfFile{path: path, info: info, original: data, updated: updated})
		}
	}
	if len(files) == 0 {
		return false, nil
	}

	// Baseline the errors the files already carry, so only an error this change
	// introduces rolls it back.
	parseErrorsBefore, err := m.runPsql(ctx, defaultConnectDatabase, socketAuthParseErrorsSQL)
	if err != nil {
		return false, core.InternalError("pg: checking pg_hba.conf/pg_ident.conf before the socket-auth change").Wrap(err)
	}

	for _, f := range files {
		if err := writePreserving(f.path+".indiepg.bak", []byte(f.original), f.info); err != nil {
			return false, core.InternalError("pg: backing up %s before socket-auth change", f.path).Wrap(err)
		}
	}
	var written []serverConfFile
	restore := func() error {
		var firstErr error
		for i := len(written) - 1; i >= 0; i-- {
			f := written[i]
			if err := writePreserving(f.path, []byte(f.original), f.info); err != nil && firstErr == nil {
				firstErr = core.InternalError("pg: restoring %s after a failed socket-auth change; the backup is at %s.indiepg.bak",
					f.path, f.path).Wrap(err)
			}
		}
		return firstErr
	}
	for _, f := range files {
		if err := writePreserving(f.path, []byte(f.updated), f.info); err != nil {
			if rerr := restore(); rerr != nil {
				return false, rerr
			}
			return false, err
		}
		written = append(written, f)
	}

	parseErrorsAfter, err := m.runPsql(ctx, defaultConnectDatabase, socketAuthParseErrorsSQL)
	var added []string
	if err == nil {
		added = newSocketAuthParseErrors(parseErrorsBefore, parseErrorsAfter)
	}
	if err != nil || len(added) > 0 {
		if rerr := restore(); rerr != nil {
			return false, rerr
		}
		if err != nil {
			return false, core.InternalError("pg: verifying pg_hba.conf/pg_ident.conf after socket-auth change; restored the previous files").Wrap(err)
		}
		return false, core.ConflictError("pg: the socket-auth change introduced a parse error in pg_hba.conf or pg_ident.conf (%s); restored the previous files", added[0]).
			WithHint("inspect SELECT * FROM pg_hba_file_rules WHERE error IS NOT NULL and SELECT * FROM pg_ident_file_mappings WHERE error IS NOT NULL, repair the invalid lines, and restart the panel")
	}

	// Reload so the new rules take effect without a restart. pg_reload_conf()
	// re-reads pg_hba.conf and pg_ident.conf as well as postgresql.conf.
	if _, err := m.runPsql(ctx, defaultConnectDatabase, "SELECT pg_reload_conf()"); err != nil {
		if rerr := restore(); rerr != nil {
			return false, rerr
		}
		// Best-effort: in case the failed call did signal a reload, load the
		// restored files. It most likely fails the same way; the original error
		// is what gets reported.
		rctx, cancel := detachedContext(ctx)
		_, _ = m.runPsql(rctx, defaultConnectDatabase, "SELECT pg_reload_conf()")
		cancel()
		return false, core.InternalError("pg: reloading config after socket-auth change; restored the previous files").Wrap(err)
	}
	return true, nil
}

// writePreserving atomically replaces path with data, preserving the original
// file's mode and ownership (so the postgres process can still read it). It
// writes and fsyncs a temp file in the same directory, renames it into place,
// then fsyncs the directory so the replacement survives a crash.
func writePreserving(path string, data []byte, info os.FileInfo) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".indiepg-hba-*")
	if err != nil {
		return core.InternalError("pg: creating temp config file").Wrap(err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op once renamed

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return core.InternalError("pg: writing temp config file").Wrap(err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return core.InternalError("pg: syncing temp config file").Wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return core.InternalError("pg: closing temp config file").Wrap(err)
	}

	if err := os.Chmod(tmpName, info.Mode().Perm()); err != nil {
		return core.InternalError("pg: chmod temp config file").Wrap(err)
	}
	// Preserve owner (root rewriting a postgres-owned file must hand it back so
	// the postgres process can read it). Best-effort: a platform without the
	// syscall stat shape simply keeps the current owner.
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if err := os.Chown(tmpName, int(st.Uid), int(st.Gid)); err != nil {
			return core.InternalError("pg: preserve config file ownership").Wrap(err)
		}
	}

	if err := os.Rename(tmpName, path); err != nil {
		return core.InternalError("pg: replacing %s", path).Wrap(err)
	}
	d, err := os.Open(dir)
	if err != nil {
		return core.InternalError("pg: opening %s to sync", dir).Wrap(err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return core.InternalError("pg: syncing %s", dir).Wrap(err)
	}
	return nil
}
