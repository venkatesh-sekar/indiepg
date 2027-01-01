package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// Row counts are taken in databases whose contents belong to somebody else. On
// this server a temporary login that is no superuser takes them (CountTarget). A
// source is counted with the login the operator gave for it, which may be a
// superuser and where indiepg creates no roles. Three rules hold for both, the
// same ones pg_dump keeps:
//
//   - names reach the server in the encoding they were quoted in (see
//     pinEncodingSQL);
//   - names in our statements are looked up in pg_catalog only (see pinned);
//   - a table is read with COPY, never with a SELECT. COPY reads the rows of one
//     plain table as they are and refuses anything else, while a SELECT is
//     planned with everything the table's owner attached to it;
//   - catalog columns are read one by one, never as a whole row converted to
//     json: some hold values of the owner's own types (pg_attribute.attmissingval,
//     pg_statistic.stavalues), and converting those is up to the type.

// pinned prefixes statements so that names in them resolve in pg_catalog only,
// whatever search_path the database or role is set to. psql sends a -c string as
// one transaction, so SET LOCAL covers the statements and leaves nothing behind
// on a connection a pooler may hand to somebody else. It cannot be used for
// statements PostgreSQL refuses in a transaction (CREATE/DROP DATABASE).
func pinned(sql string) string { return pinLocalSQL + "; " + sql }

const pinLocalSQL = "SET LOCAL search_path = pg_catalog, pg_temp"

// pinEncodingSQL comes first in every psql session. What we send is UTF-8; the
// owner of a database can set another client encoding for it, and both psql and
// the server would then read the names in our statements differently from how
// they were quoted.
const pinEncodingSQL = "SET client_encoding = 'UTF8'"

// copyAsStored makes COPY hand out the rows without converting their text, so a
// count never fails on a value that UTF-8 cannot express.
const copyAsStored = "WITH (ENCODING 'SQL_ASCII')"

// rowSecurityOffSQL makes reading a table fail when a row-security policy would
// hide rows from the connecting role, instead of returning a wrong count.
// Like pg_dump, it also reads a big table to its end whatever statement_timeout
// the database is set to.
const rowSecurityOffSQL = "SET LOCAL row_security = off; SET LOCAL statement_timeout = 0"

// tableListSQL lists every user BASE TABLE (what information_schema calls that:
// ordinary and partitioned tables the role may use, no temporary ones) as a JSON
// array of listedTable. "column" is the cheapest column to read; it is empty for
// a table without one, which COPY can read all the same. A source older than
// PostgreSQL 12 has no pg_attribute.attgenerated; there the unqualified name
// means the empty value of pre12, one level further out.
const tableListSQL = `SELECT coalesce(json_agg(json_build_object(
  'oid', c.oid::bigint, 'schema', n.nspname, 'name', c.relname, 'partitioned', c.relkind = 'p',
  'filtered', row_security_active(c.oid),
  'column', coalesce((SELECT a.attname FROM pg_catalog.pg_attribute a
     WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND attgenerated = ''
     ORDER BY CASE WHEN a.attlen > 0 THEN a.attlen ELSE 32767 END, a.attnum LIMIT 1), ''),
  'children', (SELECT coalesce(json_agg(i.inhrelid::bigint), '[]'::json)
     FROM pg_catalog.pg_inherits i WHERE i.inhparent = c.oid)
) ORDER BY n.nspname, c.relname), '[]'::json)
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
  CROSS JOIN (SELECT ''::"char" AS attgenerated) pre12
WHERE c.relkind IN ('r', 'p') AND c.relpersistence <> 't'
  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname !~ '^pg_toast'
  AND (pg_has_role(c.relowner, 'USAGE')
    OR has_table_privilege(c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')
    OR has_any_column_privilege(c.oid, 'SELECT, INSERT, UPDATE, REFERENCES'))`

// listedTable is one element of tableListSQL's array.
type listedTable struct {
	OID         uint32   `json:"oid"`
	Schema      string   `json:"schema"`
	Name        string   `json:"name"`
	Column      string   `json:"column"`
	Partitioned bool     `json:"partitioned"`
	Filtered    bool     `json:"filtered"` // row level security applies to the connected role
	Children    []uint32 `json:"children"`
}

// CountTarget counts every user table of a database on this server, like
// RowCountsByTable, but logged in as a temporary role that can read the tables
// and nothing more. Whatever a table's definition brings with it runs without
// superuser rights, should a statement of ours ever reach it.
func (e *engine) CountTarget(ctx context.Context, conn ConnInfo, database string) (map[TableKey]int64, error) {
	var counts map[TableKey]int64
	err := e.asReader(ctx, conn, database, func(reader ConnInfo) (err error) {
		counts, err = e.RowCountsByTable(ctx, reader, database)
		return err
	})
	return counts, err
}

// CheckTarget makes sure that CountTarget can log in, so that an import that could
// not be verified stops before it changes anything.
func (e *engine) CheckTarget(ctx context.Context, conn ConnInfo) error {
	return e.asReader(ctx, conn, "postgres", func(reader ConnInfo) error {
		_, err := e.psqlScalar(ctx, reader, "postgres", "SELECT 1")
		return err
	})
}

// asReader runs read with the connection of a temporary login that can read every
// table of the database, and removes the login afterwards.
func (e *engine) asReader(ctx context.Context, conn ConnInfo, database string, read func(ConnInfo) error) error {
	if err := core.ValidateCatalogName(database, "database"); err != nil {
		return err
	}
	login, err := newTempLogin("BYPASSRLS", readerConnections)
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
	// CONNECT is granted only where it is missing, which leaves the grants of all
	// other databases as they are.
	if err := e.runScript(ctx, conn, database, append(login.create(""),
		"GRANT pg_read_all_data TO "+login.role,
		fmt.Sprintf("DO $r$ BEGIN IF NOT has_database_privilege(%s, current_database(), 'CONNECT') THEN GRANT CONNECT ON DATABASE %s TO %s; END IF; END $r$",
			core.QuoteLiteral(login.role), core.QuoteIdent(database), login.role)), true); err != nil {
		return core.ExecError("preparing the row count of %s failed", core.QuoteIdent(database)).Wrap(err)
	}
	reader := conn
	reader.User, reader.Password = login.role, login.password
	reader.Host, reader.SSLMode = passwordHost(conn)
	err = read(reader)
	if err != nil && strings.Contains(errorStderr(err), "connection to server") {
		return core.ExecError("the row count could not log in to PostgreSQL as its temporary role").
			WithHint(passwordLoginHint(reader.Host)).WithDetail("stderr", errorStderr(err)).Wrap(err)
	}
	return err
}

// readerConnections leaves room for connections the server has not closed yet;
// the tables are read one after the other.
const readerConnections = 5

func parseTableList(raw string) ([]listedTable, error) {
	if raw == "" {
		raw = "[]"
	}
	var listed []listedTable
	if err := json.Unmarshal([]byte(raw), &listed); err != nil {
		return nil, core.InternalError("malformed table listing").Wrap(err)
	}
	return listed, nil
}

// copyTarget is the "table (column)" part of the COPY that reads t.
func copyTarget(t listedTable) string {
	target := core.QuoteQualified(t.Schema, t.Name)
	if t.Column != "" {
		target += " (" + core.QuoteIdent(t.Column) + ")"
	}
	return target
}

// rowSecurityAdvice says what to do about tables whose rows are hidden from the
// login. PostgreSQL's own hint is to lift FORCE ROW LEVEL SECURITY; the dump would
// then create the tables without it.
const rowSecurityAdvice = "Migrate as a superuser, or as a separate login that has BYPASSRLS and can read every table. " +
	"Do not turn row level security off on the tables for this: the copy would not have it either"

// checkRowSecurity refuses to count tables whose rows row level security may hide
// from the connected role. pg_dump refuses to dump them as well. A partitioned
// table stores no rows and is not read, so only its partitions matter.
func checkRowSecurity(listed []listedTable) error {
	var names []string
	for _, t := range listed {
		if t.Filtered && !t.Partitioned {
			names = append(names, core.QuoteQualified(t.Schema, t.Name))
		}
	}
	if len(names) == 0 {
		return nil
	}
	const shown = 5
	if len(names) > shown {
		names = append(names[:shown:shown], fmt.Sprintf("%d more", len(names)-shown))
	}
	return core.ValidationError("row level security applies to this login on %s, so it cannot read all rows. %s",
		strings.Join(names, ", "), rowSecurityAdvice)
}

// countTables returns the row count of every listed table. Like SELECT count(*),
// the count of a table includes the tables that inherit from it: its partitions
// and its children. read returns the rows stored in one table itself and is
// called once per table that stores any. Partitions that are foreign tables are
// left out: their rows live on another server, a dump does not hold them, and
// counting them would connect there with the logins the database's owner set up.
func countTables(listed []listedTable, read func(listedTable) (int64, error)) (map[TableKey]int64, error) {
	if err := checkRowSecurity(listed); err != nil {
		return nil, err
	}
	byOID := make(map[uint32]listedTable, len(listed))
	own := make(map[uint32]int64, len(listed))
	for _, t := range listed {
		byOID[t.OID] = t
		if t.Partitioned {
			continue // stores no rows itself
		}
		n, err := read(t)
		if err != nil {
			return nil, err
		}
		own[t.OID] = n
	}
	counts := make(map[TableKey]int64, len(listed))
	for _, t := range listed {
		// A table can inherit from the same ancestor along two lines; its rows
		// count once.
		var total int64
		seen := map[uint32]bool{}
		todo := []uint32{t.OID}
		for len(todo) > 0 {
			oid := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			if seen[oid] {
				continue
			}
			seen[oid] = true
			total += own[oid]
			todo = append(todo, byOID[oid].Children...)
		}
		counts[TableKey{Schema: t.Schema, Name: t.Name}] = total
	}
	return counts, nil
}
