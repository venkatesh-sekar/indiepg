package admin

import (
	"fmt"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// reassignTag is the dollar-quote tag that delimits the ReassignObjects DO body.
const reassignTag = "$indiepg_reassign$"

// reassignObjectsQuery lists, as a JSON array of ready-to-run statements, every
// user object in the current database owned by the role %[1]s (a SQL expression:
// current_user or a quoted literal), handing it to the owner literal %[2]s. It
// runs as a superuser inside a database whose contents came from elsewhere, so
// callers pin search_path to pg_catalog first (a same-named function or operator
// in a user schema can never shadow a builtin), and every name reaches the
// statements through format(%I) — quoted by the server.
//
// Covered: non-system schemas; tables, partitioned tables, views, materialized
// views and foreign tables; sequences not owned by a column (ALTER TABLE hands
// owned sequences over with their table); functions, procedures and aggregates;
// standalone composite types, domains, enums and ranges; large objects. Objects
// that belong to an extension (pg_depend deptype 'e') keep their owner — they
// are managed by the extension, not the app — and so does everything in a
// system schema (information_schema, pg_*). Only objects owned by the named
// role move: anything owned by another role is never touched. Statements are
// ordered schemas, relations, sequences, routines, types, large objects.
const reassignObjectsQuery = `WITH me AS (SELECT oid FROM pg_roles WHERE rolname = %[1]s),
ext AS (SELECT classid, objid FROM pg_depend WHERE deptype = 'e'),
stmts(ord, stmt) AS (
  SELECT 1, format('ALTER SCHEMA %%I OWNER TO %%I', n.nspname, %[2]s)
    FROM pg_namespace n, me
   WHERE n.nspowner = me.oid AND n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_'
     AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_namespace'::regclass AND ext.objid = n.oid)
  UNION ALL
  SELECT 2, format('ALTER %%s %%I.%%I OWNER TO %%I',
           CASE c.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW'
                          WHEN 'f' THEN 'FOREIGN TABLE' ELSE 'TABLE' END,
           n.nspname, c.relname, %[2]s)
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace, me
   WHERE c.relowner = me.oid AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
     AND n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_'
     AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_class'::regclass AND ext.objid = c.oid)
  UNION ALL
  SELECT 3, format('ALTER SEQUENCE %%I.%%I OWNER TO %%I', n.nspname, c.relname, %[2]s)
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace, me
   WHERE c.relowner = me.oid AND c.relkind = 'S'
     AND n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_'
     AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_class'::regclass AND ext.objid = c.oid)
     AND NOT EXISTS (SELECT 1 FROM pg_depend d
                      WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid
                        AND d.refclassid = 'pg_class'::regclass AND d.deptype IN ('a', 'i'))
  UNION ALL
  SELECT 4, format('ALTER ROUTINE %%s OWNER TO %%I', p.oid::regprocedure, %[2]s)
    FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace, me
   WHERE p.proowner = me.oid
     AND n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_'
     AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_proc'::regclass AND ext.objid = p.oid)
  UNION ALL
  SELECT 5, format('ALTER TYPE %%s OWNER TO %%I', t.oid::regtype, %[2]s)
    FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
         LEFT JOIN pg_class c ON c.oid = t.typrelid, me
   WHERE t.typowner = me.oid AND t.typtype IN ('c', 'd', 'e', 'r')
     AND (t.typtype <> 'c' OR c.relkind = 'c')
     AND n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_'
     AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_type'::regclass AND ext.objid = t.oid)
  UNION ALL
  SELECT 6, format('ALTER LARGE OBJECT %%s OWNER TO %%I', l.oid, %[2]s)
    FROM pg_largeobject_metadata l, me
   WHERE l.lomowner = me.oid
)
SELECT coalesce(json_agg(stmt ORDER BY ord), '[]'::json) FROM stmts`

// ReassignObjectsQuery builds the catalog query (see reassignObjectsQuery)
// returning, as one JSON array, the ALTER ... OWNER TO statements that hand
// every user object owned by from to the role to. An empty from means the
// connecting role (current_user). The caller must pin search_path to pg_catalog
// before running it, and run the statements it returns in one transaction.
func ReassignObjectsQuery(from, to string) (string, error) {
	fromExpr := "current_user"
	if from != "" {
		if err := core.ValidateCatalogName(from, "role"); err != nil {
			return "", err
		}
		fromExpr = core.QuoteLiteral(from)
	}
	if err := core.ValidateCatalogName(to, "role"); err != nil {
		return "", err
	}
	if from != "" && from == to {
		return "", core.ValidationError("objects are already owned by %q", to)
	}
	return fmt.Sprintf(reassignObjectsQuery, fromExpr, core.QuoteLiteral(to)), nil
}

// ReassignObjects builds a DO block that hands every user object owned by from
// to the role to, in the current database, without leaving the caller's
// transaction (so it commits or rolls back together with whatever else the
// caller runs, e.g. ALTER DATABASE ... OWNER TO). It pins search_path to
// pg_catalog for the rest of the transaction (set_config is_local) before
// reading the catalog. Same coverage and exclusions as ReassignObjectsQuery.
func ReassignObjects(from, to string) (string, error) {
	if from == "" {
		return "", core.ValidationError("reassigning objects needs an explicit source role")
	}
	for _, name := range []string{from, to} {
		if strings.Contains(name, reassignTag) {
			return "", core.ValidationError("name %q contains the reserved sequence %s", name, reassignTag)
		}
	}
	query, err := ReassignObjectsQuery(from, to)
	if err != nil {
		return "", err
	}
	return `DO ` + reassignTag + `
DECLARE
  s text;
BEGIN
  PERFORM pg_catalog.set_config('search_path', 'pg_catalog', true);
  FOR s IN SELECT json_array_elements_text((` + query + `)) LOOP
    EXECUTE s;
  END LOOP;
END
` + reassignTag + `;`, nil
}
