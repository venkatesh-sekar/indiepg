// Package admin holds pure SQL builders for the panel's guided role and
// database administration features. Every exported function returns safe,
// fully quoted SQL statements built only via core.QuoteIdent /
// core.QuoteQualified / core.QuoteLiteral after validating operator-supplied
// identifiers with core.ValidateIdentifier.
//
// Nothing in this package performs IO. Builders are deterministic and return
// typed *core.Error values (or *core.SafetyError for destructive operations)
// instead of panicking. Callers are expected to run the returned statements,
// ideally inside a single transaction so partial application can be rolled
// back.
package admin

import (
	"fmt"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// AccessLevel is the privilege tier for a grant or revoke. The tiers are
// cumulative in capability: readwrite implies everything readonly has plus
// write privileges; owner re-points database ownership.
type AccessLevel string

const (
	// AccessReadonly grants CONNECT on the database, USAGE on the schema,
	// SELECT on all existing tables/sequences, and installs ALTER DEFAULT
	// PRIVILEGES so future tables and sequences are covered automatically.
	AccessReadonly AccessLevel = "readonly"
	// AccessReadwrite grants everything readonly has plus INSERT/UPDATE/DELETE
	// on tables and USAGE/SELECT/UPDATE on sequences, with matching default
	// privileges for future objects.
	AccessReadwrite AccessLevel = "readwrite"
	// AccessCreate grants everything readwrite has plus CREATE on the schema.
	// It lets an application create tables, indexes, sequences and other objects
	// without making it the schema or database owner.
	AccessCreate AccessLevel = "create"
	// AccessOwner re-points database ownership (ALTER DATABASE ... OWNER TO),
	// makes the role the owning role of the schema, and hands it the user
	// objects in the database that are still owned by postgres.
	AccessOwner AccessLevel = "owner"
)

// NewAppUserAccess is the access level of the login user the one-click "new
// app" bundle hands to the application. It must include CREATE on public: an
// app runs its own migrations as this user, and since PostgreSQL 15 the public
// schema no longer grants CREATE to PUBLIC, so plain readwrite would make the
// first CREATE TABLE fail with "permission denied for schema public".
const NewAppUserAccess = AccessCreate

// ParseAccessLevel parses an access level string, returning a typed
// *core.Error with CodeValidation for unknown values.
func ParseAccessLevel(s string) (AccessLevel, error) {
	switch AccessLevel(s) {
	case AccessReadonly:
		return AccessReadonly, nil
	case AccessReadwrite:
		return AccessReadwrite, nil
	case AccessCreate:
		return AccessCreate, nil
	case AccessOwner:
		return AccessOwner, nil
	default:
		return "", core.ValidationError("unknown access level %q", s).
			WithHint("expected one of: readonly, readwrite, create, owner")
	}
}

// validateSchemaName validates a schema identifier. The conventional default
// schema "public" is a reserved word for core.ValidateIdentifier, but it is a
// legitimate (indeed the default) schema name, so it is accepted explicitly.
func validateSchemaName(schema string) error {
	if schema == "public" {
		return nil
	}
	return core.ValidateIdentifier(schema, "schema")
}

// validatePassword performs minimal validation on a role password. Postgres
// itself imposes no character restrictions (the value is sent as a quoted
// literal), so the only failure mode we guard is the empty string, which would
// create a passwordless login role.
func validatePassword(password string) error {
	if password == "" {
		return core.ValidationError("password cannot be empty").
			WithHint("generate a strong password before creating the role")
	}
	return nil
}

// CreateRole builds a single CREATE ROLE statement. When canLogin is true the
// role is a LOGIN role with the supplied password (emitted as a quoted
// literal); otherwise it is a NOLOGIN group role and password is ignored.
func CreateRole(name, password string, canLogin bool) (string, error) {
	if err := core.ValidateIdentifier(name, "role"); err != nil {
		return "", err
	}
	if !canLogin {
		return fmt.Sprintf("CREATE ROLE %s NOLOGIN;", core.QuoteIdent(name)), nil
	}
	if err := validatePassword(password); err != nil {
		return "", err
	}
	return fmt.Sprintf(
		"CREATE ROLE %s LOGIN PASSWORD %s;",
		core.QuoteIdent(name),
		core.QuoteLiteral(password),
	), nil
}

// GrantRoleMembership builds a "GRANT group TO member" statement making member
// a member of group. The panel uses this so its non-superuser admin role can be
// made a member of an app's owner role — a prerequisite, on a non-superuser
// connection, for CREATE DATABASE ... OWNER on that role (and later DROP of that
// database) — and, transiently, a member of the read-write role so it can set
// that role's default privileges via ALTER DEFAULT PRIVILEGES FOR ROLE.
func GrantRoleMembership(group, member string) (string, error) {
	if err := core.ValidateCatalogName(group, "role"); err != nil {
		return "", err
	}
	if err := core.ValidateCatalogName(member, "role"); err != nil {
		return "", err
	}
	return fmt.Sprintf("GRANT %s TO %s;", core.QuoteIdent(group), core.QuoteIdent(member)), nil
}

// RevokeRoleMembership builds a "REVOKE group FROM member" statement, the
// inverse of GrantRoleMembership. Default privileges already installed via
// ALTER DEFAULT PRIVILEGES FOR ROLE persist after the grantor's membership is
// revoked, so this is used to relinquish a transient membership once defaults
// are set.
func RevokeRoleMembership(group, member string) (string, error) {
	if err := core.ValidateCatalogName(group, "role"); err != nil {
		return "", err
	}
	if err := core.ValidateCatalogName(member, "role"); err != nil {
		return "", err
	}
	return fmt.Sprintf("REVOKE %s FROM %s;", core.QuoteIdent(group), core.QuoteIdent(member)), nil
}

// DefaultReadFor builds ALTER DEFAULT PRIVILEGES statements so that future
// tables and sequences created *by* creator in schema are automatically
// readable by grantee. The FOR ROLE clause is essential: default privileges
// attach to the role that creates the object, so to make a read-only user see
// tables a read-write app creates later, the defaults must name the creating
// (read-write) role — not whoever runs this DDL. The executing role must be a
// member of creator.
func DefaultReadFor(creator, schema, grantee string) ([]string, error) {
	return GrantDefaultPrivileges(AccessReadonly, creator, schema, grantee)
}

// CreateReadonlyUser builds the full ordered statement set to create a
// read-only login user "done correctly": the LOGIN role itself, CONNECT on the
// database, USAGE on the schema, SELECT on all current tables and sequences,
// and — critically — creator-scoped ALTER DEFAULT PRIVILEGES so future tables
// and sequences made by the named object creator are automatically granted to
// the user.
//
// Statements are returned in dependency order; callers should run them in a
// single transaction.
func CreateReadonlyUser(username, password, database, schema, creator string) ([]string, error) {
	if err := core.ValidateIdentifier(username, "role"); err != nil {
		return nil, err
	}
	if err := validatePassword(password); err != nil {
		return nil, err
	}
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return nil, err
	}
	if err := core.ValidateCatalogName(schema, "schema"); err != nil {
		return nil, err
	}

	role := core.QuoteIdent(username)
	stmts := []string{
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD %s;", role, core.QuoteLiteral(password)),
	}
	stmts = append(stmts, grantReadonly(username, database, schema)...)
	defaults, err := GrantDefaultPrivileges(AccessReadonly, creator, schema, username)
	if err != nil {
		return nil, err
	}
	stmts = append(stmts, defaults...)
	return stmts, nil
}

// CreateDatabase builds a CREATE DATABASE statement. owner is optional; when
// empty the database is created with the default owner (the connecting role).
func CreateDatabase(name, owner string) (string, error) {
	if err := core.ValidateIdentifier(name, "database"); err != nil {
		return "", err
	}
	if owner == "" {
		return fmt.Sprintf("CREATE DATABASE %s;", core.QuoteIdent(name)), nil
	}
	if err := core.ValidateCatalogName(owner, "role"); err != nil {
		return "", err
	}
	return fmt.Sprintf(
		"CREATE DATABASE %s OWNER %s;",
		core.QuoteIdent(name),
		core.QuoteIdent(owner),
	), nil
}

// CreateSchema builds CREATE SCHEMA for a target database connection. owner is
// required so the new namespace has an explicit accountable owner rather than
// silently inheriting the panel's administrative role.
func CreateSchema(name, owner string) (string, error) {
	if err := validateSchemaName(name); err != nil {
		return "", err
	}
	if err := core.ValidateCatalogName(owner, "role"); err != nil {
		return "", err
	}
	return fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s;", core.QuoteIdent(name), core.QuoteIdent(owner)), nil
}

// grantReadonly returns the ordered statements granting read-only access on
// existing objects in a database/schema to a validated role. Default
// privileges are creator-specific in PostgreSQL and are built separately by
// GrantDefaultPrivileges.
func grantReadonly(role, database, schema string) []string {
	r := core.QuoteIdent(role)
	sch := core.QuoteIdent(schema)
	return []string{
		fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s;", core.QuoteIdent(database), r),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s;", sch, r),
		fmt.Sprintf("GRANT SELECT ON ALL TABLES IN SCHEMA %s TO %s;", sch, r),
		fmt.Sprintf("GRANT SELECT ON ALL SEQUENCES IN SCHEMA %s TO %s;", sch, r),
	}
}

// grantReadwrite returns the ordered statements granting read-write access:
// everything readonly has, plus DML on existing tables and
// USAGE/SELECT/UPDATE on existing sequences.
func grantReadwrite(role, database, schema string) []string {
	r := core.QuoteIdent(role)
	sch := core.QuoteIdent(schema)
	stmts := grantReadonly(role, database, schema)
	stmts = append(stmts,
		fmt.Sprintf("GRANT INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %s TO %s;", sch, r),
		fmt.Sprintf("GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA %s TO %s;", sch, r),
	)
	return stmts
}

// GrantDefaultPrivileges builds creator-scoped default grants for future
// objects. PostgreSQL stores defaults on the role that creates an object, not
// on the schema or the role executing this statement, so FOR ROLE is mandatory.
func GrantDefaultPrivileges(level AccessLevel, creator, schema, grantee string) ([]string, error) {
	return defaultPrivileges(level, creator, schema, grantee, true)
}

// RevokeDefaultPrivileges reverses GrantDefaultPrivileges for the same creator.
func RevokeDefaultPrivileges(level AccessLevel, creator, schema, grantee string) ([]string, error) {
	return defaultPrivileges(level, creator, schema, grantee, false)
}

func defaultPrivileges(level AccessLevel, creator, schema, grantee string, grant bool) ([]string, error) {
	if level == AccessOwner {
		return nil, core.ValidationError("owner access does not use default privileges")
	}
	if _, err := ParseAccessLevel(string(level)); err != nil {
		return nil, err
	}
	if err := core.ValidateCatalogName(creator, "object creator role"); err != nil {
		return nil, err
	}
	if err := core.ValidateCatalogName(schema, "schema"); err != nil {
		return nil, err
	}
	if err := core.ValidateCatalogName(grantee, "role"); err != nil {
		return nil, err
	}

	verb, prep := "GRANT", "TO"
	if !grant {
		verb, prep = "REVOKE", "FROM"
	}
	c := core.QuoteIdent(creator)
	sch := core.QuoteIdent(schema)
	g := core.QuoteIdent(grantee)
	tablePrivileges := "SELECT"
	sequencePrivileges := "SELECT"
	if level == AccessReadwrite || level == AccessCreate {
		tablePrivileges = "SELECT, INSERT, UPDATE, DELETE"
		sequencePrivileges = "USAGE, SELECT, UPDATE"
	}
	return []string{
		fmt.Sprintf("ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA %s %s %s ON TABLES %s %s;", c, sch, verb, tablePrivileges, prep, g),
		fmt.Sprintf("ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA %s %s %s ON SEQUENCES %s %s;", c, sch, verb, sequencePrivileges, prep, g),
	}, nil
}

// grantOwner returns the statements re-pointing database and schema ownership
// to a (validated) role, then handing it every user object in the database that
// is still owned by PanelReadSuperuser (postgres). Without that last step, data
// imported into a postgres-owned database (or restored with --no-owner) stays
// postgres-owned, and the new owner still cannot ALTER, or even read, tables
// outside the schema named here. Objects owned by any other role, extension
// members and system schemas are left alone (see ReassignObjects). The caller
// runs the statements in the target database, in one transaction.
func grantOwner(role, database, schema string) ([]string, error) {
	reassign, err := ReassignObjects(PanelReadSuperuser, role)
	if err != nil {
		return nil, err
	}
	r := core.QuoteIdent(role)
	return []string{
		fmt.Sprintf("ALTER DATABASE %s OWNER TO %s;", core.QuoteIdent(database), r),
		fmt.Sprintf("ALTER SCHEMA %s OWNER TO %s;", core.QuoteIdent(schema), r),
		reassign,
	}, nil
}

// HandOver is grantOwner for a database as a whole. A schema that belongs to
// another role stays with it: that role's logins may have no other right to use
// it. It gives up rather than make an app's queries queue behind its locks.
func HandOver(role, database string) ([]string, error) {
	reassign, err := ReassignObjects(PanelReadSuperuser, role)
	if err != nil {
		return nil, err
	}
	return []string{
		fmt.Sprintf("SET LOCAL lock_timeout = %s;", core.QuoteLiteral(PanelReadLockTimeout)),
		fmt.Sprintf("ALTER DATABASE %s OWNER TO %s;", core.QuoteIdent(database), core.QuoteIdent(role)),
		reassign,
	}, nil
}

// Grant builds the ordered statement set granting level access on
// database/schema to role.
func Grant(level AccessLevel, role, database, schema string) ([]string, error) {
	if err := validateGrantArgs(level, role, database, schema); err != nil {
		return nil, err
	}
	switch level {
	case AccessReadonly:
		return grantReadonly(role, database, schema), nil
	case AccessReadwrite:
		return grantReadwrite(role, database, schema), nil
	case AccessCreate:
		stmts := grantReadwrite(role, database, schema)
		return append(stmts, fmt.Sprintf("GRANT CREATE ON SCHEMA %s TO %s;", core.QuoteIdent(schema), core.QuoteIdent(role))), nil
	case AccessOwner:
		return grantOwner(role, database, schema)
	default:
		// Unreachable: validateGrantArgs rejects unknown levels.
		return nil, core.ValidationError("unknown access level %q", string(level))
	}
}

// Revoke builds the ordered statement set revoking level access from existing
// objects plus the schema/database-level grants. Creator-scoped defaults are
// reversed separately by RevokeDefaultPrivileges.
func Revoke(level AccessLevel, role, database, schema string) ([]string, error) {
	if err := validateGrantArgs(level, role, database, schema); err != nil {
		return nil, err
	}
	r := core.QuoteIdent(role)
	sch := core.QuoteIdent(schema)
	db := core.QuoteIdent(database)

	switch level {
	case AccessReadonly:
		return revokeReadonly(db, sch, r), nil
	case AccessReadwrite:
		// Drop the write privileges first, then the cumulative read access.
		stmts := []string{
			fmt.Sprintf("REVOKE INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %s FROM %s;", sch, r),
			fmt.Sprintf("REVOKE USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA %s FROM %s;", sch, r),
		}
		stmts = append(stmts, revokeReadonly(db, sch, r)...)
		return stmts, nil
	case AccessCreate:
		stmts := []string{fmt.Sprintf("REVOKE CREATE ON SCHEMA %s FROM %s;", sch, r)}
		writeStmts, err := Revoke(AccessReadwrite, role, database, schema)
		if err != nil {
			return nil, err
		}
		return append(stmts, writeStmts...), nil
	case AccessOwner:
		// Revoking owner-level access re-points ownership back to the
		// connecting role; the operator chooses the new owner explicitly via a
		// subsequent Grant(owner, ...). Here we only relinquish via REASSIGN is
		// unsafe without a target, so we surface a clear validation error.
		return nil, core.ValidationError("owner access cannot be revoked directly").
			WithHint("re-point ownership by granting owner access to a different role")
	default:
		return nil, core.ValidationError("unknown access level %q", string(level))
	}
}

// revokeReadonly returns the statements revoking read-only privileges. db, sch
// and r are already-quoted identifiers.
func revokeReadonly(db, sch, r string) []string {
	return []string{
		fmt.Sprintf("REVOKE SELECT ON ALL TABLES IN SCHEMA %s FROM %s;", sch, r),
		fmt.Sprintf("REVOKE SELECT ON ALL SEQUENCES IN SCHEMA %s FROM %s;", sch, r),
		fmt.Sprintf("REVOKE USAGE ON SCHEMA %s FROM %s;", sch, r),
		fmt.Sprintf("REVOKE CONNECT ON DATABASE %s FROM %s;", db, r),
	}
}

// validateGrantArgs validates the level and identifiers shared by Grant and
// Revoke.
func validateGrantArgs(level AccessLevel, role, database, schema string) error {
	if _, err := ParseAccessLevel(string(level)); err != nil {
		return err
	}
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return err
	}
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return err
	}
	if err := core.ValidateCatalogName(schema, "schema"); err != nil {
		return err
	}
	return nil
}

// RotatePassword builds an ALTER ROLE ... PASSWORD statement with the new
// password emitted as a quoted literal.
func RotatePassword(role, newPassword string) (string, error) {
	if err := core.ValidateIdentifier(role, "role"); err != nil {
		return "", err
	}
	if err := validatePassword(newPassword); err != nil {
		return "", err
	}
	return fmt.Sprintf(
		"ALTER ROLE %s PASSWORD %s;",
		core.QuoteIdent(role),
		core.QuoteLiteral(newPassword),
	), nil
}

// DropRole builds a DROP ROLE statement guarded by a typed-name confirmation.
// It returns a *core.SafetyError (CodeSafety) unless confirmTyped exactly
// equals role.
func DropRole(role, confirmTyped string) (string, error) {
	if err := core.ValidateIdentifier(role, "role"); err != nil {
		return "", err
	}
	if serr := core.RequireConfirmation("drop role", role, confirmTyped); serr != nil {
		return "", serr
	}
	return fmt.Sprintf("DROP ROLE %s;", core.QuoteIdent(role)), nil
}

// DropDatabase builds a DROP DATABASE statement guarded by a typed-name
// confirmation. It returns a *core.SafetyError (CodeSafety) unless confirmTyped
// exactly equals database. FORCE ends the sessions that would block the drop, after
// Postgres has checked that the drop is allowed.
func DropDatabase(database, confirmTyped string) (string, error) {
	if err := core.ValidateIdentifier(database, "database"); err != nil {
		return "", err
	}
	if serr := core.RequireConfirmation("drop database", database, confirmTyped); serr != nil {
		return "", serr
	}
	return fmt.Sprintf("DROP DATABASE %s WITH (FORCE);", core.QuoteIdent(database)), nil
}

// CreateExtension builds a CREATE EXTENSION IF NOT EXISTS statement for the
// target database. The name is validated as an identifier and quoted; the
// IF NOT EXISTS clause makes re-adding an already-installed extension a no-op.
func CreateExtension(name string) (string, error) {
	if err := core.ValidateExtensionName(name); err != nil {
		return "", err
	}
	return fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS %s;", core.QuoteIdent(name)), nil
}

// AlterExtensionUpdate builds an ALTER EXTENSION ... UPDATE statement, which
// upgrades an installed extension to the default available version.
func AlterExtensionUpdate(name string) (string, error) {
	if err := core.ValidateExtensionName(name); err != nil {
		return "", err
	}
	return fmt.Sprintf("ALTER EXTENSION %s UPDATE;", core.QuoteIdent(name)), nil
}

// DropExtension builds a DROP EXTENSION statement guarded by a typed-name
// confirmation. It returns a *core.SafetyError (CodeSafety) unless confirmTyped
// exactly equals name. No CASCADE is emitted: a dependency error from Postgres
// is surfaced to the operator to resolve explicitly.
func DropExtension(name, confirmTyped string) (string, error) {
	if err := core.ValidateExtensionName(name); err != nil {
		return "", err
	}
	if serr := core.RequireConfirmation("drop extension", name, confirmTyped); serr != nil {
		return "", serr
	}
	return fmt.Sprintf("DROP EXTENSION %s;", core.QuoteIdent(name)), nil
}

// NewAppPlan describes the one-click "new app" bundle: a database owned by a
// dedicated owner role, the app's login user (read-write plus CREATE on public,
// so its migrations can create tables), and a read-only login user.
type NewAppPlan struct {
	Database      string
	OwnerRole     string
	ReadwriteUser string
	ReadwritePass string
	ReadonlyUser  string
	ReadonlyPass  string
}

// BuildNewApp returns the ordered statements that materialize a NewAppPlan:
//  1. the owner (NOLOGIN) role,
//  2. the database owned by it,
//  3. the app's login user with create-level grants (read-write plus CREATE on
//     the schema: since PostgreSQL 15 public no longer grants CREATE to PUBLIC,
//     so without it the app could not run its own migrations),
//  4. the read-only login user with grants on existing objects,
//  5. default privileges so future objects the read-write user creates are
//     automatically readable by the read-only user.
//
// All objects target the conventional "public" schema. Statements should be
// run in order; the database creation cannot run inside the same transaction
// as the grants because CREATE DATABASE is not transactional in Postgres — the
// caller is responsible for that sequencing.
//
// This is the logical definition of the bundle. When a *non-superuser* role
// executes it (as the panel's admin role does), additional role-membership
// plumbing is required and is the executor's responsibility (see
// Manager.AdminNewApp): the executor must be a member of the owner role to
// create the database it owns, and transiently a member of the read-write role
// to install step 5's FOR ROLE default privileges.
func BuildNewApp(p NewAppPlan) ([]string, error) {
	if err := core.ValidateIdentifier(p.Database, "database"); err != nil {
		return nil, err
	}
	if err := core.ValidateIdentifier(p.OwnerRole, "role"); err != nil {
		return nil, err
	}
	if err := core.ValidateIdentifier(p.ReadwriteUser, "role"); err != nil {
		return nil, err
	}
	if err := validatePassword(p.ReadwritePass); err != nil {
		return nil, err
	}
	if err := core.ValidateIdentifier(p.ReadonlyUser, "role"); err != nil {
		return nil, err
	}
	if err := validatePassword(p.ReadonlyPass); err != nil {
		return nil, err
	}
	if err := ensureDistinct(p); err != nil {
		return nil, err
	}

	const schema = "public"
	stmts := make([]string, 0, 16)

	// 1. Owner group role.
	stmts = append(stmts,
		fmt.Sprintf("CREATE ROLE %s NOLOGIN;", core.QuoteIdent(p.OwnerRole)),
	)
	// 2. Database owned by the owner role.
	stmts = append(stmts,
		fmt.Sprintf("CREATE DATABASE %s OWNER %s;",
			core.QuoteIdent(p.Database), core.QuoteIdent(p.OwnerRole)),
	)
	// 3. The app's login user: read-write plus CREATE on the schema.
	stmts = append(stmts,
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD %s;",
			core.QuoteIdent(p.ReadwriteUser), core.QuoteLiteral(p.ReadwritePass)),
	)
	rwGrants, err := Grant(NewAppUserAccess, p.ReadwriteUser, p.Database, schema)
	if err != nil {
		return nil, err
	}
	stmts = append(stmts, rwGrants...)
	// 4. Read-only login user.
	stmts = append(stmts,
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD %s;",
			core.QuoteIdent(p.ReadonlyUser), core.QuoteLiteral(p.ReadonlyPass)),
	)
	stmts = append(stmts, grantReadonly(p.ReadonlyUser, p.Database, schema)...)
	// 5. Future objects created by the read-write user are readable by the
	// read-only user (default privileges attach to the creating role).
	roDefaults, err := DefaultReadFor(p.ReadwriteUser, schema, p.ReadonlyUser)
	if err != nil {
		return nil, err
	}
	stmts = append(stmts, roDefaults...)

	return stmts, nil
}

// ensureDistinct guards against a plan that names the same role twice, which
// would produce a duplicate CREATE ROLE and fail mid-sequence.
func ensureDistinct(p NewAppPlan) error {
	roles := map[string]string{
		p.OwnerRole:     "owner",
		p.ReadwriteUser: "readwrite user",
		p.ReadonlyUser:  "readonly user",
	}
	if len(roles) != 3 {
		return core.ValidationError("owner, readwrite user, and readonly user must be distinct roles").
			WithHint("use three different role names")
	}
	return nil
}
