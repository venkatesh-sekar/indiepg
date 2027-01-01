package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/venkatesh-sekar/indiepg/internal/auth"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbadmin"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
)

// credentialResult is the response for guided actions that mint a secret (a new
// login user, a one-click app, a password rotation). The plaintext secret is
// returned exactly once, here, and never persisted by the panel — the operator
// must copy it now. Secrets is omitted when an action produces no new secret.
type credentialResult struct {
	Result         core.Result       `json:"result"`
	Secrets        map[string]string `json:"secrets,omitempty"`
	ConnectionURLs map[string]string `json:"connection_urls,omitempty"`
}

// connectionInfoResponse gives the SPA the non-secret safe local defaults used
// to build connection URLs. Even when remote access is explicitly enabled, the
// panel keeps generating the universally-valid same-host loopback URL rather
// than guessing which external interface/DNS name an app should use.
type connectionInfoResponse struct {
	Scheme  string `json:"scheme"`
	Host    string `json:"host"`
	Port    string `json:"port"`
	SSLMode string `json:"sslmode"`
}

const (
	appConnScheme  = "postgresql"
	appConnHost    = "127.0.0.1"
	appConnPort    = "5432"
	appConnSSLMode = "disable"
)

func (s *Server) handleGetConnectionInfo(w http.ResponseWriter, r *http.Request) {
	writeData(w, http.StatusOK, connectionInfoResponse{
		Scheme:  appConnScheme,
		Host:    appConnHost,
		Port:    appConnPort,
		SSLMode: appConnSSLMode,
	})
}

func appConnectionURL(username, password, database string) string {
	u := url.URL{
		Scheme: appConnScheme,
		User:   url.UserPassword(username, password),
		Host:   appConnHost + ":" + appConnPort,
		Path:   "/" + database,
	}
	q := u.Query()
	q.Set("sslmode", appConnSSLMode)
	u.RawQuery = q.Encode()
	return u.String()
}

// --- query box ---

// queryRequest is the body for POST /api/query: a single read statement.
type queryRequest struct {
	SQL string `json:"sql"`
}

// queryColumn mirrors one result column for the SPA grid.
type queryColumn struct {
	Name     string `json:"name"`
	DataType string `json:"data_type"`
}

// queryResult is the full outcome of a query-box execution. ExecutedSQL is the
// statement actually run (the guard may have injected a LIMIT); Limited reports
// whether a LIMIT is in effect so the UI can warn the rows may be truncated.
type queryResult struct {
	Columns        []queryColumn `json:"columns"`
	Rows           [][]any       `json:"rows"`
	RowCount       int           `json:"row_count"`
	Limited        bool          `json:"limited"`
	ExecutedSQL    string        `json:"executed_sql"`
	DurationMS     int64         `json:"duration_ms"`
	Classification string        `json:"classification"`
}

// handleQuery runs a single read statement from the query box. The guard
// classifies and (for unbounded reads) auto-LIMITs the SQL; a non-read or
// multi-statement input is rejected with a typed safety error before any
// execution. This is read-only and is not audited.
func (s *Server) handleQuery(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req queryRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}
	if req.SQL == "" {
		writeError(w, core.ValidationError("sql is required"))
		return
	}

	rewritten, cls, err := s.guard.Check(req.SQL)
	if err != nil {
		writeError(w, err)
		return
	}

	t0 := time.Now()
	rows, err := s.pg.ExecuteRead(ctx, rewritten)
	if err != nil {
		writeError(w, err)
		return
	}
	durationMS := time.Since(t0).Milliseconds()

	cols := make([]queryColumn, len(rows.Columns))
	for i, c := range rows.Columns {
		cols[i] = queryColumn{Name: c.Name, DataType: c.DataType}
	}
	outRows := rows.Rows
	if outRows == nil {
		outRows = [][]any{}
	}

	writeData(w, http.StatusOK, queryResult{
		Columns:        cols,
		Rows:           outRows,
		RowCount:       rows.RowCount,
		Limited:        cls.HasLimit,
		ExecutedSQL:    rewritten,
		DurationMS:     durationMS,
		Classification: cls.Class.String(),
	})
}

// --- databases ---

// databaseResponse mirrors one database for the list view.
type databaseResponse struct {
	Name      string `json:"name"`
	Owner     string `json:"owner"`
	SizeBytes int64  `json:"size_bytes"`
}

// handleListDatabases returns the cluster's databases. Read-only; not audited.
func (s *Server) handleListDatabases(w http.ResponseWriter, r *http.Request) {
	dbs, err := s.pg.ListDatabases(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]databaseResponse, 0, len(dbs))
	for _, d := range dbs {
		out = append(out, databaseResponse{Name: d.Name, Owner: d.Owner, SizeBytes: d.SizeBytes})
	}
	writeData(w, http.StatusOK, out)
}

// createDatabaseRequest is the body for POST /api/databases.
type createDatabaseRequest struct {
	Name  string `json:"name"`
	Owner string `json:"owner"`
}

// handleCreateDatabase creates a database (optionally owned by an existing role).
func (s *Server) handleCreateDatabase(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, databaseTimeout)
	defer cancel()

	var req createDatabaseRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	res, err := lockedDatabase(ctx, s, req.Name, func() (core.Result, error) { return s.pg.AdminCreateDatabase(ctx, req.Name, req.Owner) })
	if err != nil {
		s.audit(ctx, "create_database", req.Name, "failure", "create database failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "create_database", req.Name, "success", "database created", "")
	writeData(w, http.StatusOK, res)
}

type createSchemaRequest struct {
	Name  string `json:"name"`
	Owner string `json:"owner"`
}

// handleCreateSchema creates an explicitly-owned schema inside the database
// named in the URL. It is a guided DDL action and is audit logged.
func (s *Server) handleCreateSchema(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, changeTimeout)
	defer cancel()
	database := chi.URLParam(r, "name")
	var req createSchemaRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}
	res, err := locked(ctx, s, func() (core.Result, error) { return s.pg.AdminCreateSchema(ctx, database, req.Name, req.Owner) })
	if err != nil {
		s.audit(ctx, "create_schema", database+"."+req.Name, "failure", "create schema failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "create_schema", database+"."+req.Name, "success", "schema created", "")
	writeData(w, http.StatusOK, res)
}

// newAppRequest is the body for POST /api/databases/new-app: the operator names
// the database and the panel derives the role set and generates the secrets.
type newAppRequest struct {
	Database string `json:"database"`
	Pooled   bool   `json:"pooled"` // also serve it through the pooler
}

// handleNewApp provisions a one-click app bundle: an owner group role, the
// database owned by it, and read-write + read-only login users. Role names are
// derived from the database; the two login passwords are generated server-side
// and returned exactly once in Secrets.
func (s *Server) handleNewApp(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, databaseTimeout)
	defer cancel()
	allowUpdates, err := oplock.StopsPostgres(ctx, s.lockPath, 0) // the restart would lose the answer
	if err != nil {
		writeError(w, err)
		return
	}
	defer allowUpdates()

	var req newAppRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	if !oldStyleName(req.Database) || req.Pooled {
		res, err := s.newApp(ctx, req.Database, req.Pooled)
		if err != nil {
			writeError(w, err)
			return
		}
		writeData(w, http.StatusOK, res)
		return
	}

	rwUser := req.Database + "_app"
	roUser := req.Database + "_readonly"
	rwPass := auth.GeneratePassword()
	roPass := auth.GeneratePassword()

	plan := admin.NewAppPlan{
		Database:      req.Database,
		OwnerRole:     req.Database + "_owner",
		ReadwriteUser: rwUser,
		ReadwritePass: rwPass,
		ReadonlyUser:  roUser,
		ReadonlyPass:  roPass,
	}

	res, err := lockedDatabase(ctx, s, req.Database, func() (core.Result, error) { return s.pg.AdminNewApp(ctx, plan) })
	if err != nil {
		s.audit(ctx, "create_new_app", req.Database, "failure", "provision new app failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "create_new_app", req.Database, "success", "new app provisioned", "")
	writeData(w, http.StatusOK, credentialResult{
		Result: res,
		Secrets: map[string]string{
			rwUser: rwPass,
			roUser: roPass,
		},
		ConnectionURLs: map[string]string{
			rwUser: appConnectionURL(rwUser, rwPass, req.Database),
			roUser: appConnectionURL(roUser, roPass, req.Database),
		},
	})
}

// dropRequest is the typed-name confirmation body shared by destructive
// database/role drops. The drop foundation methods enforce the confirmation
// against the resource name and refuse panel-managed objects.
type dropRequest struct {
	Confirm string `json:"confirm"`
}

// dropDatabaseRequest is dropRequest plus what the panel showed and the operator
// agreed to. Without the lists, a database in use is refused and every login stays.
type dropDatabaseRequest struct {
	Confirm        string   `json:"confirm"`
	EndConnections []string `json:"end_connections"`
	DeleteLogins   []string `json:"delete_logins"`
	OID            *uint32  `json:"oid"` // of the database that was shown, 0 if it was gone
}

// handleGetDeletion says what deleting a database would do. It changes nothing.
func (s *Server) handleGetDeletion(w http.ResponseWriter, r *http.Request) {
	plan, err := s.dbService(s.pg).PlanDelete(r.Context(), pathParam(r, "name"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeData(w, http.StatusOK, plan)
}

// handleDropDatabase drops a database after a typed-name confirmation, together
// with its pooler entry and the logins that were chosen.
func (s *Server) handleDropDatabase(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, databaseTimeout)
	defer cancel()
	name := pathParam(r, "name")

	var req dropDatabaseRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}
	env, err := s.dbService(s.pg).Delete(ctx, dbadmin.DeleteRequest{
		Database: name, Confirm: req.Confirm, EndConnections: req.EndConnections, DeleteLogins: req.DeleteLogins, OID: req.OID,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeData(w, http.StatusOK, s.deletionResult(ctx, name, *env.Data))
}

// deletionResult says what was deleted and what a deleted database leaves.
func (s *Server) deletionResult(ctx context.Context, database string, d dbadmin.DeleteData) core.Result {
	res := core.Ok(fmt.Sprintf("database %q dropped", database))
	if len(d.LoginsDeleted) > 0 {
		res = res.WithData("logins_deleted", d.LoginsDeleted)
	}
	var warnings, names, kept []string
	for _, l := range d.LoginsKept {
		names = append(names, l.Name)
		kept = append(kept, fmt.Sprintf("%s (%s)", l.Name, l.Reason))
	}
	if len(kept) > 0 {
		res = res.WithData("logins_kept", names)
		warnings = append(warnings, fmt.Sprintf("These logins still exist: %s. Delete them under Users if nothing else uses them.", strings.Join(kept, ", ")))
	}
	// Only a pooler that is off, or routes every database, can still have it.
	pool, err := pgbouncer.LoadSettings(ctx, s.store)
	if err == nil && slices.Contains(pool.Databases, database) {
		warnings = append(warnings, fmt.Sprintf("The saved settings of the connection pooler, which is off, still list %q. Save the Pooler page to remove it.", database))
	}
	if len(warnings) > 0 {
		res = res.WithData("warning", strings.Join(warnings, " "))
	}
	return res
}

// handleRepairPanelRead grants the panel's own read-only role browse access to
// one database: CONNECT, USAGE/SELECT on every non-system schema, and creator
// defaults so tables added later stay readable. It is the in-product fix for a
// database whose rows the Data page cannot open ("permission denied for table").
// It only ever adds SELECT/USAGE/CONNECT for the panel's own read role and is
// idempotent, so it needs no typed confirmation; it is audit logged like every
// other ACL change.
func (s *Server) handleRepairPanelRead(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, changeTimeout)
	defer cancel()
	name := pathParam(r, "name")

	res, err := locked(ctx, s, func() (core.Result, error) { return s.pg.EnsurePanelRead(ctx, name) })
	if err != nil {
		s.audit(ctx, "repair_panel_read", name, "failure", "grant panel read access failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "repair_panel_read", name, "success", "panel read access granted", "")
	writeData(w, http.StatusOK, res)
}

// goHealPanelRead runs healPanelRead in the background, bounded by
// panelReadHealTimeout and the server's lifetime (bgCtx), tracked by healWG.
// Callers use it so the heal (which walks every database and may wait out lock
// timeouts) never sits on a startup path or holds an HTTP response.
func (s *Server) goHealPanelRead(reason string) {
	s.healWG.Add(1)
	go func() {
		defer s.healWG.Done()
		ctx, cancel := context.WithTimeout(s.bgCtx, panelReadHealTimeout)
		defer cancel()
		s.healPanelRead(ctx, reason)
	}()
}

// healPanelRead re-applies the panel's read access on every database. It is
// the self-heal for databases that predate the grant or came back from an older
// backup: run at serve start (so upgrading the binary repairs an existing box)
// and after a restore. Best-effort: failures are logged per database and never
// block the caller.
//
// Both callers race Postgres coming up: after a restore it is replaying WAL
// ("the database system is starting up", then read-only while in recovery), and
// at startup it may still be starting. Those failures are retried with backoff
// until ctx ends (goHealPanelRead bounds it by panelReadHealTimeout and the
// server's lifetime); anything else is reported once, as before.
func (s *Server) healPanelRead(ctx context.Context, reason string) {
	healPanelReadRetry(ctx, s.log, reason, s.pg.EnsurePanelReadAll, panelReadHealBackoff, panelReadHealMaxBackoff)
}

// Backoff between panel-read heal attempts while Postgres is not ready: it
// starts short (a fast restart is over in seconds) and caps so a long WAL replay
// is polled every half-minute rather than hammered.
const (
	panelReadHealBackoff    = 2 * time.Second
	panelReadHealMaxBackoff = 30 * time.Second
)

// panelReadEnsurer is the shape of pg.Manager.EnsurePanelReadAll (a seam so the
// retry loop is testable without a live Postgres).
type panelReadEnsurer func(ctx context.Context) (repaired []string, failed map[string]error, err error)

// healPanelReadRetry runs ensure until it succeeds, fails for a reason retrying
// cannot fix, or ctx ends. A retry happens when the whole call, or any single
// database, failed because Postgres is not ready yet (panelReadRetryable); the
// grants are idempotent, so re-running the databases that already succeeded is
// harmless.
func healPanelReadRetry(ctx context.Context, log *core.Logger, reason string, ensure panelReadEnsurer, backoff, maxBackoff time.Duration) {
	delay := backoff
	for attempt := 1; ; attempt++ {
		repaired, failed, err := ensure(ctx)
		cause := err
		if err == nil {
			for _, ferr := range failed {
				if panelReadRetryable(ferr) {
					cause = ferr
					break
				}
			}
		}
		switch {
		case err != nil && !panelReadRetryable(err):
			log.Warn("could not ensure panel read access on databases", "reason", reason, "err", err)
			return
		case cause == nil:
			logPanelReadResult(log, reason, repaired, failed)
			return
		}

		// Postgres is not ready yet: wait and retry, unless the bound is spent.
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			log.Warn("gave up ensuring panel read access: Postgres did not become ready in time; use \"Grant panel read access\" on the Data page",
				"reason", reason, "attempts", attempt, "err", cause)
			return
		case <-timer.C:
		}
		log.Info("Postgres not ready for the panel read self-heal; retried", "reason", reason, "attempt", attempt, "waited", delay, "err", cause)
		delay = min(delay*2, maxBackoff)
	}
}

// logPanelReadResult reports a completed heal: one warning per database that
// still failed, then the summary.
func logPanelReadResult(log *core.Logger, reason string, repaired []string, failed map[string]error) {
	for db, ferr := range failed {
		log.Warn("could not ensure panel read access; use \"Grant panel read access\" on the Data page",
			"reason", reason, "database", db, "err", ferr)
	}
	log.Info("ensured panel read access on databases", "reason", reason, "databases", len(repaired), "failed", len(failed))
}

// panelReadRetryable reports whether err means Postgres is not ready YET — down
// for a restart, starting up, replaying WAL, or still read-only in recovery —
// so the self-heal should wait and try again. Everything else (a bad grant, a
// panel that never connected) is final. It reads both pgx errors (the database
// listing) and psql's stderr, which the runner folds into its error message
// (the per-database grants).
func panelReadRetryable(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "57P03", // cannot_connect_now: starting up / in recovery / shutting down
			pgErr.Code == "57P01", pgErr.Code == "57P02", // admin / crash shutdown
			pgErr.Code == "25006",               // read_only_sql_transaction: hot standby during recovery
			strings.HasPrefix(pgErr.Code, "08"): // connection_exception
			return true
		}
		return false
	}
	var connErr *pgconn.ConnectError
	if errors.As(err, &connErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{
		"the database system is starting up",
		"the database system is in recovery mode",
		"the database system is not yet accepting connections",
		"the database system is shutting down",
		"in a read-only transaction",
		"connection refused",
		"server closed the connection unexpectedly",
		"terminating connection due to administrator command",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	// The socket file is gone while Postgres is down for the restart.
	return strings.Contains(msg, ".s.pgsql.") && strings.Contains(msg, "no such file or directory")
}

// --- roles ---

// roleResponse mirrors one role for the list view.
type roleResponse struct {
	Name        string   `json:"name"`
	CanLogin    bool     `json:"can_login"`
	IsSuperuser bool     `json:"is_superuser"`
	MemberOf    []string `json:"member_of"`
	// UnfinishedDeletion is the deleted database that the role was to go with.
	UnfinishedDeletion string `json:"unfinished_deletion,omitempty"`
}

// handleListRoles returns the cluster's roles. Read-only; not audited.
func (s *Server) handleListRoles(w http.ResponseWriter, r *http.Request) {
	roles, err := s.pg.ListRoles(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]roleResponse, 0, len(roles))
	for _, ro := range roles {
		memberOf := ro.MemberOf
		if memberOf == nil {
			memberOf = []string{}
		}
		out = append(out, roleResponse{
			Name:        ro.Name,
			CanLogin:    ro.CanLogin,
			IsSuperuser: ro.IsSuperuser,
			MemberOf:    memberOf,

			UnfinishedDeletion: ro.UnfinishedDeletion,
		})
	}
	writeData(w, http.StatusOK, out)
}

// createRoleRequest is the body for POST /api/roles. A login role requires a
// generated password; the SPA never transmits an operator-chosen one.
type createRoleRequest struct {
	Username         string `json:"username"`
	CanLogin         bool   `json:"can_login"`
	GeneratePassword bool   `json:"generate_password"`
}

// handleCreateRole creates a login or group role. For a login role the panel
// generates the password server-side and returns it once in Secrets; a login
// role without generate_password is rejected (the panel never accepts a plaintext
// password from the client). A group (NOLOGIN) role produces no secret.
func (s *Server) handleCreateRole(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, changeTimeout)
	defer cancel()
	s.extendForLongOperation(w)                                   // the answer has the only copy of the password
	allowUpdates, err := oplock.StopsPostgres(ctx, s.lockPath, 0) // the restart would lose the answer
	if err != nil {
		writeError(w, err)
		return
	}
	defer allowUpdates()

	var req createRoleRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	if req.CanLogin && !req.GeneratePassword {
		writeError(w, core.ValidationError("a generated password is required for a login role").
			WithHint("enable generate_password"))
		return
	}

	var (
		res     core.Result
		secrets map[string]string
	)
	if req.CanLogin {
		pw := auth.GeneratePassword()
		res, err = locked(ctx, s, func() (core.Result, error) { return s.pg.AdminCreateRole(ctx, req.Username, pw, true) })
		if err == nil {
			secrets = map[string]string{req.Username: pw}
		}
	} else {
		res, err = locked(ctx, s, func() (core.Result, error) { return s.pg.AdminCreateRole(ctx, req.Username, "", false) })
	}
	if err != nil {
		s.audit(ctx, "create_role", req.Username, "failure", "create role failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "create_role", req.Username, "success", "role created", "")
	writeData(w, http.StatusOK, credentialResult{Result: res, Secrets: secrets})
}

// createReadonlyUserRequest is the body for POST /api/roles/readonly.
type createReadonlyUserRequest struct {
	Username string `json:"username"`
	Database string `json:"database"`
	Schema   string `json:"schema"`
	Creator  string `json:"creator"`
}

// handleCreateReadonlyUser creates a read-only login user. Without a schema it
// can read the whole database, now and later; with one it is limited to that
// schema, including default privileges for future objects made by Creator. The
// generated password is returned once in Secrets.
func (s *Server) handleCreateReadonlyUser(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, changeTimeout)
	defer cancel()
	s.extendForLongOperation(w)                                   // the answer has the only copy of the password
	allowUpdates, err := oplock.StopsPostgres(ctx, s.lockPath, 0) // the restart would lose the answer
	if err != nil {
		writeError(w, err)
		return
	}
	defer allowUpdates()

	var req createReadonlyUserRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	if req.Schema == "" && req.Creator == "" && !oldStyleName(req.Username) {
		if err := core.ValidateIdentifier(req.Username, "role"); err != nil {
			writeError(w, err)
			return
		}
		res, err := s.newReader(ctx, req.Username, req.Database)
		if err != nil {
			writeError(w, err)
			return
		}
		writeData(w, http.StatusOK, res)
		return
	}
	pw := auth.GeneratePassword()

	res, err := locked(ctx, s, func() (core.Result, error) {
		return s.pg.AdminCreateReadonlyUser(ctx, req.Username, pw, req.Database, req.Schema, req.Creator)
	})
	if err != nil {
		s.audit(ctx, "create_readonly_user", req.Username, "failure", "create read-only user failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "create_readonly_user", req.Username, "success", "read-only user created", "")
	writeData(w, http.StatusOK, credentialResult{
		Result:         res,
		Secrets:        map[string]string{req.Username: pw},
		ConnectionURLs: map[string]string{req.Username: appConnectionURL(req.Username, pw, req.Database)},
	})
}

// handleRotatePassword sets a fresh generated password on a role and returns it
// once in Secrets. The role is taken from the path; no body is read.
func (s *Server) handleRotatePassword(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, changeTimeout)
	defer cancel()
	s.extendForLongOperation(w)                                   // the answer has the only copy of the password
	allowUpdates, err := oplock.StopsPostgres(ctx, s.lockPath, 0) // the restart would lose the answer
	if err != nil {
		writeError(w, err)
		return
	}
	defer allowUpdates()
	role := chi.URLParam(r, "role")

	res, err := s.newPassword(ctx, r.Context(), role)
	if err != nil {
		writeError(w, err)
		return
	}
	writeData(w, http.StatusOK, res)
}

// handleDropRole drops a role after a typed-name confirmation.
func (s *Server) handleDropRole(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, changeTimeout)
	defer cancel()
	role := chi.URLParam(r, "role")

	var req dropRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	res, err := locked(ctx, s, func() (core.Result, error) { return s.pg.AdminDropRole(ctx, role, req.Confirm) })
	if err != nil {
		s.audit(ctx, "drop_role", role, "failure", "drop role failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "drop_role", role, "success", "role dropped", "")
	writeData(w, http.StatusOK, res)
}

// --- grants ---

// grantRequest is the body shared by grant (POST) and revoke (DELETE). Schema
// defaults to public when omitted.
type grantRequest struct {
	Level    string `json:"level"`
	Role     string `json:"role"`
	Database string `json:"database"`
	Schema   string `json:"schema"`
	Creator  string `json:"creator"`
}

// handleGrant applies an access grant (readonly/readwrite/create/owner) to a role on a
// database/schema.
func (s *Server) handleGrant(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, changeTimeout)
	defer cancel()

	var req grantRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	lvl, err := admin.ParseAccessLevel(req.Level)
	if err != nil {
		writeError(w, err)
		return
	}
	schema := req.Schema
	if schema == "" {
		schema = "public"
	}

	res, err := locked(ctx, s, func() (core.Result, error) {
		return s.pg.AdminGrant(ctx, lvl, req.Role, req.Database, schema, req.Creator)
	})
	if err != nil {
		s.audit(ctx, "grant", req.Role, "failure", "grant access failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "grant", req.Role, "success", "access granted", "")
	writeData(w, http.StatusOK, res)
}

// handleRevoke removes an access grant, mirroring handleGrant.
func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.changeContext(w, r, changeTimeout)
	defer cancel()

	var req grantRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	lvl, err := admin.ParseAccessLevel(req.Level)
	if err != nil {
		writeError(w, err)
		return
	}
	schema := req.Schema
	if schema == "" {
		schema = "public"
	}

	res, err := locked(ctx, s, func() (core.Result, error) {
		return s.pg.AdminRevoke(ctx, lvl, req.Role, req.Database, schema, req.Creator)
	})
	if err != nil {
		s.audit(ctx, "revoke", req.Role, "failure", "revoke access failed", core.CodeOf(err))
		writeError(w, err)
		return
	}
	s.audit(ctx, "revoke", req.Role, "success", "access revoked", "")
	writeData(w, http.StatusOK, res)
}
