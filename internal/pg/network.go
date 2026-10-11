package pg

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// NetworkMode is the supported direct-Postgres exposure posture. Local is the
// secure default. Private and public both bind available interfaces, but their
// managed pg_hba rules differ sharply.
type NetworkMode string

const (
	NetworkLocal   NetworkMode = "local"
	NetworkPrivate NetworkMode = "private"
	NetworkPublic  NetworkMode = "public"
	NetworkCustom  NetworkMode = "custom" // observed unmanaged/drift state; never applied
)

const (
	remoteHBABegin = "# >>> indiepg managed (remote network access) — do not edit >>>"
	remoteHBAEnd   = "# <<< indiepg remote network access <<<"
)

type NetworkStatus struct {
	Mode            NetworkMode `json:"mode"`
	ListenAddresses string      `json:"listen_addresses"`
}

type NetworkResult struct {
	NetworkStatus
	Changed    bool   `json:"changed"`
	Restarted  bool   `json:"restarted"`
	BackupPath string `json:"backup_path,omitempty"`
}

type remoteHBASpan struct {
	start     int
	blockEnd  int
	removeEnd int
}

func parseNetworkMode(raw string) (NetworkMode, error) {
	switch NetworkMode(strings.TrimSpace(raw)) {
	case NetworkLocal:
		return NetworkLocal, nil
	case NetworkPrivate:
		return NetworkPrivate, nil
	case NetworkPublic:
		return NetworkPublic, nil
	default:
		return "", core.ValidationError("unknown database network mode %q", raw).
			WithHint("expected one of: local, private, public")
	}
}

func remoteHBABlock(mode NetworkMode) string {
	if mode == NetworkLocal {
		return ""
	}
	lines := []string{remoteHBABegin, "# Password authentication is always SCRAM-SHA-256; trust/plain are never emitted."}
	if mode == NetworkPrivate {
		lines = append(lines,
			"# mode: private",
			"# RFC1918 IPv4 and unique-local IPv6 only. Use a host firewall as a second boundary.",
			// The managed block is prepended ahead of distro/operator rules. Its
			// catch-all rejects therefore need explicit loopback exceptions or
			// local TCP clients (notably PgBouncer's fixed 127.0.0.1 upstream)
			// would be rejected before the original loopback rule is reached.
			"host    all    all    127.0.0.1/32     scram-sha-256",
			"host    all    all    ::1/128          scram-sha-256",
			"host    all    all    10.0.0.0/8       scram-sha-256",
			"host    all    all    172.16.0.0/12    scram-sha-256",
			"host    all    all    192.168.0.0/16   scram-sha-256",
			"host    all    all    fc00::/7         scram-sha-256",
			"# Stop later operator/distro rules from widening this private-only mode.",
			"host    all            all    0.0.0.0/0        reject",
			"host    all            all    ::/0             reject",
			"host    replication    all    0.0.0.0/0        reject",
			"host    replication    all    ::/0             reject",
		)
	} else {
		lines = append(lines,
			"# mode: public",
			"# PUBLIC: any source address may attempt password authentication. Firewall allowlisting is strongly recommended.",
			"host    all    all    0.0.0.0/0        scram-sha-256",
			"host    all    all    ::/0             scram-sha-256",
			"# Replication is never opened by this general client-access control.",
			"host    replication    all    0.0.0.0/0        reject",
			"host    replication    all    ::/0             reject",
		)
	}
	lines = append(lines, remoteHBAEnd, "")
	return strings.Join(lines, "\n")
}

// findRemoteHBASpans locates complete managed blocks by exact marker lines.
// Multiple complete blocks are recoverable (an older buggy apply could leave a
// duplicate), while an unmatched/nested marker is ambiguous and therefore a
// hard stop: guessing where it ends could delete operator-owned HBA rules.
func findRemoteHBASpans(existing string) ([]remoteHBASpan, error) {
	spans, reason := findMarkedSpans(existing, remoteHBABegin, remoteHBAEnd)
	if reason != "" {
		return nil, malformedRemoteHBAError(reason)
	}
	return spans, nil
}

// findMarkedSpans locates every complete begin/end marker block in a config
// file by exact marker lines. A non-empty reason reports ambiguous marker
// damage (unmatched or nested markers) that callers must refuse to rewrite.
func findMarkedSpans(existing, begin, end string) ([]remoteHBASpan, string) {
	var spans []remoteHBASpan
	open := -1
	for offset := 0; offset < len(existing); {
		lineEnd := strings.IndexByte(existing[offset:], '\n')
		next := len(existing)
		if lineEnd >= 0 {
			next = offset + lineEnd + 1
		}
		line := strings.TrimSuffix(existing[offset:next], "\n")
		line = strings.TrimSuffix(line, "\r")
		switch line {
		case begin:
			if open >= 0 {
				return nil, "a second start marker appears before the first block ends"
			}
			open = offset
		case end:
			if open < 0 {
				return nil, "an end marker appears without a matching start marker"
			}
			removeEnd := next
			for removeEnd < len(existing) && (existing[removeEnd] == '\n' || existing[removeEnd] == '\r') {
				removeEnd++
			}
			spans = append(spans, remoteHBASpan{start: open, blockEnd: next, removeEnd: removeEnd})
			open = -1
		}
		offset = next
	}
	if open >= 0 {
		return nil, "a start marker has no matching end marker"
	}
	return spans, ""
}

func malformedRemoteHBAError(reason string) error {
	return core.ConflictError("pg: indiepg's managed remote pg_hba.conf block is malformed: %s", reason).
		WithHint("repair or remove only the indiepg remote-network marker block, then apply the network mode again")
}

// replaceRemoteHBA replaces every complete indiepg remote block and preserves
// every operator/distro rule byte-for-byte. It normalizes safe-to-identify
// duplicates, but refuses ambiguous marker damage instead of guessing across
// operator-owned content.
func replaceRemoteHBA(existing string, mode NetworkMode) (string, error) {
	spans, err := findRemoteHBASpans(existing)
	if err != nil {
		return "", err
	}
	var cleaned strings.Builder
	cursor := 0
	for _, span := range spans {
		cleaned.WriteString(existing[cursor:span.start])
		cursor = span.removeEnd
	}
	cleaned.WriteString(existing[cursor:])
	withoutManaged := cleaned.String()
	block := remoteHBABlock(mode)
	if block == "" {
		return withoutManaged, nil
	}
	if withoutManaged == "" {
		return block, nil
	}
	return block + "\n" + withoutManaged, nil
}

func detectNetworkMode(listen, hba string) NetworkMode {
	spans, err := findRemoteHBASpans(hba)
	if err != nil {
		return NetworkCustom
	}
	if len(spans) == 0 && isLocalListen(listen) {
		return NetworkLocal
	}
	if listen != "*" || len(spans) != 1 {
		return NetworkCustom
	}
	managed := hba[spans[0].start:spans[0].blockEnd]
	managed = strings.ReplaceAll(managed, "\r\n", "\n")
	if !strings.HasSuffix(managed, "\n") {
		managed += "\n"
	}
	switch managed {
	case remoteHBABlock(NetworkPrivate):
		return NetworkPrivate
	case remoteHBABlock(NetworkPublic):
		return NetworkPublic
	default:
		return NetworkCustom
	}
}

func isLocalListen(listen string) bool {
	if strings.TrimSpace(listen) == "" {
		// PostgreSQL's empty listen_addresses disables TCP entirely, which is at
		// least as restrictive as indiepg's local-only posture.
		return true
	}
	parts := strings.Split(listen, ",")
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "localhost" {
			continue
		}
		addr, err := netip.ParseAddr(part)
		if err != nil || !addr.IsLoopback() {
			return false
		}
	}
	return true
}

func (m *Manager) readHBA(ctx context.Context) (string, os.FileInfo, string, error) {
	return m.readServerFile(ctx, "hba_file", "pg_hba.conf")
}

func (m *Manager) NetworkStatus(ctx context.Context) (NetworkStatus, error) {
	listen, err := m.showSetting(ctx, "listen_addresses")
	if err != nil {
		return NetworkStatus{}, err
	}
	hba, _, _, err := m.readHBA(ctx)
	if err != nil {
		return NetworkStatus{}, err
	}
	mode := detectNetworkMode(listen, hba)
	if mode != NetworkCustom {
		hbaErrors, err := m.runPsql(ctx, defaultConnectDatabase,
			"SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL")
		if err != nil {
			return NetworkStatus{}, err
		}
		if strings.TrimSpace(hbaErrors) != "0" {
			mode = NetworkCustom
		}
	}
	return NetworkStatus{Mode: mode, ListenAddresses: listen}, nil
}

// ConfigureNetwork atomically updates indiepg's remote HBA block, snapshots
// postgresql.auto.conf, writes a durable HBA backup, restarts with automatic
// auto.conf rollback, and restores HBA on every failed apply.
func (m *Manager) ConfigureNetwork(ctx context.Context, rawMode string) (NetworkResult, error) {
	mode, err := parseNetworkMode(rawMode)
	if err != nil {
		return NetworkResult{}, err
	}
	listen := "localhost"
	if mode != NetworkLocal {
		listen = "*"
	}
	existing, info, hbaPath, err := m.readHBA(ctx)
	if err != nil {
		return NetworkResult{}, err
	}
	currentListen, err := m.showSetting(ctx, "listen_addresses")
	if err != nil {
		return NetworkResult{}, err
	}
	updated, err := replaceRemoteHBA(existing, mode)
	if err != nil {
		return NetworkResult{}, err
	}
	if updated == existing && currentListen == listen {
		hbaErrors, err := m.runPsql(ctx, defaultConnectDatabase,
			"SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL")
		if err != nil {
			return NetworkResult{}, err
		}
		if strings.TrimSpace(hbaErrors) != "0" {
			return NetworkResult{}, core.ConflictError("pg: pg_hba.conf contains parse errors; refusing to report the network mode as up to date").
				WithHint("inspect SELECT * FROM pg_hba_file_rules WHERE error IS NOT NULL, repair the invalid operator-managed lines, and apply again")
		}
		return NetworkResult{NetworkStatus: NetworkStatus{Mode: mode, ListenAddresses: listen}}, nil
	}
	snap, err := m.snapshotAutoConf(ctx)
	if err != nil {
		return NetworkResult{}, err
	}
	backupPath := ""
	if updated != existing {
		backupPath = hbaPath + ".indiepg.bak"
		if err := writePreserving(backupPath, []byte(existing), info); err != nil {
			return NetworkResult{}, core.InternalError("pg: backing up pg_hba.conf before network change").Wrap(err)
		}
		if err := writePreserving(hbaPath, []byte(updated), info); err != nil {
			return NetworkResult{}, err
		}
	}
	restoreHBA := func() error {
		if updated != existing {
			if err := writePreserving(hbaPath, []byte(existing), info); err != nil {
				return core.InternalError("pg: restoring pg_hba.conf during network rollback").Wrap(err)
			}
		}
		return nil
	}
	stmt := fmt.Sprintf("ALTER SYSTEM SET listen_addresses = %s", core.QuoteLiteral(listen))
	if _, err := m.runPsql(ctx, defaultConnectDatabase, stmt); err != nil {
		if restoreErr := restoreHBA(); restoreErr != nil {
			return NetworkResult{}, restoreErr
		}
		return NetworkResult{}, err
	}
	rollback := func(reason string) error {
		// Fresh budget: the failed step may have exhausted or cancelled ctx.
		ctx, cancel := detachedContext(ctx)
		defer cancel()
		autoErr := m.restoreAutoConf(ctx, snap)
		hbaRestoreErr := restoreHBA()
		if autoErr != nil {
			return core.InternalError("pg: %s and restoring postgresql.auto.conf also failed; pg_hba.conf restoration was still attempted and PostgreSQL may be down", reason).Wrap(autoErr)
		}
		if hbaRestoreErr != nil {
			return hbaRestoreErr
		}
		if err := m.restartAndConfirm(ctx); err != nil {
			return core.InternalError("pg: %s and the rollback restart failed; PostgreSQL is down", reason).Wrap(err)
		}
		return core.NewSafetyError(
			"configure database network", nil,
			"the database network configuration did not verify and was automatically rolled back; PostgreSQL is running on the previous configuration",
		)
	}
	// Both files are written: the restart and its verification must run to
	// completion on their own budget rather than be killed midway by the
	// request's deadline/cancel (which would also roll back a good change).
	fwdCtx, fwdCancel := detachedContext(ctx)
	defer fwdCancel()
	if err := m.restartAndConfirm(fwdCtx); err != nil {
		m.log.Error("database network change prevented PostgreSQL from coming back up; rolling back both configuration files", "error", err.Error())
		return NetworkResult{}, rollback("the database network change prevented PostgreSQL from starting")
	}
	// A live postmaster alone is not enough: verify it loaded the exact listener
	// and that PostgreSQL parsed every HBA line without an error. If either check
	// fails, restore both files and restart on last-known-good before returning.
	appliedListen, listenErr := m.showSetting(fwdCtx, "listen_addresses")
	hbaErrors, hbaErr := m.runPsql(fwdCtx, defaultConnectDatabase,
		"SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL")
	if listenErr != nil || appliedListen != listen || hbaErr != nil || strings.TrimSpace(hbaErrors) != "0" {
		return NetworkResult{}, rollback("database network verification failed")
	}
	return NetworkResult{
		NetworkStatus: NetworkStatus{Mode: mode, ListenAddresses: listen},
		Changed:       true, Restarted: true, BackupPath: backupPath,
	}, nil
}
