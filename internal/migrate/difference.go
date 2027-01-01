package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// An import can't bring along everything as it was. What an app or an admin may rely on
// is named in the note of the import, but only if the database has something like that.

// Details is what the catalog of a database says about such things.
type Details struct {
	Extensions    []string // besides plpgsql
	AppExtensions []string // those that don't belong to a superuser
	PassedOn      []string // objects with a right that somebody else than the owner gave
	Multiranges   []string // multirange types with another owner than their range type
	Defaults      []string // schemas besides public with default privileges of their own
	ForeignParts  []string // partitions that are foreign tables
	Closed        []string // what PostgreSQL or an extension opens to everybody, and somebody closed
	unread        bool     // the catalog could not be read
}

// Objects that PostgreSQL made itself have an oid below 16384.
const detailsSQL = `SELECT json_build_object(
 'extensions', (SELECT json_agg(quote_ident(extname) ORDER BY extname) FROM pg_extension WHERE extname <> 'plpgsql'),
 'appextensions', (SELECT json_agg(quote_ident(extname) ORDER BY extname) FROM pg_extension x JOIN pg_roles r ON r.oid = x.extowner WHERE extname <> 'plpgsql' AND NOT r.rolsuper),
 'passedon', (SELECT json_agg(DISTINCT o.name) FROM (
   SELECT c.oid, c.oid::regclass::text AS name, c.relowner AS owner, c.relacl AS acl FROM pg_class c
   UNION ALL SELECT c.oid, c.oid::regclass::text, c.relowner, a.attacl FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
   UNION ALL SELECT p.oid, p.oid::regprocedure::text, p.proowner, p.proacl FROM pg_proc p
   UNION ALL SELECT t.oid, t.oid::regtype::text, t.typowner, t.typacl FROM pg_type t
   UNION ALL SELECT n.oid, 'schema ' || quote_ident(n.nspname), n.nspowner, n.nspacl FROM pg_namespace n) o, aclexplode(o.acl) a
   WHERE o.oid >= 16384 AND a.grantor <> o.owner),
 'multiranges', (SELECT json_agg(m.oid::regtype::text ORDER BY m.oid) FROM pg_type m JOIN pg_depend d ON d.classid = 'pg_type'::regclass AND d.objid = m.oid AND d.deptype = 'i'
   JOIN pg_type t ON d.refclassid = 'pg_type'::regclass AND t.oid = d.refobjid WHERE m.typtype = 'm' AND m.typowner <> t.typowner),
 'defaults', (SELECT json_agg(DISTINCT quote_ident(n.nspname)) FROM pg_default_acl d JOIN pg_namespace n ON n.oid = d.defaclnamespace WHERE n.nspname <> 'public'),
 'foreignparts', (SELECT json_agg(c.oid::regclass::text ORDER BY c.oid) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
   JOIN pg_class p ON p.oid = i.inhparent WHERE c.relkind = 'f' AND p.relkind = 'p'),
 'closed', (SELECT json_agg(DISTINCT o.name) FROM (
   SELECT 'pg_class'::regclass AS class, c.oid, 0 AS part, 'table ' || c.oid::regclass AS name, c.relacl AS acl, acldefault('r', c.relowner) AS usual FROM pg_class c
   UNION ALL SELECT 'pg_class'::regclass, c.oid, a.attnum, 'table ' || c.oid::regclass, a.attacl, NULL FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
   UNION ALL SELECT 'pg_proc'::regclass, p.oid, 0, 'function ' || p.oid::regprocedure, p.proacl, acldefault('f', p.proowner) FROM pg_proc p
   UNION ALL SELECT 'pg_type'::regclass, t.oid, 0, 'type ' || t.oid::regtype, t.typacl, acldefault('T', t.typowner) FROM pg_type t
   UNION ALL SELECT 'pg_language'::regclass, l.oid, 0, 'language ' || quote_ident(l.lanname), l.lanacl, acldefault('l', l.lanowner) FROM pg_language l WHERE l.lanpltrusted
   UNION ALL SELECT 'pg_namespace'::regclass, n.oid, 0, 'schema ' || quote_ident(n.nspname), n.nspacl, acldefault('n', n.nspowner) FROM pg_namespace n) o
   LEFT JOIN pg_init_privs i ON i.classoid = o.class AND i.objoid = o.oid AND i.objsubid = o.part, aclexplode(coalesce(i.initprivs, o.usual)) a
   WHERE (o.oid < 16384 OR i.objoid IS NOT NULL) AND a.grantee = 0
    AND NOT EXISTS (SELECT 1 FROM aclexplode(coalesce(o.acl, o.usual)) n WHERE n.grantee = 0 AND n.privilege_type = a.privilege_type)))`

// Details implements Engine.
func (e *engine) Details(ctx context.Context, conn ConnInfo, database string) (*Details, error) {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return nil, err
	}
	out, err := e.psqlScalar(ctx, conn, database, detailsSQL)
	if err != nil {
		return nil, err
	}
	var d Details
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		return nil, core.InternalError("malformed description of database %s", core.QuoteIdent(database)).Wrap(err)
	}
	return &d, nil
}

// ClosedInDump implements Engine.
func (e *engine) ClosedInDump(ctx context.Context, conn ConnInfo, dumpPath string) ([]string, error) {
	p, err := e.readPlan(ctx, conn, dumpPath, false)
	if err != nil {
		return nil, err
	}
	return p.opened, nil
}

// readDetails is for notes only, so an import doesn't fail over it.
func (o *Orchestrator) readDetails(ctx context.Context, conn ConnInfo, database string) *Details {
	d, err := o.engine.Details(ctx, conn, database)
	if err != nil || d == nil {
		o.log.Warn("could not read what an import brings along differently", "database", database, "error", err)
		return &Details{unread: true}
	}
	return d
}

// differences collects them for the databases of an import, so that the note names each
// kind once.
type differences struct {
	extensions, passedOn, multiranges, defaults, foreignParts, opened, unread []string
}

func in(database string, names []string) []string {
	if len(names) == 0 {
		return nil
	}
	return []string{listUpTo(names, maxListedRoles) + " in " + core.QuoteIdent(database)}
}

// add compares an imported database with its source, which is nil for a dump. Rights come
// from the source in a whole-server import (roles is true), and from the original when a
// database is replaced.
func (d *differences) add(database string, src, original, here *Details, roles, trusted bool) {
	if here.unread || src != nil && src.unread {
		d.unread = append(d.unread, core.QuoteIdent(database))
	}
	if src == nil {
		d.extensions = append(d.extensions, in(database, here.Extensions)...)
	} else {
		d.extensions = append(d.extensions, in(database, src.AppExtensions)...)
		d.open(database, slices.DeleteFunc(slices.Clone(src.Closed), func(o string) bool { return slices.Contains(here.Closed, o) }))
	}
	if roles && src != nil && !trusted {
		d.passedOn = append(d.passedOn, in(database, src.PassedOn)...)
	}
	if original != nil {
		d.passedOn = append(d.passedOn, in(database, original.PassedOn)...)
		d.defaults = append(d.defaults, in(database, original.Defaults)...)
	}
	d.multiranges = append(d.multiranges, in(database, here.Multiranges)...)
	d.foreignParts = append(d.foreignParts, in(database, here.ForeignParts)...)
}

// open names all of them, because they are rights that logins did not have on the source.
func (d *differences) open(database string, closed []string) {
	if len(closed) > 0 {
		d.opened = append(d.opened, strings.Join(closed, ", ")+" in "+core.QuoteIdent(database))
	}
}

func (o *Orchestrator) noteDifferences(d *differences) {
	note := func(format string, names []string) {
		if len(names) > 0 {
			o.note(fmt.Sprintf(format, strings.Join(names, "; ")))
		}
	}
	note("These extensions belong to postgres here, whoever had them on the source, so only a superuser can update or drop them: %s.", d.extensions)
	note("Somebody other than the owner had passed on rights on these objects: %s. The rights are the same, but they count as given by the owner now, "+
		"so only the owner can take them away.", d.passedOn)
	note("These types came without their owner, because PostgreSQL before 17 doesn't write it into a dump, and belong to postgres: %s.", d.multiranges)
	note("The default privileges of the replaced database for these schemas did not carry over: %s. Set them again if objects made there later "+
		"should be open to other roles.", d.defaults)
	note("The rows of these partitions are on another server. They were neither imported nor counted: %s.", d.foreignParts)
	note("PostgreSQL and its extensions open these to everybody. The source had closed them, which the import doesn't carry over, so logins may use them "+
		"here that could not do so there: %s. Close them again with REVOKE if they should not.", d.opened)
	note("What the import changed in these databases could not be read, so it isn't named here: %s. It is about who owns extensions and types, who passed "+
		"rights on, and which parts of PostgreSQL the source had closed to other logins.", d.unread)
	*d = differences{}
}
