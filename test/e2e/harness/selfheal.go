//go:build e2e

package harness

import (
	"strings"
	"time"
)

// backupSelfHealTimeout bounds the wait for the panel's startup pgBackRest
// self-heal. It includes a Postgres restart, which is slow on this disk.
const backupSelfHealTimeout = 5 * time.Minute

// AwaitBackupSelfHeal waits until the panel's startup pgBackRest self-heal has
// settled. The panel runs it in the BACKGROUND once it is serving (so /readyz
// is already ok): it writes the local-repo pgBackRest config, enables WAL
// archiving — RESTARTING Postgres the first time, i.e. right after a fresh
// install — and runs stanza-create. A scenario that starts before it settles
// races that restart ("the database system is shutting down"). Settled means
// archiving is live with no restart pending and the stanza exists. Up calls it
// after AwaitReady; a scenario that runs a fresh `indiepg install` calls it
// after its own AwaitReady. (Not after a restore: recovery has its own waits.)
func (e *Env) AwaitBackupSelfHeal() {
	e.t.Helper()
	Await(e.t, backupSelfHealTimeout, time.Second, "panel startup backup self-heal (archiving + stanza)", func() (bool, error) {
		out, _, err := e.execPsql(defaultDB,
			"SELECT current_setting('archive_mode') = 'on' AND NOT EXISTS (SELECT 1 FROM pg_settings WHERE pending_restart)")
		if err != nil || strings.TrimSpace(out) != "t" {
			return false, nil // Postgres restarting or archiving not yet on: keep polling
		}
		info, err := e.ExecAsUser("postgres", "pgbackrest", "--stanza=main", "info")
		if err != nil {
			return false, nil
		}
		return strings.Contains(info, "stanza: main") && !strings.Contains(info, "missing stanza"), nil
	})
}
