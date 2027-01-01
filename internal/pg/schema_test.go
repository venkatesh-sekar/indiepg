package pg

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// compile-time assertion: a pgxpool.Pool is a usable read-only queryier.
var _ queryier = (*pgxpool.Pool)(nil)

func TestListDatabases_NotConnected(t *testing.T) {
	m := New(Options{Config: config.Default()})
	_, err := m.ListDatabases(context.Background())
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

// failingList answers each query for the list with the next of these errors.
type failingList struct {
	queryier
	errs []error
}

type failedRows struct {
	pgx.Rows
	err error
}

func (failedRows) Next() bool   { return false }
func (failedRows) Close()       {}
func (r failedRows) Err() error { return r.err }

func (f *failingList) Query(context.Context, string, ...any) (pgx.Rows, error) {
	err := f.errs[0]
	f.errs = f.errs[1:]
	return failedRows{err: err}, nil
}

func TestListDatabases_DeletedMeanwhile(t *testing.T) {
	gone, gone17, other := &pgconn.PgError{Code: "3D000"}, &pgconn.PgError{Code: "42704"}, &pgconn.PgError{Code: "57014"}
	for name, tc := range map[string]struct {
		errs []error
		left int
		want error
	}{
		"none":            {errs: []error{nil, nil}, left: 1},
		"two in a row":    {errs: []error{gone, gone17, nil}},
		"again and again": {errs: []error{gone, gone, gone, nil}, left: 1, want: gone},
		"another error":   {errs: []error{other, nil}, left: 1, want: other},
	} {
		t.Run(name, func(t *testing.T) {
			q := &failingList{errs: tc.errs}
			_, err := listDatabases(context.Background(), q)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
			require.Len(t, q.errs, tc.left)
		})
	}
}

func TestListTables_InvalidDatabase(t *testing.T) {
	m := New(Options{Config: config.Default()})
	// Catalog-name rules: an existing database may carry spaces/hyphens/mixed
	// case, so only true impossibilities (empty, control chars, overlength) are
	// validation errors.
	_, err := m.ListTables(context.Background(), "bad\nname")
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))

	_, err = m.ListTables(context.Background(), "")
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

func TestListTables_NotConnected(t *testing.T) {
	m := New(Options{Config: config.Default()})
	_, err := m.ListTables(context.Background(), "mydb")
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

func TestDescribeTable_ValidationOrder(t *testing.T) {
	m := New(Options{Config: config.Default()})

	tests := []struct {
		name            string
		db, schema, tbl string
		wantCode        core.Code
	}{
		// Catalog-name rules: these name EXISTING objects, so only true
		// impossibilities are validation errors. Real-world names ("public",
		// Prisma's "User", hyphens, spaces) pass validation and proceed to the
		// not-connected guard (CodeInternal here, no live cluster in tests).
		{"empty database", "", "app", "users", core.CodeValidation},
		{"control-char schema", "appdb", "pub\nlic", "users", core.CodeValidation},
		{"empty table", "appdb", "app", "", core.CodeValidation},
		{"overlong table", "appdb", "app", strings.Repeat("x", 64), core.CodeValidation},
		{"public schema browsable", "appdb", "public", "users", core.CodeInternal},
		{"prisma User table browsable", "appdb", "public", "User", core.CodeInternal},
		{"hyphenated database browsable", "my-app", "public", "users", core.CodeInternal},
		{"reserved-word table browsable", "appdb", "public", "select", core.CodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := m.DescribeTable(context.Background(), tt.db, tt.schema, tt.tbl)
			require.Error(t, err)
			require.Equal(t, tt.wantCode, core.CodeOf(err))
		})
	}
}

func TestDescribeTable_NotConnected(t *testing.T) {
	m := New(Options{Config: config.Default()})
	// all identifiers valid (non-reserved) so validation passes and we reach the
	// not-connected guard.
	_, err := m.DescribeTable(context.Background(), "appdb", "app", "users")
	require.Error(t, err)
	require.Equal(t, core.CodeInternal, core.CodeOf(err))
}

// TestSchemaSQLConstants guards the catalog queries: they must filter out
// system schemas, bind user input as parameters where applicable, and never
// touch templates/non-connectable databases.
func TestSchemaSQLConstants(t *testing.T) {
	require.Contains(t, listDatabasesSQL, "datistemplate = false")
	require.Contains(t, listDatabasesSQL, "datallowconn = true")
	require.Contains(t, listDatabasesSQL, "pg_database_size")

	require.Contains(t, listTablesSQL, "information_schema")
	require.Contains(t, listTablesSQL, "pg_catalog")
	require.Contains(t, listTablesSQL, "pg_total_relation_size")
	// only ordinary + partitioned tables.
	require.Contains(t, listTablesSQL, "relkind IN ('r', 'p')")

	// describe queries bind schema/table positionally — no interpolation.
	require.Contains(t, describeColumnsSQL, "n.nspname = $1")
	require.Contains(t, describeColumnsSQL, "c.relname = $2")
	require.Contains(t, describeColumnsSQL, "format_type")
	require.Contains(t, describeTableMetaSQL, "n.nspname = $1")
	require.Contains(t, describeTableMetaSQL, "c.relname = $2")

	// no raw user identifier should ever be string-concatenated: the only $1/$2
	// placeholders are the binding mechanism.
	require.False(t, strings.Contains(describeColumnsSQL, "'%s'"))
}
