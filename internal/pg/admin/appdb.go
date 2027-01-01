package admin

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// Kinds of login a marker can name.
const (
	LoginApp      = "app"
	LoginReadonly = "readonly"
)

// States an app marker can hold.
const (
	AppCreating = "creating"
	AppReady    = "ready"
)

const (
	appMarkerPrefix   = "indiepg:app v1 db="
	loginMarkerPrefix = "indiepg:login v1 db="
	appMarkerSep      = " state="
	loginMarkerSep    = " kind="
	roleGuardTag      = "$indiepg_role_guard$"
	scramPrefix       = "SCRAM-SHA-256$"
)

// RefusedPrefix starts the error messages raised by the checks in this file that
// run inside a transaction, so that callers can tell them from failures.
const RefusedPrefix = "indiepg refused: "

// IsGuard reports whether stmt only protects a transaction (keeps it out of the
// log, chooses the role it runs as, checks a precondition) and changes nothing
// that an operator would want to see in a result.
func IsGuard(stmt string) bool {
	return strings.HasPrefix(stmt, "SET LOCAL log_") || strings.HasPrefix(stmt, "SET LOCAL ROLE ") ||
		strings.HasPrefix(stmt, "DO "+roleGuardTag)
}

// guard builds a DO block that locks the named role, so that nothing can change
// it before the transaction ends, and then runs checks. The checks see the
// role's name as who and its pg_authid row as r.
func guard(role, checks string) (string, error) {
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return "", err
	}
	stmt := `DO ` + roleGuardTag + `
DECLARE
  who text := ` + core.QuoteLiteral(role) + `;
  r record;
BEGIN
  PERFORM pg_catalog.set_config('search_path', 'pg_catalog', true);
  SELECT oid, rolsuper, rolreplication, rolbypassrls, rolcanlogin, rolpassword INTO r
    FROM pg_authid WHERE rolname = who FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION '` + RefusedPrefix + `role "%" does not exist', who;
  END IF;
` + checks + `END
` + roleGuardTag + `;`
	if strings.Count(stmt, roleGuardTag) != 2 {
		return "", core.ValidationError("a name contains the reserved sequence %s", roleGuardTag)
	}
	return stmt, nil
}

// RequireComment stops the transaction unless role still has exactly this
// comment. It belongs in front of every write that is only allowed because of a
// marker read earlier.
func RequireComment(role, comment string) (string, error) {
	return guard(role, `  IF shobj_description(r.oid, 'pg_authid') IS DISTINCT FROM `+core.QuoteLiteral(comment)+` THEN
    RAISE EXCEPTION '`+RefusedPrefix+`role "%" changed in the meantime', who;
  END IF;
`)
}

// RequireIdle stops the transaction while role has connections.
func RequireIdle(role string) (string, error) {
	return guard(role, `  IF EXISTS (SELECT 1 FROM pg_stat_activity WHERE usesysid = r.oid) THEN
    RAISE EXCEPTION '`+RefusedPrefix+`"%" is in use with another password, and an app would lose access; give the password it has, or stop the app first', who;
  END IF;
`)
}

// RequireNoCreate stops the transaction if role can still create schemas in
// database.
func RequireNoCreate(database, role string) (string, error) {
	db := core.QuoteLiteral(database)
	// An owner without the right can simply grant it to itself. has_database_privilege
	// leaves out what the role gets only after SET ROLE, so ask for every role it is
	// in as well.
	return guard(role, `  IF has_database_privilege(r.oid, `+db+`, 'CREATE')
     OR EXISTS (SELECT 1 FROM pg_roles g WHERE pg_has_role(r.oid, g.oid, 'MEMBER') AND has_database_privilege(g.oid, `+db+`, 'CREATE'))
     OR EXISTS (SELECT 1 FROM pg_database WHERE datname = `+db+` AND pg_has_role(r.oid, datdba, 'MEMBER')) THEN
    RAISE EXCEPTION '`+RefusedPrefix+`role "%" may still create schemas: it owns the database, or the right comes from another role', who;
  END IF;
`)
}

// AppMarker is the comment on the owner role of an app database. Together with
// LoginMarker it is the proof that indiepg created the objects: it is written in
// the transaction that creates the role, so a role with the same name made by
// someone else never carries it. The database itself is proven by its owner.
func AppMarker(database, state string) string {
	return appMarkerPrefix + database + appMarkerSep + state
}

// loginBinding is the per-database setting of a login that belongs to that
// database. Postgres keeps it under the object ids of both, removes it with
// either, carries it through pg_upgrade and never gives it to a database that
// later takes the same name. Only a superuser can set it.
const (
	loginBindingName  = "indiepg.login"
	loginBindingValue = "v1"
)

// BoundDatabases is the SQL for a JSON list of the databases that the role with
// the object id in expression role is bound to.
func BoundDatabases(role string) string {
	return `(SELECT coalesce(json_agg(bd.datname ORDER BY bd.datname), '[]') FROM pg_catalog.pg_db_role_setting bs
     JOIN pg_catalog.pg_database bd ON bd.oid = bs.setdatabase
    WHERE bs.setrole = ` + role + ` AND '` + loginBindingName + `=` + loginBindingValue + `' = ANY (bs.setconfig))`
}

// adopted is the setting beside the binding of a login that indiepg did not make
// but only took over for that database.
const adopted = "indiepg.adopted"

// Adopted is the SQL for whether the role with the object id in expression role was
// only taken over for the database with the one in expression database.
func Adopted(role, database string) string {
	return `EXISTS (SELECT 1 FROM pg_catalog.pg_db_role_setting ad
    WHERE ad.setrole = ` + role + ` AND ad.setdatabase = ` + database + ` AND '` + adopted + `=v1' = ANY (ad.setconfig))`
}

// MarkAdopted notes that a login was only taken over for a database, so that it
// stays when the database is deleted.
func MarkAdopted(database, role string) (string, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return "", err
	}
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return "", err
	}
	return fmt.Sprintf("ALTER ROLE %s IN DATABASE %s SET %s = 'v1';", core.QuoteIdent(role), core.QuoteIdent(database), adopted), nil
}

// BindLogin ties a login to the database that exists under this name now. A
// LoginMarker only counts together with it.
func BindLogin(database, role string) (string, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return "", err
	}
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return "", err
	}
	return fmt.Sprintf("ALTER ROLE %s IN DATABASE %s SET %s = '%s';",
		core.QuoteIdent(role), core.QuoteIdent(database), loginBindingName, loginBindingValue), nil
}

// RequireLogin stops the transaction unless role is the login that indiepg made
// for exactly this database.
func RequireLogin(role, database, kind string) (string, error) {
	return guard(role, `  IF shobj_description(r.oid, 'pg_authid') IS DISTINCT FROM `+core.QuoteLiteral(LoginMarker(database, kind))+`
     OR NOT (`+BoundDatabases("r.oid")+`::jsonb ? `+core.QuoteLiteral(database)+`) THEN
    RAISE EXCEPTION '`+RefusedPrefix+`role "%" changed in the meantime', who;
  END IF;
`)
}

// RequireUnbound stops the transaction if role belongs to another database than
// this one, or if its comment is no longer the one that was looked at.
func RequireUnbound(role, database, comment string) (string, error) {
	return guard(role, `  IF coalesce(shobj_description(r.oid, 'pg_authid'), '') <> `+core.QuoteLiteral(comment)+`
     OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(`+BoundDatabases("r.oid")+`::jsonb) b WHERE b <> `+core.QuoteLiteral(database)+`) THEN
    RAISE EXCEPTION '`+RefusedPrefix+`role "%" changed in the meantime', who;
  END IF;
`)
}

// LoginMarker is the comment on a login role made for database. A name can be
// used again, so it proves nothing without BindLogin.
func LoginMarker(database, kind string) string {
	return loginMarkerPrefix + database + loginMarkerSep + kind
}

// ParseAppMarker splits an AppMarker. A database name may itself contain the
// separator, a state cannot, so the last separator is the one that counts.
func ParseAppMarker(comment string) (database, state string, ok bool) {
	database, state, ok = parseMarker(comment, appMarkerPrefix, appMarkerSep)
	return database, state, ok && (state == AppCreating || state == AppReady)
}

// ParseLoginMarker splits a LoginMarker.
func ParseLoginMarker(comment string) (database, kind string, ok bool) {
	database, kind, ok = parseMarker(comment, loginMarkerPrefix, loginMarkerSep)
	return database, kind, ok && (kind == LoginApp || kind == LoginReadonly)
}

func parseMarker(comment, prefix, sep string) (database, value string, ok bool) {
	rest, ok := strings.CutPrefix(comment, prefix)
	if !ok {
		return "", "", false
	}
	i := strings.LastIndex(rest, sep)
	if i < 1 {
		return "", "", false
	}
	return rest[:i], rest[i+len(sep):], true
}

// LogGuards keeps the statements after it, up to the end of the transaction, out
// of the server log, also when they fail. Only a superuser may set these.
func LogGuards() []string {
	return []string{
		"SET LOCAL log_statement = 'none';",
		"SET LOCAL log_min_duration_statement = -1;",
		"SET LOCAL log_min_duration_sample = -1;",
		"SET LOCAL log_min_error_statement = 'panic';",
	}
}

// SetLocalRole makes the rest of the transaction run as role. The empty string
// returns to the login role.
func SetLocalRole(role string) string {
	if role == "" {
		return "SET LOCAL ROLE NONE;"
	}
	return fmt.Sprintf("SET LOCAL ROLE %s;", core.QuoteIdent(role))
}

// CommentOnRole sets the comment of a role.
func CommentOnRole(role, comment string) (string, error) {
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return "", err
	}
	return fmt.Sprintf("COMMENT ON ROLE %s IS %s;", core.QuoteIdent(role), core.QuoteLiteral(comment)), nil
}

// CreateAppOwner builds the statements for the owner role of an app database:
// the NOLOGIN role, its marker, and membership for panelAdmin, which as a
// non-superuser needs it to create and later drop the database. They belong in
// one transaction.
func CreateAppOwner(database, owner, panelAdmin string) ([]string, error) {
	if err := core.ValidateIdentifier(database, "database"); err != nil {
		return nil, err
	}
	create, err := CreateRole(owner, "", false)
	if err != nil {
		return nil, err
	}
	member, err := GrantRoleMembership(owner, panelAdmin)
	if err != nil {
		return nil, err
	}
	mark, err := CommentOnRole(owner, AppMarker(database, AppCreating))
	if err != nil {
		return nil, err
	}
	return []string{create, member, mark}, nil
}

// AppAccess names the roles of an app database for AppGrants.
type AppAccess struct {
	Database   string
	Owner      string
	App        string
	Readonly   string
	AppSchemas bool     // the app login may create schemas
	PanelRoles []string // the panel's own logins, which must stay able to connect
}

// AppGrants builds everything the two logins of an app database may do. Only
// the roles named here can connect: PUBLIC loses CONNECT and TEMPORARY, which
// PostgreSQL gives every login on the server by default. Runs as a superuser
// inside the database.
func AppGrants(a AppAccess) ([]string, error) {
	app, err := Grant(NewAppUserAccess, a.App, a.Database, "public")
	if err != nil {
		return nil, err
	}
	// Every schema, now and later. The database is empty, so the catalog does not
	// know yet who will create objects in it: name both roles that can.
	readonly, err := PanelReadAccess(a.Database, a.Readonly, a.App, a.Owner)
	if err != nil {
		return nil, err
	}
	db := core.QuoteIdent(a.Database)
	privileges := "CONNECT, TEMPORARY"
	if a.AppSchemas {
		privileges += ", CREATE"
	}
	stmts := []string{
		fmt.Sprintf("REVOKE CONNECT, TEMPORARY ON DATABASE %s FROM PUBLIC;", db),
		fmt.Sprintf("GRANT %s ON DATABASE %s TO %s;", privileges, db, core.QuoteIdent(a.App)),
	}
	for _, role := range a.PanelRoles {
		if err := core.ValidateCatalogName(role, "role"); err != nil {
			return nil, err
		}
		stmts = append(stmts, fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s;", db, core.QuoteIdent(role)))
	}
	return append(append(stmts, app...), readonly...), nil
}

// EndSessionsWithoutAccess ends the sessions in database whose login may not
// connect to it. PostgreSQL looks at CONNECT only when a session starts: one that
// began while everybody could connect would otherwise stay.
func EndSessionsWithoutAccess(database string) (string, error) {
	stmt := `DO ` + roleGuardTag + `
BEGIN
  PERFORM pg_catalog.set_config('search_path', 'pg_catalog', true);
  PERFORM pg_terminate_backend(a.pid, 5000) FROM pg_stat_activity a
    WHERE a.datname = ` + core.QuoteLiteral(database) + ` AND a.backend_type = 'client backend'
      AND has_database_privilege(a.usesysid, a.datid, 'CONNECT') IS NOT TRUE;
END
` + roleGuardTag + `;`
	if strings.Count(stmt, roleGuardTag) != 2 {
		return "", core.ValidationError("a name contains the reserved sequence %s", roleGuardTag)
	}
	return stmt, nil
}

// SetRoleVerifier builds the statements that give an existing login role a new
// password, as a SCRAM verifier. They run as a superuser, so PostgreSQL refuses
// nothing by itself: the first statement locks the role and raises an error for
// roles whose password is not the panel's to change. Both belong in one
// transaction. A value that is not a verifier is refused, so that plaintext can
// never get here by mistake.
//
// old is what the server stored when the caller looked. If that has changed since,
// nothing is written: a script that is carried out late, after the run that sent
// it was interrupted, must not undo what a later run did. Only a hash of old is
// sent.
func SetRoleVerifier(role, old, verifier string) ([]string, error) {
	if !strings.HasPrefix(verifier, scramPrefix) {
		return nil, core.InternalError("a password must be converted to a SCRAM verifier before it is sent")
	}
	check, err := guard(role, `  IF left(who, 3) = 'pg_' OR `+OwnRole("who", "r.oid")+` THEN
    RAISE EXCEPTION '`+RefusedPrefix+`role "%" belongs to the server', who;
  ELSIF r.rolsuper OR r.rolreplication OR r.rolbypassrls OR NOT r.rolcanlogin THEN
    RAISE EXCEPTION '`+RefusedPrefix+`role "%" is not a plain login role', who;
  ELSIF encode(sha256(convert_to(coalesce(r.rolpassword, ''), 'UTF8')), 'hex') <> '`+fmt.Sprintf("%x", sha256.Sum256([]byte(old)))+`' THEN
    RAISE EXCEPTION '`+RefusedPrefix+`the password of "%" was changed in the meantime', who;
  END IF;
`)
	if err != nil {
		return nil, err
	}
	return []string{
		check,
		fmt.Sprintf("ALTER ROLE %s PASSWORD %s;", core.QuoteIdent(role), core.QuoteLiteral(verifier)),
	}, nil
}

// SetConnectionLimit builds ALTER DATABASE ... CONNECTION LIMIT. -1 removes the
// limit. 0 would lock every app out and is refused.
func SetConnectionLimit(database string, limit int) (string, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return "", err
	}
	if limit != -1 && limit < 1 {
		return "", core.ValidationError("connection limit must be at least 1, or -1 for no limit")
	}
	return fmt.Sprintf("ALTER DATABASE %s CONNECTION LIMIT %d;", core.QuoteIdent(database), limit), nil
}

// SetCreateOnDatabase builds the grant that lets role create schemas in
// database, or takes it away.
func SetCreateOnDatabase(database, role string, on bool) (string, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return "", err
	}
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return "", err
	}
	verb, preposition := "GRANT", "TO"
	if !on {
		verb, preposition = "REVOKE", "FROM"
	}
	return fmt.Sprintf("%s CREATE ON DATABASE %s %s %s;",
		verb, core.QuoteIdent(database), preposition, core.QuoteIdent(role)), nil
}

// CreateExtensionIn is CreateExtension with the target schema named, for
// transactions that do not use the search_path of the database.
func CreateExtensionIn(name, schema string) (string, error) {
	stmt, err := CreateExtension(name)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s SCHEMA %s;", strings.TrimSuffix(stmt, ";"), core.QuoteIdent(schema)), nil
}
