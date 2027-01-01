package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// A database that is replaced keeps its rules about who may use it. The
// replacement is closed to everybody else while it is filled, and opened with
// the grants, settings and limits of the original once its data is verified.

const contentMark = " content "

const heldSubscriptions = ` UNION ALL SELECT 'pg_subscription'::regclass, oid FROM pg_subscription WHERE subdbid = (SELECT oid FROM pg_database WHERE datname = current_database())
`

// databaseObjects lists what a database holds, without the members of
// extensions and what PostgreSQL adds to another object by itself.
//
// Behind contentMark comes a hash of what can differ under the same name and that a
// replacement doesn't get from the original (see OpenReplacement). A table always
// differs: its rows aren't compared.
const databaseObjects = `WITH held(class, oid) AS (
 SELECT 'pg_namespace'::regclass, oid FROM pg_namespace WHERE nspname !~ '^pg_(toast_)?temp_'
 UNION ALL SELECT 'pg_extension'::regclass, oid FROM pg_extension
 UNION ALL SELECT 'pg_class'::regclass, oid FROM pg_class WHERE relkind <> 't' AND relpersistence <> 't'
 UNION ALL SELECT 'pg_type'::regclass, oid FROM pg_type
 UNION ALL SELECT 'pg_proc'::regclass, oid FROM pg_proc
 UNION ALL SELECT 'pg_operator'::regclass, oid FROM pg_operator
 UNION ALL SELECT 'pg_opclass'::regclass, oid FROM pg_opclass
 UNION ALL SELECT 'pg_opfamily'::regclass, oid FROM pg_opfamily
 UNION ALL SELECT 'pg_cast'::regclass, oid FROM pg_cast
 UNION ALL SELECT 'pg_transform'::regclass, oid FROM pg_transform
 UNION ALL SELECT 'pg_conversion'::regclass, oid FROM pg_conversion
 UNION ALL SELECT 'pg_collation'::regclass, oid FROM pg_collation
 UNION ALL SELECT 'pg_am'::regclass, oid FROM pg_am
 UNION ALL SELECT 'pg_language'::regclass, oid FROM pg_language
 UNION ALL SELECT 'pg_event_trigger'::regclass, oid FROM pg_event_trigger
 UNION ALL SELECT 'pg_foreign_data_wrapper'::regclass, oid FROM pg_foreign_data_wrapper
 UNION ALL SELECT 'pg_foreign_server'::regclass, oid FROM pg_foreign_server
 UNION ALL SELECT 'pg_publication'::regclass, oid FROM pg_publication
` + heldSubscriptions + ` UNION ALL SELECT 'pg_ts_config'::regclass, oid FROM pg_ts_config
 UNION ALL SELECT 'pg_ts_dict'::regclass, oid FROM pg_ts_dict
 UNION ALL SELECT 'pg_ts_parser'::regclass, oid FROM pg_ts_parser
 UNION ALL SELECT 'pg_ts_template'::regclass, oid FROM pg_ts_template
 UNION ALL SELECT 'pg_largeobject'::regclass, oid FROM pg_largeobject_metadata
), own AS (SELECT * FROM held o WHERE (o.oid >= 16384 OR o.class = 'pg_largeobject'::regclass) AND NOT EXISTS (SELECT 1 FROM pg_depend d
 WHERE d.classid = o.class AND d.objid = o.oid AND d.objsubid = 0 AND d.deptype IN ('e', 'i')))
`

// heldObjects are their names alone. It doesn't read what is in them.
const heldObjects = databaseObjects + `SELECT json_agg(pg_describe_object(class, oid, 0)) FROM own`

// heldContent has the hashes too, and what differs between databases without any object.
const heldContent = databaseObjects + `SELECT json_agg(DISTINCT what || '` + contentMark + `' || md5(content)) FROM (
 SELECT pg_describe_object(o.class, o.oid, 0) AS what, concat_ws('|', CASE o.class
   WHEN 'pg_largeobject'::regclass THEN (SELECT string_agg(pageno || md5(data), ',' ORDER BY pageno) FROM pg_largeobject WHERE loid = o.oid)
   WHEN 'pg_proc'::regclass THEN (SELECT CASE prokind WHEN 'a' THEN '' ELSE pg_get_functiondef(oid) END FROM pg_proc WHERE oid = o.oid)
   WHEN 'pg_class'::regclass THEN (SELECT CASE WHEN relkind = 'm' AND relispopulated THEN current_database()::text -- has rows, like a table
     WHEN relkind IN ('v', 'm') THEN pg_get_viewdef(oid) || coalesce(reloptions::text, '')
     WHEN relkind = 'S' THEN (SELECT seqtypid || row(seqstart, seqincrement, seqmax, seqmin, seqcache, seqcycle)::text FROM pg_sequence WHERE seqrelid = o.oid) ||
      query_to_xml('SELECT last_value, is_called FROM ' || o.oid::regclass, true, true, '')
     WHEN relkind IN ('r', 'p', 'f') THEN current_database() END FROM pg_class WHERE oid = o.oid) END,
   (SELECT string_agg(objsubid || description, ',' ORDER BY objsubid) FROM pg_description WHERE classoid = o.class AND objoid = o.oid),
   (SELECT pg_get_userbyid(lomowner) || coalesce(lomacl::text, '') FROM pg_largeobject_metadata WHERE o.class = 'pg_largeobject'::regclass AND oid = o.oid),
   (SELECT string_agg(quote_literal(enumlabel), ',' ORDER BY enumsortorder) FROM pg_enum WHERE o.class = 'pg_type'::regclass AND enumtypid = o.oid),
   (SELECT typacl::text FROM pg_type WHERE o.class = 'pg_type'::regclass AND oid = o.oid),
   (SELECT lanacl::text FROM pg_language WHERE o.class = 'pg_language'::regclass AND oid = o.oid),
   (SELECT fdwacl::text FROM pg_foreign_data_wrapper WHERE o.class = 'pg_foreign_data_wrapper'::regclass AND oid = o.oid),
   (SELECT srvacl::text FROM pg_foreign_server WHERE o.class = 'pg_foreign_server'::regclass AND oid = o.oid)) AS content FROM own o
 UNION ALL SELECT 'changed comments on built-in objects', string_agg(concat_ws(' ', classoid, objoid, objsubid, description), ',' ORDER BY classoid, objoid, objsubid)
  FROM pg_description WHERE objoid < 16384 AND classoid <> 'pg_largeobject'::regclass
 UNION ALL SELECT 'changed rights on built-in objects', string_agg(what || acl, ',' ORDER BY what) FROM (
  SELECT 'f' || oid, proacl::text FROM pg_proc WHERE oid < 16384 UNION ALL SELECT 'c' || oid, relacl::text FROM pg_class WHERE oid < 16384
  UNION ALL SELECT 'a' || attrelid || ' ' || attnum, attacl::text FROM pg_attribute WHERE attrelid < 16384
  UNION ALL SELECT 't' || oid, typacl::text FROM pg_type WHERE oid < 16384 UNION ALL SELECT 'l' || oid, lanacl::text FROM pg_language WHERE oid < 16384
  UNION ALL SELECT 'n' || oid, nspacl::text FROM pg_namespace WHERE oid < 16384 AND nspname <> 'public') b(what, acl)
 UNION ALL SELECT 'its own encoding, locale or tablespace', concat_ws('|', encoding, datcollate, datctype, dattablespace, to_jsonb(d) ->> 'datlocprovider',
   to_jsonb(d) ->> 'datlocale', to_jsonb(d) ->> 'daticulocale', to_jsonb(d) ->> 'daticurules') FROM pg_database d WHERE datname = current_database()) c`

// jsonList runs a query that returns a JSON array of strings, or nothing.
func (e *engine) jsonList(ctx context.Context, conn ConnInfo, database, sql string) ([]string, error) {
	out, err := e.psqlScalar(ctx, conn, database, sql)
	if err != nil || strings.TrimSpace(out) == "" {
		return nil, err
	}
	var list []string
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, core.InternalError("malformed description of database %s", core.QuoteIdent(database)).Wrap(err)
	}
	return list, nil
}

// PrepareReplacement implements Engine.
func (e *engine) PrepareReplacement(ctx context.Context, conn ConnInfo, original, name string, trusted bool) error {
	// They may have come along from template1.
	stmts, err := e.jsonList(ctx, conn, name, clearDefaults("true"))
	if err != nil {
		return err
	}
	where := "true"
	if trusted {
		where = "r.rolname <> current_user"
	}
	kept, err := e.jsonList(ctx, conn, original, keptDefaults("quote_ident(r.rolname)", where))
	if err != nil {
		return err
	}
	stmts = append(stmts, kept...)
	if trusted {
		// The superuser creates everything, on behalf of the owner.
		kept, err := e.jsonList(ctx, conn, original, keptDefaults("quote_ident(current_user)", currentOwner))
		if err != nil {
			return err
		}
		stmts = append(stmts, kept...)
	}
	end, err := admin.EndSessionsWithoutAccess(name)
	if err != nil {
		return err
	}
	if err := e.runScript(ctx, conn, name, append([]string{
		fmt.Sprintf("REVOKE CONNECT, TEMPORARY ON DATABASE %s FROM PUBLIC", core.QuoteIdent(name)),
		"REVOKE CREATE ON SCHEMA public FROM PUBLIC",
	}, stmts...), true); err != nil {
		return err
	}
	return e.runScript(ctx, conn, name, []string{end}, false) // of whoever was faster than this
}

// keptDefaults selects the default privileges a replacement can have from the start.
// Those for other schemas than public go with the schemas.
func keptDefaults(role, where string) string {
	return defaultPrivileges("'ALTER DEFAULT PRIVILEGES FOR ROLE ' || "+role, "("+where+
		") AND (d.defaclnamespace = 0 OR EXISTS (SELECT 1 FROM pg_namespace p WHERE p.oid = d.defaclnamespace AND p.nspname = 'public'))")
}

// ObjectsLost implements Engine.
func (e *engine) ObjectsLost(ctx context.Context, conn ConnInfo, original, name string) ([]string, error) {
	held, err := e.jsonList(ctx, conn, original, heldContent)
	if err != nil {
		return nil, err
	}
	// What the server puts into every new database isn't lost.
	kept, err := e.jsonList(ctx, conn, name, heldContent)
	if err != nil {
		return nil, err
	}
	lost := slices.DeleteFunc(held, func(o string) bool { return slices.Contains(kept, o) })
	for i, o := range lost {
		lost[i] = o[:strings.LastIndex(o, contentMark)]
	}
	return lost, nil
}

// LikeNew implements Engine.
func (e *engine) LikeNew(ctx context.Context, conn ConnInfo, name string) (bool, error) {
	for _, db := range []string{name, "template1"} {
		if held, err := e.jsonList(ctx, conn, db, heldObjects); err != nil || len(held) > 0 {
			return false, err
		}
	}
	lost, err := e.ObjectsLost(ctx, conn, name, "template1")
	return err == nil && len(lost) == 0, err
}

// Relations implements Engine.
func (e *engine) Relations(ctx context.Context, conn ConnInfo, name string) ([]string, error) {
	return e.jsonList(ctx, conn, name, "SELECT json_agg(oid::text) FROM pg_class WHERE relnamespace = 'public'::regnamespace")
}

// SetDatabaseOwner implements Engine.
func (e *engine) SetDatabaseOwner(ctx context.Context, conn ConnInfo, name, owner string) error {
	return e.runScript(ctx, conn, "postgres", []string{
		fmt.Sprintf("ALTER DATABASE %s OWNER TO %s", core.QuoteIdent(name), core.QuoteIdent(owner)),
	}, true)
}

// OpenReplacement implements Engine.
func (e *engine) OpenReplacement(ctx context.Context, conn ConnInfo, original, name string, held []string, trusted bool) error {
	app, err := e.jsonList(ctx, conn, original, appLoginGrants(name, held))
	if err != nil {
		return err
	}
	if original == name {
		if len(app) == 0 {
			return nil
		}
		return e.runScript(ctx, conn, name, app, true)
	}
	f, err := e.readDatabaseFacts(ctx, conn, "postgres", original)
	if err != nil {
		return err
	}
	rights, err := e.psqlScalar(ctx, conn, original, formerAccess)
	if err != nil {
		return err
	}
	stmts := []string{"REVOKE ALL ON SCHEMA public FROM PUBLIC"}
	if trusted {
		// What the superuser creates from now on is its own again.
		cleared, err := e.jsonList(ctx, conn, name, clearDefaults("rolname = current_user"))
		if err != nil {
			return err
		}
		own, err := e.jsonList(ctx, conn, original, keptDefaults("quote_ident(r.rolname)", "r.rolname = current_user"))
		if err != nil {
			return err
		}
		stmts = append(append(stmts, cleared...), own...)
	}
	stmts = append(stmts, app...)
	if err := e.runScript(ctx, conn, name, stmts, true); err != nil {
		return err
	}
	if rights != "" {
		if err := e.runScript(ctx, conn, name, []string{giveFormerAccess(rights)}, false); err != nil {
			return err
		}
	}
	// The other schemas are here only now.
	schemas, err := e.psqlScalar(ctx, conn, name, "SELECT json_agg(nspname) FROM pg_namespace WHERE nspname NOT IN ('public', 'information_schema') AND nspname !~ '^pg_'")
	if err != nil {
		return err
	}
	stmts = nil
	if schemas != "" {
		if stmts, err = e.jsonList(ctx, conn, original, defaultPrivileges("'ALTER DEFAULT PRIVILEGES FOR ROLE ' || quote_ident(r.rolname)",
			"EXISTS (SELECT 1 FROM pg_namespace p WHERE p.oid = d.defaclnamespace AND "+core.QuoteLiteral(schemas)+"::jsonb ? p.nspname::text)")); err != nil {
			return err
		}
	}
	if !f.HasACL {
		stmts = append(stmts, openToAll(name, f.Owner)...)
	}
	stmts = append(append(stmts, settingStatements(name, f)...), databaseAccess(name, f.Owner, f)...)
	if f.DB.Limit >= 0 {
		stmts = append(stmts, fmt.Sprintf("ALTER DATABASE %s CONNECTION LIMIT %d", core.QuoteIdent(name), f.DB.Limit))
	}
	return e.runScript(ctx, conn, name, stmts, true)
}

// settingStatements gives a database the settings in f, also those it has for a role.
func settingStatements(name string, f *databaseFacts) []string {
	db := core.QuoteIdent(name)
	var stmts []string
	for _, s := range f.Settings {
		target := "ALTER DATABASE " + db
		if s.Role != "" {
			target = "ALTER ROLE " + core.QuoteIdent(s.Role) + " IN DATABASE " + db
		}
		for _, c := range s.Config {
			setting, value, _ := strings.Cut(c, "=")
			value = core.QuoteLiteral(value)
			if quotedLists[strings.ToLower(setting)] {
				// Stored with its quotes; only the server can split it again.
				stmts = append(stmts, fmt.Sprintf("DO $r$ BEGIN PERFORM pg_catalog.set_config(%s, %s, true); END $r$", core.QuoteLiteral(setting), value),
					target+" SET "+quoteSetting(setting)+" FROM CURRENT", "SET LOCAL search_path = pg_catalog, pg_temp")
				continue
			}
			stmts = append(stmts, target+" SET "+quoteSetting(setting)+" TO "+value)
		}
	}
	return stmts
}

// quotedLists are the settings whose stored value is a list of quoted names.
var quotedLists = map[string]bool{
	"search_path": true, "temp_tablespaces": true, "session_preload_libraries": true, "local_preload_libraries": true,
}
