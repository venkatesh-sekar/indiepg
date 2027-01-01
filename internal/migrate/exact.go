package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// ClusterID implements Engine. A server that was restored to an earlier point gives the
// same IDs again to other objects, but it is on another timeline then.
func (e *engine) ClusterID(ctx context.Context, conn ConnInfo) (string, error) {
	return e.psqlScalar(ctx, conn, "postgres",
		"SELECT s.system_identifier || '/' || c.timeline_id FROM pg_control_system() s, pg_control_checkpoint() c")
}

// openToLogins tells whether anybody but the panel, a superuser and the temporary logins
// of an import may connect to the database d.
var openToLogins = `EXISTS (SELECT 1 FROM aclexplode(coalesce(d.datacl, acldefault('d', d.datdba))) a LEFT JOIN pg_roles r ON r.oid = a.grantee
 WHERE a.privilege_type = 'CONNECT' AND (a.grantee = 0 OR NOT r.rolsuper AND NOT ` + admin.OwnRole("r.rolname", "r.oid") + `))`

// databaseWhere looks one database up. The answer is one JSON object, so the name never
// has to be parsed back out of psql output.
func (e *engine) databaseWhere(ctx context.Context, conn ConnInfo, where string) (string, DBIdentity, error) {
	out, err := e.psqlScalar(ctx, conn, "postgres",
		"SELECT json_build_object('name', datname, 'oid', oid::bigint, 'valid', datconnlimit <> -2, 'closed', NOT datallowconn, 'open', "+openToLogins+
			") FROM pg_catalog.pg_database d WHERE "+where)
	if err != nil || out == "" {
		return "", DBIdentity{}, err
	}
	var row struct {
		Name                string
		OID                 uint32
		Valid, Closed, Open bool
	}
	if err := json.Unmarshal([]byte(out), &row); err != nil || row.OID == 0 {
		return "", DBIdentity{}, core.InternalError("malformed identity of a database (%s)", where).Wrap(err)
	}
	return row.Name, DBIdentity{Exists: true, OID: row.OID, Valid: row.Valid, Closed: row.Closed, Open: row.Open}, nil
}

// DatabaseByOID implements Engine.
func (e *engine) DatabaseByOID(ctx context.Context, conn ConnInfo, oid uint32) (string, DBIdentity, error) {
	return e.databaseWhere(ctx, conn, "oid = "+strconv.FormatUint(uint64(oid), 10))
}

// CloseDatabase implements Engine.
func (e *engine) CloseDatabase(ctx context.Context, conn ConnInfo, name string) error {
	owner, err := e.DatabaseOwner(ctx, conn, name)
	if err != nil {
		return err
	}
	db := core.QuoteIdent(name)
	return e.runScript(ctx, conn, "postgres", []string{
		"REVOKE CONNECT, TEMPORARY ON DATABASE " + db + " FROM PUBLIC",
		"REVOKE CONNECT ON DATABASE " + db + " FROM " + core.QuoteIdent(owner),
		"ALTER DATABASE " + db + " ALLOW_CONNECTIONS true",
	}, true)
}

// shutAtFirst is the option of CREATE DATABASE for one that an import makes: nobody gets
// in before CloseDatabase has taken the rights that every new database gives.
func shutAtFirst(name string) string {
	if importDBRE.MatchString(name) {
		return " ALLOW_CONNECTIONS false"
	}
	return ""
}

// OpenDatabase implements Engine.
func (e *engine) OpenDatabase(ctx context.Context, conn ConnInfo, name string, access []string) error {
	owner, err := e.DatabaseOwner(ctx, conn, name)
	if err != nil {
		return err
	}
	if access == nil {
		access = openToAll(name, owner)
	}
	if len(access) == 0 {
		return nil
	}
	return e.runScript(ctx, conn, "postgres", access, true)
}

// openToAll gives back what CloseDatabase took: what every new database has.
func openToAll(name, owner string) []string {
	db := core.QuoteIdent(name)
	return []string{
		"GRANT CONNECT, TEMPORARY ON DATABASE " + db + " TO PUBLIC",
		"GRANT CONNECT ON DATABASE " + db + " TO " + core.QuoteIdent(owner),
	}
}

// RenameExact implements Engine. The name is checked against the ID in the transaction
// that changes it, so it never hits a database that somebody else gave the name to.
func (e *engine) RenameExact(ctx context.Context, conn ConnInfo, from, to string, oid uint32) error {
	if oid == 0 { // without an ID, rename would go by the name alone
		return core.InternalError("the ID of database %s is not known, so it was not renamed", core.QuoteIdent(from))
	}
	return e.rename(ctx, conn, from, to, oid, true)
}

// RenameShut implements Engine.
func (e *engine) RenameShut(ctx context.Context, conn ConnInfo, from, to string, oid uint32) error {
	if oid == 0 {
		return core.InternalError("the ID of database %s is not known, so it was not renamed", core.QuoteIdent(from))
	}
	return e.rename(ctx, conn, from, to, oid, false)
}

// DropExact implements Engine. DROP DATABASE knows only names and can't be part of a
// transaction. So the database gets a random name first, which RenameExact proves to be
// this one.
func (e *engine) DropExact(ctx context.Context, conn ConnInfo, name string, oid uint32) error {
	_, id, err := e.databaseWhere(ctx, conn, "datname = "+core.QuoteLiteral(name))
	if err != nil {
		return err
	}
	if !id.Exists {
		return nil
	}
	if oid == 0 || id.OID != oid {
		return core.ConflictError("database %s is not the one this import created; it was left as it is", core.QuoteIdent(name))
	}
	if id.Valid { // else a DROP DATABASE was interrupted, and it can't be renamed
		token, err := newToken()
		if err != nil {
			return err
		}
		if err := e.rename(ctx, conn, name, importDBPrefix+token, oid, false); err != nil {
			return err
		}
		name = importDBPrefix + token
	}
	return e.DropDatabase(ctx, conn, name)
}

// checkedRename renames a database if it has the given ID, or changes nothing.
func checkedRename(from, to string, oid uint32) []string {
	return []string{
		"ALTER DATABASE " + core.QuoteIdent(from) + " RENAME TO " + core.QuoteIdent(to),
		fmt.Sprintf("DO $r$ BEGIN IF (SELECT oid FROM pg_database WHERE datname = %s) <> %d THEN RAISE EXCEPTION 'this is another database'; END IF; END $r$",
			core.QuoteLiteral(to), oid),
	}
}
