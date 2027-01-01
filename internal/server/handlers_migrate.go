package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/go-chi/chi/v5"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/migrate"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
)

// sourceConnRequest is the user-supplied source Postgres connection for a
// direct-pull migration. The Password is read from the request but is NEVER
// persisted to the store, logged, or placed in any error/audit text — only the
// redacted "user@host:port/db" form (ConnInfo.Redacted()) is ever surfaced.
type sourceConnRequest struct {
	Host     string `json:"host"`
	Port     string `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	Database string `json:"database"`
	SSLMode  string `json:"sslmode"`
}

// toConnInfo converts the wire shape to a migrate.ConnInfo.
func (c sourceConnRequest) toConnInfo() migrate.ConnInfo {
	return migrate.ConnInfo{
		Host:     c.Host,
		Port:     c.Port,
		User:     c.User,
		Password: c.Password,
		SSLMode:  c.SSLMode,
		Database: c.Database,
	}
}

// singleDBRequest drives a direct single-database pull: dump one database from
// the source and restore it into TargetDatabase on this panel's Postgres.
type singleDBRequest struct {
	Source         sourceConnRequest `json:"source"`
	TargetDatabase string            `json:"target_database"`
	Overwrite      bool              `json:"overwrite"`
	Confirm        string            `json:"confirm"`
	// TrustedSource restores this one dump with superuser rights.
	TrustedSource trustedFlag `json:"trusted_source"`
}

// clusterRequest drives a direct whole-cluster pull: every non-template source
// database plus globals, restored into this panel's Postgres.
type clusterRequest struct {
	Source    sourceConnRequest `json:"source"`
	Overwrite bool              `json:"overwrite"`
	// Exclude names source databases to skip entirely (never dumped, dropped, or
	// restored).
	Exclude []string `json:"exclude"`
	// PostgresAs is the name the source's database postgres gets here. Empty: it isn't
	// imported, and if it holds anything it has to be excluded by name.
	PostgresAs string `json:"postgres_as"`
	// UseExistingRoles names roles of this server that stand in for the source's roles of
	// the same name. Any other name that is taken stops the import before it writes.
	UseExistingRoles []string `json:"use_existing_roles"`
	// Confirm gates the most destructive operation in the feature: a whole-cluster
	// overwrite drops EVERY matching local database. Because there is no single
	// database name to echo, the operator must type the fixed sentinel
	// clusterOverwriteConfirm ("OVERWRITE") to authorize it.
	Confirm string `json:"confirm"`
	// TrustedSource restores this one import with superuser rights.
	TrustedSource trustedFlag `json:"trusted_source"`
}

// job is the import the request asks for.
func (r clusterRequest) job(source migrate.ConnInfo) migrate.Job {
	return migrate.Job{
		Mode:             migrate.ModeCluster,
		Source:           source,
		Overwrite:        r.Overwrite,
		ExcludeDatabases: r.Exclude,
		PostgresAs:       r.PostgresAs,
		ExistingRoles:    r.UseExistingRoles,
	}
}

// clusterOverwriteConfirm is the fixed phrase an operator must type to authorize
// a destructive whole-cluster overwrite (which can drop every matching local
// database). A bare boolean is never sufficient.
const clusterOverwriteConfirm = "OVERWRITE"

// createSessionRequest creates the ssh-less TARGET session (S3 channel) for a
// named database. The 6-char code it returns is shared with the source panel.
type createSessionRequest struct {
	Database string `json:"database"`
	// TrustedSource restores the dump of this one session with superuser rights.
	// The receiving panel decides; the sending panel cannot ask for it.
	TrustedSource trustedFlag `json:"trusted_source"`
}

// trustedFlag is the import option "trusted source": the dump is restored as the
// Postgres superuser, so any code in it runs with full admin rights on the
// database server. Only a literal JSON true turns it on; a missing, null or
// malformed value is off. It belongs to one import and is never stored as a
// setting.
type trustedFlag bool

// UnmarshalJSON never fails: a value it does not understand must not become
// true, and the restricted import is the safe way to go on.
func (f *trustedFlag) UnmarshalJSON(b []byte) error {
	*f = trustedFlag(string(b) == "true")
	return nil
}

// describe adds the option to the text that audit and history show, so that it
// stays visible which imports ran with superuser rights.
func (f trustedFlag) describe(summary string) string {
	if !f {
		return summary
	}
	return summary + " (trusted source)"
}

// exportSessionRequest joins an ssh-less session as the SOURCE and starts the
// export of the named database to the shared bucket.
type exportSessionRequest struct {
	Source   sourceConnRequest `json:"source"`
	Database string            `json:"database"`
}

// migrateStartedResponse is the immediate response for an async migration job:
// the local record id the SPA polls plus the initial status.
type migrateStartedResponse struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
}

// handleMigrateSingleDB starts a DIRECT single-database pull. It needs NO S3: the
// panel runs pg_dump against the user-supplied source and pg_restore into its own
// Postgres. It validates input, inserts a local record (the source of truth the
// SPA polls), spawns the background worker on a context that survives the
// response, and returns the record id immediately. POST /migrate/single-db.
func (s *Server) handleMigrateSingleDB(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req singleDBRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	source := req.Source.toConnInfo()
	if err := validateDirectSource(source, true); err != nil {
		s.audit(ctx, "migrate_single_db", req.TargetDatabase, "failure", "invalid source connection", core.CodeOf(err))
		writeError(w, err)
		return
	}
	if err := core.ValidateIdentifier(req.TargetDatabase, "database"); err != nil {
		s.audit(ctx, "migrate_single_db", req.TargetDatabase, "failure", "invalid target database", core.CodeOf(err))
		writeError(w, err)
		return
	}

	// A destructive overwrite must be authorized by re-typing the target database
	// name server-side, not by a bare boolean. A checkbox alone can never drop a
	// non-empty target: when Overwrite is set the operator must echo TargetDatabase
	// in Confirm, otherwise this returns a typed *core.SafetyError (CodeSafety) and
	// no job is started. (The orchestrator's non-empty refusal remains a second
	// line of defence for the case where the operator did NOT opt into overwrite.)
	if req.Overwrite {
		if err := core.RequireConfirmation("overwrite database "+req.TargetDatabase, req.TargetDatabase, req.Confirm); err != nil {
			s.audit(ctx, "migrate_single_db", req.TargetDatabase, "failure", "overwrite not confirmed", core.CodeOf(err))
			writeError(w, err)
			return
		}
	}

	// The target is this panel's local Postgres; it is resolved inside the worker
	// (it needs a live Postgres for the port) so the handler can record the job and
	// return an id even when Postgres is momentarily unreachable — the worker then
	// fails the job with a clear error rather than the request failing opaquely.
	job := migrate.Job{
		Mode:           migrate.ModeSingleDB,
		Source:         source,
		TargetDatabase: req.TargetDatabase,
		Overwrite:      req.Overwrite,
	}
	id, err := s.startDirectJob(ctx, job, req.TrustedSource)
	if err != nil {
		s.audit(ctx, "migrate_single_db", req.TargetDatabase, "failure", "could not record migration", core.CodeOf(err))
		writeError(w, err)
		return
	}

	s.audit(ctx, "migrate_single_db", req.TargetDatabase, "success",
		req.TrustedSource.describe(migrationSummaryFor(migrate.ModeSingleDB, source.Redacted())), "")
	writeData(w, http.StatusAccepted, migrateStartedResponse{ID: id, Status: string(migrate.StatusImporting)})
}

// handleMigrateCluster starts a DIRECT whole-cluster pull. Like single-db it
// needs NO S3. POST /migrate/cluster.
func (s *Server) handleMigrateCluster(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req clusterRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	source := req.Source.toConnInfo()
	// Cluster mode targets the whole instance, so no source database is required.
	if err := validateDirectSource(source, false); err != nil {
		s.audit(ctx, "migrate_cluster", "", "failure", "invalid source connection", core.CodeOf(err))
		writeError(w, err)
		return
	}

	// Excluded names refer to EXISTING source databases, so they get the catalog-name
	// check (mixed case, hyphens, etc. are legitimate), not the create-name one.
	for _, name := range req.Exclude {
		if err := core.ValidateCatalogName(name, "excluded database"); err != nil {
			s.audit(ctx, "migrate_cluster", source.Redacted(), "failure", "invalid excluded database", core.CodeOf(err))
			writeError(w, err)
			return
		}
	}

	if req.PostgresAs != "" {
		if err := core.ValidateCatalogName(req.PostgresAs, "database"); err != nil {
			s.audit(ctx, "migrate_cluster", source.Redacted(), "failure", "invalid name for the database postgres", core.CodeOf(err))
			writeError(w, err)
			return
		}
	}

	for _, name := range req.UseExistingRoles {
		if err := core.ValidateCatalogName(name, "role"); err != nil {
			s.audit(ctx, "migrate_cluster", source.Redacted(), "failure", "invalid role name", core.CodeOf(err))
			writeError(w, err)
			return
		}
	}

	// A whole-cluster overwrite drops every matching local database, so it requires
	// the operator to type the fixed sentinel; a bare boolean can never authorize
	// it. (directCluster additionally refuses any non-empty target when Overwrite is
	// NOT set, mirroring the single-db gate.)
	if req.Overwrite {
		if err := core.RequireConfirmation("overwrite all databases on this panel", clusterOverwriteConfirm, req.Confirm); err != nil {
			s.audit(ctx, "migrate_cluster", source.Redacted(), "failure", "overwrite not confirmed", core.CodeOf(err))
			writeError(w, err)
			return
		}
	}

	// The target (this panel's local Postgres) is resolved inside the worker; see
	// the single-db handler for why.
	id, err := s.startDirectJob(ctx, req.job(source), req.TrustedSource)
	if err != nil {
		s.audit(ctx, "migrate_cluster", source.Redacted(), "failure", "could not record migration", core.CodeOf(err))
		writeError(w, err)
		return
	}

	s.audit(ctx, "migrate_cluster", source.Redacted(), "success",
		req.TrustedSource.describe(migrationSummaryFor(migrate.ModeCluster, source.Redacted())), "")
	writeData(w, http.StatusAccepted, migrateStartedResponse{ID: id, Status: string(migrate.StatusImporting)})
}

// importTargetKey is the admission-gate key for a direct job: the single target
// database for single-db, or the whole-cluster sentinel for a cluster import (which
// targets every database and has no single name).
func importTargetKey(job migrate.Job) string {
	if job.Mode == migrate.ModeCluster {
		return clusterImportTarget
	}
	return job.TargetDatabase
}

// startDirectJob inserts the local migration record and spawns the direct-pull
// worker on a background context. It returns the record id. The Source.Redacted()
// summary is the only source detail persisted — never the password.
//
// It first claims the target database in the process-local admission gate so a
// second import into the same local target (any mode) is rejected rather than racing
// the restore; the spawned worker releases the claim when it exits.
func (s *Server) startDirectJob(ctx context.Context, job migrate.Job, trusted trustedFlag) (int64, error) {
	// The lock covers the moment the import is recorded: a change to the same
	// database either ends before that, or sees the record and refuses. Only an
	// import of the whole server keeps it until the end. An update of indiepg, which
	// would end the import half way, stays out until the end of any import.
	allowUpdates, err := oplock.StopsPostgres(ctx, s.lockPath, 0)
	if err != nil {
		return 0, err
	}
	unlock, err := s.lockWholeServer(ctx)
	if err != nil {
		allowUpdates()
		return 0, err
	}
	target := importTargetKey(job)
	if err := s.claimImport(ctx, target, directTargetLabel(job)); err != nil {
		unlock()
		allowUpdates()
		return 0, err
	}
	rec := storeMigrationRecord(job)
	rec.SourceSummary = trusted.describe(rec.SourceSummary)
	id, err := s.store.InsertMigration(ctx, rec)
	if err != nil {
		s.releaseImportTarget(target)
		unlock()
		allowUpdates()
		return 0, err
	}
	if job.Mode != migrate.ModeCluster {
		unlock()
	}
	go func() {
		defer allowUpdates()
		defer unlock()
		s.runDirectJob(id, job, trusted)
	}()
	return id, nil
}

// directTargetLabel is the human-readable target for a busy-target conflict message:
// the database name for single-db, or "the cluster" when no single name applies.
func directTargetLabel(job migrate.Job) string {
	if job.Mode == migrate.ModeCluster {
		return "the cluster"
	}
	return job.TargetDatabase
}

// handleListMigrations returns the migration history, newest first. Read-only;
// no audit. GET /migrate.
func (s *Server) handleListMigrations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	recs, err := s.store.ListMigrations(ctx, 50)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]migrationResponse, 0, len(recs))
	for _, m := range recs {
		out = append(out, toMigrationResponse(m))
	}
	writeData(w, http.StatusOK, map[string]any{"migrations": out})
}

// handleGetMigration returns one migration record by id so the SPA can poll a
// direct job's progress. Read-only; no audit. GET /migrate/{id}.
func (s *Server) handleGetMigration(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := parseIDParam(r, "id")
	if err != nil {
		writeError(w, err)
		return
	}
	rec, err := s.store.GetMigration(ctx, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeData(w, http.StatusOK, toMigrationResponse(*rec))
}

// handleCreateMigrationSession creates an ssh-less TARGET session over the shared
// S3 bucket. This is the ONLY honest "requires S3" path: when no S3 target is
// configured s.migrate is nil and we return a typed CodeInternal error pointing
// the operator at either configuring S3 or using the direct pull (which needs
// none). POST /migrate/sessions.
func (s *Server) handleCreateMigrationSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc := s.migrateService()
	if svc == nil {
		writeError(w, errSSHLessRequiresS3())
		return
	}

	var req createSessionRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	// Validate the target name up front so the admission gate can be claimed BEFORE any
	// S3 session document is written. CreateSession applies the same checks, but doing
	// them here means a busy-target (or invalid-name) rejection leaves NO orphaned
	// session.json in the bucket. Mirrors migrate.Service.CreateSession.
	if req.Database == "" {
		writeError(w, core.ValidationError("database is required to create a migration session"))
		return
	}
	if err := core.ValidateIdentifier(req.Database, "database"); err != nil {
		writeError(w, err)
		return
	}

	// Claim the local target BEFORE CreateSession: a target another import is already
	// restoring into must reject this one rather than race the restore — and rejecting
	// before the S3 write means a busy-target refusal cannot orphan a session. The
	// worker releases the claim when it exits (after import or TTL).
	if err := s.claimImport(ctx, req.Database, req.Database); err != nil {
		s.audit(ctx, "migrate_session_create", req.Database, "failure", "target busy or refused", core.CodeOf(err))
		writeError(w, err)
		return
	}
	targetClaimHeld := true
	defer func() {
		if targetClaimHeld {
			s.releaseImportTarget(req.Database)
		}
	}()

	sess, err := svc.CreateSession(ctx, req.Database, migrate.DefaultTTL)
	if err != nil {
		s.audit(ctx, "migrate_session_create", req.Database, "failure", "create session failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	// From here a pre-worker failure must also delete the session.json we just wrote, or
	// it would linger in S3 until the expiry sweep. Cleared once the worker owns it.
	sessionCreated := true
	defer func() {
		if sessionCreated {
			// Use a background context so cleanup runs even if the request ctx is done.
			if cerr := svc.CleanupSession(context.Background(), sess.Code); cerr != nil {
				s.log.Warn("could not clean up orphaned migration session", "code", sess.Code, "err", cerr)
			}
		}
	}()

	rec := sessionMigrationRecord(sess.Code, sess.Database)
	if req.TrustedSource {
		rec.SourceSummary = req.TrustedSource.describe("session " + sess.Code)
	}
	id, err := s.store.InsertMigration(ctx, rec)
	if err != nil {
		s.audit(ctx, "migrate_session_create", req.Database, "failure", "could not record migration", core.CodeOf(err))
		writeError(w, err)
		return
	}

	// The target side waits for the source to export, then imports. It resolves
	// the local target Postgres itself so the request returns immediately.
	go s.runImportWorker(id, sess.Code, sess.Database, req.TrustedSource)
	targetClaimHeld = false // the worker now owns the claim
	sessionCreated = false  // the worker now owns the session lifecycle

	s.audit(ctx, "migrate_session_create", sess.Code, "success",
		req.TrustedSource.describe("ssh-less target session created"), "")
	writeData(w, http.StatusCreated, sess)
}

// handleGetMigrationSession returns the ssh-less session document by code (the
// cross-panel channel) and best-effort mirrors its status into the local record.
// Requires S3. GET /migrate/sessions/{code}.
func (s *Server) handleGetMigrationSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc := s.migrateService()
	if svc == nil {
		writeError(w, errSSHLessRequiresS3())
		return
	}
	code := chi.URLParam(r, "code")
	sess, err := svc.GetSession(ctx, code)
	if err != nil {
		writeError(w, err)
		return
	}
	writeData(w, http.StatusOK, sess)
}

// handleExportMigrationSession joins an ssh-less session as the SOURCE and starts
// the export of the named database to the shared bucket. Requires S3.
// POST /migrate/sessions/{code}/export.
func (s *Server) handleExportMigrationSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc := s.migrateService()
	if svc == nil {
		writeError(w, errSSHLessRequiresS3())
		return
	}
	code := chi.URLParam(r, "code")

	var req exportSessionRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	sess, err := svc.GetSession(ctx, code)
	if err != nil {
		s.audit(ctx, "migrate_session_export", code, "failure", "session not found", core.CodeOf(err))
		writeError(w, err)
		return
	}

	// The database to EXPORT is the source database chosen on this panel; the
	// session's Database is the name the receiving panel restores INTO, which may
	// differ. It is only the default when this side names no database.
	source := req.Source.toConnInfo()
	if req.Database != "" {
		source.Database = req.Database
	}
	if source.Database == "" {
		source.Database = sess.Database
	}
	if err := validateDirectSource(source, true); err != nil {
		s.audit(ctx, "migrate_session_export", code, "failure", "invalid source connection", core.CodeOf(err))
		writeError(w, err)
		return
	}
	rec := sessionMigrationRecord(sess.Code, source.Database)
	rec.Role = "source"
	rec.SourceSummary = source.Redacted()
	id, err := s.store.InsertMigration(ctx, rec)
	if err != nil {
		s.audit(ctx, "migrate_session_export", code, "failure", "could not record migration", core.CodeOf(err))
		writeError(w, err)
		return
	}

	go s.runExportJob(id, sess, source)

	s.audit(ctx, "migrate_session_export", code, "success",
		migrationSummaryFor(migrate.ModeSession, source.Redacted()), "")
	writeData(w, http.StatusAccepted, migrateStartedResponse{ID: id, Status: string(migrate.StatusExporting)})
}

// handleCancelMigrationSession cancels an ssh-less session that is NOT running:
// it deletes the shared session document and dump and marks the local record
// failed. Requires S3. DELETE /migrate/sessions/{code}.
//
// A session that is being exported or imported is refused, like a running
// drop-off import. Deleting its documents would not stop the worker: an import
// would keep restoring into this server's database, and an export would simply
// re-create session.json on its next update — so "cancelled" would be a lie.
func (s *Server) handleCancelMigrationSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc := s.migrateService()
	if svc == nil {
		writeError(w, errSSHLessRequiresS3())
		return
	}
	code := chi.URLParam(r, "code")

	if err := s.sessionCancellable(ctx, svc, code); err != nil {
		s.audit(ctx, "migrate_session_cancel", code, "failure", "session is running", core.CodeOf(err))
		writeError(w, err)
		return
	}

	if err := svc.CleanupSession(ctx, code); err != nil {
		s.audit(ctx, "migrate_session_cancel", code, "failure", "cleanup failed", core.CodeOf(err))
		writeError(w, err)
		return
	}

	// Best-effort: mark the local record for this code failed/cancelled so the UI
	// reflects the cancellation. A missing record is not an error.
	if rec, err := s.store.GetMigrationByCode(ctx, code); err == nil {
		if rec.Status != string(migrate.StatusCompleted) {
			rec.Status = string(migrate.StatusFailed)
			rec.Phase = ""
			rec.Error = "cancelled"
			now := nowUTC()
			rec.FinishedAt = &now
			if uerr := s.store.UpdateMigration(ctx, *rec); uerr != nil {
				s.log.Warn("could not mark cancelled migration record", "code", code, "err", uerr)
			}
		}
	}

	s.audit(ctx, "migrate_session_cancel", code, "success", "ssh-less session cancelled", "")
	writeData(w, http.StatusOK, map[string]any{"ok": true})
}

// sessionCancellable refuses a cancel while either side is actively working on
// the session: the shared document says exporting/importing, or this panel's own
// record for the code is mid-export/import. A missing session document is fine
// (nothing left to stop).
func (s *Server) sessionCancellable(ctx context.Context, svc *migrate.Service, code string) error {
	running := func(st string) bool {
		return st == string(migrate.StatusExporting) || st == string(migrate.StatusImporting)
	}
	sess, err := svc.GetSession(ctx, code)
	if err != nil && core.CodeOf(err) != core.CodeNotFound {
		return err
	}
	busy := err == nil && running(string(sess.Status))
	if rec, rerr := s.store.GetMigrationByCode(ctx, code); rerr == nil && rec.FinishedAt == nil && running(rec.Status) {
		busy = true
	}
	if busy {
		return core.ConflictError("migration session %s is being exported or imported right now and cannot be cancelled", code).
			WithHint("wait for it to finish or fail; a failed import removes any database it created")
	}
	return nil
}

// restoreInFlightTarget is the admission-gate key a backup restore holds (with
// clusterImportTarget) for its whole run; like clusterImportTarget, the NUL byte
// keeps it from colliding with a real database name.
const restoreInFlightTarget = "\x00backup-restore"

// backupConfigInFlightTarget is the admission-gate key the pgBackRest self-heal
// (at startup, and before each scheduled backup) holds with clusterImportTarget:
// it may enable WAL archiving, which restarts PostgreSQL, so no import may run
// meanwhile.
const backupConfigInFlightTarget = "\x00backup-config"

// claimExclusive reserves the whole server under key: it succeeds only when
// nothing holds the admission gate, and while held it blocks every new import
// (the cluster sentinel it also holds conflicts with any per-database or
// cluster claim) and every other exclusive claim. release must be called when
// the work ends.
func (s *Server) claimExclusive(key string) (release func(), ok bool) {
	s.importTargetsMu.Lock()
	defer s.importTargetsMu.Unlock()
	if s.inFlightImportTargets == nil {
		s.inFlightImportTargets = make(map[string]struct{})
	}
	if len(s.inFlightImportTargets) > 0 {
		return nil, false
	}
	s.inFlightImportTargets[clusterImportTarget] = struct{}{}
	s.inFlightImportTargets[key] = struct{}{}
	return func() {
		s.importTargetsMu.Lock()
		defer s.importTargetsMu.Unlock()
		delete(s.inFlightImportTargets, clusterImportTarget)
		delete(s.inFlightImportTargets, key)
	}, true
}

// claimRestoreExclusive reserves the server for a backup restore, which replaces
// the whole data directory (see claimExclusive).
func (s *Server) claimRestoreExclusive() (release func(), ok bool) {
	return s.claimExclusive(restoreInFlightTarget)
}

// gateHeld reports whether key holds the admission gate.
func (s *Server) gateHeld(key string) bool {
	s.importTargetsMu.Lock()
	defer s.importTargetsMu.Unlock()
	_, ok := s.inFlightImportTargets[key]
	return ok
}

// restoreInFlight reports whether a backup restore holds the admission gate.
func (s *Server) restoreInFlight() bool {
	return s.gateHeld(restoreInFlightTarget)
}

// backupConfigInFlight reports whether the backup self-heal (startup or
// scheduled) holds the admission gate.
func (s *Server) backupConfigInFlight() bool {
	return s.gateHeld(backupConfigInFlightTarget)
}

// migrationImportInFlight reports whether anything other than a backup restore
// — a migration import, or the startup backup self-heal that may restart
// PostgreSQL — currently holds the admission gate. The version-upgrade handlers
// call it while holding upgradeMu; claimImport claims under the same lock, so an
// import and an upgrade can never both start.
func (s *Server) migrationImportInFlight() bool {
	s.importTargetsMu.Lock()
	defer s.importTargetsMu.Unlock()
	n := len(s.inFlightImportTargets)
	if _, ok := s.inFlightImportTargets[restoreInFlightTarget]; ok {
		n -= 2 // the restore's own two keys
	}
	return n > 0
}

// errBackupConfigInFlight is the refusal an import, restore or upgrade gets
// while the backup self-heal (startup or scheduled) runs.
func errBackupConfigInFlight() error {
	return core.ConflictError("the panel is re-applying the stored backup settings (this can restart PostgreSQL)").
		WithHint("retry in a minute or two")
}

// gateBusyError is the refusal for work that needs the server to itself while
// the admission gate is held: it names the startup backup self-heal when that is
// the holder, and a migration import otherwise.
func (s *Server) gateBusyError() error {
	if s.backupConfigInFlight() {
		return errBackupConfigInFlight()
	}
	return errMigrationInFlight()
}

// errMigrationInFlight is the refusal a backup restore or version upgrade gets
// while a migration is importing into this server.
func errMigrationInFlight() error {
	return core.ConflictError("a migration is importing into this server right now").
		WithHint("wait for the migration to finish or fail (see Migrate), then retry")
}

// claimImport claims a local import target like claimImportTarget, but first
// refuses a target that no import may write to (see admitImportTarget). It also
// refuses while a PostgreSQL version upgrade is running or awaits finalize /
// rollback, and reports a running backup restore distinctly. Holding upgradeMu
// for the claim makes it atomic with the upgrade handlers' in-flight check.
func (s *Server) claimImport(ctx context.Context, target, label string) error {
	if target != clusterImportTarget {
		if err := s.admitImportTarget(ctx, target); err != nil {
			return err
		}
	}
	if !s.upgradeMu.TryLock() {
		return core.ConflictError("a PostgreSQL version upgrade is running on this server").
			WithHint("wait for the upgrade to finish before starting a migration")
	}
	defer s.upgradeMu.Unlock()
	if s.upgrades != nil {
		if st, err := s.upgrades.Load(ctx); err == nil && st.Pending != nil {
			return core.ConflictError("a PostgreSQL major upgrade is waiting to be finalized or rolled back").
				WithHint("finalize or roll back the upgrade first; a rollback would discard anything imported meanwhile")
		}
	}
	if !s.claimImportTarget(target) {
		if s.restoreInFlight() {
			return core.ConflictError("a backup restore is running on this server").
				WithHint("wait for the restore to finish before starting a migration")
		}
		if s.backupConfigInFlight() {
			return errBackupConfigInFlight()
		}
		return errImportTargetBusy(label)
	}
	return nil
}

// errSSHLessRequiresS3 is the single, honest "S3 required" error. It is returned
// ONLY by the ssh-less handshake endpoints when no S3 target is configured; the
// direct pull endpoints never produce it. The hint points the operator at the
// no-S3 alternative.
func errSSHLessRequiresS3() error {
	return core.InternalError("cross-panel (ssh-less) migration requires S3 object storage").
		WithHint("configure an S3 backup target in Settings, or use Direct pull which needs no S3")
}

// validateDirectSource validates a user-supplied source connection for a direct
// pull or ssh-less export. A source must be remote (a real host); a missing host
// is rejected so the panel never tries to "migrate" from itself by accident.
// requireDatabase gates whether a source database name is mandatory (single-db
// and export require it; cluster does not).
func validateDirectSource(c migrate.ConnInfo, requireDatabase bool) error {
	if c.Host == "" {
		return core.ValidationError("source host is required").
			WithHint("enter the source Postgres host (and port/credentials) to pull from")
	}
	if err := validateSourceHost(c.Host); err != nil {
		return err
	}
	if strings.Contains(c.User, "://") || strings.Contains(c.Database, "://") {
		return errConnectionString()
	}
	if requireDatabase {
		if c.Database == "" {
			return core.ValidationError("source database is required")
		}
		// An EXISTING source database name: catalog rules (my-app, user and order
		// are legal), always quoted downstream. The strict identifier rule applies
		// only to names this panel creates.
		if err := core.ValidateCatalogName(c.Database, "source database"); err != nil {
			return err
		}
	}
	if err := validateSourcePort(c.Port); err != nil {
		return err
	}
	if err := validateSourceUser(c.User); err != nil {
		return err
	}
	if err := validateSourceSSLMode(c.SSLMode); err != nil {
		return err
	}
	return nil
}

// validateSourceHost rejects anything but a host name or address. The host is stored
// and shown with the job, and a pasted connection string would carry its password
// there. For the same reason the message does not repeat the value.
func validateSourceHost(host string) error {
	for _, r := range host {
		if unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(`/@=?#&'"\`, r) {
			return errConnectionString()
		}
	}
	return nil
}

func errConnectionString() error {
	return core.ValidationError("source host, user and database must be plain values, not a connection string").
		WithHint("enter only the host name or IP address as host, and the user, password and database in their own fields")
}

// validateSourcePort rejects a non-numeric or out-of-range source port. The port
// is a string carried verbatim into the `-p <port>` libpq argv (value position,
// no shell — never an injection); validating it just turns an opaque connect-time
// libpq failure into a clear up-front error. Empty is allowed (defaults to 5432).
func validateSourcePort(port string) error {
	if port == "" {
		return nil
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return core.ValidationError("source port must be a number between 1 and 65535").
			WithHint("enter the source Postgres port, e.g. 5432, or leave it blank")
	}
	return nil
}

// validateSourceUser rejects a source role name carrying a control character or
// exceeding Postgres's 63-byte identifier limit. The user flows into the `-U
// <user>` libpq argv (value position, no shell — never an injection); the guard
// keeps a stray newline/NUL out of the argv and fails a too-long name fast with a
// clear message instead of a confusing libpq error. Empty is allowed (libpq then
// defaults to the OS user). Role names legitimately contain mixed case and
// symbols, so only control characters — never ordinary punctuation — are rejected.
func validateSourceUser(user string) error {
	if user == "" {
		return nil
	}
	if len(user) > 63 {
		return core.ValidationError("source user name is too long (max 63 bytes)")
	}
	for _, r := range user {
		if r < 0x20 || r == 0x7f {
			return core.ValidationError("source user name contains a control character")
		}
	}
	return nil
}

// allowedSSLModes is the exact set of libpq sslmode values. Validating against it
// (PGSSLMODE flows into the client env in value position, no shell) turns a typo
// like "yes" into a clear up-front error rather than an opaque libpq connect
// failure. Empty is allowed — libpq then applies its own default (prefer).
var allowedSSLModes = map[string]bool{
	"disable":     true,
	"allow":       true,
	"prefer":      true,
	"require":     true,
	"verify-ca":   true,
	"verify-full": true,
}

func validateSourceSSLMode(mode string) error {
	if mode == "" {
		return nil
	}
	if !allowedSSLModes[mode] {
		return core.ValidationError("source sslmode must be one of disable, allow, prefer, require, verify-ca, verify-full").
			WithHint("leave sslmode blank to use the libpq default")
	}
	return nil
}
