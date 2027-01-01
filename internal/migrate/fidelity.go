package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// What an import can't carry over by restoring a dump, and what it says about that. A
// dump holds the query of a materialized view and not its rows, a new database takes its
// locale from template1, and a whole server is imported without its database postgres.

// MatView is what a materialized view holds.
type MatView struct {
	Rows int64
	// Hash is empty when the rows were not read.
	Hash string
}

// viewContentSQL reads all materialized views in one statement. It is a query, which
// COPY can't avoid here, so the planner evaluates the expressions somebody put into an
// index or statistics of the view. Views with those are not read (see rowcount.go).
// The settings make values look the same on both servers; before PostgreSQL 12 a float
// was only exact to 15 digits.
const viewContentSQL = `SET LOCAL row_security = off; SET LOCAL statement_timeout = 0; SET LOCAL datestyle = 'ISO, YMD'; SET LOCAL intervalstyle = 'postgres';
SET LOCAL timezone = 'UTC'; SET LOCAL extra_float_digits = 0; SET LOCAL bytea_output = 'hex'; SET LOCAL lc_monetary = 'C';
SELECT json_object_agg(name, json_build_object('Rows', coalesce(substring(x from '<n>(.*?)</n>'), '0')::bigint, 'Hash', coalesce(substring(x from '<h>(.*?)</h>'), ''))) FROM (
 SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) AS name,
  CASE WHEN has_schema_privilege(n.oid, 'USAGE') AND has_table_privilege(c.oid, 'SELECT')
    AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND (i.indexprs IS NOT NULL OR i.indpred IS NOT NULL))
    AND NOT EXISTS (SELECT 1 FROM pg_statistic_ext s WHERE s.stxrelid = c.oid)
   THEN query_to_xml(format('SELECT count(*) AS n, coalesce(sum((''x'' || substr(h, 1, 15))::bit(60)::bigint::numeric), 0) || ''-'' ||
     coalesce(sum((''x'' || substr(h, 16, 15))::bit(60)::bigint::numeric), 0) AS h
     FROM (SELECT md5(convert_to(textin(record_out(m.*)), ''UTF8'')) AS h FROM %I.%I m) rows', n.nspname, c.relname), true, true, '')::text END AS x
 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE c.relkind = 'm' AND c.relispopulated AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')) v`

// ViewContent implements Engine.
func (e *engine) ViewContent(ctx context.Context, conn ConnInfo, database string, here bool) (map[string]MatView, error) {
	if here {
		var views map[string]MatView
		err := e.asReader(ctx, conn, database, func(reader ConnInfo) (err error) {
			views, err = e.ViewContent(ctx, reader, database, false)
			return err
		})
		return views, err
	}
	out, err := e.psqlScalar(ctx, conn, database, viewContentSQL)
	if err != nil || out == "" {
		return nil, err
	}
	var views map[string]MatView
	if err := json.Unmarshal([]byte(out), &views); err != nil {
		return nil, core.InternalError("malformed content of the materialized views in %s", core.QuoteIdent(database)).Wrap(err)
	}
	return views, nil
}

// FillViews implements Engine. The views of a single database were filled by the role
// that restored them. Now that they belong to the owner of the database, they are filled
// as that owner, in the order of the dump, because one view can read another. A view
// that can't be filled keeps what it has; the comparison with the source names it.
func (e *engine) FillViews(ctx context.Context, conn ConnInfo, database, dumpPath string) error {
	p, err := e.readPlan(ctx, conn, dumpPath, false)
	if err != nil || len(p.filled) == 0 {
		return err
	}
	out, err := e.psqlScalar(ctx, conn, database, `SELECT json_agg(json_build_object('key', n.nspname || ' ' || c.relname || ' ',
  'object', 'materialized view ' || quote_ident(n.nspname) || '.' || quote_ident(c.relname), 'role', pg_get_userbyid(c.relowner)))
 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'm' AND c.relispopulated`)
	if err != nil || out == "" {
		return err
	}
	var views []struct{ Key, Object, Role string }
	if err := json.Unmarshal([]byte(out), &views); err != nil {
		return core.InternalError("malformed list of materialized views").Wrap(err)
	}
	fill := &restorePlan{}
	for _, entry := range p.filled {
		for _, v := range views {
			if strings.HasPrefix(entry, strings.NewReplacer("\n", " ", "\r", " ").Replace(v.Key)) {
				fill.refresh = append(fill.refresh, ownerChange{object: v.Object, role: v.Role})
			}
		}
	}
	login, err := newTempLogin("NOINHERIT", readerConnections)
	if err != nil {
		return err
	}
	liveRestores.Store(login.role, true)
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), targetCleanupTimeout)
		defer cancel()
		defer liveRestores.Delete(login.role)
		if derr := e.dropRestoreRole(cctx, conn, login.role); derr != nil {
			e.log.Warn("could not remove a temporary login; the next import removes it", "role", login.role, "error", derr)
		}
	}()
	if err := e.runScript(ctx, conn, database, append(login.create(""),
		fmt.Sprintf("GRANT CONNECT, TEMPORARY ON DATABASE %s TO %s", core.QuoteIdent(database), login.role)), true); err != nil {
		return err
	}
	var failed error
	for _, v := range fill.refresh {
		if err := e.refreshAsOwners(ctx, conn, database, login, &restorePlan{refresh: []ownerChange{v}}); err != nil {
			if ctx.Err() != nil {
				return err
			}
			e.log.Warn("could not fill a materialized view as its owner", "database", database, "view", v.object, "error", err)
			failed = err
		}
	}
	return failed
}

// noteViews compares the materialized views with those of the source, and names the ones
// an app would find other rows in. Without from there is no source to ask.
func (o *Orchestrator) noteViews(ctx context.Context, tgt ConnInfo, database string, from *sourceFacts) {
	here, err := o.engine.ViewContent(ctx, tgt, database, true)
	if err != nil {
		o.log.Warn("could not read the materialized views of an imported database", "database", database, "error", err)
	}
	var differ, unknown []string
	rows := func(n int64) string {
		if n == 1 {
			return "1 row"
		}
		return strconv.FormatInt(n, 10) + " rows"
	}
	names := maps.Clone(here)
	if names == nil {
		names = map[string]MatView{}
	}
	if from != nil {
		maps.Copy(names, from.views)
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		h, isHere := here[name]
		if from == nil || err != nil {
			unknown = append(unknown, name)
			continue
		}
		s, there := from.views[name]
		switch {
		case !isHere:
			differ = append(differ, fmt.Sprintf("%s (%s on the source, not filled here)", name, rows(s.Rows)))
		case !there || s.Hash == "" || h.Hash == "":
			unknown = append(unknown, name)
		case s != h:
			differ = append(differ, fmt.Sprintf("%s (%s on the source, %d here)", name, rows(s.Rows), h.Rows))
		}
	}
	db := core.QuoteIdent(database)
	if len(differ) > 0 {
		o.note(fmt.Sprintf("These materialized views in %s hold other rows than on the source: %s. An import fills them again, so they show the imported "+
			"tables as they are now, and as the owner of the view may see them. Check them before your app relies on them.", db, strings.Join(differ, ", ")))
	}
	if len(unknown) > 0 {
		o.note(fmt.Sprintf("The import filled these materialized views in %s again and could not compare them with the source: %s. "+
			"Check them before your app relies on them.", db, strings.Join(unknown, ", ")))
	}
}

// sourceFacts is what a live source says about a database next to its dump.
type sourceFacts struct {
	views   map[string]MatView
	facts   *databaseFacts
	details *Details
}

// readSource reads them. It comes right after the dump, so that little can have changed.
func (o *Orchestrator) readSource(ctx context.Context, src ConnInfo, database string) *sourceFacts {
	s := &sourceFacts{details: o.readDetails(ctx, src, database)}
	var err error
	if s.views, err = o.engine.ViewContent(ctx, src, database, false); err != nil {
		o.log.Warn("could not read the materialized views of the source", "database", database, "error", err)
	}
	if s.facts, err = o.engine.DatabaseFacts(ctx, src, database); err != nil {
		o.log.Warn("could not read the settings of the source database", "database", database, "error", err)
	}
	return s
}

// DatabaseFacts implements Engine.
func (e *engine) DatabaseFacts(ctx context.Context, conn ConnInfo, database string) (*databaseFacts, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return nil, err
	}
	via := "postgres"
	if conn.Database != "" {
		via = conn.Database
	}
	return e.readDatabaseFacts(ctx, conn, via, database)
}

// LimitConnections implements Engine.
func (e *engine) LimitConnections(ctx context.Context, conn ConnInfo, database string, limit int) error {
	return e.runScript(ctx, conn, "postgres", []string{fmt.Sprintf("ALTER DATABASE %s CONNECTION LIMIT %d", core.QuoteIdent(database), max(limit, -1))}, true)
}

// locale describes how a database stores and sorts text.
func (f *databaseFacts) locale() string {
	provider := map[string]string{"i": "icu", "b": "builtin"}[f.DB.Provider]
	if provider == "" {
		return fmt.Sprintf("encoding %s, collation %s, character type %s", f.Encoding, f.DB.Collate, f.DB.Ctype)
	}
	s := fmt.Sprintf("encoding %s, collation %s of the provider %s", f.Encoding, f.DB.Locale+f.DB.ICULocale, provider)
	if f.DB.ICURules != "" {
		s += " with rules"
	}
	return s
}

// sameLocale compares all of it, also what only ICU databases show in their details.
func (f *databaseFacts) sameLocale(g *databaseFacts) bool {
	a, b := f.DB, g.DB
	return f.Encoding == g.Encoding && a.Provider == b.Provider && a.Collate == b.Collate && a.Ctype == b.Ctype &&
		a.Locale+a.ICULocale == b.Locale+b.ICULocale && a.ICURules == b.ICURules
}

// noteOutside says what belongs to the database of the source itself. A single import
// goes into a database of this server, which has its own.
func (o *Orchestrator) noteOutside(ctx context.Context, tgt ConnInfo, database string, from *sourceFacts) {
	if from == nil || from.facts == nil {
		return
	}
	here, err := o.engine.DatabaseFacts(ctx, tgt, database)
	if err != nil || here == nil {
		o.log.Warn("could not read the settings of an imported database", "database", database, "error", err)
		return
	}
	src, db := from.facts, core.QuoteIdent(database)
	// The same locale has another spelling on another system.
	spelled := func(s string) string { return strings.ReplaceAll(strings.ToLower(s), "utf-8", "utf8") }
	if a, b := src.locale(), here.locale(); spelled(a) != spelled(b) {
		o.note(fmt.Sprintf("%s stores and sorts text by its own rules (%s), not by those of the source (%s). The order of text can differ.", db, b, a))
	}
	same := map[string]bool{}
	for _, s := range here.Settings {
		for _, c := range s.Config {
			same[s.Role+"\x00"+c] = true
		}
	}
	var left []string
	for _, s := range src.Settings {
		for _, c := range s.Config {
			if same[s.Role+"\x00"+c] {
				continue
			}
			name, _, _ := strings.Cut(c, "=")
			if s.Role != "" {
				name += " of the role " + core.QuoteIdent(s.Role)
			}
			left = append(left, name)
		}
	}
	if len(left) > 0 {
		left = []string{"its settings (" + strings.Join(left, ", ") + ")"}
	}
	if src.DB.Limit != here.DB.Limit && src.DB.Limit >= 0 {
		left = append(left, fmt.Sprintf("its connection limit (%d)", src.DB.Limit))
	}
	if src.Comment != "" && src.Comment != here.Comment {
		left = append(left, "its comment")
	}
	if len(left) > 0 {
		o.note(fmt.Sprintf("A single import copies what is inside a database. Of the source database itself this was not copied to %s: %s. "+
			"Set it here if your app needs it.", db, strings.Join(left, ", ")))
	}
	var without []string
	for _, r := range src.Granted {
		if !slices.Contains(here.Granted, r) && r != here.Owner {
			without = append(without, core.QuoteIdent(r))
		}
	}
	if len(without) > 0 || src.Defaults && !here.Defaults {
		roles := "."
		if len(without) > 0 {
			roles = fmt.Sprintf(": These roles have rights on objects in the source database, but none in %s: %s.", db, listUpTo(without, maxListedRoles))
		}
		o.note("A single import copies neither rights nor default privileges" + roles + " Give them here if your app needs them.")
	}

}

// noteFormerOwners names the roles that owned something in the original. Using it is not
// all that an app does which runs its own migrations.
func (o *Orchestrator) noteFormerOwners(ctx context.Context, tgt ConnInfo, sw *targetSwap) {
	was, err := o.engine.DatabaseFacts(ctx, tgt, sw.backup)
	if err != nil {
		o.log.Warn("could not read who owned what in a replaced database", "database", sw.name, "error", err)
	}
	if err != nil || was == nil || len(was.Owners) == 0 {
		return
	}
	owners := make([]string, len(was.Owners))
	for i, r := range was.Owners {
		owners[i] = core.QuoteIdent(r)
	}
	o.note(fmt.Sprintf("Everything in %s belongs to the owner of the database now. These roles owned objects in it before and can use those of the same name, "+
		"but not change or drop them: %s. If an app runs its migrations as one of them, make that role the owner of its objects again.",
		core.QuoteIdent(sw.name), listUpTo(owners, maxListedRoles)))
}

// CreateReplacement implements Engine. The new database has the encoding, the locale and
// the place on disk of the original. Only when template1 has the same locale can it have
// the contents of template1 too, as PostgreSQL copies no other way.
func (e *engine) CreateReplacement(ctx context.Context, conn ConnInfo, original, name, owner string) error {
	f, err := e.readDatabaseFacts(ctx, conn, "postgres", original)
	if err != nil {
		return err
	}
	same, err := e.likeTemplate(ctx, conn, f)
	if err != nil {
		return err
	}
	if !same {
		f.Owner = owner
		return e.createLike(ctx, f, conn, name, false)
	}
	if err := e.CreateDatabase(ctx, conn, name, owner); err != nil {
		return err
	}
	template, err := e.readDatabaseFacts(ctx, conn, "postgres", name)
	if err != nil || template.Tablespace == f.Tablespace {
		return err
	}
	_, err = e.psql(ctx, conn, "postgres", "ALTER DATABASE "+core.QuoteIdent(name)+" SET TABLESPACE "+core.QuoteIdent(f.Tablespace))
	return err
}

// likeTemplate reports whether a plain CREATE DATABASE gives the locale of f.
func (e *engine) likeTemplate(ctx context.Context, conn ConnInfo, f *databaseFacts) (bool, error) {
	t, err := e.readDatabaseFacts(ctx, conn, "postgres", "template1")
	return err == nil && f.sameLocale(t), err
}

// CheckLocale implements Engine.
func (e *engine) CheckLocale(ctx context.Context, from, tgt ConnInfo, database, scratch string) error {
	f, err := e.DatabaseFacts(ctx, from, database)
	if err != nil {
		return err
	}
	if same, err := e.likeTemplate(ctx, tgt, f); err != nil || same {
		return err
	}
	liveRestores.Store(scratch, true)
	defer liveRestores.Delete(scratch)
	if err := e.createLike(ctx, f, tgt, scratch, true); err != nil {
		return carryStderr(core.ConflictError("this server can't create a database like %s (%s); nothing was changed", core.QuoteIdent(database), f.locale()).
			WithHint("install that locale on this server and restart PostgreSQL, or import into a new database, which gets the locale of this server"), err).Wrap(err)
	}
	return e.DropDatabase(context.WithoutCancel(ctx), tgt, scratch)
}

// eachOnce sorts names and leaves out the second of two equal ones.
func eachOnce(names []string) []string {
	slices.Sort(names)
	return slices.Compact(names)
}

// listSome lists the first few of many names.
func listSome(names []string) string {
	if len(names) > 5 {
		names = append(slices.Clone(names[:5]), fmt.Sprintf("%d more", len(names)-5))
	}
	return strings.Join(names, ", ")
}

// LeftOut implements Engine. An extension without tables for its settings holds nothing.
// In template1 it counts, because every new database gets it.
func (e *engine) LeftOut(ctx context.Context, src ConnInfo) (contents, added, templates []string, err error) {
	version, err := e.psqlScalar(ctx, src, "postgres", "SELECT current_setting('server_version_num')::int < 100000")
	if err != nil {
		return nil, nil, nil, err
	}
	// A login of the source that is no superuser can't read the subscriptions.
	objects := strings.Replace(heldObjects, heldSubscriptions, "", 1)
	if version == "t" {
		// These came with PostgreSQL 10 and 9.5.
		for _, kind := range []string{"pg_publication", "pg_transform"} {
			objects = strings.Replace(objects, " UNION ALL SELECT '"+kind+"'::regclass, oid FROM "+kind+"\n", "", 1)
		}
	}
	contents, err = e.jsonList(ctx, src, "postgres", objects)
	if err != nil {
		return nil, nil, nil, err
	}
	// It is only for a note, and a source can keep everybody out of template1.
	if added, err = e.jsonList(ctx, src, "template1", objects); err != nil {
		e.log.Warn("could not read what was added to template1 of the source", "error", err)
	}
	added = slices.DeleteFunc(eachOnce(added), func(o string) bool { return o == "extension plpgsql" })
	empty, err := e.jsonList(ctx, src, "postgres", `SELECT json_agg('extension ' || quote_ident(extname)) FROM pg_extension WHERE extconfig IS NULL`)
	if err != nil {
		return nil, nil, nil, err
	}
	contents = slices.DeleteFunc(eachOnce(contents), func(o string) bool { return slices.Contains(empty, o) })
	templates, err = e.jsonList(ctx, src, "postgres", `SELECT json_agg(datname ORDER BY datname) FROM pg_database WHERE datistemplate AND datname NOT IN ('template0', 'template1')`)
	return contents, added, templates, err
}

// targetName is the name a database of the source gets here.
func (j Job) targetName(database string) string {
	if database == "postgres" {
		return j.PostgresAs
	}
	return database
}

// addPostgres settles what happens to the databases a whole-server import passes over.
// Every server has a database postgres of its own, so that of the source needs another
// name here, and a person who decides about it.
func (o *Orchestrator) addPostgres(ctx context.Context, job Job, dbs []DatabaseSize) ([]DatabaseSize, error) {
	contents, added, templates, err := o.engine.LeftOut(ctx, job.Source)
	if err != nil {
		return nil, withSuffix(err, "; the import has to know what the source's database postgres holds, so nothing was changed")
	}
	if len(templates) > 0 {
		o.note("Not imported, because they are templates on the source: " + strings.Join(templates, ", ") + ". Import each as a single database if you need it.")
	}
	if len(added) > 0 {
		o.note("On the source, every new database gets what template1 holds there: " + listSome(added) + ". It was not added to template1 here, so a database you create here later comes without it.")
	}
	excluded := slices.Contains(job.ExcludeDatabases, "postgres")
	switch {
	case job.PostgresAs != "" && excluded:
		return nil, core.ValidationError("the source's database postgres is both excluded and given the name %s here; nothing was changed", core.QuoteIdent(job.PostgresAs)).
			WithHint("choose one of the two")
	case job.PostgresAs != "":
		if err := core.ValidateCatalogName(job.PostgresAs, "database"); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(dbs, func(d DatabaseSize) bool { return d.Name == job.PostgresAs }) || systemDatabases[job.PostgresAs] {
			return nil, core.ConflictError("the source's database postgres can't be called %s here, because another database has that name; nothing was changed",
				core.QuoteIdent(job.PostgresAs)).WithHint("choose another name")
		}
		size, err := o.engine.DatabaseSize(ctx, job.Source, "postgres")
		if err != nil {
			return nil, err
		}
		return append(slices.Clone(dbs), DatabaseSize{Name: "postgres", SizeBytes: size}), nil
	case len(contents) == 0:
		return dbs, nil
	case excluded:
		o.note("Not imported, because you excluded it: the source's database postgres, which holds " + listSome(contents) + ".")
		return dbs, nil
	}
	return nil, core.ConflictError("the source's database postgres holds %s, and every server has a database of that name already; nothing was changed", listSome(contents)).
		WithHint("give it another name here to import it too, or add postgres to the excluded databases to leave it out")
}

var systemDatabases = map[string]bool{"postgres": true, "template0": true, "template1": true}
