//go:build integration

// Integration test proving the table explorer works against a real Postgres:
// typed filter comparisons (the parameter cast, not text ordering), sorting,
// pagination, the bounded count, and browsing names ValidateIdentifier would
// refuse (public schema, a Prisma-style "User" table, reserved-word columns).
//
// Gated behind the "integration" build tag; skips unless INDIEPG_TEST_SOCKET
// points at a cluster provisioned with the indiepg_readonly and indiepg_admin
// login roles. Run via:
//
//	go test -tags integration ./internal/pg/ -run TestExploreRows_Integration -v
package pg

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
)

func TestExploreRows_Integration(t *testing.T) {
	sock := os.Getenv("INDIEPG_TEST_SOCKET")
	if sock == "" {
		t.Skip("set INDIEPG_TEST_SOCKET to a cluster provisioned with the indiepg roles")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	m := New(Options{Config: config.Config{
		PGSocketDir:      sock,
		StatementTimeout: 5 * time.Second,
	}})
	require.NoError(t, m.Connect(ctx))
	defer m.Close()

	// Seed a schema that exercises the hard cases via the privileged pool:
	// a Prisma-style quoted "User" table with a reserved-word "user" column,
	// mixed types, and NULLs.
	priv := m.PrivPool()
	require.NotNil(t, priv)
	seed := []string{
		`DROP TABLE IF EXISTS public."User"`,
		`CREATE TABLE public."User" (
			id bigint PRIMARY KEY,
			email text,
			"user" varchar(64),
			score numeric,
			created_at timestamptz NOT NULL DEFAULT now(),
			meta jsonb
		)`,
		`INSERT INTO public."User" (id, email, "user", score, meta)
		 SELECT i,
		        CASE WHEN i % 10 = 0 THEN NULL ELSE 'u' || i || '@example.com' END,
		        'name' || i,
		        i * 1.5,
		        CASE WHEN i % 2 = 0 THEN jsonb_build_object('n', i) ELSE NULL END
		 FROM generate_series(1, 25) AS i`,
		fmt.Sprintf(`GRANT SELECT ON public."User" TO %s`, ReadOnlyRole),
	}
	for _, stmt := range seed {
		_, err := priv.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	t.Cleanup(func() {
		_, _ = priv.Exec(context.Background(), `DROP TABLE IF EXISTS public."User"`)
	})

	db := defaultConnectDatabase

	t.Run("plain page with exact bounded count", func(t *testing.T) {
		page, err := m.ExploreRows(ctx, db, RowsRequest{Schema: "public", Table: "User", Limit: 10})
		require.NoError(t, err)
		require.Len(t, page.Rows, 10)
		require.Equal(t, int64(25), page.Total)
		require.Equal(t, "exact", page.TotalKind)
		require.Equal(t, "id", page.Columns[0].Name)
	})

	t.Run("numeric gt compares typed, not as text", func(t *testing.T) {
		// Text ordering would keep "9" > "10"; a typed compare must not.
		page, err := m.ExploreRows(ctx, db, RowsRequest{
			Schema: "public", Table: "User",
			Filters: []RowFilter{{Column: "id", Op: "gt", Value: "9"}},
		})
		require.NoError(t, err)
		require.Equal(t, int64(16), page.Total, "ids 10..25 — includes 10, which text ordering would drop")
		require.Equal(t, "exact", page.TotalKind)
	})

	t.Run("ilike, null checks, and IN on a reserved-word column", func(t *testing.T) {
		page, err := m.ExploreRows(ctx, db, RowsRequest{
			Schema: "public", Table: "User",
			Filters: []RowFilter{{Column: "email", Op: "is_null"}},
		})
		require.NoError(t, err)
		require.Equal(t, int64(2), page.Total, "ids 10 and 20")

		page, err = m.ExploreRows(ctx, db, RowsRequest{
			Schema: "public", Table: "User",
			Filters: []RowFilter{{Column: "email", Op: "ilike", Value: "U1@EXAMPLE.%"}},
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), page.Total)

		page, err = m.ExploreRows(ctx, db, RowsRequest{
			Schema: "public", Table: "User",
			Filters: []RowFilter{{Column: "user", Op: "in", Values: []string{"name3", "name7", "nope"}}},
		})
		require.NoError(t, err)
		require.Equal(t, int64(2), page.Total)
	})

	t.Run("sort and offset paginate deterministically", func(t *testing.T) {
		page, err := m.ExploreRows(ctx, db, RowsRequest{
			Schema: "public", Table: "User",
			Sort:  []RowSort{{Column: "id", Desc: true}},
			Limit: 5, Offset: 5,
		})
		require.NoError(t, err)
		require.Len(t, page.Rows, 5)
		// Descending ids 25..1, second page of 5 → first row id 20.
		require.EqualValues(t, 20, page.Rows[0][0])
	})

	t.Run("filter value that fails the cast surfaces as an exec error", func(t *testing.T) {
		_, err := m.ExploreRows(ctx, db, RowsRequest{
			Schema: "public", Table: "User",
			Filters: []RowFilter{{Column: "id", Op: "eq", Value: "not-a-number"}},
		})
		require.Error(t, err)
		require.Equal(t, core.CodeExec, core.CodeOf(err))
	})

	t.Run("missing table is a not-found, hostile names never execute", func(t *testing.T) {
		_, err := m.ExploreRows(ctx, db, RowsRequest{Schema: "public", Table: "no_such_table"})
		require.Error(t, err)
		require.Equal(t, core.CodeNotFound, core.CodeOf(err))

		// A quoted-injection "table name" is just a name that doesn't exist.
		_, err = m.ExploreRows(ctx, db, RowsRequest{
			Schema: "public", Table: `User"; DROP TABLE "User`,
		})
		require.Error(t, err)
		require.Equal(t, core.CodeNotFound, core.CodeOf(err))
	})

	t.Run("ListTables sees the table with estimates", func(t *testing.T) {
		tables, err := m.ListTables(ctx, db)
		require.NoError(t, err)
		var found bool
		for _, tb := range tables {
			if tb.Schema == "public" && tb.Name == "User" {
				found = true
			}
		}
		require.True(t, found, "public.User should be listed")
	})
}
