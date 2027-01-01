package pg

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// Step names and results of EnsureApp and its siblings.
const (
	stepOwnerRole       = "owner_role"
	stepDatabase        = "database"
	stepLogins          = "logins"
	stepPanelRead       = "panel_read"
	stepExtension       = "extension " // followed by the extension name
	stepConnectionLimit = "connection_limit"
	stepFinish          = "finish"
	stepReadonlyLogin   = "readonly_login"
	stepReadAccess      = "read_access"

	statusDone      = "done"
	statusUnchanged = "unchanged"
	statusPlanned   = "planned"
	statusFailed    = "failed"
	statusSkipped   = "skipped"
)

const (
	kindOther = "other"
	// invalidDatabase is what datconnlimit holds after an interrupted DROP
	// DATABASE. Such a database can only be dropped.
	invalidDatabase = -2
	unlimited       = -1
)

// roleFacts is what the catalog says about one role.
type roleFacts struct {
	ID          string `json:"id"` // system identifier and object id
	Comment     string `json:"comment"`
	Login       bool   `json:"login"`
	Super       bool   `json:"super"`
	Replication bool   `json:"replication"`
	BypassRLS   bool   `json:"bypassrls"`
	Password    string `json:"password"` // the stored verifier, never plaintext
	// Bound lists the databases the role is tied to by admin.BindLogin.
	Bound []string `json:"bound"`
}

// madeFor reports whether indiepg made this login for the database that has
// this name now. The marker alone does not say so: it outlives its database.
func (r roleFacts) madeFor(database, kind string) bool {
	return r.Comment == admin.LoginMarker(database, kind) && slices.Contains(r.Bound, database)
}

var roleFactsColumns = `'id', (SELECT system_identifier::text FROM pg_control_system()) || '/' || r.oid::text, 'bound', ` + admin.BoundDatabases("r.oid") + `, 'comment', coalesce(shobj_description(r.oid, 'pg_authid'), ''),
  'login', r.rolcanlogin, 'super', r.rolsuper, 'replication', r.rolreplication, 'bypassrls', r.rolbypassrls`

// databaseFacts is what the catalog says about one database.
type databaseFacts struct {
	Owner    string `json:"owner"`
	Limit    int    `json:"limit"`
	Template bool   `json:"template"`
}

// appFacts is everything the state of an app database is decided from.
type appFacts struct {
	Database   *databaseFacts
	Roles      map[string]roleFacts
	Extensions []string // installed in the database
}

// queryJSON runs one SELECT that yields a single JSON value, as the local
// superuser. The panel's own roles cannot see verifiers, and JSON carries any
// name the cluster holds. search_path is pinned: see pinSearchPath.
func (m *Manager) queryJSON(ctx context.Context, database, query string, dest any) error {
	if m.runner == nil {
		return core.InternalError("pg: reading the catalog requires a Runner")
	}
	out, err := m.runPsql(ctx, database, "SET search_path = pg_catalog; "+query)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(out), dest); err != nil {
		return core.InternalError("pg: unexpected answer from the catalog").Wrap(err)
	}
	return nil
}

func literals(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = core.QuoteLiteral(n)
	}
	return strings.Join(quoted, ", ")
}

// loadRoles returns the facts of those names that exist.
func (m *Manager) loadRoles(ctx context.Context, names ...string) (map[string]roleFacts, error) {
	roles := map[string]roleFacts{}
	err := m.queryJSON(ctx, defaultConnectDatabase, `SELECT coalesce(json_object_agg(r.rolname, json_build_object(
  `+roleFactsColumns+`, 'password', coalesce(r.rolpassword, ''))), '{}')
  FROM pg_authid r WHERE r.rolname IN (`+literals(names)+`)`, &roles)
	return roles, err
}

// loadDatabase returns nil when the database does not exist.
func (m *Manager) loadDatabase(ctx context.Context, name string) (*databaseFacts, error) {
	var d *databaseFacts
	err := m.queryJSON(ctx, defaultConnectDatabase, `SELECT coalesce((SELECT json_build_object(
  'owner', pg_get_userbyid(datdba), 'limit', datconnlimit, 'template', datistemplate)
  FROM pg_database WHERE datname = `+core.QuoteLiteral(name)+`), 'null')`, &d)
	return d, err
}

func (m *Manager) extensionNames(ctx context.Context, database string) ([]string, error) {
	names := []string{}
	err := m.queryJSON(ctx, database,
		`SELECT coalesce(json_agg(extname ORDER BY extname), '[]') FROM pg_extension`, &names)
	return names, err
}

func (m *Manager) loadApp(ctx context.Context, s dbmodel.AppSpec) (appFacts, error) {
	var f appFacts
	var err error
	if f.Roles, err = m.loadRoles(ctx, s.Owner, s.App, s.Readonly); err != nil {
		return f, err
	}
	if f.Database, err = m.loadDatabase(ctx, s.Database); err != nil {
		return f, err
	}
	// Only look inside a database that is ours.
	if state, _ := f.judge(s); state != dbmodel.StateForeign && f.Database != nil {
		f.Extensions, err = m.extensionNames(ctx, s.Database)
	}
	return f, err
}

// judge decides who made the objects of s, and how far that got. A role is ours
// only with the exact marker for this database, and the database only if our
// owner role owns it. Anything else that carries one of the names is foreign,
// and one foreign object makes the whole app foreign.
func (f appFacts) judge(s dbmodel.AppSpec) (dbmodel.State, []string) {
	var foreign []string
	owner, ownerExists := f.Roles[s.Owner]
	markedDB, progress, marked := admin.ParseAppMarker(owner.Comment)
	ownerOurs := ownerExists && marked && markedDB == s.Database
	if ownerExists && !ownerOurs {
		foreign = append(foreign, "role "+s.Owner)
	}
	for _, l := range [][2]string{{s.App, admin.LoginApp}, {s.Readonly, admin.LoginReadonly}} {
		role, exists := f.Roles[l[0]]
		// A marked login without the owner role is left over from an app whose
		// database was dropped. Whoever has its password must not get into a new one.
		ours := role.madeFor(s.Database, l[1])
		if f.Database == nil { // dropped or renamed; gone refuses to go on
			ours = role.Comment == admin.LoginMarker(s.Database, l[1])
		}
		if exists && (!ownerExists || !ours) {
			foreign = append(foreign, "role "+l[0])
		}
	}
	if d := f.Database; d != nil && (!ownerOurs || d.Owner != s.Owner || d.Limit == invalidDatabase) {
		foreign = append(foreign, "database "+s.Database)
	}
	switch {
	case len(foreign) > 0:
		return dbmodel.StateForeign, foreign
	case !ownerExists:
		return dbmodel.StateAbsent, nil
	case progress == admin.AppCreating:
		return dbmodel.StatePartial, nil
	default:
		return dbmodel.StateReady, nil
	}
}

// gone lists the parts of an app that existed once and do not any more. The
// logins are created inside the database, so a login without the database means
// that it was dropped or renamed. After a rename the logins are still in use:
// going on would create an empty database and give live logins a new password.
func (f appFacts) gone(s dbmodel.AppSpec, state dbmodel.State) []string {
	_, app := f.Roles[s.App]
	_, readonly := f.Roles[s.Readonly]
	ready := state == dbmodel.StateReady
	var gone []string
	if f.Database == nil && (ready || app || readonly) {
		gone = append(gone, "database "+s.Database)
	}
	if ready && !app {
		gone = append(gone, "role "+s.App)
	}
	if ready && !readonly {
		gone = append(gone, "role "+s.Readonly)
	}
	return gone
}

// missing lists the steps still to do, in order.
func (f appFacts) missing(s dbmodel.AppSpec, state dbmodel.State) []string {
	var steps []string
	add := func(name string, needed bool) {
		if needed {
			steps = append(steps, name)
		}
	}
	_, owner := f.Roles[s.Owner]
	creating := state != dbmodel.StateReady
	add(stepOwnerRole, !owner)
	add(stepDatabase, f.Database == nil)
	add(stepLogins, creating)
	add(stepPanelRead, creating)
	for _, name := range s.Extensions {
		add(stepExtension+name, !slices.Contains(f.Extensions, name))
	}
	add(stepConnectionLimit, f.limitDiffers(s))
	add(stepFinish, creating)
	return steps
}

func (f appFacts) limitDiffers(s dbmodel.AppSpec) bool {
	if s.ConnectionLimit == nil {
		return false
	}
	current := unlimited
	if f.Database != nil {
		current = f.Database.Limit
	}
	return current != *s.ConnectionLimit
}

func (f appFacts) mismatch(s dbmodel.AppSpec, pw dbmodel.AppPasswords) []string {
	var names []string
	for _, l := range []struct {
		name string
		pw   dbmodel.Password
	}{{s.App, pw.App}, {s.Readonly, pw.Readonly}} {
		if role, ok := f.Roles[l.name]; ok && !core.ScramMatches(role.Password, l.pw.Reveal()) {
			names = append(names, l.name)
		}
	}
	return names
}

func refuseSystemDatabase(name string) error {
	if admin.ReservedDatabase(name) {
		return core.NewSafetyError("change database", nil, "database %q belongs to the server and is not changed", name)
	}
	return nil
}

func refuseReservedRole(name string) error {
	if admin.ReservedRole(name) {
		return core.NewSafetyError("change role", nil, "role %q belongs to the server and is not changed", name)
	}
	return nil
}

// validateApp checks everything about s that needs no connection.
func validateApp(s dbmodel.AppSpec) error {
	if err := core.ValidateIdentifier(s.Database, "database"); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, role := range []string{s.Owner, s.App, s.Readonly} {
		if err := core.ValidateIdentifier(role, "role"); err != nil {
			return err
		}
		if seen[role] {
			return core.ValidationError("role %q is named twice", role)
		}
		seen[role] = true
	}
	if s.ConnectionLimit != nil {
		if _, err := admin.SetConnectionLimit(s.Database, *s.ConnectionLimit); err != nil {
			return err
		}
	}
	for _, name := range s.Extensions {
		if _, err := admin.CreateExtension(name); err != nil {
			return err
		}
	}
	return nil
}

// refuseReservedApp is about an app that indiepg makes. Those get no name that
// starts like one of Postgres or indiepg, although others may have one.
func refuseReservedApp(s dbmodel.AppSpec) error {
	reserved := func(name string) bool { return strings.HasPrefix(name, "pg_") || strings.HasPrefix(name, "indiepg") }
	if admin.ReservedDatabase(s.Database) || reserved(s.Database) {
		return core.NewSafetyError("change database", nil, "database %q belongs to the server and is not changed", s.Database)
	}
	for _, role := range []string{s.Owner, s.App, s.Readonly} {
		if admin.ReservedRole(role) || reserved(role) {
			return core.NewSafetyError("change role", nil, "role %q belongs to the server and is not changed", role)
		}
	}
	return nil
}

func goneError(s dbmodel.AppSpec, gone []string) error {
	return core.ConflictError("%q was created before, but is missing now: %s", s.Database, strings.Join(gone, ", ")).
		WithHint("dropped or renamed? nothing is recreated silently; drop what is left of the app, then create it again")
}

func foreignError(s dbmodel.AppSpec, foreign []string) error {
	return core.ConflictError("cannot create %q: already present and not created by this command: %s",
		s.Database, strings.Join(foreign, ", ")).
		WithHint("drop the listed object(s) or choose a different database name")
}

// InspectApp reports how much of s exists. It changes nothing. With pw it also
// reports which logins have another password. An app that was finished and lost a
// part since is an error naming that part.
func (m *Manager) InspectApp(ctx context.Context, s dbmodel.AppSpec, pw *dbmodel.AppPasswords) (dbmodel.AppStatus, error) {
	if err := validateApp(s); err != nil {
		return dbmodel.AppStatus{}, err
	}
	if err := refuseReservedApp(s); err != nil {
		return dbmodel.AppStatus{}, err
	}
	f, err := m.loadApp(ctx, s)
	if err != nil {
		return dbmodel.AppStatus{}, err
	}
	state, foreign := f.judge(s)
	status := dbmodel.AppStatus{State: state, Foreign: foreign}
	if state == dbmodel.StateForeign {
		return status, nil
	}
	if gone := f.gone(s, state); len(gone) > 0 {
		return status, goneError(s, gone)
	}
	status.Missing = f.missing(s, state)
	if pw != nil {
		status.Mismatch = f.mismatch(s, *pw)
	}
	return status, nil
}

// EnsureApp creates the app database s, or finishes an earlier attempt. It is
// safe to repeat: what exists stays as it is, and nothing that indiepg did not
// create for this very database is taken over. The steps done so far come back
// with an error too.
func (m *Manager) EnsureApp(ctx context.Context, s dbmodel.AppSpec, pw dbmodel.AppPasswords) ([]dbmodel.Step, error) {
	if err := validateApp(s); err != nil {
		return nil, err
	}
	if err := refuseReservedApp(s); err != nil {
		return nil, err
	}
	run := appRun{m: m}
	err := run.ensure(ctx, s, pw)
	return run.steps, err
}

// appRun is the work of one EnsureApp.
type appRun struct {
	m        *Manager
	steps    []dbmodel.Step
	done     map[string]bool // steps this run has taken, over all passes
	recorded []string        // redacted SQL, for the panel's result
	// tolerateReadError turns a failed panel read grant into readErr.
	tolerateReadError bool
	readErr           error
}

func (r *appRun) step(name, detail string, needed bool, do func() error) error {
	st := dbmodel.Step{Name: name, Detail: detail, Status: statusUnchanged}
	var err error
	if needed {
		if err = do(); err == nil {
			r.done[name] = true
		}
	}
	switch {
	case err != nil:
		st.Status = statusFailed
	case r.done[name]:
		st.Status = statusDone
	}
	r.steps = append(r.steps, st)
	if err == nil && r.m.afterAppStep != nil {
		err = r.m.afterAppStep(name)
	}
	return err
}

// record keeps what a transaction did, without its session settings.
func (r *appRun) record(stmts []string, err error) error {
	r.recorded = append(r.recorded, visibleStatements(stmts)...)
	return err
}

func visibleStatements(stmts []string) []string {
	return slices.DeleteFunc(slices.Clone(stmts), admin.IsGuard)
}

// ensure takes the steps that are missing. A step that fails is tried once more,
// after another look at what exists: something else may have taken it in the
// meantime. That is no reason to trust the result, so every pass judges anew.
func (r *appRun) ensure(ctx context.Context, s dbmodel.AppSpec, pw dbmodel.AppPasswords) error {
	r.done = map[string]bool{}
	return r.m.settled(ctx, s.Database, func(ctx context.Context) (string, error) {
		err := r.pass(ctx, s, pw)
		return r.failedStep(), err
	})
}

func (r *appRun) failedStep() string {
	if n := len(r.steps); n > 0 && r.steps[n-1].Status == statusFailed {
		return r.steps[n-1].Name
	}
	return ""
}

// onAppConn runs do on a connection of the panel's admin role that carries the
// session name of ctx.
func (m *Manager) onAppConn(ctx context.Context, do func(*pgxpool.Pool) error) error {
	if m.PrivPool() == nil {
		return notConnected()
	}
	pool, err := m.openPool(ctx, connConfig{
		SocketDir: m.socketDir(), Database: defaultConnectDatabase, User: AdminRole, SessionName: sessionName(ctx),
	}, 1)
	if err != nil {
		return err
	}
	defer pool.Close()
	return do(pool)
}

// pass looks at what exists and takes the missing steps until one fails.
func (r *appRun) pass(ctx context.Context, s dbmodel.AppSpec, pw dbmodel.AppPasswords) error {
	m := r.m
	f, err := m.loadApp(ctx, s)
	if err != nil {
		return err
	}
	state, foreign := f.judge(s)
	if state == dbmodel.StateForeign {
		return foreignError(s, foreign)
	}
	creating := state != dbmodel.StateReady
	mismatch := f.mismatch(s, pw)
	if gone := f.gone(s, state); len(gone) > 0 {
		return goneError(s, gone)
	}
	if !creating && len(mismatch) > 0 {
		return core.ConflictError("%q exists with a different password for %s", s.Database, strings.Join(mismatch, ", ")).
			WithHint("rotate the password to change it")
	}
	// Everything that can be refused is refused before anything is created.
	verifiers := map[string]string{}
	for name, p := range map[string]dbmodel.Password{s.App: pw.App, s.Readonly: pw.Readonly} {
		if verifiers[name], err = core.ScramVerifier(p.Reveal()); err != nil {
			return err
		}
	}
	for _, name := range s.Extensions {
		if _, err := m.checkExtension(ctx, s.Database, name, f.Database != nil); err != nil {
			return err
		}
	}

	r.steps, r.readErr = nil, nil
	_, ownerExists := f.Roles[s.Owner]
	if err := r.step(stepOwnerRole, s.Owner, !ownerExists, func() error {
		stmts, err := admin.CreateAppOwner(s.Database, s.Owner, AdminRole)
		if err != nil {
			return err
		}
		return m.onAppConn(ctx, func(pool *pgxpool.Pool) error {
			return r.record(m.runStmtsTx(ctx, pool, stmts))
		})
	}); err != nil {
		return err
	}

	if err := r.step(stepDatabase, s.Database, f.Database == nil, func() error {
		stmt, err := admin.CreateDatabase(s.Database, s.Owner)
		if err != nil {
			return err
		}
		return m.onAppConn(ctx, func(pool *pgxpool.Pool) error {
			if err := m.createDatabase(ctx, pool, s.Database, stmt); err != nil {
				return err
			}
			return r.record([]string{stmt}, nil)
		})
	}); err != nil {
		return err
	}

	if err := r.step(stepLogins, s.App+", "+s.Readonly, creating, func() error {
		stmts, err := appLoginStatements(s, f, verifiers, mismatch)
		if err != nil {
			return err
		}
		done, err := m.runPsqlTx(ctx, s.Database, stmts)
		return r.record(done, stillCreating(s, err))
	}); err != nil {
		return err
	}

	if err := r.step(stepPanelRead, ReadOnlyRole, creating, func() error {
		err := r.record(m.ensurePanelRead(ctx, s.Database, s.App, s.Owner))
		if err != nil && r.tolerateReadError {
			r.readErr = err
			return nil
		}
		return err
	}); err != nil {
		return err
	}

	for _, name := range s.Extensions {
		if err := r.step(stepExtension+name, s.Database, !slices.Contains(f.Extensions, name), func() error {
			_, err := m.createExtension(ctx, s.Database, name)
			return err
		}); err != nil {
			return err
		}
	}

	if s.ConnectionLimit != nil {
		if err := r.step(stepConnectionLimit, fmt.Sprint(*s.ConnectionLimit), f.limitDiffers(s), func() error {
			return m.alterConnectionLimit(ctx, s.Database, *s.ConnectionLimit)
		}); err != nil {
			return err
		}
	}

	return r.step(stepFinish, s.Database, creating, func() error {
		check, err := admin.RequireComment(s.Owner, admin.AppMarker(s.Database, admin.AppCreating))
		if err != nil {
			return err
		}
		mark, err := admin.CommentOnRole(s.Owner, admin.AppMarker(s.Database, admin.AppReady))
		if err != nil {
			return err
		}
		// Until its rights were set, every login on the server could connect.
		end, err := admin.EndSessionsWithoutAccess(s.Database)
		if err != nil {
			return err
		}
		_, err = m.runPsqlTx(ctx, defaultConnectDatabase, []string{check, end, mark})
		return stillCreating(s, err)
	})
}

// stillCreating explains a refused marker check: another run finished the app,
// or changed it, after this one looked.
func stillCreating(s dbmodel.AppSpec, err error) error {
	if why, refused := refusedBySQL(err); refused {
		return core.ConflictError("%q changed while it was being created: %s", s.Database, why).
			WithHint("run the same command again")
	}
	return err
}

// createLoginStatements creates marked login roles in one superuser transaction.
// The roles are created as the panel's admin role, not as the superuser: from
// PostgreSQL 16 on only the creator can alter, grant and drop a role without
// being a superuser, and the panel does all three.
func createLoginStatements(database string, logins [][3]string) ([]string, error) {
	stmts := admin.LogGuards()
	if len(logins) == 0 {
		return stmts, nil
	}
	var marks []string
	stmts = append(stmts, admin.SetLocalRole(AdminRole))
	for _, l := range logins {
		name, kind, verifier := l[0], l[1], l[2]
		create, err := admin.CreateRole(name, verifier, true)
		if err != nil {
			return nil, err
		}
		mark, err := admin.CommentOnRole(name, admin.LoginMarker(database, kind))
		if err != nil {
			return nil, err
		}
		bind, err := admin.BindLogin(database, name)
		if err != nil {
			return nil, err
		}
		stmts, marks = append(stmts, create), append(marks, mark, bind)
	}
	stmts = append(stmts, admin.SetLocalRole(""))
	return append(stmts, marks...), nil
}

// appLoginStatements creates the logins that are missing, gives the others the
// wanted password if theirs differs, and grants both what they may do.
func appLoginStatements(s dbmodel.AppSpec, f appFacts, verifiers map[string]string, mismatch []string) ([]string, error) {
	var create [][3]string
	for _, l := range [][2]string{{s.App, admin.LoginApp}, {s.Readonly, admin.LoginReadonly}} {
		if _, exists := f.Roles[l[0]]; !exists {
			create = append(create, [3]string{l[0], l[1], verifiers[l[0]]})
		}
	}
	// The state was read before this transaction. Passwords may only be written
	// while the app is still being created, so the marker is checked again here,
	// and locked: a finished app keeps its passwords.
	check, err := admin.RequireComment(s.Owner, admin.AppMarker(s.Database, admin.AppCreating))
	if err != nil {
		return nil, err
	}
	stmts, err := createLoginStatements(s.Database, create)
	if err != nil {
		return nil, err
	}
	stmts = append([]string{check}, stmts...)
	for _, name := range mismatch {
		kind := admin.LoginApp
		if name == s.Readonly {
			kind = admin.LoginReadonly
		}
		ours, err := admin.RequireLogin(name, s.Database, kind)
		if err != nil {
			return nil, err
		}
		idle, err := admin.RequireIdle(name)
		if err != nil {
			return nil, err
		}
		set, err := admin.SetRoleVerifier(name, f.Roles[name].Password, verifiers[name])
		if err != nil {
			return nil, err
		}
		stmts = append(append(stmts, ours, idle), set...)
	}
	if _, exists := f.Roles[s.App]; exists && !s.AppSchemas {
		revoke, err := admin.SetCreateOnDatabase(s.Database, s.App, false)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, revoke)
	}
	grants, err := admin.AppGrants(admin.AppAccess{
		Database: s.Database, Owner: s.Owner, App: s.App, Readonly: s.Readonly,
		AppSchemas: s.AppSchemas, PanelRoles: []string{AdminRole, ReadOnlyRole},
	})
	if err != nil {
		return nil, err
	}
	return append(stmts, grants...), nil
}

// existingDatabase loads a database that may be changed.
func (m *Manager) existingDatabase(ctx context.Context, name string) (*databaseFacts, error) {
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return nil, err
	}
	if err := refuseSystemDatabase(name); err != nil {
		return nil, err
	}
	d, err := m.loadDatabase(ctx, name)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, core.NotFoundError("database %q does not exist", name)
	}
	if d.Template {
		return nil, core.NewSafetyError("change database", nil, "database %q is a template and is not changed", name)
	}
	if d.Limit == invalidDatabase {
		return nil, core.ConflictError("database %q is left over from an interrupted drop; it can only be dropped", name)
	}
	return d, nil
}

// passwordRefusal says why the password of a role is not ours to change.
func passwordRefusal(name string, r roleFacts) string {
	switch {
	case admin.ReservedRole(name):
		return "it belongs to the server"
	case r.Super:
		return "it is a superuser"
	case r.Replication:
		return "it is a replication role"
	case r.BypassRLS:
		return "it bypasses row-level security"
	case !r.Login:
		return "it cannot log in"
	}
	return ""
}

func loginFrom(name string, r roleFacts) dbmodel.Login {
	l := dbmodel.Login{Name: name, Kind: kindOther, Exists: true, ID: r.ID, Verifier: dbmodel.Password(r.Password), Refused: passwordRefusal(name, r)}
	if db, kind, ok := admin.ParseLoginMarker(r.Comment); ok && r.madeFor(db, kind) {
		l.Kind, l.Managed = kind, true
	}
	return l
}

// InspectLogin describes a login role. A role that does not exist is not an
// error: Exists is false.
func (m *Manager) InspectLogin(ctx context.Context, login string) (dbmodel.Login, error) {
	if err := core.ValidateCatalogName(login, "role"); err != nil {
		return dbmodel.Login{}, err
	}
	roles, err := m.loadRoles(ctx, login)
	if err != nil {
		return dbmodel.Login{}, err
	}
	role, ok := roles[login]
	if !ok {
		return dbmodel.Login{Name: login, Kind: kindOther}, nil
	}
	return loginFrom(login, role), nil
}

// MayConnect returns those of logins that may connect to any of databases. It asks
// Postgres the question that Postgres asks itself when they do, so that rights of
// a group and of PUBLIC count too. Missing are the names Postgres has no database
// for, for example because it is being renamed: whoever may connect to it is not
// among the logins returned.
func (m *Manager) MayConnect(ctx context.Context, logins, databases []string) (may, missing []string, err error) {
	if len(logins) == 0 || len(databases) == 0 {
		return nil, nil, nil
	}
	var found struct{ May, Databases []string }
	err = m.queryJSON(ctx, defaultConnectDatabase, fmt.Sprintf(`SELECT json_build_object(
  'may', (SELECT json_agg(r.rolname) FROM pg_roles r WHERE r.rolname IN (%[1]s) AND EXISTS (SELECT 1 FROM pg_database d
    WHERE d.datname IN (%[2]s) AND has_database_privilege(r.oid, d.oid, 'CONNECT'))),
  'databases', (SELECT json_agg(d.datname) FROM pg_database d WHERE d.datname IN (%[2]s)))`, literals(logins), literals(databases)), &found)
	if err != nil {
		return nil, nil, err
	}
	for _, name := range databases {
		if !slices.Contains(found.Databases, name) {
			missing = append(missing, name)
		}
	}
	return found.May, missing, nil
}

// SetLoginPassword gives a login a new password. It reports false, and writes
// nothing, when the login already has it: a new salt would make the stored
// verifier differ from the copy the connection pooler holds. This runs as a
// superuser, because the panel's admin role may not change a role it did not
// create, so superusers and the server's own roles are refused here.
func (m *Manager) SetLoginPassword(ctx context.Context, login string, pw dbmodel.Password) (bool, error) {
	return m.setPassword(ctx, login, pw, true)
}

// HasPassword reports whether pw is the password of a login. It waits for a
// change of that login that may still be running on the server.
func (m *Manager) HasPassword(ctx context.Context, login string, pw dbmodel.Password) (bool, error) {
	if err := core.ValidateCatalogName(login, "role"); err != nil {
		return false, err
	}
	ctx, err := m.Settle(ctx, login)
	if err != nil {
		return false, err
	}
	roles, err := m.loadRoles(ctx, login)
	return err == nil && core.ScramMatches(roles[login].Password, pw.Reveal()), err
}

// setPassword is SetLoginPassword with a choice for roles that are not plain
// logins (superusers, replication, BYPASSRLS, NOLOGIN). With plainOnly they are
// refused. Without it the change runs with the rights of the panel's admin role,
// so PostgreSQL decides, by its version and by who created the role. The
// superuser connection is never used for them: that would let the panel take
// over roles it has no rights on. Roles indiepg depends on are always refused.
func (m *Manager) setPassword(ctx context.Context, login string, pw dbmodel.Password, plainOnly bool) (bool, error) {
	if err := core.ValidateCatalogName(login, "role"); err != nil {
		return false, err
	}
	sent := false // once it is, its answer can be lost after the change was made
	return m.settledChange(ctx, login, func(ctx context.Context) (bool, error) {
		roles, err := m.loadRoles(ctx, login)
		if err != nil {
			return false, err
		}
		role, ok := roles[login]
		if !ok {
			return false, core.NotFoundError("login %q does not exist", login)
		}
		if why := passwordRefusal(login, role); why != "" {
			if plainOnly || reservedRoles[login] {
				return false, core.NewSafetyError("rotate password", nil, "the password of %q is not changed: %s", login, why)
			}
			err := m.setPasswordAsPanel(ctx, login, pw)
			return err == nil, err
		}
		if core.ScramMatches(role.Password, pw.Reveal()) {
			return sent, nil
		}
		verifier, err := core.ScramVerifier(pw.Reveal())
		if err != nil {
			return false, err
		}
		set, err := admin.SetRoleVerifier(login, role.Password, verifier)
		if err != nil {
			return false, err
		}
		sent = true
		_, err = m.runPsqlTx(ctx, defaultConnectDatabase, append(admin.LogGuards(), set...))
		if why, refused := refusedBySQL(err); refused {
			err = core.NewSafetyError("rotate password", nil, "refused: %s", why)
		}
		return true, err
	})
}

// setPasswordAsPanel changes a password with the rights of the panel's admin role.
// Nothing can be left over of it: the server undoes the transaction when the
// panel is gone before the end.
func (m *Manager) setPasswordAsPanel(ctx context.Context, role string, pw dbmodel.Password) error {
	verifier, err := core.ScramVerifier(pw.Reveal())
	if err != nil {
		return err
	}
	stmt, err := admin.RotatePassword(role, verifier)
	if err != nil {
		return err
	}
	pool := m.PrivPool()
	if pool == nil {
		return notConnected()
	}
	_, err = m.runStmtsTx(ctx, pool, []string{stmt})
	return err
}

// refusedBySQL finds the reason in an error raised by one of our own checks
// inside a transaction.
func refusedBySQL(err error) (why string, refused bool) {
	if err == nil {
		return "", false
	}
	_, why, refused = strings.Cut(err.Error(), admin.RefusedPrefix)
	return firstLine(why), refused
}

// InspectReadonly reports whether login is the read-only login indiepg created
// for database, and whether it has this password.
func (m *Manager) InspectReadonly(ctx context.Context, database, login string, pw *dbmodel.Password) (dbmodel.State, bool, error) {
	if _, err := m.existingDatabase(ctx, database); err != nil {
		return "", false, err
	}
	if err := core.ValidateIdentifier(login, "role"); err != nil {
		return "", false, err
	}
	if err := refuseReservedRole(login); err != nil {
		return "", false, err
	}
	roles, err := m.loadRoles(ctx, login)
	if err != nil {
		return "", false, err
	}
	role, exists := roles[login]
	switch {
	case !exists:
		return dbmodel.StateAbsent, false, nil
	case !role.madeFor(database, admin.LoginReadonly):
		return dbmodel.StateForeign, false, nil
	}
	return dbmodel.StateReady, pw != nil && core.ScramMatches(role.Password, pw.Reveal()), nil
}

// EnsureReadonly creates a login that can read everything in database, now and
// later, and write nothing.
func (m *Manager) EnsureReadonly(ctx context.Context, database, login string, pw dbmodel.Password) ([]dbmodel.Step, error) {
	var steps []dbmodel.Step
	err := m.settled(ctx, database, func(ctx context.Context) (failed string, err error) {
		state, matches, err := m.InspectReadonly(ctx, database, login, &pw)
		if err != nil {
			return "", err
		}
		step := dbmodel.Step{Name: stepReadonlyLogin, Detail: login, Status: statusUnchanged}
		switch {
		case state == dbmodel.StateForeign:
			return "", core.ConflictError("role %q already exists and was not created for reading %q", login, database).
				WithHint("choose another login name, or let it read this database too: indiepg db update " + database + " --adopt-login " + login)
		case state == dbmodel.StateReady && !matches:
			return "", core.ConflictError("login %q exists with a different password", login).
				WithHint("rotate the password to change it")
		case state != dbmodel.StateReady:
			step.Status = statusDone
			if _, err = m.createReadonly(ctx, database, login, pw); err != nil {
				step.Status, failed = statusFailed, step.Name
			}
		}
		steps = []dbmodel.Step{step}
		return failed, err
	})
	return steps, err
}

// createReadonly creates the login with its marker and all its grants in one
// transaction, so it is either complete or absent.
func (m *Manager) createReadonly(ctx context.Context, database, login string, pw dbmodel.Password) ([]string, error) {
	ctx = withSessionName(ctx, runSessionName(database)) // the panel comes here directly
	verifier, err := core.ScramVerifier(pw.Reveal())
	if err != nil {
		return nil, err
	}
	creators, err := m.schemaCreators(ctx, database)
	if err != nil {
		return nil, err
	}
	stmts, err := createLoginStatements(database, [][3]string{{login, admin.LoginReadonly, verifier}})
	if err != nil {
		return nil, err
	}
	grants, err := admin.PanelReadAccess(database, login, creators...)
	if err != nil {
		return nil, err
	}
	recorded, err := m.runPsqlTx(ctx, database, append(stmts, grants...))
	return visibleStatements(recorded), err
}

// schemaCreators lists the roles that may create schemas in database.
// PanelReadAccess does not look for them: they need not have created anything.
func (m *Manager) schemaCreators(ctx context.Context, database string) ([]string, error) {
	names := []string{}
	err := m.queryJSON(ctx, defaultConnectDatabase, `SELECT coalesce(json_agg(DISTINCT r.rolname), '[]')
  FROM pg_database d, aclexplode(d.datacl) a JOIN pg_roles r ON r.oid = a.grantee
 WHERE d.datname = `+core.QuoteLiteral(database)+` AND a.privilege_type = 'CREATE' AND left(r.rolname, 3) <> 'pg_'`, &names)
	return names, err
}

// SetConnectionLimit limits how many connections a database takes; -1 removes
// the limit.
func (m *Manager) SetConnectionLimit(ctx context.Context, database string, limit int) (bool, error) {
	if _, err := admin.SetConnectionLimit(database, limit); err != nil {
		return false, err
	}
	return m.settledChange(ctx, database, func(ctx context.Context) (bool, error) {
		d, err := m.existingDatabase(ctx, database)
		if err != nil || d.Limit == limit {
			return false, err
		}
		return true, m.alterConnectionLimit(ctx, database, limit)
	})
}

func (m *Manager) alterConnectionLimit(ctx context.Context, database string, limit int) error {
	stmt, err := admin.SetConnectionLimit(database, limit)
	if err != nil {
		return err
	}
	_, err = m.runPsqlStmtsTx(ctx, defaultConnectDatabase, []string{stmt})
	return err
}

func (m *Manager) mayCreateSchemas(ctx context.Context, database, role string) (bool, error) {
	var may bool
	err := m.queryJSON(ctx, defaultConnectDatabase, fmt.Sprintf(`SELECT to_json(has_database_privilege(%s, %s, 'CREATE'))`,
		core.QuoteLiteral(role), core.QuoteLiteral(database)), &may)
	return may, err
}

// SetAppSchemas lets a login create schemas in database, or stops it. When the
// login would keep the right some other way (it owns the database, or a role it
// belongs to has it), "off" is refused and changes nothing.
func (m *Manager) SetAppSchemas(ctx context.Context, database, login string, on bool) (bool, error) {
	return m.settledChange(ctx, database, func(ctx context.Context) (bool, error) {
		return m.trySetAppSchemas(ctx, database, login, on)
	})
}

func (m *Manager) trySetAppSchemas(ctx context.Context, database, login string, on bool) (wrote bool, err error) {
	if _, err := m.existingDatabase(ctx, database); err != nil {
		return false, err
	}
	stmt, err := admin.SetCreateOnDatabase(database, login, on)
	if err != nil {
		return false, err
	}
	if err := refuseReservedRole(login); err != nil {
		return false, err
	}
	roles, err := m.loadRoles(ctx, login)
	if err != nil {
		return false, err
	}
	if _, ok := roles[login]; !ok {
		return false, core.NotFoundError("login %q does not exist", login)
	}
	may, err := m.mayCreateSchemas(ctx, database, login)
	if err != nil || (on && may) {
		return false, err
	}
	var stmts []string
	if may != on {
		stmts = append(stmts, stmt)
	}
	if !on {
		check, err := admin.RequireNoCreate(database, login)
		if err != nil {
			return false, err
		}
		stmts = append(stmts, check)
	}
	if _, err := m.runPsqlTx(ctx, defaultConnectDatabase, stmts); err != nil {
		if why, refused := refusedBySQL(err); refused {
			return false, core.NewSafetyError("change app schemas", nil, "refused: %s", why)
		}
		return may != on, err
	}
	return may != on, nil
}

// ownershipOf fingerprints who owns what in database. Objects of the bootstrap
// superuser are not recorded in pg_shdepend, so handing them over shows as well.
func (m *Manager) ownershipOf(ctx context.Context, database string) (string, error) {
	var sum string
	err := m.queryJSON(ctx, database, `SELECT to_json(md5(coalesce(string_agg(
  concat_ws('.', s.classid, s.objid, s.refobjid), ',' ORDER BY s.classid, s.objid, s.refobjid), '')))
  FROM pg_shdepend s, pg_database d
 WHERE d.datname = current_database() AND s.deptype = 'o'
   AND (s.dbid = d.oid OR (s.classid = 'pg_database'::regclass AND s.objid = d.oid))`, &sum)
	return sum, err
}

// SetDatabaseOwner hands a database, and everything in it that belongs to the
// superuser, to role.
func (m *Manager) SetDatabaseOwner(ctx context.Context, database, role string) (bool, error) {
	if _, err := m.existingDatabase(ctx, database); err != nil {
		return false, err
	}
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return false, err
	}
	if err := refuseReservedRole(role); err != nil {
		return false, err
	}
	roles, err := m.loadRoles(ctx, role)
	if err != nil {
		return false, err
	}
	if r, ok := roles[role]; !ok {
		return false, core.NotFoundError("role %q does not exist", role)
	} else if r.Super {
		return false, core.NewSafetyError("change owner", nil, "role %q is a superuser and gets no database", role)
	}
	stmts, err := admin.HandOver(role, database)
	if err != nil {
		return false, err
	}
	before := ""
	if _, err := m.settledChange(ctx, database, func(ctx context.Context) (wrote bool, err error) {
		if before == "" {
			if before, err = m.ownershipOf(ctx, database); err != nil {
				return false, err
			}
		}
		if _, err = m.runPsqlStmtsTx(ctx, database, stmts); err == nil {
			m.withPanelRead(ctx, core.Result{}, database, role)
		} else if strings.Contains(err.Error(), "due to lock timeout") {
			err = (&core.Error{Code: oplock.CodeBusy, Message: fmt.Sprintf("the owner of %q was not changed: an open transaction uses something in it", database),
				Hint: "nothing was changed; run it again when the app is quiet"}).Wrap(err)
		}
		return true, err
	}); err != nil {
		return false, err
	}
	after, err := m.ownershipOf(ctx, database)
	return err == nil && before != after, err
}

// extensionFacts is what the server says about one extension.
type extensionFacts struct {
	OnDisk    bool   `json:"on_disk"`
	Installed bool   `json:"installed"`
	Schema    string `json:"schema"` // the schema its files insist on, if any
	Preloaded string `json:"preloaded"`
}

// CheckExtension reports whether database has the extension, and fails if it
// cannot be added without changing the server. A database that does not exist
// yet is fine: the files and the preload list belong to the whole server.
func (m *Manager) CheckExtension(ctx context.Context, database, name string) (bool, error) {
	if _, err := admin.CreateExtension(name); err != nil {
		return false, err
	}
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return false, err
	}
	if err := refuseSystemDatabase(database); err != nil {
		return false, err
	}
	d, err := m.loadDatabase(ctx, database)
	if err != nil {
		return false, err
	}
	f, err := m.checkExtension(ctx, database, name, d != nil)
	return f.Installed, err
}

func (m *Manager) checkExtension(ctx context.Context, database, name string, exists bool) (extensionFacts, error) {
	var f extensionFacts
	in, lit := database, core.QuoteLiteral(name)
	if !exists {
		in = defaultConnectDatabase
	}
	if err := m.queryJSON(ctx, in, `SELECT json_build_object(
  'on_disk', EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = `+lit+`),
  'installed', EXISTS (SELECT 1 FROM pg_extension WHERE extname = `+lit+`),
  'schema', coalesce((SELECT v.schema FROM pg_available_extension_versions v JOIN pg_available_extensions e
     ON e.name = v.name AND e.default_version = v.version WHERE e.name = `+lit+`), ''),
  'preloaded', current_setting('shared_preload_libraries'))`, &f); err != nil {
		return f, err
	}
	f.Installed = f.Installed && exists
	if f.Installed {
		return f, nil
	}
	const hint = "add it in the panel, which can install its package and restart the server"
	if !f.OnDisk {
		return f, core.NewSafetyError("add extension", nil, "extension %q is not installed on this server; %s", name, hint)
	}
	entry, known := LookupCatalog(name)
	if !known || !entry.RequiresPreload {
		return f, nil
	}
	if _, missing := MergePreloadLibraries(f.Preloaded, entry.PreloadLib); missing {
		return f, core.NewSafetyError("add extension", nil, "extension %q needs a server restart; %s", name, hint)
	}
	if name == "pg_cron" {
		cronDB, err := m.cronDatabase(ctx)
		if err != nil {
			return f, err
		}
		if cronDB != database {
			return f, core.NewSafetyError("add extension", nil, "pg_cron only works in the database %q", cronDB)
		}
	}
	return f, nil
}

// AddExtension creates the extension in database unless it is there already.
func (m *Manager) AddExtension(ctx context.Context, database, name string) (bool, error) {
	if _, err := admin.CreateExtension(name); err != nil {
		return false, err
	}
	if _, err := m.existingDatabase(ctx, database); err != nil {
		return false, err
	}
	return m.settledChange(ctx, database, func(ctx context.Context) (bool, error) {
		return m.createExtension(ctx, database, name)
	})
}

func (m *Manager) createExtension(ctx context.Context, database, name string) (wrote bool, err error) {
	f, err := m.checkExtension(ctx, database, name, true)
	if err != nil || f.Installed {
		return false, err
	}
	stmt, err := createExtensionStatement(name, f.Schema)
	if err != nil {
		return false, err
	}
	_, err = m.runPsqlTx(ctx, database, []string{stmt})
	return true, err
}

// createExtensionStatement names the schema, so that the search_path of the
// database does not choose it: the one the extension insists on, or public.
func createExtensionStatement(name, fixedSchema string) (string, error) {
	if fixedSchema == "" {
		fixedSchema = "public"
	}
	return admin.CreateExtensionIn(name, fixedSchema)
}

// coverageFacts is what one login can read in a database.
type coverageFacts struct {
	dbmodel.ReadCoverage
	Managed bool `json:"managed"`
	// Gaps counts the grants PanelReadAccess would add.
	Gaps int `json:"gaps"`
	// Comment and Bound say what the login was made for.
	Comment string   `json:"comment"`
	Bound   []string `json:"bound"`
	// Problems says why this is not a plain read-only login.
	Problems []string `json:"problems"`
}

// coverageSQL describes the read-only logins of the current database: the
// panel's own, the ones we made for it (marker in the first %s, and bound to it)
// and, not as ours, the ones that only look like it: an old marker, or one of
// the names in the second %s. A gap is a missing explicit grant, by the same rule as
// admin.PanelReadAccess; roles that may create schemas count as creators too.
var coverageSQL = `WITH db AS (
  SELECT oid, datdba, datacl FROM pg_database WHERE datname = current_database()
), nsp AS (
  SELECT oid, nspname, nspowner, nspacl FROM pg_namespace
   WHERE nspname <> 'information_schema' AND left(nspname, 3) <> 'pg_'
), rel AS (
  SELECT c.oid, c.relowner, c.relacl, c.relkind, n.oid AS nsp, n.nspname
    FROM pg_class c JOIN nsp n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S')
), candidate(roleid, creates) AS (
  SELECT datdba, true FROM db
  UNION ALL SELECT nspowner, true FROM nsp
  UNION ALL SELECT relowner, true FROM rel
  UNION ALL SELECT a.grantee, true FROM nsp, aclexplode(nspacl) a WHERE a.privilege_type = 'CREATE'
  UNION ALL SELECT a.grantee, true FROM db, aclexplode(datacl) a WHERE a.privilege_type = 'CREATE'
  UNION ALL SELECT oid, false FROM pg_roles WHERE rolname = '` + admin.PanelReadSuperuser + `'
), creator AS (
  SELECT r.oid, r.rolname, bool_or(k.creates) AS creates
    FROM candidate k JOIN pg_roles o ON o.oid = k.roleid
    JOIN pg_roles r ON r.oid = CASE WHEN o.rolname = 'pg_database_owner' THEN (SELECT datdba FROM db) ELSE o.oid END
   WHERE left(r.rolname, 3) <> 'pg_' GROUP BY r.oid, r.rolname
), login AS (
  SELECT r.*, coalesce(shobj_description(r.oid, 'pg_authid') = %[1]s, false)
         AND ` + admin.BoundDatabases("r.oid") + `::jsonb ? current_database()::text AS managed FROM pg_roles r
   WHERE r.rolname IN ('` + ReadOnlyRole + `', %[2]s) OR shobj_description(r.oid, 'pg_authid') = %[1]s
), seen AS (
  SELECT l.oid AS login, r.*, NOT EXISTS (
           SELECT 1 FROM aclexplode(coalesce(r.relacl, acldefault(CASE r.relkind WHEN 'S' THEN 's' ELSE 'r' END::"char", r.relowner))) a
            WHERE a.grantee = l.oid AND a.privilege_type = 'SELECT') AS gap,
         NOT (has_database_privilege(l.oid, (SELECT oid FROM db), 'CONNECT') AND has_schema_privilege(l.oid, r.nsp, 'USAGE')
              AND has_table_privilege(l.oid, r.oid, 'SELECT')) AS unreadable
    FROM login l, rel r
), undefaulted AS (
  SELECT l.oid AS login, c.rolname, c.creates, (
         SELECT count(*) FROM (VALUES ('n'::"char", 'USAGE'), ('r'::"char", 'SELECT'), ('S'::"char", 'SELECT')) v(kind, priv)
          WHERE NOT EXISTS (SELECT 1 FROM pg_default_acl d, aclexplode(d.defaclacl) a
             WHERE d.defaclrole = c.oid AND d.defaclnamespace = 0 AND d.defaclobjtype = v.kind
               AND a.grantee = l.oid AND a.privilege_type = v.priv)) AS gaps
    FROM login l, creator c WHERE c.oid <> l.oid
)
SELECT coalesce(json_agg(json_build_object(
  'login', l.rolname, 'managed', l.managed,
  'comment', coalesce(shobj_description(l.oid, 'pg_authid'), ''), 'bound', ` + admin.BoundDatabases("l.oid") + `,
  'relations', (SELECT count(*) FROM rel),
  'unreadable', (SELECT count(*) FROM seen s WHERE s.login = l.oid AND s.unreadable),
  'unreadable_schemas', (SELECT coalesce(json_agg(n.nspname ORDER BY n.nspname), '[]') FROM nsp n
     WHERE NOT has_schema_privilege(l.oid, n.oid, 'USAGE')
        OR EXISTS (SELECT 1 FROM seen s WHERE s.login = l.oid AND s.nsp = n.oid AND s.unreadable)),
  'creators_without_defaults', (SELECT coalesce(json_agg(u.rolname ORDER BY u.rolname), '[]') FROM undefaulted u
     WHERE u.login = l.oid AND u.creates AND u.gaps > 0),
  'definer_functions', (SELECT coalesce(json_agg(f.name ORDER BY f.name), '[]') FROM (
     SELECT format('%%I.%%I(%%s)', n.nspname, p.proname, pg_get_function_identity_arguments(p.oid)) AS name
       FROM pg_proc p JOIN nsp n ON n.oid = p.pronamespace
      WHERE p.prosecdef AND p.proowner <> l.oid AND has_function_privilege(l.oid, p.oid, 'EXECUTE')
        AND p.prorettype NOT IN ('trigger'::regtype, 'event_trigger'::regtype)) f),
  'gaps', (SELECT count(*) FROM db WHERE NOT EXISTS (SELECT 1 FROM aclexplode(coalesce(db.datacl, acldefault('d', db.datdba))) a
              WHERE a.grantee = l.oid AND a.privilege_type = 'CONNECT'))
        + (SELECT count(*) FROM nsp n WHERE NOT EXISTS (SELECT 1 FROM aclexplode(coalesce(n.nspacl, acldefault('n', n.nspowner))) a
              WHERE a.grantee = l.oid AND a.privilege_type = 'USAGE'))
        + (SELECT count(*) FROM seen s WHERE s.login = l.oid AND s.gap)
        + (SELECT coalesce(sum(u.gaps), 0) FROM undefaulted u WHERE u.login = l.oid),
  'problems', array_to_json(array_remove(ARRAY[
     CASE WHEN NOT l.rolcanlogin THEN 'cannot log in' END,
     CASE WHEN l.rolsuper OR l.rolcreaterole OR l.rolcreatedb OR l.rolreplication OR l.rolbypassrls
          THEN 'has a special role attribute' END,
     CASE WHEN EXISTS (SELECT 1 FROM pg_auth_members m WHERE m.member = l.oid) THEN 'is a member of another role' END,
     CASE WHEN EXISTS (SELECT 1 FROM pg_shdepend s WHERE s.refclassid = 'pg_authid'::regclass AND s.refobjid = l.oid
          AND s.deptype = 'o') THEN 'owns something' END,
     CASE WHEN EXISTS (SELECT 1 FROM rel r WHERE has_table_privilege(l.oid, r.oid, 'INSERT, UPDATE, DELETE, TRUNCATE')
          OR (r.relkind <> 'S' AND has_any_column_privilege(l.oid, r.oid, 'INSERT, UPDATE'))
          OR (r.relkind = 'S' AND has_sequence_privilege(l.oid, r.oid, 'USAGE, UPDATE'))) THEN 'can write to a table or sequence' END,
     CASE WHEN EXISTS (SELECT 1 FROM db, aclexplode(db.datacl) a WHERE a.grantee = l.oid AND a.privilege_type = 'CREATE')
          OR EXISTS (SELECT 1 FROM nsp n, aclexplode(n.nspacl) a WHERE a.grantee = l.oid AND a.privilege_type = 'CREATE')
          THEN 'can create objects' END], NULL))
  ) ORDER BY l.rolname), '[]') FROM login l`

func (m *Manager) readCoverage(ctx context.Context, database string, also ...string) ([]coverageFacts, error) {
	var facts []coverageFacts
	err := m.queryJSON(ctx, database, fmt.Sprintf(coverageSQL,
		core.QuoteLiteral(admin.LoginMarker(database, admin.LoginReadonly)),
		literals(append(also, database+"_readonly"))), &facts)
	// A login that belongs to another database is not this one's reader, whatever
	// it is called.
	facts = slices.DeleteFunc(facts, func(f coverageFacts) bool {
		return !f.Managed && f.Login != ReadOnlyRole && !slices.Contains(also, f.Login) && f.boundElsewhere(database) != ""
	})
	return facts, err
}

// boundElsewhere names another database the login was made for, if there is one.
func (f coverageFacts) boundElsewhere(database string) string {
	for _, name := range f.Bound {
		if name != database {
			return name
		}
	}
	return ""
}

func coverageOf(facts []coverageFacts) []dbmodel.ReadCoverage {
	out := make([]dbmodel.ReadCoverage, len(facts))
	for i, f := range facts {
		out[i] = f.ReadCoverage
		out[i].More = f.Problems
	}
	return out
}

// RepairReadAccess gives the read-only logins of database the read grants they
// lack, including the defaults for objects created later. It only adds read
// grants, and only to logins indiepg made for this very database; one that only
// looks like it is skipped, see AdoptReadonly. With only, the others are left
// alone. The coverage returned is the one after
// the repair, or the current one for a dry run.
func (m *Manager) RepairReadAccess(ctx context.Context, database string, dryRun bool, only ...string) ([]dbmodel.Step, []dbmodel.ReadCoverage, error) {
	done := map[string]bool{} // logins repaired by this run, over all tries
	if dryRun {
		return m.repairReadAccess(ctx, database, true, done, only)
	}
	var steps []dbmodel.Step
	var coverage []dbmodel.ReadCoverage
	err := m.settled(ctx, database, func(ctx context.Context) (failed string, err error) {
		steps, coverage, err = m.repairReadAccess(ctx, database, false, done, only)
		if n := len(steps); n > 0 && steps[n-1].Status == statusFailed {
			failed = steps[n-1].Detail
		}
		return failed, err
	})
	return steps, coverage, err
}

func (m *Manager) repairReadAccess(ctx context.Context, database string, dryRun bool, done map[string]bool, only []string) ([]dbmodel.Step, []dbmodel.ReadCoverage, error) {
	if _, err := m.existingDatabase(ctx, database); err != nil {
		return nil, nil, err
	}
	facts, err := m.readCoverage(ctx, database)
	if err != nil {
		return nil, nil, err
	}
	creators, err := m.schemaCreators(ctx, database)
	if err != nil {
		return nil, nil, err
	}
	var steps []dbmodel.Step
	repaired := false
	for _, f := range facts {
		if len(only) > 0 && !slices.Contains(only, f.Login) {
			continue
		}
		st := dbmodel.Step{Name: stepReadAccess, Detail: f.Login, Status: statusUnchanged}
		switch {
		case !f.Managed && f.Login != ReadOnlyRole:
			// Whoever has its password may have got it for something else.
			st.Status = statusSkipped
			st.Detail = fmt.Sprintf("%s: nothing proves that it was made to read this database; if it was: indiepg db update %s --adopt-login %s",
				f.Login, database, f.Login)
		case f.Gaps == 0 && done[f.Login]:
			st.Status = statusDone
		case f.Gaps == 0:
		case dryRun:
			st.Status = statusPlanned
		default:
			stmts, err := admin.PanelReadAccess(database, f.Login, creators...)
			if err == nil && f.Managed {
				var ours string
				ours, err = admin.RequireLogin(f.Login, database, admin.LoginReadonly)
				stmts = append([]string{ours}, stmts...)
			}
			if err == nil {
				_, err = m.runPsqlTx(ctx, database, stmts)
			}
			if err != nil {
				st.Status = statusFailed
				return append(steps, st), coverageOf(facts), err
			}
			st.Status, repaired, done[f.Login] = statusDone, true, true
		}
		steps = append(steps, st)
	}
	if repaired {
		if facts, err = m.readCoverage(ctx, database); err != nil {
			return steps, nil, err
		}
	}
	return steps, coverageOf(facts), nil
}

// AdoptReadonly makes an existing login the read-only login of database: one
// from before indiepg marked them, or one whose own database is gone. It is
// refused if the login belongs to another database or can do more than read. Its
// password stays. The step says whether anything was, or would be, changed.
func (m *Manager) AdoptReadonly(ctx context.Context, database, login string, dryRun bool) (dbmodel.Step, error) {
	step := dbmodel.Step{Name: stepReadonlyLogin, Detail: login, Status: statusUnchanged}
	if dryRun {
		_, needed, err := m.adoption(ctx, database, login)
		if needed {
			step.Status = statusPlanned
		}
		return step, err
	}
	err := m.settled(ctx, database, func(ctx context.Context) (string, error) {
		stmts, needed, err := m.adoption(ctx, database, login)
		if err != nil || !needed {
			return "", err
		}
		if _, err = m.runPsqlTx(ctx, database, stmts); err != nil {
			step.Status = statusFailed
			return step.Name, err
		}
		step.Status = statusDone
		return "", nil
	})
	return step, err
}

// adoption checks whether login may become the reader of database and builds
// the one transaction that does it.
func (m *Manager) adoption(ctx context.Context, database, login string) (stmts []string, needed bool, err error) {
	if _, err := m.existingDatabase(ctx, database); err != nil {
		return nil, false, err
	}
	if err := core.ValidateCatalogName(login, "role"); err != nil {
		return nil, false, err
	}
	if err := refuseReservedRole(login); err != nil {
		return nil, false, err
	}
	facts, err := m.readCoverage(ctx, database, login)
	if err != nil {
		return nil, false, err
	}
	i := slices.IndexFunc(facts, func(f coverageFacts) bool { return f.Login == login })
	if i < 0 {
		return nil, false, core.NotFoundError("login %q does not exist", login)
	}
	f := facts[i]
	if f.Managed {
		return nil, false, nil
	}
	if other := f.boundElsewhere(database); other != "" {
		return nil, false, core.ConflictError("login %q belongs to database %q", login, other).
			WithHint("nothing was changed; create a login of its own: indiepg db add-readonly " + database + " --login NAME")
	}
	if len(f.Problems) > 0 {
		return nil, false, core.ConflictError("login %q is not a plain read-only login: it %s", login, strings.Join(f.Problems, ", ")).
			WithHint("nothing was changed; create a login of its own: indiepg db add-readonly " + database + " --login NAME")
	}
	creators, err := m.schemaCreators(ctx, database)
	if err != nil {
		return nil, false, err
	}
	free, err := admin.RequireUnbound(login, database, f.Comment)
	if err != nil {
		return nil, false, err
	}
	mark, err := admin.CommentOnRole(login, admin.LoginMarker(database, admin.LoginReadonly))
	if err != nil {
		return nil, false, err
	}
	bind, err := admin.BindLogin(database, login)
	if err != nil {
		return nil, false, err
	}
	taken, err := admin.MarkAdopted(database, login)
	if err != nil {
		return nil, false, err
	}
	grants, err := admin.PanelReadAccess(database, login, creators...)
	return append([]string{free, mark, bind, taken}, grants...), true, err
}

// detailFacts is one row of detailSQL.
type detailFacts struct {
	dbmodel.Database
	OwnerComment string `json:"owner_comment"`
	Connectable  bool   `json:"connectable"`
	Roles        []struct {
		roleFacts
		Name    string `json:"name"`
		Connect bool   `json:"connect"` // named in the database's own access list
		Create  bool   `json:"create"`
	} `json:"roles"`
}

var detailSQL = `SELECT coalesce(json_agg(json_build_object(
  'name', d.datname, 'owner', pg_get_userbyid(d.datdba), 'size_bytes', pg_database_size(d.oid),
  'connection_limit', d.datconnlimit, 'connectable', d.datallowconn,
  'owner_comment', coalesce(shobj_description(d.datdba, 'pg_authid'), ''),
  'connections', (SELECT count(*) FROM pg_stat_activity a WHERE a.datid = d.oid AND a.backend_type = 'client backend'),
  'public_connect', EXISTS (SELECT 1 FROM aclexplode(coalesce(d.datacl, acldefault('d', d.datdba))) a
     WHERE a.grantee = 0 AND a.privilege_type = 'CONNECT'),
  'roles', (SELECT coalesce(json_agg(json_build_object('name', r.rolname, ` + roleFactsColumns + `,
       'connect', x.connect, 'create', has_database_privilege(r.oid, d.oid, 'CREATE')) ORDER BY r.rolname), '[]')
     FROM pg_roles r, LATERAL (SELECT EXISTS (
            SELECT 1 FROM aclexplode(coalesce(d.datacl, acldefault('d', d.datdba))) a
             WHERE a.grantee = r.oid AND a.privilege_type = 'CONNECT') AS connect) x
    WHERE r.rolcanlogin AND NOT r.rolsuper AND NOT ` + admin.OwnRole("r.rolname", "r.oid") + ` AND left(r.rolname, 3) <> 'pg_'
      AND (x.connect OR shobj_description(r.oid, 'pg_authid') IS NOT NULL
           OR r.rolname IN (d.datname || '_app', d.datname || '_readwrite', d.datname || '_readonly')))
  ) ORDER BY d.datname), '[]') FROM pg_database d WHERE `

func (m *Manager) databaseDetails(ctx context.Context, where string) ([]detailFacts, error) {
	var rows []detailFacts
	if err := m.queryJSON(ctx, defaultConnectDatabase, detailSQL+where, &rows); err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].finish()
	}
	return rows, nil
}

// finish derives the state, the logins and the app's right to create schemas.
func (d *detailFacts) finish() {
	d.State = dbmodel.StateForeign
	if db, progress, ok := admin.ParseAppMarker(d.OwnerComment); ok && db == d.Name {
		d.State = dbmodel.StatePartial
		if progress == admin.AppReady {
			d.State = dbmodel.StateReady
		}
	}
	d.Logins = []dbmodel.Login{}
	for _, r := range d.Roles {
		l := loginFrom(r.Name, r.roleFacts)
		_, kind, marked := admin.ParseLoginMarker(r.Comment)
		l.Managed = marked && r.madeFor(d.Name, kind)
		if !l.Managed {
			// A name is not enough: a login from before there were markers was
			// given the right to connect by name, and that right goes away with
			// its database. One with a marker was made for something else.
			usual := r.Name
			if marked || !r.Connect {
				usual = ""
			}
			switch usual {
			case d.Name + "_app", d.Name + "_readwrite":
				l.Kind = admin.LoginApp
			case d.Name + "_readonly":
				l.Kind = admin.LoginReadonly
			default:
				if !r.Connect {
					continue // a login of some other database
				}
				l.Kind = kindOther
			}
		}
		if l.Kind == admin.LoginApp && r.Create {
			d.AppSchemas = true
		}
		d.Logins = append(d.Logins, l)
	}
}

// DatabaseDetail describes one database, including what its read-only logins
// can read.
func (m *Manager) DatabaseDetail(ctx context.Context, name string) (dbmodel.Database, error) {
	if err := core.ValidateCatalogName(name, "database"); err != nil {
		return dbmodel.Database{}, err
	}
	rows, err := m.databaseDetails(ctx, "d.datname = "+core.QuoteLiteral(name))
	if err != nil {
		return dbmodel.Database{}, err
	}
	if len(rows) == 0 {
		return dbmodel.Database{}, core.NotFoundError("database %q does not exist", name)
	}
	d := rows[0]
	if !d.Connectable || d.ConnectionLimit == invalidDatabase {
		return d.Database, nil
	}
	if d.Extensions, err = m.extensionNames(ctx, name); err != nil {
		return dbmodel.Database{}, err
	}
	facts, err := m.readCoverage(ctx, name)
	if err != nil {
		return dbmodel.Database{}, err
	}
	d.ReadAccess = coverageOf(facts)
	return d.Database, nil
}

// ListDatabaseDetails describes every database except templates, broken ones and
// the copies a restore keeps. It leaves ReadAccess out, and Extensions of a
// database it cannot look into.
func (m *Manager) ListDatabaseDetails(ctx context.Context) ([]dbmodel.Database, error) {
	rows, err := m.databaseDetails(ctx, fmt.Sprintf(
		"NOT d.datistemplate AND d.datconnlimit <> %d AND d.datname !~ %s",
		invalidDatabase, core.QuoteLiteral(replacedDatabasePattern)))
	if err != nil {
		return nil, err
	}
	out := make([]dbmodel.Database, 0, len(rows))
	for _, d := range rows {
		if d.Connectable {
			if d.Extensions, err = m.extensionNames(ctx, d.Name); err != nil {
				m.log.Warn("could not list the extensions of a database", "database", d.Name, "error", err.Error())
				d.Extensions = nil
			}
		}
		out = append(out, d.Database)
	}
	return out, nil
}
