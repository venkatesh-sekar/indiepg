package pg

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// This file is the privileged execution layer: it runs the pure SQL builders in
// internal/pg/admin against the cluster over the admin (privileged) pool. It is
// the only place those builders are executed.
//
// Three rules govern execution:
//   - Role-level DDL (CREATE/DROP/ALTER ROLE) and CREATE/DROP DATABASE are
//     cluster-global and run on the privileged pool bound to the maintenance
//     database. CREATE/DROP DATABASE cannot run inside a transaction.
//   - Schema/object grants must run INSIDE the target database, so they go
//     through a transient privileged connection to that database (acquirePriv).
//   - Every statement recorded in the returned Result is redacted of any
//     PASSWORD literal before it is surfaced or audited.

// reservedRoles are the panel's own login roles, which must never be dropped via
// the admin surface (doing so would lock the panel out of Postgres).
var reservedRoles = map[string]bool{
	AdminRole:    true,
	ReadOnlyRole: true,
	"postgres":   true,
}

// reservedDatabases are databases the admin surface refuses to drop.
var reservedDatabases = map[string]bool{
	"postgres":  true,
	"template0": true,
	"template1": true,
}

// acquirePriv returns a privileged (AdminRole) queryable scoped to database.
// When database is the maintenance database the shared privileged pool is
// returned; otherwise a transient privileged pool to that database is opened and
// closed by the returned release func. Unlike acquireRead, the connection is
// writable — it is used to run guided DDL inside the target database.
func (m *Manager) acquirePriv(ctx context.Context, database string) (*pgxpool.Pool, func(), error) {
	if database == defaultConnectDatabase {
		pool := m.PrivPool()
		if pool == nil {
			return nil, nil, notConnected()
		}
		return pool, func() {}, nil
	}
	pool, err := m.openPool(ctx, connConfig{
		SocketDir: m.socketDir(),
		Database:  database,
		User:      AdminRole,
		// no statement timeout: guided DDL may legitimately run long.
	}, privPoolMaxConns)
	if err != nil {
		return nil, nil, core.InternalError("pg: connecting to %s as admin", database).Wrap(err)
	}
	return pool, pool.Close, nil
}

// notConnected is the standard error when the privileged pool is unavailable.
func notConnected() error {
	return core.InternalError("pg: not connected").
		WithHint("Postgres is not reachable from the panel")
}

// runStmtsTx runs stmts in a single transaction on pool and returns the redacted
// statements for the audit/dry-run record. Any failure rolls back.
func (m *Manager) runStmtsTx(ctx context.Context, pool *pgxpool.Pool, stmts []string) ([]string, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, core.ExecError("pg: begin transaction").Wrap(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	recorded := make([]string, 0, len(stmts))
	for _, stmt := range stmts {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return nil, core.ExecError("admin statement failed: %s", firstLine(redactPasswordLiteral(err.Error())))
		}
		recorded = append(recorded, redactPasswordLiteral(stmt))
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, core.ExecError("pg: commit transaction").Wrap(err)
	}
	return recorded, nil
}

// runStmtPriv runs a single statement (no transaction) on the privileged
// maintenance pool. Used for CREATE/DROP DATABASE, which Postgres forbids inside
// a transaction block.
func (m *Manager) runStmtPriv(ctx context.Context, stmt string) (string, error) {
	pool := m.PrivPool()
	if pool == nil {
		return "", notConnected()
	}
	return runStmt(ctx, pool, stmt)
}

func runStmt(ctx context.Context, pool *pgxpool.Pool, stmt string) (string, error) {
	if _, err := pool.Exec(ctx, stmt); err != nil {
		return "", core.ExecError("admin statement failed: %s", firstLine(redactPasswordLiteral(err.Error())))
	}
	return redactPasswordLiteral(stmt), nil
}

// createDatabase runs one CREATE DATABASE and waits a moment for sessions in
// template1 to go away.
func (m *Manager) createDatabase(ctx context.Context, pool *pgxpool.Pool, name, stmt string) error {
	return admin.CreateFromTemplate(ctx, name, func() error {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			return core.ExecError("admin statement failed: %s", firstLine(err.Error())).Wrap(err)
		}
		return nil
	}, func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && pgErr.Code == admin.ObjectInUse
	}, func() (found []admin.TemplateSession, err error) {
		return found, m.queryJSON(ctx, defaultConnectDatabase, admin.TemplateSessionsSQL, &found)
	})
}

// AdminCreateRole creates a role (login or group). password is required when
// canLogin is true; Postgres only ever sees its SCRAM verifier.
func (m *Manager) AdminCreateRole(ctx context.Context, name, password string, canLogin bool) (core.Result, error) {
	stmt, err := admin.CreateRole(name, password, canLogin) // checks the password as typed
	if err != nil {
		return core.Result{}, err
	}
	if canLogin {
		verifier, err := core.ScramVerifier(password)
		if err != nil {
			return core.Result{}, err
		}
		if stmt, err = admin.CreateRole(name, verifier, true); err != nil {
			return core.Result{}, err
		}
	}
	pool := m.PrivPool()
	if pool == nil {
		return core.Result{}, notConnected()
	}
	recorded, err := m.runStmtsTx(ctx, pool, []string{stmt})
	if err != nil {
		return core.Result{}, err
	}
	return core.Ok(fmt.Sprintf("role %q created", name)).WithStatements(recorded...), nil
}

// AdminCreateReadonlyUser creates a read-only login user on a database,
// including default privileges for future objects. With a schema it can read
// that schema, and later objects of creator; without one it can read the whole
// database, whatever the app adds later, and is marked as created here. All
// statements (including CREATE ROLE) run atomically through the local
// peer-authenticated postgres path, because existing objects may be owned by
// roles the panel admin cannot inherit (including postgres itself).
func (m *Manager) AdminCreateReadonlyUser(ctx context.Context, username, password, database, schema, creator string) (core.Result, error) {
	var recorded []string
	var err error
	if schema == "" {
		if _, err := admin.CreateRole(username, password, true); err != nil {
			return core.Result{}, err // checks the password as typed
		}
		recorded, err = m.createReadonly(ctx, database, username, dbmodel.Password(password))
	} else {
		recorded, err = m.createSchemaReader(ctx, username, password, database, schema, creator)
	}
	if err != nil {
		return core.Result{}, err
	}
	return core.Ok(fmt.Sprintf("read-only user %q created on %q", username, database)).WithStatements(recorded...), nil
}

func (m *Manager) createSchemaReader(ctx context.Context, username, password, database, schema, creator string) ([]string, error) {
	if _, err := admin.CreateReadonlyUser(username, password, database, schema, creator); err != nil {
		return nil, err // checks the password as typed
	}
	verifier, err := core.ScramVerifier(password)
	if err != nil {
		return nil, err
	}
	stmts, err := admin.CreateReadonlyUser(username, verifier, database, schema, creator)
	if err != nil {
		return nil, err
	}
	// Created as the panel's admin role, or the panel could not change or drop
	// it later (see createLoginStatements).
	script := append(admin.LogGuards(), admin.SetLocalRole(AdminRole), stmts[0], admin.SetLocalRole(""))
	recorded, err := m.runPsqlStmtsTx(ctx, database, append(script, stmts[1:]...))
	return visibleStatements(recorded), err
}

// ensurePanelRead grants the panel's own read-only role browse access to
// database — CONNECT, USAGE/SELECT across every non-system schema, and
// database-wide creator defaults so tables (and schemas) added later stay
// readable. creators are roles the caller knows can create objects there; the
// SQL also discovers the rest from the catalog (see admin.PanelReadAccess).
//
// It runs through the local peer-authenticated postgres path for the same reason
// AdminGrant does: a database's objects may be owned by roles the panel's admin
// role cannot inherit, and ALTER DEFAULT PRIVILEGES FOR ROLE requires membership
// in the creating role. A re-run that finds nothing missing writes nothing.
func (m *Manager) ensurePanelRead(ctx context.Context, database string, creators ...string) ([]string, error) {
	stmts, err := admin.PanelReadAccess(database, ReadOnlyRole, creators...)
	if err != nil {
		return nil, err
	}
	return m.runPsqlStmtsTx(ctx, database, stmts)
}

// EnsurePanelRead repairs panel read access on an existing database. Databases
// created before this grant existed — or adopted from outside the panel, or
// whose app started creating objects as a new role — have no (or incomplete) ACL
// for the panel's read-only role, which surfaces as "permission denied for table
// ..." on the Data page even though the table tree lists fine (pg_catalog is
// world-readable, so listing never needed a grant).
func (m *Manager) EnsurePanelRead(ctx context.Context, database string) (core.Result, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return core.Result{}, err
	}
	if reservedDatabases[database] && database != defaultConnectDatabase {
		return core.Result{}, core.ValidationError("database %q is a template and cannot be browsed", database)
	}
	recorded, err := m.ensurePanelRead(ctx, database)
	if err != nil {
		return core.Result{}, err
	}
	return core.Ok(fmt.Sprintf("panel read access ensured on %q", database)).
		WithStatements(recorded...), nil
}

// replacedDatabasePattern mirrors migrate.ReplacedName: an overwrite migration
// keeps the original it is replacing under indiepg_replaced_<hash> until the
// copy is verified, then drops it (or renames it back). It is mid-swap state,
// not a database to browse.
const replacedDatabasePattern = `^indiepg_replaced_[0-9a-f]{16}$`

// panelReadDatabasesSQL lists every database the panel can browse: connectable,
// valid (an interrupted DROP DATABASE leaves datconnlimit -2, and connecting to
// such a database fails), non-template databases, minus the originals an
// overwrite migration is holding aside.
const panelReadDatabasesSQL = `
SELECT datname FROM pg_catalog.pg_database
WHERE datallowconn AND datconnlimit <> -2 AND NOT datistemplate
  AND datname !~ '` + replacedDatabasePattern + `'
ORDER BY datname`

// databaseBrowseableSQL re-checks one database against panelReadDatabasesSQL's
// connectability rules.
const databaseBrowseableSQL = `
SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_database
               WHERE datname = $1 AND datallowconn AND datconnlimit <> -2)`

// EnsurePanelReadAll runs EnsurePanelRead on every browseable database. It is
// the self-heal for installs whose databases predate the grant (or were
// restored from such a backup): it runs at serve start and after a restore, so
// an upgraded box is repaired by the restart alone. One database failing does
// not stop the rest; the failures are returned keyed by database, and err is
// only set when the databases cannot be listed at all.
func (m *Manager) EnsurePanelReadAll(ctx context.Context) (repaired []string, failed map[string]error, err error) {
	names, err := m.panelReadDatabases(ctx)
	if err != nil {
		return nil, nil, err
	}
	repaired, failed = m.ensurePanelReadEach(ctx, names)
	return repaired, failed, nil
}

// panelReadDatabases lists the connectable, non-template databases.
func (m *Manager) panelReadDatabases(ctx context.Context) ([]string, error) {
	pool := m.PrivPool()
	if pool == nil {
		return nil, notConnected()
	}
	rows, err := pool.Query(ctx, panelReadDatabasesSQL)
	if err != nil {
		return nil, core.InternalError("pg: listing databases").Wrap(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, core.InternalError("pg: scanning database row").Wrap(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, core.InternalError("pg: reading databases").Wrap(err)
	}
	return names, nil
}

// ensurePanelReadEach applies ensurePanelRead to each named database,
// collecting per-database failures instead of stopping at the first. A database
// that stopped being browseable after it was listed — renamed, dropped, or
// closed to connections mid-heal, which is exactly what a migration's overwrite
// swap does (it takes no lock this heal could see) — is skipped, not reported:
// there is nothing to repair on it.
func (m *Manager) ensurePanelReadEach(ctx context.Context, names []string) ([]string, map[string]error) {
	var repaired []string
	failed := map[string]error{}
	for _, name := range names {
		if _, err := m.ensurePanelRead(ctx, name); err != nil {
			if !m.databaseBrowseable(ctx, name) {
				m.log.Info("skipped panel read access on a database that is no longer connectable", "database", name)
				continue
			}
			failed[name] = err
			continue
		}
		repaired = append(repaired, name)
	}
	return repaired, failed
}

// databaseBrowseable reports whether a database still exists and accepts
// connections. When that cannot be checked it answers true, so the original
// failure is still reported.
func (m *Manager) databaseBrowseable(ctx context.Context, name string) bool {
	pool := m.PrivPool()
	if pool == nil {
		return true
	}
	var ok bool
	if err := pool.QueryRow(ctx, databaseBrowseableSQL, name).Scan(&ok); err != nil {
		return true
	}
	return ok
}

// withPanelRead makes a just-created database (or schema) browseable by the
// panel. The object already exists when this runs — CREATE DATABASE cannot
// share a transaction with the grants — so a grant failure must not turn the
// call into an error: the operator would be told the database was not created
// when it was. The result instead stays successful and carries a warning that
// names the repair.
func (m *Manager) withPanelRead(ctx context.Context, res core.Result, database string, creators ...string) core.Result {
	recorded, err := m.ensurePanelRead(ctx, database, creators...)
	if err != nil {
		return m.warnPanelRead(res, database, err)
	}
	return res.WithStatements(append(res.Statements, recorded...)...)
}

func (m *Manager) warnPanelRead(res core.Result, database string, err error) core.Result {
	m.log.Warn("could not grant the panel read access to a database it created",
		"database", database, "error", err.Error())
	return res.
		WithData("warning", fmt.Sprintf(
			"the panel could not grant itself read access to %q (%s); its tables will not open on the Data page until you use \"Grant panel read access\" there",
			database, firstLine(err.Error())))
}

// AdminCreateDatabase creates a database (optionally owned by owner). CREATE
// DATABASE is non-transactional, so it runs as a single statement.
func (m *Manager) AdminCreateDatabase(ctx context.Context, name, owner string) (core.Result, error) {
	stmt, err := admin.CreateDatabase(name, owner)
	if err != nil {
		return core.Result{}, err
	}
	recorded := make([]string, 0, 2)
	if owner != "" {
		membership, err := admin.GrantRoleMembership(owner, AdminRole)
		if err != nil {
			return core.Result{}, err
		}
		priv := m.PrivPool()
		if priv == nil {
			return core.Result{}, notConnected()
		}
		rec, err := m.runStmtsTx(ctx, priv, []string{membership})
		if err != nil {
			return core.Result{}, err
		}
		recorded = append(recorded, rec...)
	}
	pool := m.PrivPool()
	if pool == nil {
		return core.Result{}, notConnected()
	}
	if err := m.createDatabase(ctx, pool, name, stmt); err != nil {
		return core.Result{}, err
	}
	recorded = append(recorded, stmt)

	// A database the panel creates must be readable by the panel. Without this
	// the Data page lists the new database's tables (from pg_catalog) and then
	// fails every row fetch with "permission denied". The owner (or, with none,
	// the admin role that ran CREATE DATABASE) is the role that will create its
	// objects.
	creator := owner
	if creator == "" {
		creator = AdminRole
	}
	res := core.Ok(fmt.Sprintf("database %q created", name)).WithStatements(recorded...)
	return m.withPanelRead(ctx, res, name, creator), nil
}

// AdminCreateSchema creates a schema inside database in one transaction. The
// database is selected by the privileged connection, never interpolated into
// SQL; the schema and owner are validated and quoted by admin.CreateSchema.
func (m *Manager) AdminCreateSchema(ctx context.Context, database, name, owner string) (core.Result, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return core.Result{}, err
	}
	stmt, err := admin.CreateSchema(name, owner)
	if err != nil {
		return core.Result{}, err
	}
	ownerToAdmin, err := admin.GrantRoleMembership(owner, AdminRole)
	if err != nil {
		return core.Result{}, err
	}
	pool, release, err := m.acquirePriv(ctx, database)
	if err != nil {
		return core.Result{}, err
	}
	defer release()
	// PostgreSQL requires the creator to be able to SET ROLE to an explicit
	// schema owner. Keep the same owner-role membership used by the one-click app
	// flow so later guided ownership/grant changes remain possible.
	recorded, err := m.runStmtsTx(ctx, pool, []string{ownerToAdmin, stmt})
	if err != nil {
		return core.Result{}, err
	}
	// The new schema needs USAGE for the panel's read role, and its owner is the
	// role that will create objects in it.
	res := core.Ok(fmt.Sprintf("schema %q created in %q", name, database)).WithStatements(recorded...)
	return m.withPanelRead(ctx, res, database, owner), nil
}

// AdminNewApp materializes a full "new app" bundle: an owner group role, a
// database owned by it, and read-write + read-only login users with their
// grants. It takes the same steps as EnsureApp, so a run that stopped halfway is
// finished by the next one, but it refuses an app that exists already.
func (m *Manager) AdminNewApp(ctx context.Context, plan admin.NewAppPlan) (core.Result, error) {
	// Validate the whole plan (identifiers + distinct role names) up front.
	if _, err := admin.BuildNewApp(plan); err != nil {
		return core.Result{}, err
	}

	// Refuse collisions with panel-managed objects.
	for _, role := range []string{plan.OwnerRole, plan.ReadwriteUser, plan.ReadonlyUser} {
		if reservedRoles[role] {
			return core.Result{}, core.ValidationError("derived name %q is reserved by indiepg; choose a different database name", role)
		}
	}
	if reservedDatabases[plan.Database] {
		return core.Result{}, core.ValidationError("database %q is reserved by indiepg", plan.Database)
	}

	spec := dbmodel.AppSpec{Database: plan.Database, Owner: plan.OwnerRole, App: plan.ReadwriteUser, Readonly: plan.ReadonlyUser}
	if m.PrivPool() == nil {
		return core.Result{}, notConnected()
	}
	facts, err := m.loadApp(ctx, spec)
	if err != nil {
		return core.Result{}, err
	}
	// Only what an unfinished run of ours left behind may be there already.
	state, _ := facts.judge(spec)
	if state == dbmodel.StateForeign || state == dbmodel.StateReady || len(facts.gone(spec, state)) > 0 {
		conflicts, err := m.newAppConflicts(ctx, plan)
		if err != nil {
			return core.Result{}, err
		}
		return core.Result{}, core.ValidationError(
			"cannot provision app %q: already present: %s", plan.Database, strings.Join(conflicts, ", ")).
			WithHint("drop the listed object(s) or choose a different database name, then retry")
	}

	run := &appRun{m: m, tolerateReadError: true}
	if err := run.ensure(ctx, spec, dbmodel.AppPasswords{
		App: dbmodel.Password(plan.ReadwritePass), Readonly: dbmodel.Password(plan.ReadonlyPass),
	}); err != nil {
		return core.Result{}, err
	}
	res := core.Ok(fmt.Sprintf("app %q provisioned", plan.Database)).WithStatements(run.recorded...)
	if run.readErr != nil {
		return m.warnPanelRead(res, plan.Database, run.readErr), nil
	}
	return res, nil
}

// AdminGrant applies an access grant. Existing-object ACLs and the named object
// creator's future-object defaults run atomically through the local postgres
// administration path so mixed-owner schemas are handled completely.
func (m *Manager) AdminGrant(ctx context.Context, level admin.AccessLevel, role, database, schema, creator string) (core.Result, error) {
	if reservedRoles[role] {
		return core.Result{}, core.ValidationError("role %q is managed by indiepg and cannot be modified", role)
	}
	// Owner access also hands the role every postgres-owned user object in the
	// database. On the maintenance database and the templates (copied into every
	// new database) that would give an app role control over the cluster's own
	// objects, so ownership there is never transferred.
	if level == admin.AccessOwner && reservedDatabases[database] {
		return core.Result{}, core.ValidationError("ownership of %q stays with postgres", database).
			WithHint("create a dedicated database for the app and grant owner access on that")
	}
	stmts, err := admin.Grant(level, role, database, schema)
	if err != nil {
		return core.Result{}, err
	}
	creators := []string{creator}
	if level != admin.AccessOwner {
		defaults, err := admin.GrantDefaultPrivileges(level, creator, schema, role)
		if err != nil {
			return core.Result{}, err
		}
		stmts = append(stmts, defaults...)
	}
	if level == admin.AccessCreate || level == admin.AccessOwner {
		creators = append(creators, role)
	}
	recorded, err := m.runPsqlStmtsTx(ctx, database, stmts)
	if err != nil {
		return core.Result{}, err
	}
	// Keep the panel able to read what this grant lets the app create. Granting
	// CREATE or ownership introduces a new object creator (typically the app role
	// a migrated database is handed to), and the named creator is one by
	// definition; without creator defaults for them, every table the app adds
	// afterwards would be invisible on the Data page. It runs after, not inside,
	// the operator's grant: it touches every schema and table in the database, so
	// unrelated app DDL contention could otherwise roll back the grant that was
	// asked for. A failure here only adds a warning naming the repair.
	res := core.Ok(fmt.Sprintf("granted %s on %q to %q", level, database, role)).WithStatements(recorded...)
	return m.withPanelRead(ctx, res, database, creators...), nil
}

// AdminRevoke removes an access grant and the same creator-scoped defaults,
// mirroring AdminGrant through the mixed-owner-safe local postgres path.
func (m *Manager) AdminRevoke(ctx context.Context, level admin.AccessLevel, role, database, schema, creator string) (core.Result, error) {
	if reservedRoles[role] {
		return core.Result{}, core.ValidationError("role %q is managed by indiepg and cannot be modified", role)
	}
	stmts, err := admin.Revoke(level, role, database, schema)
	if err != nil {
		return core.Result{}, err
	}
	defaults, err := admin.RevokeDefaultPrivileges(level, creator, schema, role)
	if err != nil {
		return core.Result{}, err
	}
	stmts = append(defaults, stmts...)
	recorded, err := m.runPsqlStmtsTx(ctx, database, stmts)
	if err != nil {
		return core.Result{}, err
	}
	return core.Ok(fmt.Sprintf("revoked %s on %q from %q", level, database, role)).WithStatements(recorded...), nil
}

// AdminRotatePassword sets a new password on a role. Postgres only ever sees its
// SCRAM verifier, and a password that a login has already is left alone.
// Superusers and other roles that are not plain logins can be changed as far as
// PostgreSQL lets the panel's admin role do that.
func (m *Manager) AdminRotatePassword(ctx context.Context, role, password string) (core.Result, error) {
	if reservedRoles[role] {
		return core.Result{}, core.ValidationError("role %q is managed by indiepg and cannot be modified", role)
	}
	stmt, err := admin.RotatePassword(role, password)
	if err != nil {
		return core.Result{}, err
	}
	changed, err := m.setPassword(ctx, role, dbmodel.Password(password), false)
	if err != nil {
		return core.Result{}, err
	}
	res := core.Ok(fmt.Sprintf("password rotated for %q", role))
	if changed {
		res = res.WithStatements(redactPasswordLiteral(stmt))
	}
	return res, nil
}

// AdminDropRole drops a role after a typed-name confirmation. The panel's own
// login roles are refused.
//
// The panel's read access installs default privileges FOR every role that can
// create objects (admin.PanelReadAccess), and each such entry keeps its creator
// referenced. Those entries are the panel's own bookkeeping, not something the
// operator set up, so they are removed first, in every connectable database;
// otherwise dropping any former app role would fail with "N objects in database
// ...". Anything else still depending on the role (objects it owns, privileges
// granted to it, defaults the operator configured) keeps blocking the drop, and
// the error says how to clear it.
func (m *Manager) AdminDropRole(ctx context.Context, role, confirm string) (core.Result, error) {
	if reservedRoles[role] {
		return core.Result{}, core.ValidationError("role %q is managed by indiepg and cannot be dropped", role)
	}
	stmt, err := admin.DropRole(role, confirm)
	if err != nil {
		return core.Result{}, err
	}
	pool := m.PrivPool()
	if pool == nil {
		return core.Result{}, notConnected()
	}
	revoke, err := admin.RevokePanelReadDefaults(role, ReadOnlyRole)
	if err != nil {
		return core.Result{}, err
	}
	databases, err := m.panelReadDatabases(ctx)
	if err != nil {
		return core.Result{}, err
	}
	var revoked []string
	for _, db := range databases {
		if _, err := m.runPsqlStmtsTx(ctx, db, []string{revoke}); err != nil {
			m.restorePanelReadDefaults(ctx, role, revoked)
			return core.Result{}, core.ExecError("removing the panel's default privileges for role %q in database %q failed: %s",
				role, db, firstLine(err.Error())).Wrap(err)
		}
		revoked = append(revoked, db)
	}
	if _, err := pool.Exec(ctx, stmt); err != nil {
		// The role stays, and so must the panel's read access to what it creates
		// from now on: put back the defaults removed above.
		m.restorePanelReadDefaults(ctx, role, revoked)
		return core.Result{}, dropRoleError(role, err)
	}
	return core.Ok(fmt.Sprintf("role %q dropped", role)).WithStatements(stmt), nil
}

// restorePanelReadDefaults re-applies the panel's read access (creator defaults
// included) for role in each database, after a role drop that removed them
// failed. Best effort on a context detached from the request's: a database it
// misses only needs "Grant panel read access" on the Data page, which the log
// says.
func (m *Manager) restorePanelReadDefaults(ctx context.Context, role string, databases []string) {
	if len(databases) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commandTimeout)
	defer cancel()
	for _, db := range databases {
		if _, err := m.ensurePanelRead(ctx, db, role); err != nil {
			m.log.Warn("could not restore the panel's read access after a failed role drop; use \"Grant panel read access\" on the Data page",
				"database", db, "role", role, "error", err.Error())
		}
	}
}

// dependentObjectsStillExist is SQLSTATE 2BP01.
const dependentObjectsStillExist = "2BP01"

// dropRoleError renders a failed DROP ROLE. When other objects still depend on
// the role, Postgres lists them (per database) in the error DETAIL; that list is
// the actionable part, so it is kept, with a hint naming the fix.
func dropRoleError(role string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == dependentObjectsStillExist {
		msg := pgErr.Message
		if pgErr.Detail != "" {
			msg += ": " + strings.Join(strings.Fields(pgErr.Detail), " ")
		}
		return core.ExecError("admin statement failed: %s", msg).
			WithHint(fmt.Sprintf("in each database listed, move or remove what still references %s first: "+
				"REASSIGN OWNED BY %s TO <new owner>; then DROP OWNED BY %s; (DROP OWNED also drops the objects it still owns and revokes its privileges)",
				core.QuoteIdent(role), core.QuoteIdent(role), core.QuoteIdent(role)))
	}
	return core.ExecError("admin statement failed: %s", firstLine(redactPasswordLiteral(err.Error())))
}

// DatabaseIdentity says which database currently has a name.
type DatabaseIdentity struct {
	OID      uint32 // 0 if there is none
	Template bool   // new databases are copied from it
}

// DescribeDatabase looks up the database that has this name now.
func (m *Manager) DescribeDatabase(ctx context.Context, name string) (DatabaseIdentity, error) {
	out, err := m.runPsql(ctx, defaultConnectDatabase,
		"SELECT oid, datistemplate FROM pg_database WHERE datname = "+core.QuoteLiteral(name))
	if err != nil {
		return DatabaseIdentity{}, err
	}
	row := strings.TrimSpace(out)
	if row == "" {
		return DatabaseIdentity{}, nil
	}
	oid, template, _ := strings.Cut(row, "|")
	id, err := strconv.ParseUint(oid, 10, 32)
	if err != nil || id == 0 || (template != "t" && template != "f") {
		return DatabaseIdentity{}, core.InternalError("pg: unexpected answer about database %q", name)
	}
	return DatabaseIdentity{OID: uint32(id), Template: template == "t"}, nil
}

// newAppConflicts returns the human-readable names of any roles or the database
// in plan that already exist, for the message AdminNewApp refuses with.
func (m *Manager) newAppConflicts(ctx context.Context, plan admin.NewAppPlan) ([]string, error) {
	pool := m.PrivPool()
	if pool == nil {
		return nil, notConnected()
	}

	var conflicts []string

	roleNames := []string{plan.OwnerRole, plan.ReadwriteUser, plan.ReadonlyUser}
	rows, err := pool.Query(ctx, `SELECT rolname FROM pg_roles WHERE rolname = ANY($1)`, roleNames)
	if err != nil {
		return nil, core.InternalError("pg: checking existing roles").Wrap(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, core.InternalError("pg: scanning role row").Wrap(err)
		}
		conflicts = append(conflicts, "role "+name)
	}
	if err := rows.Err(); err != nil {
		return nil, core.InternalError("pg: reading roles").Wrap(err)
	}

	var dbExists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)`, plan.Database).Scan(&dbExists); err != nil {
		return nil, core.InternalError("pg: checking existing database").Wrap(err)
	}
	if dbExists {
		conflicts = append(conflicts, "database "+plan.Database)
	}

	return conflicts, nil
}
