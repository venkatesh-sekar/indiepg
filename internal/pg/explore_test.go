package pg

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// testColumns is a realistic catalog description: mixed types, a mixed-case
// (Prisma-style) column, and a reserved-word column name.
var testColumns = []ColumnInfo{
	{Name: "id", DataType: "bigint"},
	{Name: "email", DataType: "text"},
	{Name: "createdAt", DataType: "timestamp with time zone"},
	{Name: "user", DataType: "character varying(255)"},
	{Name: "meta", DataType: "jsonb"},
}

func TestBuildRowsQuery_Basic(t *testing.T) {
	rowsSQL, countSQL, args, err := buildRowsQuery(RowsRequest{
		Schema: "public", Table: "users",
	}, testColumns)
	require.NoError(t, err)
	require.Empty(t, args)
	require.Equal(t, `SELECT * FROM "public"."users" LIMIT 100 OFFSET 0`, rowsSQL)
	// The count is bounded — never a bare COUNT(*) over the whole table.
	require.Contains(t, countSQL, "SELECT count(*) FROM (")
	require.Contains(t, countSQL, "LIMIT 50001")
}

func TestBuildRowsQuery_FiltersCastTheParameterNotTheColumn(t *testing.T) {
	rowsSQL, countSQL, args, err := buildRowsQuery(RowsRequest{
		Schema: "public", Table: "users",
		Filters: []RowFilter{
			{Column: "id", Op: "gt", Value: "9"},
			{Column: "email", Op: "ilike", Value: "%@gmail.com"},
		},
	}, testColumns)
	require.NoError(t, err)
	require.Equal(t, []any{"9", "%@gmail.com"}, args)
	// Typed comparison: the PARAMETER is cast to the column type so 10 > 9
	// compares numerically, not as text.
	require.Contains(t, rowsSQL, `"id" > ($1)::bigint`)
	// Pattern match runs on the column's text form (works for any type).
	require.Contains(t, rowsSQL, `"email"::text ILIKE $2`)
	require.Contains(t, rowsSQL, " WHERE ")
	require.Contains(t, rowsSQL, " AND ")
	// The count shares the same WHERE + args.
	require.Contains(t, countSQL, `"id" > ($1)::bigint`)
	require.Contains(t, countSQL, `"email"::text ILIKE $2`)
}

func TestBuildRowsQuery_NullAndInOps(t *testing.T) {
	rowsSQL, _, args, err := buildRowsQuery(RowsRequest{
		Schema: "public", Table: "users",
		Filters: []RowFilter{
			{Column: "meta", Op: "is_null"},
			{Column: "id", Op: "in", Values: []string{"1", "2", "3"}},
		},
	}, testColumns)
	require.NoError(t, err)
	// is_null binds nothing; in binds the whole list as one text[] arg.
	require.Len(t, args, 1)
	require.Equal(t, []string{"1", "2", "3"}, args[0])
	require.Contains(t, rowsSQL, `"meta" IS NULL`)
	require.Contains(t, rowsSQL, `"id" = ANY(SELECT v::bigint FROM unnest($1::text[])`)
}

func TestBuildRowsQuery_SortQuotedAndNullsLast(t *testing.T) {
	rowsSQL, countSQL, _, err := buildRowsQuery(RowsRequest{
		Schema: "public", Table: "users",
		Sort: []RowSort{{Column: "createdAt", Desc: true}, {Column: "id"}},
	}, testColumns)
	require.NoError(t, err)
	require.Contains(t, rowsSQL, `ORDER BY "createdAt" DESC NULLS LAST, "id" ASC NULLS LAST`)
	// ORDER BY is wasted work for a count — it must not leak into it.
	require.NotContains(t, countSQL, "ORDER BY")
}

func TestBuildRowsQuery_RejectsUnknownColumnAndOp(t *testing.T) {
	// The catalog column set is the allowlist: a column that isn't on the
	// table is refused before any SQL is built, whatever it contains.
	_, _, _, err := buildRowsQuery(RowsRequest{
		Schema: "public", Table: "users",
		Filters: []RowFilter{{Column: `id"; DROP TABLE x; --`, Op: "eq", Value: "1"}},
	}, testColumns)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))

	_, _, _, err = buildRowsQuery(RowsRequest{
		Schema: "public", Table: "users",
		Sort: []RowSort{{Column: "nope"}},
	}, testColumns)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))

	_, _, _, err = buildRowsQuery(RowsRequest{
		Schema: "public", Table: "users",
		Filters: []RowFilter{{Column: "id", Op: "between", Value: "1"}},
	}, testColumns)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

func TestBuildRowsQuery_ValuesNeverInSQLText(t *testing.T) {
	// A hostile filter VALUE is only ever a bound parameter — the SQL text
	// must not contain it no matter what it looks like.
	hostile := `'; DROP TABLE users; --`
	rowsSQL, countSQL, args, err := buildRowsQuery(RowsRequest{
		Schema: "public", Table: "users",
		Filters: []RowFilter{{Column: "email", Op: "eq", Value: hostile}},
	}, testColumns)
	require.NoError(t, err)
	require.Equal(t, []any{hostile}, args)
	require.NotContains(t, rowsSQL, "DROP TABLE")
	require.NotContains(t, countSQL, "DROP TABLE")
}

func TestBuildRowsQuery_QuotesReservedAndMixedCaseIdentifiers(t *testing.T) {
	rowsSQL, _, _, err := buildRowsQuery(RowsRequest{
		Schema: "public", Table: "User", // Prisma-style
		Filters: []RowFilter{{Column: "user", Op: "eq", Value: "bob"}},
		Sort:    []RowSort{{Column: "createdAt"}},
	}, testColumns)
	require.NoError(t, err)
	require.Contains(t, rowsSQL, `FROM "public"."User"`)
	require.Contains(t, rowsSQL, `"user" = ($1)::character varying(255)`)
	require.Contains(t, rowsSQL, `"createdAt" ASC`)
}

func TestBuildRowsQuery_LimitClampAndOffset(t *testing.T) {
	// Zero limit → default page size.
	rowsSQL, _, _, err := buildRowsQuery(RowsRequest{Schema: "s", Table: "t"}, testColumns)
	require.NoError(t, err)
	require.Contains(t, rowsSQL, "LIMIT 100 OFFSET 0")

	// Oversized limit → clamped to the ceiling, not rejected (dumb-proof).
	rowsSQL, _, _, err = buildRowsQuery(RowsRequest{Schema: "s", Table: "t", Limit: 10_000, Offset: 200}, testColumns)
	require.NoError(t, err)
	require.Contains(t, rowsSQL, "LIMIT 500 OFFSET 200")

	// Negative offset is meaningless → validation error.
	_, _, _, err = buildRowsQuery(RowsRequest{Schema: "s", Table: "t", Offset: -1}, testColumns)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

func TestBuildRowsQuery_EmptyInList(t *testing.T) {
	_, _, _, err := buildRowsQuery(RowsRequest{
		Schema: "s", Table: "t",
		Filters: []RowFilter{{Column: "id", Op: "in"}},
	}, testColumns)
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

func TestBuildRowsQuery_LimitNeverUsesParameterInterpolation(t *testing.T) {
	// LIMIT/OFFSET are integers formatted from validated ints — ensure no
	// stray %d/%s escaped into the final SQL.
	rowsSQL, countSQL, _, err := buildRowsQuery(RowsRequest{Schema: "s", Table: "t", Limit: 50, Offset: 100}, testColumns)
	require.NoError(t, err)
	require.False(t, strings.ContainsAny(rowsSQL, "%"))
	require.False(t, strings.Contains(countSQL, "%"))
}

func TestExploreRows_NotConnected(t *testing.T) {
	m := New(Options{Config: config.Default()})
	_, err := m.ExploreRows(context.Background(), "appdb", RowsRequest{Schema: "public", Table: "users"})
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

func TestExploreRows_InvalidNames(t *testing.T) {
	m := New(Options{Config: config.Default()})
	_, err := m.ExploreRows(context.Background(), "appdb", RowsRequest{Schema: "", Table: "users"})
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

// "permission denied" on a row fetch is the panel's read role missing a grant,
// not a broken query: it is tagged so the Data page can offer the repair.
func TestRowsError_tagsMissingPanelGrant(t *testing.T) {
	denied := &pgconn.PgError{Severity: "ERROR", Code: "42501", Message: "permission denied for table orders"}
	err := rowsError("fetching rows failed", "appdb", fmt.Errorf("query: %w", denied))
	var ce *core.Error
	require.ErrorAs(t, err, &ce)
	require.Equal(t, core.CodeExec, ce.Code)
	require.Contains(t, ce.Message, "permission denied for table orders")
	require.Equal(t, RepairPanelRead, ce.Details["repair"])
	require.Contains(t, ce.Hint, `"appdb"`)

	other := rowsError("fetching rows failed", "appdb", &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"})
	require.ErrorAs(t, other, &ce)
	require.Nil(t, ce.Details)
	require.Empty(t, ce.Hint)
}
