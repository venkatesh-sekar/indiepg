package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// Who may use the objects of an imported database. A single database comes without
// the grants of its source, whose roles mean nothing here. Its objects belong to the
// owner of the database, and are open to
//   - whom the owner's default privileges name, as for any object the owner makes;
//   - the login the panel made for the app of this database;
//   - when a database is replaced, whoever had a right on the object of the same name,
//     and nobody else: what was taken back from an object stays taken back.
//
// Nobody else gets anything, whatever the default privileges of other roles say. A
// whole server brings its own grants, and gets none from here.

// currentOwner is true for the owner of the database, as a row r of pg_roles.
const currentOwner = `r.oid = (SELECT datdba FROM pg_database WHERE datname = current_database())`

// clearDefaults selects the statements that take back the default privileges of the
// roles matching where.
func clearDefaults(where string) string {
	return `SELECT json_agg(DISTINCT stmt) FROM (
  SELECT f.start || ' REVOKE ALL ON ' || f.kind || ' FROM ' || CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(a.grantee)) END AS stmt
  FROM (` + defaultsOf + `) f, aclexplode(f.acl) a WHERE (` + where + `) AND a.grantee <> f.oid
  UNION ALL
  SELECT f.start || ' GRANT ALL ON ' || f.kind || ' TO ' || g FROM (` + defaultsOf + `) f, LATERAL (
    SELECT quote_ident(f.rolname) UNION ALL SELECT 'PUBLIC' WHERE f.kind IN ('FUNCTIONS', 'TYPES')) x(g) WHERE (` + where + `) AND f.nsp = 0) s`
}

const defaultsOf = `SELECT r.oid, r.rolname, k.kind, d.defaclnamespace AS nsp, d.defaclacl AS acl, 'ALTER DEFAULT PRIVILEGES FOR ROLE ' || quote_ident(r.rolname) ||
    CASE WHEN d.defaclnamespace <> 0 THEN ' IN SCHEMA ' || quote_ident(n.nspname) ELSE '' END AS start
  FROM pg_default_acl d JOIN pg_roles r ON r.oid = d.defaclrole LEFT JOIN pg_namespace n ON n.oid = d.defaclnamespace
    JOIN (VALUES ('r', 'TABLES'), ('S', 'SEQUENCES'), ('f', 'FUNCTIONS'), ('T', 'TYPES'), ('n', 'SCHEMAS')) k(type, kind) ON k.type = d.defaclobjtype::text`

// closedFunctions makes the role that restores create functions nobody else can call.
// A function may have been closed on the source, which the dump only says at its end.
func closedFunctions(role string) string {
	return "ALTER DEFAULT PRIVILEGES FOR ROLE " + role + " REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC"
}

// openFunctions opens the functions of role to everyone, as PostgreSQL does by itself.
// When the owner of the database closes its new functions, they stay closed, unless it's
// a whole server that is imported. closeObjects follows in the same transaction.
func openFunctions(role string, cluster bool) string {
	return "DO " + core.QuoteLiteral(`
DECLARE f text;
BEGIN
  IF `+fmt.Sprint(cluster)+` OR NOT EXISTS (SELECT 1 FROM pg_default_acl d JOIN pg_roles r ON r.oid = d.defaclrole WHERE `+currentOwner+` AND d.defaclobjtype = 'f'
      AND d.defaclnamespace = 0 AND NOT EXISTS (SELECT 1 FROM aclexplode(d.defaclacl) a WHERE a.grantee = 0)) THEN
    FOR f IN SELECT oid::regprocedure FROM pg_proc WHERE proowner = `+core.QuoteLiteral(role)+`::regrole LOOP
      EXECUTE format('GRANT EXECUTE ON ROUTINE %s TO PUBLIC', f);
    END LOOP;
  END IF;
END`)
}

// openExtensions opens the functions of extensions as the extension itself does. While
// the superuser restores a dump, what it makes gets the default privileges of the owner.
const openExtensions = `DO $$
DECLARE s text;
BEGIN
  FOR s IN SELECT format('GRANT EXECUTE ON ROUTINE %s TO PUBLIC', p.oid::regprocedure) FROM pg_proc p JOIN pg_depend d ON d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e'
    WHERE p.proacl IS NOT NULL AND NOT EXISTS (SELECT 1 FROM aclexplode(p.proacl) a WHERE a.grantee = 0)
      AND NOT EXISTS (SELECT 1 FROM pg_init_privs i WHERE i.classoid = d.classid AND i.objoid = p.oid) LOOP
    EXECUTE s;
  END LOOP;
END $$`

// openAgain opens the functions and types that everyone could use in the database before.
// The owner's default privileges close them when they are for new ones only.
func (e *engine) openAgain(ctx context.Context, conn ConnInfo, before string) (string, error) {
	var open []string
	if before != "" {
		var err error
		if open, err = e.jsonList(ctx, conn, before, `SELECT json_agg(kind || name) FROM (
  SELECT 'ROUTINE ' AS kind, p.oid::regprocedure::text AS name, coalesce(p.proacl, acldefault('f', p.proowner)) AS acl FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
   WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
  UNION ALL SELECT 'TYPE ', t.oid::regtype::text, coalesce(t.typacl, acldefault('T', t.typowner)) FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace LEFT JOIN pg_class c ON c.oid = t.typrelid
   WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' AND (t.typtype IN ('b', 'd', 'e', 'r') OR c.relkind = 'c') AND t.typelem = 0
) o WHERE EXISTS (SELECT 1 FROM aclexplode(acl) a WHERE a.grantee = 0)`); err != nil {
			return "", err
		}
	}
	if open == nil { // nothing was open: an empty list, not null
		open = []string{}
	}
	list, err := json.Marshal(open)
	if err != nil {
		return "", core.InternalError("malformed list of functions").Wrap(err)
	}
	return "DO " + core.QuoteLiteral(`
DECLARE o text;
BEGIN
  FOR o IN SELECT jsonb_array_elements_text(`+core.QuoteLiteral(string(list))+`) LOOP
    IF starts_with(o, 'ROUTINE ') AND to_regprocedure(substr(o, 9)) IS NOT NULL OR starts_with(o, 'TYPE ') AND to_regtype(substr(o, 6)) IS NOT NULL THEN
      EXECUTE 'GRANT ALL ON ' || o || ' TO PUBLIC';
    END IF;
  END LOOP;
END`), nil
}

// closeObjects runs the statements of a dump that close a function or type to everyone.
// One that is not here belongs to an extension, which has another version here.
func closeObjects(closed []string) string {
	body := "\nBEGIN"
	for _, s := range closed {
		body += `
  BEGIN
    EXECUTE ` + core.QuoteLiteral(s) + `;
  EXCEPTION WHEN undefined_function OR undefined_object THEN NULL;
  END;`
	}
	return "DO " + core.QuoteLiteral(body+"\n  NULL;\nEND")
}

// closedToAll is the object of a REVOKE ... ON object FROM PUBLIC.
func closedToAll(toks []globalsToken) string {
	n := len(toks)
	if n < 6 || !isKeyword(toks, 0, "revoke") || !isKeyword(toks, n-2, "from") || !isKeyword(toks, n-1, "public") {
		return ""
	}
	for i := range toks {
		if isKeyword(toks, i, "on") {
			return renderTokens(toks[i+1 : n-2])
		}
	}
	return ""
}

// closesObject is true for a statement of a dump that takes back what PostgreSQL gives
// everyone on a new function or type.
func closesObject(toks []globalsToken) bool {
	n := len(toks)
	if n < 6 || !isKeyword(toks, 0, "revoke") || !isKeyword(toks, n-2, "from") || !isKeyword(toks, n-1, "public") {
		return false
	}
	for i := range toks {
		if isKeyword(toks, i, "on") {
			for _, kind := range []string{"function", "procedure", "type", "domain"} {
				if isKeyword(toks, i+1, kind) {
					return true
				}
			}
			return false
		}
	}
	return false
}

// appLoginGrants selects the statements that open the imported tables to the login the
// panel made for the app of the database. That name counts as long as the login is tied
// to this very database; one left from an earlier database is not.
// The relations in held were there before the import, so they stay as they are.
func appLoginGrants(name string, held []string) string {
	grants := `VALUES ('SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public'), ('USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA public')`
	if len(held) > 0 {
		grants = `SELECT CASE relkind WHEN 'S' THEN 'USAGE, SELECT, UPDATE ON SEQUENCE ' ELSE 'SELECT, INSERT, UPDATE, DELETE ON ' END || format('public.%I', relname)
  FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p', 'f', 'v', 'm', 'S')
   AND oid NOT IN (` + strings.Join(held, ", ") + `)`
	}
	return `SELECT json_agg('GRANT ' || p.privileges || ' TO ' || quote_ident(r.rolname))
 FROM pg_roles r, (` + grants + `) p(privileges)
 WHERE shobj_description(r.oid, 'pg_authid') = ` + core.QuoteLiteral(admin.LoginMarker(name, admin.LoginApp)) + `
  AND ` + admin.BoundDatabases("r.oid") + `::jsonb ? current_database()`
}

// formerAccess lists who had which right on what in a database that is replaced, also on
// what came with PostgreSQL, if somebody changed the rights there. The
// owner of a table could give itself any right on it, but the new table belongs to the
// owner of the database, so the former one gets what it needs to work with the data.
const formerAccess = `WITH every AS (
  SELECT '' AS col, CASE WHEN c.relkind IN ('r', 'p', 'f') THEN 'TABLE' WHEN c.relkind IN ('v', 'm') THEN 'VIEW' ELSE 'SEQUENCE' END AS kind,
    n.nspname, c.relname::text AS name, c.relowner AS owner, c.relacl AS acl,
    (SELECT initprivs FROM pg_init_privs WHERE classoid = c.tableoid AND objoid = c.oid AND objsubid = 0) AS init
   FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p', 'f', 'v', 'm', 'S')
  UNION ALL SELECT quote_ident(a.attname), 'COLUMN', n.nspname, c.relname, c.relowner, a.attacl, (SELECT initprivs FROM pg_init_privs WHERE classoid = c.tableoid AND objoid = c.oid AND objsubid = a.attnum) FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
    JOIN pg_namespace n ON n.oid = c.relnamespace WHERE a.attacl IS NOT NULL AND NOT a.attisdropped
  UNION ALL SELECT '', 'SCHEMA', nspname, '', nspowner, nspacl, NULL FROM pg_namespace WHERE nspname !~ '^pg_' AND nspname <> 'information_schema'
  UNION ALL SELECT '', 'ROUTINE', n.nspname, p.oid::regprocedure::text, p.proowner, p.proacl,
    (SELECT initprivs FROM pg_init_privs WHERE classoid = p.tableoid AND objoid = p.oid) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
   WHERE p.proacl IS NOT NULL OR NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
  UNION ALL SELECT '', 'TYPE', n.nspname, t.oid::regtype::text, t.typowner, t.typacl, NULL FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace LEFT JOIN pg_class c ON c.oid = t.typrelid
   WHERE (t.typtype IN ('b', 'd', 'e', 'r') OR c.relkind = 'c') AND NOT EXISTS (SELECT 1 FROM pg_type e WHERE e.typarray = t.oid)
    AND (t.typacl IS NOT NULL OR NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e'))
  UNION ALL SELECT '', 'LANGUAGE', '', quote_ident(lanname), lanowner, lanacl, NULL FROM pg_language WHERE lanpltrusted
), held AS (
  SELECT * FROM every WHERE nspname !~ '^pg_' AND nspname <> 'information_schema' OR nspname IN ('pg_catalog', 'information_schema') AND acl IS DISTINCT FROM init
), rights AS (
  SELECT col, kind, nspname, name, a.grantee, a.privilege_type AS privilege, a.is_grantable AS option FROM held, aclexplode(acl) a
   WHERE a.grantee <> owner AND (a.grantee <> 0 OR kind NOT IN ('ROUTINE', 'TYPE', 'LANGUAGE'))
  UNION ALL SELECT col, kind, nspname, name, owner, p, false FROM held, unnest(CASE kind WHEN 'TABLE' THEN ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE']
    WHEN 'VIEW' THEN ARRAY['SELECT'] WHEN 'SEQUENCE' THEN ARRAY['USAGE', 'SELECT', 'UPDATE'] WHEN 'SCHEMA' THEN ARRAY['USAGE', 'CREATE'] WHEN 'ROUTINE' THEN ARRAY['EXECUTE'] WHEN 'TYPE' THEN ARRAY['USAGE'] END) p
  UNION ALL SELECT col, kind, nspname, name, 0, 'RESET', false FROM held WHERE kind <> 'COLUMN'
  UNION ALL SELECT col, kind, nspname, name, 0, '', false FROM held WHERE kind IN ('ROUTINE', 'TYPE', 'LANGUAGE') AND acl IS NOT NULL
   AND NOT EXISTS (SELECT 1 FROM aclexplode(acl) a WHERE a.grantee = 0)
) SELECT json_agg(json_build_object('col', col, 'kind', kind, 'nsp', nspname, 'name', name, 'grantee', r.rolname, 'privilege', privilege, 'option', option))
 FROM rights LEFT JOIN pg_roles r ON r.oid = grantee
 WHERE (grantee = 0 OR NOT (r.rolsuper OR r.rolname = 'pg_database_owner' OR ` + currentOwner + `
  AND kind <> 'LANGUAGE' AND nspname NOT IN ('pg_catalog', 'information_schema')))`

// giveFormerAccess gives those rights on the objects of the same name and kind, after
// taking back what the owner's default privileges gave there. A
// function or type that was closed is closed first, and one that the source closed isn't
// opened to everyone again. It commits as it goes, see handOverSQL.
func giveFormerAccess(rights string) string {
	return "DO " + core.QuoteLiteral(`
DECLARE s text; n int := 0; rights jsonb := `+core.QuoteLiteral(rights)+`;
BEGIN
  PERFORM pg_catalog.set_config('search_path', 'pg_catalog, pg_temp', false);
  FOR s IN SELECT DISTINCT format('REVOKE ALL ON %s %s FROM %s', o.kind, o.name, CASE WHEN x.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(r.rolname) END)
    FROM (SELECT * FROM jsonb_to_recordset(rights) a(kind text, nsp text, name text, privilege text) WHERE privilege = 'RESET') a, LATERAL (
      SELECT CASE a.kind WHEN 'VIEW' THEN 'TABLE' ELSE a.kind END, format('%I.%I', a.nsp, a.name), c.relacl, c.relowner FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
       WHERE n.nspname = a.nsp AND c.relname = a.name AND c.relkind::text = ANY (CASE a.kind WHEN 'TABLE' THEN ARRAY['r', 'p', 'f'] WHEN 'VIEW' THEN ARRAY['v', 'm'] WHEN 'SEQUENCE' THEN ARRAY['S'] END)
      UNION ALL SELECT a.kind, quote_ident(nspname), nspacl, nspowner FROM pg_namespace WHERE a.kind = 'SCHEMA' AND nspname = a.nsp
      UNION ALL SELECT a.kind, a.name, proacl, proowner FROM pg_proc WHERE a.kind = 'ROUTINE' AND oid = to_regprocedure(CASE a.kind WHEN 'ROUTINE' THEN a.name END)
      UNION ALL SELECT a.kind, a.name, typacl, typowner FROM pg_type WHERE a.kind = 'TYPE' AND oid = to_regtype(CASE a.kind WHEN 'TYPE' THEN a.name END)
      UNION ALL SELECT a.kind, a.name, lanacl, lanowner FROM pg_language WHERE a.kind = 'LANGUAGE' AND quote_ident(lanname) = a.name
    ) o(kind, name, acl, owner), aclexplode(o.acl) x LEFT JOIN pg_roles r ON r.oid = x.grantee
    WHERE x.grantee <> o.owner AND CASE WHEN x.grantee = 0 THEN a.kind NOT IN ('ROUTINE', 'TYPE', 'LANGUAGE') ELSE NOT (r.rolsuper OR r.rolname = 'pg_database_owner') END LOOP
    EXECUTE s;
    n := n + 1;
    IF n % 200 = 0 THEN COMMIT; END IF;
  END LOOP;
  FOR s IN SELECT CASE WHEN a.privilege = '' THEN format('REVOKE ALL ON %s %s FROM PUBLIC', a.kind, a.name)
      ELSE format('GRANT %s ON %s %s TO %s', a.privilege || CASE WHEN a.col <> '' THEN ' (' || a.col || ')' ELSE '' END, CASE WHEN a.kind IN ('VIEW', 'COLUMN') THEN 'TABLE' ELSE a.kind END,
        CASE WHEN a.kind = 'SCHEMA' THEN quote_ident(a.nsp) WHEN a.kind IN ('ROUTINE', 'TYPE', 'LANGUAGE') THEN a.name ELSE format('%I.%I', a.nsp, a.name) END,
        CASE WHEN a.grantee IS NULL THEN 'PUBLIC' ELSE quote_ident(a.grantee) END || CASE WHEN a.option THEN ' WITH GRANT OPTION' ELSE '' END) END
    FROM jsonb_to_recordset(rights) a(col text, kind text, nsp text, name text, grantee text, privilege text, option bool)
    WHERE a.privilege <> 'RESET' AND CASE a.kind WHEN 'SCHEMA' THEN EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = a.nsp) WHEN 'ROUTINE' THEN to_regprocedure(a.name) IS NOT NULL WHEN 'TYPE' THEN to_regtype(a.name) IS NOT NULL
      WHEN 'LANGUAGE' THEN EXISTS (SELECT 1 FROM pg_language WHERE quote_ident(lanname) = a.name)
      WHEN 'COLUMN' THEN EXISTS (SELECT 1 FROM pg_attribute t JOIN pg_class c ON c.oid = t.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = a.nsp AND c.relname = a.name AND quote_ident(t.attname) = a.col AND t.attnum > 0 AND c.relkind IN ('r', 'p', 'f', 'v', 'm'))
      ELSE EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = a.nsp AND c.relname = a.name
        AND c.relkind::text = ANY (CASE a.kind WHEN 'TABLE' THEN ARRAY['r', 'p', 'f'] WHEN 'VIEW' THEN ARRAY['v', 'm'] ELSE ARRAY['S'] END)) END
    ORDER BY a.privilege <> '' LOOP
    EXECUTE s;
    n := n + 1;
    IF n % 200 = 0 THEN COMMIT; END IF;
  END LOOP;
END`)
}

// access is who may use the tables of a database, next to its owner.
type access struct {
	Owner   string
	Tables  int
	Closed  int // functions that not everyone can call
	Grants  []accessGrant
	Without []string // may create tables next to the imported ones, but use none of them
}

type accessGrant struct {
	Role          string // empty: everyone
	Reads, Writes int
}

// Access implements Engine.
func (e *engine) Access(ctx context.Context, conn ConnInfo, database string) (access, error) {
	var a access
	out, err := e.psqlScalar(ctx, conn, database, `WITH t AS (
  SELECT c.oid, c.relowner, c.relacl FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f') AND NOT c.relispartition AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
    AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
), g AS (
  SELECT a.grantee, count(DISTINCT t.oid) FILTER (WHERE a.privilege_type = 'SELECT') AS reads,
    count(DISTINCT t.oid) FILTER (WHERE a.privilege_type IN ('INSERT', 'UPDATE', 'DELETE', 'TRUNCATE')) AS writes
   FROM t, aclexplode(t.relacl) a LEFT JOIN pg_roles r ON r.oid = a.grantee
   WHERE a.grantee <> t.relowner AND (a.grantee = 0 OR NOT (starts_with(r.rolname::text, 'indiepg') OR r.rolname = 'pg_database_owner' OR `+currentOwner+`)) GROUP BY 1
) SELECT json_build_object('owner', (SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = current_database()), 'tables', (SELECT count(*) FROM t),
 'closed', (SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE p.proacl IS NOT NULL AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
   AND NOT EXISTS (SELECT 1 FROM aclexplode(p.proacl) a WHERE a.grantee = 0)
   AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')),
 'grants', (SELECT json_agg(json_build_object('role', CASE WHEN grantee = 0 THEN '' ELSE pg_get_userbyid(grantee) END, 'reads', reads, 'writes', writes)
   ORDER BY pg_get_userbyid(grantee)) FROM g WHERE reads + writes > 0),
 'without', (SELECT json_agg(r.rolname ORDER BY r.rolname) FROM pg_namespace n, aclexplode(n.nspacl) a JOIN pg_roles r ON r.oid = a.grantee
   WHERE n.nspname = 'public' AND a.privilege_type = 'CREATE' AND a.grantee <> n.nspowner AND NOT (r.rolsuper OR `+currentOwner+`)
    AND NOT EXISTS (SELECT 1 FROM t WHERE has_table_privilege(r.oid, t.oid, 'SELECT'))))`)
	if err != nil {
		return a, err
	}
	if err := json.Unmarshal([]byte(out), &a); err != nil {
		return a, core.InternalError("malformed description of who may use database %s", core.QuoteIdent(database)).Wrap(err)
	}
	return a, nil
}

// note says it to the person who runs the import.
func (a access) note(database string) string {
	db, owner := core.QuoteIdent(database), core.QuoteIdent(a.Owner)
	var b strings.Builder
	switch {
	case a.Tables == 0:
		fmt.Fprintf(&b, "Who may use %s: it holds no tables.", db)
	case len(a.Grants) == 0:
		fmt.Fprintf(&b, "Who may use the %d table(s) in %s: Only %s, the owner. No other login was given a right on them.", a.Tables, db, owner)
	default:
		listed := make([]string, len(a.Grants))
		for i, g := range a.Grants {
			who, does := "everyone", ""
			if g.Role != "" {
				who = core.QuoteIdent(g.Role)
			}
			switch {
			case g.Reads == g.Writes:
				does = fmt.Sprintf("reads and changes %d", g.Reads)
			case g.Writes == 0:
				does = fmt.Sprintf("reads %d", g.Reads)
			default:
				does = fmt.Sprintf("reads %d, changes %d", g.Reads, g.Writes)
			}
			listed[i] = who + " (" + does + ")"
		}
		fmt.Fprintf(&b, "Who may use the %d table(s) in %s: Besides the owner %s: %s.", a.Tables, db, owner, listUpTo(listed, maxListedRoles))
	}
	if a.Closed > 0 {
		fmt.Fprintf(&b, " %d function(s) are closed to other logins, as on the source, in the database before, or by what the owner gives by default here.", a.Closed)
	}
	if len(a.Without) > 0 {
		quoted := make([]string, len(a.Without))
		for i, r := range a.Without {
			quoted[i] = core.QuoteIdent(r)
		}
		fmt.Fprintf(&b, " %s may create tables here but can't use the imported ones. If it should, give it access under Roles & Databases.",
			listUpTo(quoted, maxListedRoles))
	}
	return b.String()
}
