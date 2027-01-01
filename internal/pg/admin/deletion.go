package admin

import (
	"fmt"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// deletionMarkName is a setting of a role that is deleted together with a
// database. The binding of a login disappears with the database, so a deletion
// that was interrupted after that could not tell any more which logins were its
// own. The mark names the server and the object id of the database, so it says
// nothing about another server or a later database with the same name. Only a
// superuser can set it.
const deletionMarkName = "indiepg.delete_with"

// DeletionMark is the value for one database of one server.
func DeletionMark(system string, oid uint32, database string) string {
	return fmt.Sprintf("%s/%d/%s", system, oid, database)
}

// RoleDeletionMark is the SQL for the mark of the role with the object id in
// expression role, or NULL.
func RoleDeletionMark(role string) string {
	return fmt.Sprintf(`(SELECT substr(c, %d) FROM pg_catalog.pg_db_role_setting ds, unnest(ds.setconfig) c
    WHERE ds.setrole = %s AND ds.setdatabase = 0 AND starts_with(c, '%s='))`, len(deletionMarkName)+2, role, deletionMarkName)
}

// UnfinishedDeletion is the SQL for the name of the deleted database that the role
// with the object id in expression role was to go with, or NULL. A name that another
// database has by now does not count: deleting it would mean that one.
func UnfinishedDeletion(role string) string {
	const name = `regexp_replace(m.mark, '^[0-9]+/[0-9]+/', '')`
	return `(SELECT ` + name + ` FROM (SELECT ` + RoleDeletionMark(role) + ` AS mark) m
    WHERE m.mark ~ '^[0-9]+/[0-9]+/' AND split_part(m.mark, '/', 1) = (SELECT system_identifier::text FROM pg_catalog.pg_control_system())
      AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_database d WHERE d.oid::text = split_part(m.mark, '/', 2) OR d.datname = ` + name + `))`
}

// SetDeletionMark notes that role goes with a database.
func SetDeletionMark(role, mark string) (string, error) {
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return "", err
	}
	return fmt.Sprintf("ALTER ROLE %s SET %s = %s;", core.QuoteIdent(role), deletionMarkName, core.QuoteLiteral(mark)), nil
}

// ClearDeletionMark takes the note back.
func ClearDeletionMark(role string) (string, error) {
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return "", err
	}
	return fmt.Sprintf("ALTER ROLE %s RESET %s;", core.QuoteIdent(role), deletionMarkName), nil
}

// ReasonsToKeep is the SQL for a text[] of what a role is or has besides the
// database with the object id in expression database. pg_shdepend covers every
// database of the server.
func ReasonsToKeep(role, database string) string {
	depends := func(types string) string {
		return `EXISTS (SELECT 1 FROM pg_catalog.pg_shdepend k WHERE k.refclassid = 'pg_catalog.pg_authid'::regclass AND k.refobjid = ` + role + `
       AND k.deptype ` + types + ` AND k.dbid <> ` + database + `
       AND NOT (k.dbid = 0 AND k.classid = 'pg_catalog.pg_database'::regclass AND k.objid = ` + database + `))`
	}
	return `array_remove(ARRAY[
     CASE WHEN EXISTS (SELECT 1 FROM pg_catalog.pg_roles k WHERE k.oid = ` + role + `
       AND (k.rolsuper OR k.rolcreaterole OR k.rolcreatedb OR k.rolreplication OR k.rolbypassrls)) THEN 'has a special role attribute' END,
     CASE WHEN ` + depends(`= 'o'`) + ` THEN 'owns something outside this database' END,
     CASE WHEN ` + depends(`<> 'o'`) + ` THEN 'has rights outside this database' END,
     CASE WHEN EXISTS (SELECT 1 FROM pg_catalog.pg_auth_members k WHERE k.member = ` + role + `) THEN 'is a member of another role' END,
     CASE WHEN EXISTS (SELECT 1 FROM pg_catalog.pg_auth_members k JOIN pg_catalog.pg_roles g ON g.oid = k.member
       WHERE k.roleid = ` + role + ` AND NOT g.rolsuper AND NOT ` + OwnRole("g.rolname", "g.oid") + `) THEN 'has other roles as members' END,
     CASE WHEN EXISTS (SELECT 1 FROM pg_catalog.pg_db_role_setting k WHERE k.setrole = ` + role + `
       AND k.setdatabase NOT IN (0, ` + database + `)) THEN 'is set up for another database' END,
     CASE WHEN EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity k WHERE k.usesysid = ` + role + `
       AND k.datid IS DISTINCT FROM ` + database + `) THEN 'is connected to another database' END], NULL)`
}

// DropMarkedRole builds the statements that remove a role once its database is
// gone. The first stops the transaction if the role is not marked for exactly this
// database, if the database still exists, or if the role is used elsewhere by now.
func DropMarkedRole(role, mark string, database uint32) ([]string, error) {
	oid := fmt.Sprintf("%d::oid", database)
	check, err := guard(role, `  IF `+RoleDeletionMark("r.oid")+` IS DISTINCT FROM `+core.QuoteLiteral(mark)+`
     OR EXISTS (SELECT 1 FROM pg_database WHERE oid = `+oid+`) THEN
    RAISE EXCEPTION '`+RefusedPrefix+`role "%" changed in the meantime', who;
  END IF;
  IF cardinality(`+ReasonsToKeep("r.oid", oid)+`) > 0 THEN
    RAISE EXCEPTION '`+RefusedPrefix+`role "%" is in use: it %', who, array_to_string(`+ReasonsToKeep("r.oid", oid)+`, ', ');
  END IF;
`)
	if err != nil {
		return nil, err
	}
	return []string{check, fmt.Sprintf("DROP ROLE %s;", core.QuoteIdent(role))}, nil
}

// ForeignSession is the SQL condition for a session, a row a of
// pg_stat_activity, that a drop of its database would take from somebody: not
// this one, not the panel's own, and not a helper of either Postgres or a query.
var ForeignSession = `a.usesysid IS NOT NULL AND a.leader_pid IS NULL AND a.pid <> pg_catalog.pg_backend_pid() AND NOT ` + OwnRole("a.usename", "a.usesysid")

// DROP DATABASE and ALTER DATABASE ... RENAME take a name, never an id, and look it
// up when they start. A name that was checked before can belong to another database
// by then. Both lock the database first, so a database is renamed to a name nobody
// else uses, that name is checked while the lock is held, and then dropped by it.

const (
	asidePrefix = "indiepg_deleting_"
	// AsidePattern matches the names a database gets right before it is dropped.
	AsidePattern = "^" + asidePrefix + "[0-9a-f]{16}$"

	// asideMarkName is a setting of such a database, with a DeletionMark that says
	// which one it is and what it was called. Only a superuser can set it.
	asideMarkName = "indiepg.deleting"
)

// AsideName is the name for a database that is about to be dropped.
func AsideName(random [8]byte) string { return fmt.Sprintf("%s%x", asidePrefix, random) }

// AsideMark is the SQL for the mark of the database with the object id in
// expression database, or NULL.
func AsideMark(database string) string {
	return fmt.Sprintf(`(SELECT substr(c, %d) FROM pg_catalog.pg_db_role_setting ds, unnest(ds.setconfig) c
    WHERE ds.setdatabase = %s AND ds.setrole = 0 AND starts_with(c, '%s='))`, len(asideMarkName)+2, database, asideMarkName)
}

// isDatabase stops a transaction unless name belongs to the database with this
// object id. checks run before that.
func isDatabase(name string, oid uint32, declare, checks string) (string, error) {
	check := `DO ` + roleGuardTag + declare + `
BEGIN
  PERFORM pg_catalog.set_config('search_path', 'pg_catalog', true);
  IF NOT EXISTS (SELECT 1 FROM pg_database WHERE oid = ` + fmt.Sprint(oid) + ` AND datname = ` + core.QuoteLiteral(name) + `) THEN
    RAISE EXCEPTION '` + RefusedPrefix + `the database changed in the meantime';
  END IF;
` + checks + `END
` + roleGuardTag + `;`
	if strings.Count(check, roleGuardTag) != 2 {
		return "", core.ValidationError("a name contains the reserved sequence %s", roleGuardTag)
	}
	return check, nil
}

func textArray(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = core.QuoteLiteral(name)
	}
	return "ARRAY[" + strings.Join(quoted, ", ") + "]::text[]"
}

// foreignOf and endable are the SQL conditions for a session a of the database: that
// its login is neither indiepg's nor in end, and that it may be ended if there is no
// such session. Without any login in end only indiepg's own are ended.
func foreignOf(oid uint32, end []string) string {
	return fmt.Sprintf("a.datid = %d AND %s AND NOT a.usename = ANY (%s)", oid, ForeignSession, textArray(end))
}

func endable(oid uint32, end []string) string {
	may := fmt.Sprintf("a.datid = %d AND a.pid <> pg_backend_pid()", oid)
	if len(end) == 0 {
		may += " AND " + OwnRole("a.usename", "a.usesysid")
	}
	return may
}

// SetAside builds the statements, for one transaction, that give the database with
// this object id the name aside and the mark mark. They stop if a login that is not
// in end is connected, or if any session is left once the database is locked.
func SetAside(database, confirmTyped string, oid uint32, end []string, aside, mark string) ([]string, error) {
	if err := core.ValidateIdentifier(database, "database"); err != nil {
		return nil, err
	}
	if serr := core.RequireConfirmation("drop database", database, confirmTyped); serr != nil {
		return nil, serr
	}
	before, err := isDatabase(database, oid, `
DECLARE
  others text;`, `  SELECT string_agg(DISTINCT quote_ident(a.usename), ', ') INTO others FROM pg_stat_activity a WHERE `+foreignOf(oid, end)+`;
  IF others IS NOT NULL THEN
    RAISE EXCEPTION '`+RefusedPrefix+`there are new connections, from %', others;
  END IF;
  PERFORM pg_terminate_backend(a.pid, 5000) FROM pg_stat_activity a WHERE `+endable(oid, end)+`;
`)
	if err != nil {
		return nil, err
	}
	after, err := isDatabase(aside, oid, "", "")
	return []string{before,
		fmt.Sprintf("ALTER DATABASE %s RENAME TO %s;", core.QuoteIdent(database), core.QuoteIdent(aside)),
		after,
		fmt.Sprintf("ALTER DATABASE %s SET %s = %s;", core.QuoteIdent(aside), asideMarkName, core.QuoteLiteral(mark))}, err
}

// EndSessions is the SQL that ends the sessions SetAside waits for: those that came
// between its look and its lock. It does nothing unless a session named run holds
// that lock, which keeps new ones out, and nothing if a session has to stay.
func EndSessions(oid uint32, end []string, run string) string {
	return `SELECT count(pg_terminate_backend(a.pid)) FROM pg_stat_activity a WHERE ` + endable(oid, end) + `
  AND EXISTS (SELECT 1 FROM pg_locks l JOIN pg_stat_activity r ON r.pid = l.pid
    WHERE l.locktype = 'object' AND l.classid = 'pg_database'::regclass AND l.objid = ` + fmt.Sprint(oid) + ` AND l.objsubid = 0
      AND l.mode = 'AccessExclusiveLock' AND l.granted AND r.usename = 'postgres' AND r.application_name = ` + core.QuoteLiteral(run) + `)
  AND NOT EXISTS (SELECT 1 FROM pg_stat_activity a WHERE ` + foreignOf(oid, end) + `)`
}

// DropAside drops a database that was set aside. Nobody can have connected to it by
// its old name since.
func DropAside(aside string) string { return "DROP DATABASE " + core.QuoteIdent(aside) + ";" }

// PutBack builds the statements, for one transaction, that give a database that was
// set aside its name back.
func PutBack(aside, database string, oid uint32) ([]string, error) {
	before, err := isDatabase(aside, oid, "", `  IF EXISTS (SELECT 1 FROM pg_database WHERE datname = `+core.QuoteLiteral(database)+`) THEN
    RAISE EXCEPTION '`+RefusedPrefix+`another database has its name';
  END IF;
`)
	if err != nil {
		return nil, err
	}
	after, err := isDatabase(database, oid, "", "")
	return []string{before,
		fmt.Sprintf("ALTER DATABASE %s RENAME TO %s;", core.QuoteIdent(aside), core.QuoteIdent(database)),
		after,
		fmt.Sprintf("ALTER DATABASE %s RESET %s;", core.QuoteIdent(database), asideMarkName)}, err
}
