package admin

import (
	"fmt"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// PanelReadSuperuser is the local superuser that every panel psql path runs as
// (guided ACL changes, migration restores). It is always treated as a known
// object creator: a migrated database's restored objects are owned by it, and
// any later object it creates must stay browseable too.
const PanelReadSuperuser = "postgres"

// panelReadTag is the dollar-quote tag that delimits the DO bodies below.
const panelReadTag = "$indiepg_panel_read$"

// PanelReadLockTimeout bounds how long the panel read grants wait for a lock.
// They run unattended (serve start, after a restore, after a create) against
// live databases, where an app's open DDL transaction holds the catalog row a
// GRANT has to rewrite. Waiting behind it would stall the caller for as long as
// the app keeps its transaction open; failing fast leaves the database to the
// next run or the Data page's repair action instead.
const PanelReadLockTimeout = "2s"

// PanelReadAccess builds the grants that make a database browseable by the
// panel's own read-only login role (pg.ReadOnlyRole), which is what the Data page
// and the read path of the SQL console connect as.
//
// This is deliberately separate from the per-app <db>_readonly user built by
// CreateReadonlyUser. That one is a credential handed to the operator's app; the
// role here is the panel's internal identity. The panel used to wire up the
// former but never the latter, so it could create a database it was then unable
// to read: the table tree rendered (pg_catalog is world-readable, so listing
// needs no grant) but every row fetch failed with "permission denied for table".
//
// Two halves, and both are required:
//
//   - Existing objects, across EVERY non-system schema. Granting only on public
//     misses databases whose tables live in an app schema (drizzle, pgboss, ...).
//   - Future objects, via ALTER DEFAULT PRIVILEGES FOR ROLE <creator>. PostgreSQL
//     attaches default privileges to the role that creates an object, so a bare
//     grant on existing tables is a point-in-time snapshot. The defaults are
//     database-wide (no IN SCHEMA) and also cover USAGE ON SCHEMAS, so a schema
//     the app adds later — and every table in it — is readable too.
//
// The creator set is the union of: the callers' known creators (the roles the
// panel just made able to create objects), PanelReadSuperuser, the database
// owner, every non-system schema owner (pg_database_owner, which owns public on
// PG15+ but never creates anything itself, is resolved to the database owner),
// every relation owner, and every role holding CREATE on a non-system schema.
// Together that is every role that can create objects here, except via PUBLIC
// CREATE or inherited group membership; re-running the builder (the repair
// action, the startup self-heal) picks up creators that appear later.
//
// A re-run is a true no-op. Every GRANT and ALTER DEFAULT PRIVILEGES rewrites
// its catalog row even when the privilege is already there, which on a busy
// database means new row versions on every table's pg_class entry, relcache
// invalidations for every backend, and a wait behind any app DDL transaction
// touching the same rows. So each object is granted only when its ACL holds no
// entry for the role yet, and each creator's defaults are set only when
// pg_default_acl has no matching entry. The check reads the stored ACL (or the
// built-in default when it is NULL), not has_*_privilege: a privilege that only
// comes from PUBLIC is still granted explicitly, so it survives an operator
// later revoking it from PUBLIC. The first statement caps every lock wait at
// PanelReadLockTimeout (SET LOCAL: callers run the set in one transaction).
//
// The grants are SELECT/USAGE/CONNECT only: this never grants a write privilege,
// never grants WITH GRANT OPTION, and never grants role membership. That is not
// on its own a write barrier, though. USAGE on an app schema lets the role call
// that schema's functions (EXECUTE is granted to PUBLIC by default), and a
// SECURITY DEFINER function runs with its owner's write privileges. What stops
// such a write is the READ ONLY transaction every panel read path runs in (see
// pg.beginReadTx and provisionSQL); that layer is required, not optional.
//
// Both DO blocks pin search_path to pg_catalog before touching the catalog. They
// run as a superuser inside databases whose contents may come from elsewhere (a
// migrated dump), where a same-named function or operator in a user schema could
// otherwise shadow a builtin.
//
// Names are checked with ValidateCatalogName, not the strict identifier rule:
// the repair must work on any database the cluster actually holds (an adopted
// "my-app"), and every name reaches SQL quoted (format %I, quote_ident, or a
// QuoteLiteral'd literal).
func PanelReadAccess(database, role string, creators ...string) ([]string, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return nil, err
	}
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return nil, err
	}
	known := []string{core.QuoteLiteral(PanelReadSuperuser)}
	for _, c := range creators {
		if c == "" || c == PanelReadSuperuser {
			continue
		}
		if err := core.ValidateCatalogName(c, "object creator role"); err != nil {
			return nil, err
		}
		known = append(known, core.QuoteLiteral(c))
	}
	if err := checkPanelReadTag(append([]string{database, role}, creators...)...); err != nil {
		return nil, err
	}

	// The names are injected once as SQL literals and then applied through
	// format(%I) inside the DO blocks, so they are quoted by the server rather
	// than spliced into statement text.
	roleLit := core.QuoteLiteral(role)

	// System schemas: information_schema plus everything prefixed "pg_"
	// (pg_catalog, pg_toast, pg_temp_N, ...). left() avoids LIKE, whose "_" is a
	// wildcard (the old NOT LIKE 'pg_%' also skipped "pgboss") and whose escape
	// handling depends on standard_conforming_strings.
	const userSchema = `<> 'information_schema' AND left(%s, 3) <> 'pg_'`
	nsp := func(col string) string { return col + " " + fmt.Sprintf(userSchema, col) }
	// missing is true when acl (NULL meaning the object type's built-in default,
	// which never names the panel role) has no entry granting priv to roid.
	missing := func(acl, kind, owner, priv string) string {
		return fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM aclexplode(coalesce(%s, acldefault('%s', %s))) a
                       WHERE a.grantee = roid AND a.privilege_type = '%s')`, acl, kind, owner, priv)
	}

	// Existing objects. Each GRANT names exactly the objects still missing the
	// privilege, in one statement per object kind, and is skipped when there are
	// none. GRANT ... ON TABLE covers the same relation kinds as ON ALL TABLES:
	// tables, partitioned tables, views, materialized views, and foreign tables.
	existing := `DO ` + panelReadTag + `
DECLARE
  ro text := ` + roleLit + `;
  db text := ` + core.QuoteLiteral(database) + `;
  roid oid;
  objs text;
BEGIN
  PERFORM pg_catalog.set_config('search_path', 'pg_catalog', true);
  SELECT oid INTO roid FROM pg_roles WHERE rolname = ro;
  IF roid IS NULL THEN
    RAISE EXCEPTION 'role "%" does not exist', ro;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_database d WHERE d.datname = db AND
      ` + missing("d.datacl", "d", "d.datdba", "CONNECT") + `) THEN
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO %I', db, ro);
  END IF;
  SELECT string_agg(quote_ident(n.nspname), ', ' ORDER BY n.nspname) INTO objs
    FROM pg_namespace n
   WHERE ` + nsp("n.nspname") + `
     AND ` + missing("n.nspacl", "n", "n.nspowner", "USAGE") + `;
  IF objs IS NOT NULL THEN
    EXECUTE format('GRANT USAGE ON SCHEMA %s TO %I', objs, ro);
  END IF;
  SELECT string_agg(format('%I.%I', n.nspname, c.relname), ', ' ORDER BY n.nspname, c.relname) INTO objs
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f') AND ` + nsp("n.nspname") + `
     AND ` + missing("c.relacl", "r", "c.relowner", "SELECT") + `;
  IF objs IS NOT NULL THEN
    EXECUTE format('GRANT SELECT ON TABLE %s TO %I', objs, ro);
  END IF;
  SELECT string_agg(format('%I.%I', n.nspname, c.relname), ', ' ORDER BY n.nspname, c.relname) INTO objs
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE c.relkind = 'S' AND ` + nsp("n.nspname") + `
     AND ` + missing("c.relacl", "s", "c.relowner", "SELECT") + `;
  IF objs IS NOT NULL THEN
    EXECUTE format('GRANT SELECT ON SEQUENCE %s TO %I', objs, ro);
  END IF;
END
` + panelReadTag + `;`

	future := `DO ` + panelReadTag + `
DECLARE
  ro text := ` + roleLit + `;
  known text[] := ARRAY[` + strings.Join(known, ", ") + `]::text[];
  roid oid;
  dbowner oid;
  dbownerrole oid;
  creator oid;
  kind record;
BEGIN
  PERFORM pg_catalog.set_config('search_path', 'pg_catalog', true);
  SELECT oid INTO roid FROM pg_roles WHERE rolname = ro;
  SELECT datdba INTO dbowner FROM pg_database WHERE datname = current_database();
  SELECT oid INTO dbownerrole FROM pg_roles WHERE rolname = 'pg_database_owner';
  FOR creator IN
    WITH candidate(roleid) AS (
      SELECT dbowner
      UNION SELECT oid FROM pg_roles WHERE rolname = ANY (known)
      UNION SELECT nspowner FROM pg_namespace WHERE ` + nsp("nspname") + `
      UNION SELECT c.relowner
              FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S') AND ` + nsp("n.nspname") + `
      UNION SELECT a.grantee
              FROM pg_namespace n, aclexplode(n.nspacl) a
             WHERE ` + nsp("n.nspname") + ` AND a.privilege_type = 'CREATE' AND a.grantee <> 0
    )
    SELECT DISTINCT r.oid
      FROM candidate k
      JOIN pg_roles r
        ON r.oid = CASE WHEN k.roleid = dbownerrole THEN dbowner ELSE k.roleid END
     WHERE r.oid <> roid AND left(r.rolname, 3) <> 'pg_'
  LOOP
    FOR kind IN
      SELECT * FROM (VALUES ('n'::"char", 'USAGE', 'SCHEMAS'),
                            ('r'::"char", 'SELECT', 'TABLES'),
                            ('S'::"char", 'SELECT', 'SEQUENCES')) AS v(objtype, priv, objects)
       WHERE NOT EXISTS (
         SELECT 1 FROM pg_default_acl d, aclexplode(d.defaclacl) a
          WHERE d.defaclrole = creator AND d.defaclnamespace = 0 AND d.defaclobjtype = v.objtype
            AND a.grantee = roid AND a.privilege_type = v.priv)
    LOOP
      EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I GRANT %s ON %s TO %I',
                     pg_get_userbyid(creator), kind.priv, kind.objects, ro);
    END LOOP;
  END LOOP;
END
` + panelReadTag + `;`

	return []string{
		fmt.Sprintf("SET LOCAL lock_timeout = %s;", core.QuoteLiteral(PanelReadLockTimeout)),
		existing,
		future,
	}, nil
}

// RevokePanelReadDefaults builds the statement that removes every default
// privilege creator has set up for the panel's read role in the current
// database, database-wide and per schema. PanelReadAccess installs those entries
// for every role that can create objects, and an entry keeps its creator
// referenced, so without this DROP ROLE of a former creator fails with "N
// objects in database ..." for entries the operator never made. It revokes
// only what names role; entries the operator set up for other grantees stay
// and still block the drop, as they should. Runs as a superuser in each
// database, in a single DO block with search_path pinned to pg_catalog.
func RevokePanelReadDefaults(creator, role string) (string, error) {
	if err := core.ValidateCatalogName(creator, "role"); err != nil {
		return "", err
	}
	if err := core.ValidateCatalogName(role, "role"); err != nil {
		return "", err
	}
	if err := checkPanelReadTag(creator, role); err != nil {
		return "", err
	}
	return `DO ` + panelReadTag + `
DECLARE
  ro text := ` + core.QuoteLiteral(role) + `;
  who text := ` + core.QuoteLiteral(creator) + `;
  e record;
BEGIN
  PERFORM pg_catalog.set_config('search_path', 'pg_catalog', true);
  FOR e IN
    SELECT DISTINCT n.nspname,
           CASE d.defaclobjtype WHEN 'r' THEN 'TABLES' WHEN 'S' THEN 'SEQUENCES'
                                WHEN 'n' THEN 'SCHEMAS' WHEN 'f' THEN 'FUNCTIONS'
                                WHEN 'T' THEN 'TYPES' END AS objects
      FROM pg_default_acl d
      LEFT JOIN pg_namespace n ON n.oid = d.defaclnamespace,
           aclexplode(d.defaclacl) a
     WHERE d.defaclrole = (SELECT oid FROM pg_roles WHERE rolname = who)
       AND a.grantee = (SELECT oid FROM pg_roles WHERE rolname = ro)
       AND d.defaclobjtype IN ('r', 'S', 'n', 'f', 'T')
  LOOP
    IF e.nspname IS NULL THEN
      EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I REVOKE ALL ON %s FROM %I', who, e.objects, ro);
    ELSE
      EXECUTE format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA %I REVOKE ALL ON %s FROM %I',
                     who, e.nspname, e.objects, ro);
    END IF;
  END LOOP;
END
` + panelReadTag + `;`, nil
}

// checkPanelReadTag refuses names containing the DO bodies' dollar-quote tag.
// The names sit inside a dollar-quoted body as literals, where QuoteLiteral's
// escaping does not apply to the closing tag: a (legal) name containing it
// would end the body early and splice the rest in as SQL.
func checkPanelReadTag(names ...string) error {
	for _, name := range names {
		if strings.Contains(name, panelReadTag) {
			return core.ValidationError("name %q contains the reserved sequence %s", name, panelReadTag)
		}
	}
	return nil
}
