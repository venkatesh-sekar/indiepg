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

// replaceRemoteHBA replaces only indiepg's remote block and preserves every
// operator/distro rule byte-for-byte. It is pure and idempotent.
func replaceRemoteHBA(existing string, mode NetworkMode) string {
	cleaned := existing
	if start := strings.Index(cleaned, remoteHBABegin); start >= 0 {
		if endRel := strings.Index(cleaned[start:], remoteHBAEnd); endRel >= 0 {
			end := start + endRel + len(remoteHBAEnd)
			for end < len(cleaned) && (cleaned[end] == '\n' || cleaned[end] == '\r') {
				end++
			}
			cleaned = cleaned[:start] + cleaned[end:]
		}
	}
	block := remoteHBABlock(mode)
	if block == "" {
		return cleaned
	}
	return block + "\n" + cleaned
}

func detectNetworkMode(listen, hba string) NetworkMode {
	switch {
	case listen == "*" && strings.Contains(hba, "# mode: public") && strings.Contains(hba, remoteHBABegin):
		return NetworkPublic
	case listen == "*" && strings.Contains(hba, "# mode: private") && strings.Contains(hba, remoteHBABegin):
		return NetworkPrivate
	case !strings.Contains(hba, remoteHBABegin) && isLocalListen(listen):
		return NetworkLocal
	default:
		return NetworkCustom
	}
}

func isLocalListen(listen string) bool {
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
	out, err := m.runPsql(ctx, defaultConnectDatabase, "SHOW hba_file")
	if err != nil {
		return "", nil, "", err
	}
	path := strings.TrimSpace(out)
	if path == "" {
		return "", nil, "", core.InternalError("pg: could not determine pg_hba.conf path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, "", core.InternalError("pg: stat pg_hba.conf %q", path).Wrap(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", nil, "", core.InternalError("pg: read pg_hba.conf %q", path).Wrap(err)
	}
	return string(data), info, path, nil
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
	return NetworkStatus{Mode: detectNetworkMode(listen, hba), ListenAddresses: listen}, nil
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
	updated := replaceRemoteHBA(existing, mode)
	if updated == existing && currentListen == listen {
		return NetworkResult{NetworkStatus: NetworkStatus{Mode: mode, ListenAddresses: listen}}, nil
	}
	snap, err := m.snapshotAutoConf(ctx)
	if err != nil {
		return NetworkResult{}, err
	}
	backupPath := hbaPath + ".indiepg.bak"
	if updated != existing {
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
	if err := m.restartWithRollback(ctx, snap, "database network access"); err != nil {
		if restoreErr := restoreHBA(); restoreErr != nil {
			return NetworkResult{}, restoreErr
		}
		if _, reloadErr := m.runPsql(ctx, defaultConnectDatabase, "SELECT pg_reload_conf()"); reloadErr != nil {
			return NetworkResult{}, core.InternalError(
				"pg: PostgreSQL listener rollback succeeded but the restored pg_hba.conf could not be reloaded",
			).Wrap(reloadErr)
		}
		return NetworkResult{}, err
	}
	// A live postmaster alone is not enough: verify it loaded the exact listener
	// and that PostgreSQL parsed every HBA line without an error. If either check
	// fails, restore both files and restart on last-known-good before returning.
	appliedListen, listenErr := m.showSetting(ctx, "listen_addresses")
	hbaErrors, hbaErr := m.runPsql(ctx, defaultConnectDatabase,
		"SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL")
	if listenErr != nil || appliedListen != listen || hbaErr != nil || strings.TrimSpace(hbaErrors) != "0" {
		if err := m.restoreAutoConf(ctx, snap); err != nil {
			return NetworkResult{}, core.InternalError("pg: network verification failed and restoring postgresql.auto.conf also failed; PostgreSQL may still be running with the unverified configuration").Wrap(err)
		}
		if err := restoreHBA(); err != nil {
			return NetworkResult{}, err
		}
		if err := m.restartAndConfirm(ctx); err != nil {
			return NetworkResult{}, core.InternalError("pg: network verification failed and the rollback restart failed; PostgreSQL is down").Wrap(err)
		}
		return NetworkResult{}, core.NewSafetyError(
			"configure database network", nil,
			"the database network configuration did not verify and was automatically rolled back; PostgreSQL is running on the previous configuration",
		)
	}
	return NetworkResult{
		NetworkStatus: NetworkStatus{Mode: mode, ListenAddresses: listen},
		Changed:       true, Restarted: true, BackupPath: backupPath,
	}, nil
}
