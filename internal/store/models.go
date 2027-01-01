package store

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// Instance is the panel's stable identity row.
type Instance struct {
	InstanceID   string    `json:"instance_id"`
	Label        string    `json:"label"`
	Hostname     string    `json:"hostname"`
	PGSystemID   string    `json:"pg_system_id"`
	PanelVersion string    `json:"panel_version"`
	CreatedAt    time.Time `json:"created_at"`
}

// AuthRecord holds the admin credential and lockout state.
type AuthRecord struct {
	PasswordHash   string     `json:"-"`
	SessionSecret  []byte     `json:"-"`
	FailedAttempts int        `json:"failed_attempts"`
	LockedUntil    *time.Time `json:"locked_until,omitempty"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// String renders the record with its two secrets — the Argon2id PasswordHash and
// the raw HMAC SessionSecret used to sign every session token — replaced by the
// redaction marker. These are the most sensitive bytes the panel holds, so an
// AuthRecord must never leak them through a log line, an error string, or any
// fmt verb; only the non-secret lockout/state fields are shown.
func (r AuthRecord) String() string {
	return fmt.Sprintf(
		"AuthRecord{PasswordHash:%s SessionSecret:%s FailedAttempts:%d LockedUntil:%v UpdatedAt:%v}",
		core.Redact(r.PasswordHash), core.RedactBytes(r.SessionSecret),
		r.FailedAttempts, r.LockedUntil, r.UpdatedAt,
	)
}

// LogValue makes AuthRecord an slog.LogValuer so structured logging renders the
// redacted String() form instead of reflecting into the secret fields.
func (r AuthRecord) LogValue() slog.Value { return slog.StringValue(r.String()) }

// GoString makes AuthRecord an fmt.GoStringer so even the %#v Go-syntax verb —
// which bypasses String() — renders the redacted form rather than the raw
// password hash and session signing secret.
func (r AuthRecord) GoString() string { return r.String() }

// AuditEntry is one row of the audit log.
type AuditEntry struct {
	ID      int64     `json:"id"`
	TS      time.Time `json:"ts"`
	Actor   string    `json:"actor"`
	Action  string    `json:"action"`
	Target  string    `json:"target"`
	Summary string    `json:"summary"`
	Result  string    `json:"result"`
	Detail  string    `json:"detail"`
}

// BackupRecord is one pgBackRest run record with stats.
type BackupRecord struct {
	ID            int64      `json:"id"`
	Label         string     `json:"label"`
	BackupType    string     `json:"backup_type"`
	StartedAt     time.Time  `json:"started_at"`
	StoppedAt     *time.Time `json:"stopped_at,omitempty"`
	SizeBytes     int64      `json:"size_bytes"`
	DatabaseBytes int64      `json:"database_bytes"`
	RepoBytes     int64      `json:"repo_bytes"`
	WALStart      string     `json:"wal_start"`
	WALStop       string     `json:"wal_stop"`
	Result        string     `json:"result"`
	RepoPath      string     `json:"repo_path"`
	Error         string     `json:"error"`
}

// RestoreTestRecord is one restore-test result.
type RestoreTestRecord struct {
	ID           int64     `json:"id"`
	TestedAt     time.Time `json:"tested_at"`
	SourceLabel  string    `json:"source_label"`
	VerifiedRows int64     `json:"verified_rows"`
	Result       string    `json:"result"`
	DurationMS   int64     `json:"duration_ms"`
	Detail       string    `json:"detail"`
}

// AlertRecord is a persisted alert rule plus its evaluation state. Definition
// is the JSON-encoded rule body (thresholds, channels, cooldowns); the alert
// package owns its schema.
type AlertRecord struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Enabled     bool       `json:"enabled"`
	Definition  string     `json:"definition"`
	Severity    string     `json:"severity"`
	State       string     `json:"state"`
	LastFiredAt *time.Time `json:"last_fired_at,omitempty"`
	LastEvalAt  *time.Time `json:"last_eval_at,omitempty"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// AlertHistoryRecord is one alert state/delivery outcome. It records both the
// rule transition and what happened when indiepg tried to notify a channel.
type AlertHistoryRecord struct {
	ID        int64     `json:"id"`
	TS        time.Time `json:"ts"`
	RuleID    string    `json:"rule_id"`
	RuleName  string    `json:"rule_name"`
	State     string    `json:"state"`
	Severity  string    `json:"severity"`
	Metric    string    `json:"metric"`
	Value     float64   `json:"value"`
	Threshold float64   `json:"threshold"`
	Message   string    `json:"message"`
	Channel   string    `json:"channel"`
	Result    string    `json:"result"`
	Error     string    `json:"error"`
}

// MigrationRecord is the local-store source of truth for one database-migration
// job — direct-pull (single-db/cluster) or ssh-less handshake. Source passwords
// are NEVER stored here; SourceSummary holds only a redacted "user@host:port/db".
// RowCountsSrc/RowCountsTgt are JSON objects mapping "schema.table" -> count.
type MigrationRecord struct {
	ID             int64  `json:"id"`
	Mode           string `json:"mode"`
	Role           string `json:"role"`
	Status         string `json:"status"`
	Phase          string `json:"phase"`
	SourceSummary  string `json:"source_summary"`
	TargetDatabase string `json:"target_database"`
	Overwrite      bool   `json:"overwrite"`
	Code           string `json:"code"`
	ProgressDone   int64  `json:"progress_done"`
	ProgressTotal  int64  `json:"progress_total"`
	BytesTotal     int64  `json:"bytes_total"`
	Error          string `json:"error"`
	// Notes is a JSON array of operator remarks the job produced (who owns the
	// imported data, what was removed from migrated roles, ...), kept whether
	// the job completed or failed. "" means none.
	Notes        string     `json:"notes"`
	RowCountsSrc string     `json:"row_counts_src"`
	RowCountsTgt string     `json:"row_counts_tgt"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
}

// MigrationSwap is one journaled overwrite swap (see the migration_swaps table):
// the target database TargetDatabase of migration MigrationID whose original was
// (or is about to be) renamed to ReplacedDatabase. OriginalOID is the original's
// pg_database OID; CreatedOID is the OID of the database the import created under
// TargetDatabase, or 0 while that is not known.
type MigrationSwap struct {
	ID               int64     `json:"id"`
	MigrationID      int64     `json:"migration_id"`
	TargetDatabase   string    `json:"target_database"`
	ReplacedDatabase string    `json:"replaced_database"`
	OriginalOID      int64     `json:"original_oid"`
	CreatedOID       int64     `json:"created_oid"`
	CreatedAt        time.Time `json:"created_at"`
}

// DropoffRecord is the local-store source of truth for one "drop-off link"
// migration session. It stores only the S3 object KEYS (dump_key/meta_key) — never
// the presigned URLs (short-lived secrets returned once at mint) nor any source
// password. MigrationID links the migrations-table row created when the import
// starts, so the SPA can poll the shared migration progress path.
type DropoffRecord struct {
	ID             int64  `json:"id"`
	Code           string `json:"code"`
	MigrationID    *int64 `json:"migration_id,omitempty"`
	DumpKey        string `json:"dump_key"`
	MetaKey        string `json:"meta_key"`
	TargetDatabase string `json:"target_database"`
	Overwrite      bool   `json:"overwrite"`
	// CreatedTarget records that THIS import created the target database (vs restoring
	// into a pre-existing one). Startup reconciliation of an interrupted import drops a
	// partially-restored target it created so a non-overwrite retry is not blocked.
	CreatedTarget bool `json:"created_target"`
	// CreatedTargetOID is that database's object ID, 0 if it is not known.
	CreatedTargetOID uint32 `json:"-"`

	Status    string    `json:"status"`
	Error     string    `json:"error"`
	ByteSize  int64     `json:"byte_size"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TelemetrySample is one buffered metric sample for the in-panel dashboard.
// Labels is a JSON object string.
type TelemetrySample struct {
	ID     int64     `json:"id"`
	TS     time.Time `json:"ts"`
	Metric string    `json:"metric"`
	Value  float64   `json:"value"`
	Labels string    `json:"labels"`
}

// TelemetryPoint is one compacted bucket of telemetry samples. Value is the
// average sample value inside the bucket; Min/Max preserve the observed bounds
// so callers can show spikes without shipping every raw row.
type TelemetryPoint struct {
	TS    time.Time `json:"ts"`
	Value float64   `json:"value"`
	Min   float64   `json:"min"`
	Max   float64   `json:"max"`
	Count int       `json:"count"`
}
