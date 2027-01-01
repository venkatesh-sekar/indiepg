package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/backup"
	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// handleGetConfig returns the current panel configuration. The S3 secret key is
// never serialized (config.S3Target tags it json:"-"); the response indicates
// whether a secret is set without revealing it.
func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := config.Load(r.Context(), s.store)
	if err != nil {
		writeError(w, err)
		return
	}
	writeData(w, http.StatusOK, map[string]any{
		"config":               cfg,
		"backup_secret_is_set": cfg.Backup.SecretKey != "",
		"backup_cipher_is_set": cfg.Backup.CipherPass != "",
	})
}

// handleGetTuning returns the read-only host-sized tuning surface: the detected
// RAM/CPU, the live applied settings (best-effort — absent if Postgres is
// unreachable), and the recommendation for each workload profile so the UI can
// label every override by its effect. It never mutates Postgres.
//
// ActiveProfile reflects the operator's PERSISTED choice (config.TuningProfile,
// default mixed) rather than pg's hardcoded best-default: pg knows "what's
// applied" (read from pg_settings), the handler owns "what's chosen". This is
// what lets the UI flip the "— current" marker once a profile is applied.
func (s *Server) handleGetTuning(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	status, err := s.pg.CurrentTuning(ctx)
	if err != nil {
		writeError(w, err)
		return
	}

	profile, err := s.persistedTuningProfile(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	status.ActiveProfile = profile

	writeData(w, http.StatusOK, status)
}

// persistedTuningProfile reports the workload profile the operator has chosen and
// we have applied to this box: the persisted config value (default mixed). A
// stored value that fails to parse falls back to mixed rather than failing the
// surface, so a hand-edited or stale store row can never break the tuning page —
// pg.ParseWorkloadProfile only rejects genuinely unknown strings.
func (s *Server) persistedTuningProfile(ctx context.Context) (pg.WorkloadProfile, error) {
	cfg, err := config.Load(ctx, s.store)
	if err != nil {
		return "", err
	}
	profile, perr := pg.ParseWorkloadProfile(cfg.TuningProfile)
	if perr != nil {
		return pg.ProfileMixed, nil
	}
	return profile, nil
}

// applyTuningRequest selects the workload profile to apply. An invalid or missing
// value is a 400 (pg.ParseWorkloadProfile refuses to silently mis-size the box),
// so a typo can't quietly restart Postgres onto the wrong profile.
type applyTuningRequest struct {
	Profile string `json:"profile"`
}

// handleApplyTuning applies a workload profile to Postgres' host-sized settings.
// This is the deliberate, system-mutating counterpart to GET /tuning: it resizes
// shared_buffers/max_connections and restarts Postgres (a few seconds of
// downtime), so it is a CSRF-gated POST behind requireAuth.
//
// Order matters and is the contract: ApplyProfile runs FIRST, and the chosen
// profile is persisted ONLY once Postgres is confirmed running on it. So the
// recorded "chosen" profile can never get ahead of what's actually applied — if
// the postmaster rejects a value, ApplyTuning rolls back to last-known-good and
// returns CodeSafety, and if Postgres is unreachable ApplyProfile errors; either
// way we surface the error and leave the persisted profile untouched. On success
// we re-read the live status and stamp the now-persisted profile so the response
// reflects exactly what the box is running.
func (s *Server) handleApplyTuning(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, packageTimeout)
	defer cancel()

	var req applyTuningRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}
	// A missing profile is a 400 here, not the Mixed best-default: applying
	// restarts Postgres, so we never silently restart onto a profile the operator
	// didn't pick. ParseWorkloadProfile then rejects any unknown string.
	if strings.TrimSpace(req.Profile) == "" {
		writeError(w, core.ValidationError("profile is required (oltp, mixed, or olap)"))
		return
	}
	profile, err := pg.ParseWorkloadProfile(req.Profile)
	if err != nil {
		writeError(w, err)
		return
	}

	unlock, err := s.lockPostgresSettings(ctx) // applying restarts Postgres
	if err != nil {
		writeError(w, err)
		return
	}
	defer unlock()

	// Serialize the WHOLE apply-and-persist sequence below. Two overlapping applies
	// could otherwise interleave ALTER SYSTEM / restart / rollback / persist, so the
	// last persisted profile might differ from the settings that actually won, and
	// one apply's rollback could undo the other's. We Lock (queue) rather than reject
	// with 409: applying is idempotent and the operator's intent is simply "make the
	// box this profile", so briefly serializing yields a consistent last-writer-wins
	// result — friendlier than a conflict the SPA would only have to retry.
	s.tuningMu.Lock()
	defer s.tuningMu.Unlock()

	// Apply FIRST. On any failure (rejected value rolled back to last-known-good,
	// or Postgres unreachable) surface it and DO NOT persist the profile. The
	// audit target is the profile itself (oltp/mixed/olap), not a generic "tuning":
	// this is the only persistent record of an action that restarts Postgres, so it
	// must say WHICH profile a restart switched to — matching the convention where
	// target is the specific object acted on (extensions use the extension name,
	// backups the backup type).
	if _, err := s.pg.ApplyProfile(ctx, profile); err != nil {
		s.audit(ctx, "apply_tuning", string(profile), "failure", "apply workload profile failed", core.CodeOf(err))
		writeError(w, err)
		return
	}

	// Postgres is now running the profile. Record the success in the audit log
	// BEFORE persisting the choice: the box has already been reconfigured, so the
	// event must be captured even if the persist below fails — otherwise a store
	// error after a real Postgres change would leave that change with no audit trail.
	s.audit(ctx, "apply_tuning", string(profile), "success", "applied workload profile", "")

	// Persist the chosen profile with a targeted single-key write, not a full
	// config Load+Save: only this one string key changes, so re-reading and
	// re-writing (and re-Validating) every field would only widen the window in
	// which a store error could fail the request after the box is already retuned.
	// If this does fail, the next GET /tuning shows the new applied values against
	// the stale active profile (visible drift) and re-applying is a PG-side no-op.
	// Surface that explicitly: a bare store error ("write config 'tuning_profile':
	// ...") would leave the operator unable to tell whether their downtime was
	// wasted. Name what WAS applied and that recovery is safe, so they don't fear a
	// half-done change.
	//
	// Crucially, do NOT interpolate the raw err into the client Message: toAPIError
	// returns a typed error's Message verbatim, so a %v would leak the wrapped
	// SQLite/OS error to the SPA. Log the underlying cause server-side for
	// diagnostics and Wrap it (the cause is never serialized — only Message/Hint/
	// Details reach the wire), returning a clean operator-facing explanation.
	if err := config.SaveTuningProfile(ctx, s.store, string(profile)); err != nil {
		s.log.Error("persisting tuning profile failed after Postgres was retuned",
			"profile", profile, "err", err)
		writeError(w, core.InternalError(
			"Postgres is now running the %s profile, but saving that choice failed "+
				"— reload the page; the active profile will show as drifted and re-applying is safe",
			profile).Wrap(err))
		return
	}

	// Re-read the fresh applied values and stamp the now-persisted profile so the
	// SPA can update from the returned status in one round trip.
	status, err := s.pg.CurrentTuning(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	status.ActiveProfile = profile

	writeData(w, http.StatusOK, status)
}

// updateConfigRequest is the mutable subset of configuration exposed to the UI.
// Network bind and PG socket settings are deliberately excluded from the API:
// changing the bind address over the network could lock the operator out, so it
// is install/CLI-only. Secrets are write-only — an empty SecretKey preserves
// the stored value rather than clearing it.
type updateConfigRequest struct {
	OTLPEndpoint  *string             `json:"otlp_endpoint,omitempty"`
	OTLPInsecure  *bool               `json:"otlp_insecure,omitempty"`
	Stanza        *string             `json:"stanza,omitempty"`
	RetentionDays *int                `json:"retention_days,omitempty"`
	QueryLimit    *int                `json:"query_limit,omitempty"`
	Backup        *backupTargetUpdate `json:"backup,omitempty"`
	Schedules     *schedulesUpdate    `json:"schedules,omitempty"`
}

// backupTargetUpdate mirrors the editable S3 fields; SecretKey is write-only.
type backupTargetUpdate struct {
	Endpoint  *string `json:"endpoint,omitempty"`
	Region    *string `json:"region,omitempty"`
	Bucket    *string `json:"bucket,omitempty"`
	Prefix    *string `json:"prefix,omitempty"`
	AccessKey *string `json:"access_key,omitempty"`
	SecretKey *string `json:"secret_key,omitempty"`
	UseSSL    *bool   `json:"use_ssl,omitempty"`
	// URIStyle is "host" (default) or "path" (MinIO / self-hosted S3). It is not a
	// secret and round-trips through the API like the other structural locators.
	URIStyle *string `json:"uri_style,omitempty"`
	// CipherPass enables repo encryption; write-only, like SecretKey.
	CipherPass *string `json:"cipher_pass,omitempty"`
}

// schedulesUpdate mirrors the editable cron expressions.
type schedulesUpdate struct {
	FullBackup        *string `json:"full_backup,omitempty"`
	IncrementalBackup *string `json:"incremental_backup,omitempty"`
	RestoreTest       *string `json:"restore_test,omitempty"`
	TelemetrySample   *string `json:"telemetry_sample,omitempty"`
	Digest            *string `json:"digest,omitempty"`
}

// handleUpdateConfig applies a partial configuration update. It loads the
// current config, overlays only the provided fields, re-validates (which
// re-asserts the private-bind safety rule on the unchanged bind addr), and
// persists. Validation failures return the typed core error unchanged.
func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	// Applying backup settings may restart PostgreSQL (and wait for another
	// self-heal first), which can outlast the server's WriteTimeout; a cut-off
	// response invites a retry (a second restart).
	ctx, cancel := s.changeContext(w, r, packageTimeout)
	defer cancel()

	var req updateConfigRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	// Serialize the ENTIRE config update — Load -> overlay -> validate -> save ->
	// transport swap — under the drop-off lifecycle lock, which a drop-off mint also
	// holds. EVERY config save must be mutually exclusive with both a mint AND any
	// other config save, not just the S3-changing path: a concurrent non-S3 save could
	// otherwise Load the OLD S3 target, then Save it back AFTER another request changed
	// S3 (or after a mint slipped in), silently reverting the target and orphaning that
	// mint's sessions. Holding the lock across the whole critical section makes the
	// uncleaned-session check, the Save, and the transport swap one atomic step.
	// Config saves are rare, so briefly serializing mints is immaterial.
	s.dropLifecycleMu.Lock()
	defer s.dropLifecycleMu.Unlock()

	cfg, err := config.Load(ctx, s.store)
	if err != nil {
		writeError(w, err)
		return
	}

	// Capture the S3 target BEFORE the overlay so we can detect a re-point below.
	prevBackup := cfg.Backup
	applyConfigUpdate(&cfg, req)
	if _, err := ensureNamespacedBackupPrefix(ctx, s.store, &cfg, s.log); err != nil {
		writeError(w, err)
		return
	}

	if err := cfg.Validate(); err != nil {
		writeError(w, err)
		return
	}

	if err := s.checkCipherWriteOnce(ctx, cfg.Stanza, prevBackup, cfg.Backup); err != nil {
		writeError(w, err)
		return
	}

	// Refuse to re-point the S3 target while ANY drop-off session may still own
	// objects in the OLD bucket. A non-'expired' session's dump and metadata live in
	// the old bucket; swapping s.drops to a new target would orphan that dump and
	// break the import/retry/cleanup it expects. This covers not just the in-flight
	// states but also 'failed' (its dump is kept for retry) and 'completed'/'canceled'
	// (whose best-effort cleanup delete may have failed) — only the sweep's terminal
	// 'expired' proves the objects are gone. Make the operator finish, cancel, or let
	// the open sessions expire first.
	//
	// The whole handler already runs under dropLifecycleMu (acquired above), which a
	// concurrent mint also holds for its read-transport -> insert sequence, so a mint
	// cannot slip a session in between this check and the transport swap below (and so
	// point its URLs at the old bucket).
	if s3TargetChanged(prevBackup, cfg.Backup) {
		if uncleaned, cerr := s.store.CountUncleanedDropoffs(ctx); cerr != nil {
			writeError(w, cerr)
			return
		} else if uncleaned > 0 {
			writeError(w, core.ConflictError(
				"cannot change the S3 target while a drop-off migration may still own objects in the current bucket").
				WithHint("finish, cancel, or let the open drop-off sessions expire under Migrate first, then change S3"))
			return
		}
	}

	if err := config.Save(ctx, s.store, cfg); err != nil {
		writeError(w, err)
		return
	}

	// Refresh the live backup Manager so a freshly-saved S3 target (and its
	// single-writer ownership guard) takes effect immediately, without a restart.
	s.backups.Reconfigure(cfg, backupOwnerFor(ctx, s.store, cfg, s.log))
	// Atomically re-point the drop-off transport at the saved S3 target too, so a
	// newly configured (or changed) bucket/credentials are usable immediately —
	// mirroring the backup Manager refresh above. The refusal above guarantees no
	// active session still depends on the previous transport.
	s.setDropTransport(dropTransportFor(cfg, s.log))
	// Rebuild the ssh-less session Service against the saved S3 target as well, so
	// session migration becomes available the moment S3 is configured — without it,
	// s.migrate stayed nil (built only at startup) and the ssh-less handshake kept
	// reporting "requires S3" until a restart, even though backups and drop-off had
	// already picked up the new target.
	s.setMigrateService(migrateServiceFor(cfg, s.runner, s.log))

	s.audit(ctx, "update_config", "config", "success", "panel configuration updated", "")

	resp := map[string]any{
		"config":               cfg,
		"backup_secret_is_set": cfg.Backup.SecretKey != "",
		"backup_cipher_is_set": cfg.Backup.CipherPass != "",
	}

	// If a backup target is configured, (re)render the pgBackRest config and
	// initialize the stanza. The config is already saved, so a provisioning
	// failure does NOT fail the request — it is surfaced as a non-fatal warning so
	// the operator can fix the underlying cause (Postgres down, bad credentials)
	// and re-save. Never echo secrets in the warning (typed errors are curated).
	//
	// It runs under the backup single-flight guard: stanza-create (and a config
	// rewrite) would collide with a running backup's stanza lock, and a restore
	// holds the guard for its whole run. A held guard surfaces as the same
	// non-fatal warning; the next backup re-applies the saved config under the
	// guard anyway.
	//
	// Applying it may also enable WAL archiving, which RESTARTS PostgreSQL, so it
	// first claims the import admission gate like the startup and scheduled
	// self-heals: never under a migration import or swap, a restore, or a version
	// upgrade (a non-fatal "saved but not applied yet" warning instead). It waits
	// briefly for another self-heal holding the gate — e.g. the one every panel
	// start runs — instead of failing with a misleading "a backup is running".
	var changed bool
	var perr error
	if release, ok := s.claimGateForConfigSave(ctx); ok {
		perr = s.backups.WithBackupGuard(ctx, func(ctx context.Context) error {
			var cerr error
			changed, cerr = s.applySavedBackupConfig(ctx)
			return cerr
		})
		release()
	} else {
		perr = errConfigSaveGateBusy()
	}
	if perr != nil {
		s.audit(ctx, "configure_backup", "pgbackrest", "failure", "configure pgBackRest failed", core.CodeOf(perr))
		ae, _ := toAPIError(perr)
		resp["backup_configured"] = false
		resp["backup_warning"] = ae.Message
		if ae.Hint != "" {
			resp["backup_hint"] = ae.Hint
		}
		// Surface the underlying command's stderr (the precise reason) so the
		// operator sees WHY the target failed right where they entered it.
		if s, ok := ae.Details["stderr"].(string); ok && s != "" {
			resp["backup_detail"] = s
		}
		s.log.Warn("pgBackRest configuration failed after config save", "err", perr)
	} else {
		resp["backup_configured"] = true
		if changed {
			s.audit(ctx, "configure_backup", "pgbackrest", "success", "pgBackRest configured", "")
		}
	}

	// Reload so the response reflects exactly what was persisted (secrets stay
	// redacted via the json:"-" tags).
	writeData(w, http.StatusOK, resp)
}

// applyConfigUpdate overlays the provided pointer fields onto cfg. Nil pointers
// are left unchanged. An empty SecretKey string preserves the stored secret
// (write-only semantics); to clear it the operator must use the CLI.
func applyConfigUpdate(cfg *config.Config, req updateConfigRequest) {
	setIf(&cfg.OTLPEndpoint, req.OTLPEndpoint)
	setIfBool(&cfg.OTLPInsecure, req.OTLPInsecure)
	setIf(&cfg.Stanza, req.Stanza)
	setIfInt(&cfg.RetentionDays, req.RetentionDays)
	setIfInt(&cfg.QueryLimit, req.QueryLimit)

	if b := req.Backup; b != nil {
		setIf(&cfg.Backup.Endpoint, b.Endpoint)
		setIf(&cfg.Backup.Region, b.Region)
		setIf(&cfg.Backup.Bucket, b.Bucket)
		setIf(&cfg.Backup.Prefix, b.Prefix)
		setIf(&cfg.Backup.AccessKey, b.AccessKey)
		setIfBool(&cfg.Backup.UseSSL, b.UseSSL)
		setIf(&cfg.Backup.URIStyle, b.URIStyle)
		// Write-only secrets: only overwrite when a non-empty value is given, so a
		// round-tripped (redacted) form never clears the stored value.
		if b.SecretKey != nil && *b.SecretKey != "" {
			cfg.Backup.SecretKey = *b.SecretKey
		}
		if b.CipherPass != nil && *b.CipherPass != "" {
			cfg.Backup.CipherPass = *b.CipherPass
		}
	}

	if sc := req.Schedules; sc != nil {
		setIf(&cfg.Schedules.FullBackup, sc.FullBackup)
		setIf(&cfg.Schedules.IncrementalBackup, sc.IncrementalBackup)
		setIf(&cfg.Schedules.RestoreTest, sc.RestoreTest)
		setIf(&cfg.Schedules.TelemetrySample, sc.TelemetrySample)
		setIf(&cfg.Schedules.Digest, sc.Digest)
	}
}

// checkCipherWriteOnce refuses to change the repo cipher (including turning
// encryption on) once the current repo is initialised. pgBackRest encrypts
// backup.info/archive.info with the cipher in force at stanza-create, so a new
// passphrase leaves every backup, archive-push and restore unable to decrypt the
// repo: WAL piles up until the disk fills and the old passphrase is gone. A new
// cipher is only safe on a fresh repo, so a change that also moves the repo
// (endpoint, bucket or prefix) is allowed only when the new location is fresh
// (see checkMovedRepoCipher).
//
// "Initialised" is the managed pgbackrest.conf being on disk (the server writes
// it right before enabling archiving and stanza-create, which also runs on every
// startup) or any successful backup in history. Both are local, need no network,
// and err on the side of refusing.
func (s *Server) checkCipherWriteOnce(ctx context.Context, stanza string, prev, next config.S3Target) error {
	if backupRepoMoved(prev, next) {
		return s.checkMovedRepoCipher(ctx, stanza, next, prev.CipherPass != "" || next.CipherPass != "")
	}
	if prev.CipherPass == next.CipherPass {
		return nil
	}
	initialised, err := s.backups.ConfigInstalled()
	if err != nil {
		return err
	}
	if !initialised {
		if _, lerr := s.store.LatestSuccessfulBackup(ctx); lerr == nil {
			initialised = true
		} else if core.CodeOf(lerr) != core.CodeNotFound {
			return lerr
		}
	}
	if !initialised {
		return nil
	}
	return core.ConflictError("backup encryption settings can't change after the repo is initialised").
		WithHint("encryption settings can't change after the repo is initialised; start a new repo prefix " +
			"(and keep the old passphrase to restore existing backups)")
}

// checkMovedRepoCipher guards a move of the backup repo when encryption is
// involved on either side. The stored passphrase is applied to whatever repo
// the new location names, so the move is only safe when that location holds no
// stanza yet: a previously used prefix is encrypted with the passphrase it was
// created with, and the local repo (which startup initialises while no S3
// target is set) is unencrypted. The panel cannot tell which cipher an existing
// repo uses, so any existing stanza is refused, and a failed check (network,
// permissions) is refused too: fail closed.
func (s *Server) checkMovedRepoCipher(ctx context.Context, stanza string, next config.S3Target, encrypted bool) error {
	if !encrypted {
		return nil
	}
	held, err := s.backups.RepoHoldsStanza(ctx, backup.ConfigParams{
		Stanza:        stanza,
		Endpoint:      next.Endpoint,
		Region:        next.Region,
		Bucket:        next.Bucket,
		Prefix:        next.Prefix,
		AccessKey:     next.AccessKey,
		SecretKey:     next.SecretKey,
		UseSSL:        next.UseSSL,
		URIStyle:      next.URIStyle,
		LocalRepoPath: s.backups.LocalRepoPath(),
	})
	if err != nil {
		return core.ConflictError("could not check whether the new backup location already holds a repo, so the encryption passphrase was not applied to it").
			WithHint("check the S3 endpoint, bucket and credentials (or local repo permissions) and retry; " +
				"encryption settings can't change after a repo is initialised, so only a new repo prefix is accepted").
			Wrap(err)
	}
	if held {
		return core.ConflictError("the new backup location already holds a pgBackRest repo whose encryption can't be changed").
			WithHint("encryption settings can't change after the repo is initialised; start a new repo prefix that has never held " +
				"backups (and keep each old passphrase to restore that repo's backups)")
	}
	return nil
}

// backupRepoMoved reports whether the repository location (endpoint, bucket or
// prefix) differs, i.e. the next config points at a different pgBackRest repo.
func backupRepoMoved(a, b config.S3Target) bool {
	return a.Endpoint != b.Endpoint || a.Bucket != b.Bucket || a.Prefix != b.Prefix
}

// s3TargetChanged reports whether the fields that define the S3 transport (shared
// by backups and the drop-off mode) differ between two targets. SecretKey is
// included so rotating credentials counts as a change; an empty incoming SecretKey
// means "unchanged" (applyConfigUpdate preserves the stored secret), so it compares
// equal and is not falsely flagged. Prefix/CipherPass are backup-repo concerns that
// don't affect which bucket the drop-off transport talks to, so they're excluded.
func s3TargetChanged(a, b config.S3Target) bool {
	return a.Endpoint != b.Endpoint ||
		a.Region != b.Region ||
		a.Bucket != b.Bucket ||
		a.AccessKey != b.AccessKey ||
		a.SecretKey != b.SecretKey ||
		a.UseSSL != b.UseSSL ||
		a.PathStyle() != b.PathStyle()
}

func setIf(dst *string, src *string) {
	if src != nil {
		*dst = *src
	}
}

func setIfBool(dst *bool, src *bool) {
	if src != nil {
		*dst = *src
	}
}

func setIfInt(dst *int, src *int) {
	if src != nil {
		*dst = *src
	}
}
