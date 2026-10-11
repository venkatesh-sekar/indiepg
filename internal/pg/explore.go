package pg

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// insufficientPrivilege is SQLSTATE 42501.
const insufficientPrivilege = "42501"

// RepairPanelRead is the error detail value ("repair" key) that tells the SPA a
// failure is the panel's read role lacking a grant, which the "Grant panel read
// access" action (Manager.EnsurePanelRead) fixes.
const RepairPanelRead = "panel_read"

// rowsError wraps a row-fetch failure. "permission denied" is the panel's read
// role missing a grant on a database created or changed outside the grant
// paths; it is tagged so the Data page can offer the one-click repair instead of
// a bare SQL error.
func rowsError(what, database string, err error) error {
	out := core.ExecError("%s: %s", what, firstLine(err.Error()))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == insufficientPrivilege {
		return out.
			WithHint(fmt.Sprintf("the panel's read-only role has no read access to this table; grant it panel read access to %q (SELECT only, no write access)", database)).
			WithDetail("repair", RepairPanelRead)
	}
	return out
}

// The table explorer: server-side filtered/sorted/paginated row browsing for
// the Data page. Everything here rides the read-only path (indiepg_readonly
// role, in a READ ONLY transaction with a local statement_timeout that is
// always rolled back, via acquireRead). SQL is built from validated,
// QuoteIdent-quoted identifiers with every user value bound as a parameter —
// a filter value can never reach the SQL text.

// Explore paging bounds. The limit ceiling keeps a single page bounded in
// panel memory; countCap bounds the row-count probe so a huge table never
// pays a full COUNT(*) — past the cap the count is reported as inexact.
const (
	exploreDefaultLimit = 100
	exploreMaxLimit     = 500
	exploreCountCap     = 50_000
)

// RowFilter is one column predicate. Value carries the operand for scalar ops;
// Values carries the operand list for "in". For is_null/not_null both are
// ignored.
type RowFilter struct {
	Column string
	Op     string
	Value  string
	Values []string
}

// RowSort is one ORDER BY term.
type RowSort struct {
	Column string
	Desc   bool
}

// RowsRequest describes one page of a table to fetch.
type RowsRequest struct {
	Schema  string
	Table   string
	Filters []RowFilter
	Sort    []RowSort
	Limit   int
	Offset  int
}

// RowsPage is one fetched page plus the column metadata and an honest row
// count: TotalKind reports how Total should be read — "exact" (counted),
// "estimate" (planner reltuples; unfiltered table past the count cap), or
// "at_least" (filtered count hit the cap).
type RowsPage struct {
	Columns   []ColumnInfo
	Rows      [][]any
	RowCount  int
	Total     int64
	TotalKind string
}

// filterOps maps the wire operator names to SQL templates. %[1]s is the quoted
// column, %[2]s the bound parameter placeholder, %[3]s the column's catalog
// type. Comparisons cast the PARAMETER to the column's type so numeric/date
// filters compare typed values, not text (where "10" < "9"). like/ilike
// compare on the column's text form instead so any column type is matchable.
var filterOps = map[string]string{
	"eq":       "%[1]s = (%[2]s)::%[3]s",
	"neq":      "%[1]s <> (%[2]s)::%[3]s",
	"gt":       "%[1]s > (%[2]s)::%[3]s",
	"gte":      "%[1]s >= (%[2]s)::%[3]s",
	"lt":       "%[1]s < (%[2]s)::%[3]s",
	"lte":      "%[1]s <= (%[2]s)::%[3]s",
	"like":     "%[1]s::text LIKE %[2]s",
	"ilike":    "%[1]s::text ILIKE %[2]s",
	"is_null":  "%[1]s IS NULL",
	"not_null": "%[1]s IS NOT NULL",
	"in":       "%[1]s = ANY(SELECT v::%[3]s FROM unnest(%[2]s::text[]) AS u(v))",
}

// buildRowsQuery renders req into the page-fetch SQL, the bounded count SQL,
// and the shared bound args. columns is the table's catalog column set; every
// filter/sort column must name one of them (the catalog is the allowlist), and
// the column's catalog type drives the parameter casts. Pure — no I/O — so the
// SQL/args contract is unit-testable.
func buildRowsQuery(req RowsRequest, columns []ColumnInfo) (rowsSQL, countSQL string, args []any, err error) {
	types := make(map[string]string, len(columns))
	for _, c := range columns {
		types[c.Name] = c.DataType
	}

	from := core.QuoteQualified(req.Schema, req.Table)

	var where []string
	for _, f := range req.Filters {
		colType, ok := types[f.Column]
		if !ok {
			return "", "", nil, core.ValidationError("unknown filter column %q", f.Column).
				WithHint("filter columns must exist on the table")
		}
		tmpl, ok := filterOps[f.Op]
		if !ok {
			return "", "", nil, core.ValidationError("unknown filter operator %q", f.Op).
				WithHint("supported: eq, neq, gt, gte, lt, lte, like, ilike, in, is_null, not_null")
		}

		quoted := core.QuoteIdent(f.Column)
		switch f.Op {
		case "is_null", "not_null":
			where = append(where, fmt.Sprintf(tmpl, quoted))
		case "in":
			if len(f.Values) == 0 {
				return "", "", nil, core.ValidationError("filter on %q: \"in\" needs at least one value", f.Column)
			}
			args = append(args, f.Values)
			where = append(where, fmt.Sprintf(tmpl, quoted, fmt.Sprintf("$%d", len(args)), colType))
		default:
			args = append(args, f.Value)
			where = append(where, fmt.Sprintf(tmpl, quoted, fmt.Sprintf("$%d", len(args)), colType))
		}
	}

	var b strings.Builder
	b.WriteString("SELECT * FROM ")
	b.WriteString(from)
	if len(where) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(where, " AND "))
	}

	// The count subquery shares the WHERE and its args but not ORDER BY/LIMIT.
	countSQL = fmt.Sprintf(
		"SELECT count(*) FROM (%s LIMIT %d) AS bounded_count",
		b.String(), exploreCountCap+1,
	)

	if len(req.Sort) > 0 {
		terms := make([]string, 0, len(req.Sort))
		for _, s := range req.Sort {
			if _, ok := types[s.Column]; !ok {
				return "", "", nil, core.ValidationError("unknown sort column %q", s.Column).
					WithHint("sort columns must exist on the table")
			}
			dir := "ASC"
			if s.Desc {
				dir = "DESC"
			}
			terms = append(terms, fmt.Sprintf("%s %s NULLS LAST", core.QuoteIdent(s.Column), dir))
		}
		b.WriteString(" ORDER BY ")
		b.WriteString(strings.Join(terms, ", "))
	}

	limit := req.Limit
	if limit <= 0 {
		limit = exploreDefaultLimit
	}
	if limit > exploreMaxLimit {
		limit = exploreMaxLimit
	}
	offset := req.Offset
	if offset < 0 {
		return "", "", nil, core.ValidationError("offset cannot be negative")
	}
	fmt.Fprintf(&b, " LIMIT %d OFFSET %d", limit, offset)

	return b.String(), countSQL, args, nil
}

// ExploreRows fetches one filtered/sorted page of a table plus an honest total
// for pagination. The table's catalog description is fetched first: it is both
// the column-name allowlist for filters/sorts and the column metadata returned
// to the UI. Everything runs on a read-only connection to the target database.
func (m *Manager) ExploreRows(ctx context.Context, database string, req RowsRequest) (*RowsPage, error) {
	// DescribeTable validates database/schema/table (catalog-name rules) and
	// returns CodeNotFound for a missing table before any SQL is built.
	info, err := m.DescribeTable(ctx, database, req.Schema, req.Table)
	if err != nil {
		return nil, err
	}

	rowsSQL, countSQL, args, err := buildRowsQuery(req, info.Columns)
	if err != nil {
		return nil, err
	}

	conn, release, err := m.acquireRead(ctx, database)
	if err != nil {
		return nil, err
	}
	defer release()

	rows, err := conn.Query(ctx, rowsSQL, args...)
	if err != nil {
		return nil, rowsError("fetching rows failed", database, err)
	}
	defer rows.Close()

	page := &RowsPage{Columns: info.Columns, Rows: [][]any{}}
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, rowsError("reading row failed", database, err)
		}
		row := make([]any, len(vals))
		for i, v := range vals {
			row[i] = normalizeValue(v)
		}
		page.Rows = append(page.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, rowsError("reading rows failed", database, err)
	}
	page.RowCount = len(page.Rows)

	// Bounded count: exact under the cap; past it fall back to the planner
	// estimate (unfiltered) or an "at_least" floor (filtered) rather than
	// paying a full COUNT(*) on a huge table.
	var counted int64
	if err := conn.QueryRow(ctx, countSQL, args...).Scan(&counted); err != nil {
		return nil, rowsError("counting rows failed", database, err)
	}
	switch {
	case counted <= exploreCountCap:
		page.Total, page.TotalKind = counted, "exact"
	case len(req.Filters) == 0 && info.RowEstimate > exploreCountCap:
		page.Total, page.TotalKind = info.RowEstimate, "estimate"
	default:
		page.Total, page.TotalKind = exploreCountCap, "at_least"
	}
	return page, nil
}
