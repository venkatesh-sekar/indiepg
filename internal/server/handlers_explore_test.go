package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// The explorer endpoints are behind requireAuth like every other /api route.
func TestExplore_RequiresAuth(t *testing.T) {
	srv, _ := newTestServer(t)

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/databases/appdb/tables"},
		{http.MethodPost, "/api/databases/appdb/table-rows"},
	} {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(tc.method, tc.path, nil)
		srv.Handler().ServeHTTP(rec, r)
		require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s", tc.method, tc.path)
	}
}

// Request-shape validation fails fast, before any Postgres work: the test
// server has no live cluster, so anything past validation would surface as a
// 500 — a 400 here proves the gate fired first.
func TestTableRows_RequestValidation(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)

	manyFilters := make([]map[string]any, maxExploreFilters+1)
	for i := range manyFilters {
		manyFilters[i] = map[string]any{"column": "id", "op": "eq", "value": "1"}
	}
	manySorts := make([]map[string]any, maxExploreSorts+1)
	for i := range manySorts {
		manySorts[i] = map[string]any{"column": "id"}
	}
	manyValues := make([]string, maxExploreInList+1)
	for i := range manyValues {
		manyValues[i] = "x"
	}

	cases := []struct {
		name string
		body any
	}{
		{"missing schema and table", map[string]any{}},
		{"missing table", map[string]any{"schema": "public"}},
		{"unknown JSON field", map[string]any{"schema": "public", "table": "users", "nope": 1}},
		{"too many filters", map[string]any{"schema": "public", "table": "users", "filters": manyFilters}},
		{"too many sorts", map[string]any{"schema": "public", "table": "users", "sort": manySorts}},
		{"oversized in-list", map[string]any{
			"schema": "public", "table": "users",
			"filters": []map[string]any{{"column": "id", "op": "in", "values": manyValues}},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := authedRequest(t, srv, http.MethodPost, "/api/databases/appdb/table-rows", token, tc.body)
			require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
		})
	}
}

// A database path segment with an encoded control character is decoded by
// pathParam and then refused by catalog-name validation — 400, not a 500 from
// deeper in the stack.
func TestListTables_RejectsControlCharDatabase(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)

	rec := authedRequest(t, srv, http.MethodGet, "/api/databases/bad%0Aname/tables", token, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
}
