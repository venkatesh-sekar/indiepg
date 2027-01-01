package admin

import (
	"regexp"
	"strings"
)

// What is indiepg's own is told by exact names, and for the temporary login of an
// import by the comment that it carries as well. That a name starts with
// "indiepg" says nothing: an app may have such a login or database too.
const (
	// TempRolePattern and TempRoleComment tell the login of a running import,
	// TempDatabasePattern the scratch and set-aside databases. They mirror package
	// migrate, and a test there compares them. The third name that an import gives,
	// "indiepg_import_" and 16 digits, is not here: such a database is indiepg's only if
	// it is on the list of what imports made (migrate.Temporary).
	TempRolePattern     = `^indiepg_restore_[0-9a-f]{16}$`
	TempRoleComment     = "temporary, made by indiepg for an import; "
	TempDatabasePattern = `^indiepg_(check|replaced)_[0-9a-f]{16}$`

	panelLogins = `'indiepg_admin', 'indiepg_readonly'` // pg.AdminRole, pg.ReadOnlyRole
)

// KeptForImport says how a database goes that an import made or set aside.
const KeptForImport = "indiepg puts it back or removes it when the import ends, or soon after if the import was interrupted; " +
	"what stays is listed on the Migrate page under \"Left over from stopped imports\" and can be deleted there. " +
	"If it is not listed and you have looked at what is in it, drop it as a Postgres superuser"

var (
	tempRoleRE     = regexp.MustCompile(TempRolePattern)
	tempDatabaseRE = regexp.MustCompile(TempDatabasePattern)
	asideRE        = regexp.MustCompile(AsidePattern)
)

// OwnRole is the SQL condition that the role with this name and object id, both
// expressions, is one of indiepg's own.
func OwnRole(name, oid string) string {
	return `(` + name + ` IN (` + panelLogins + `) OR (` + name + ` ~ '` + TempRolePattern + `'
     AND coalesce(pg_catalog.starts_with(pg_catalog.shobj_description(` + oid + `, 'pg_authid'), '` + TempRoleComment + `'), false)))`
}

// ReservedRole reports whether an existing role with this name belongs to
// Postgres, which gives nobody else a name with "pg_", or to indiepg.
func ReservedRole(name string) bool {
	return name == "postgres" || strings.HasPrefix(name, "pg_") ||
		name == "indiepg_admin" || name == "indiepg_readonly" || tempRoleRE.MatchString(name)
}

// ReservedDatabase is the same for a database. Postgres reserves no names there.
func ReservedDatabase(name string) bool {
	return name == "postgres" || name == "template0" || name == "template1" || tempDatabaseRE.MatchString(name)
}

// TemporaryDatabase reports whether a database with this name is one that indiepg
// made or renamed for the time of an import or a deletion.
func TemporaryDatabase(name string) bool {
	return tempDatabaseRE.MatchString(name) || asideRE.MatchString(name)
}
