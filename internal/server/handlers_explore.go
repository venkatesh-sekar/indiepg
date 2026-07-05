package server

import (
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// The table explorer surface: browse a database's tables and page through a
// table's rows with server-built (always parameter-bound) filters and sorts.
// Both endpoints are read-only — they ride the indiepg_readonly role and the
// read pool's statement_timeout — and are not audited, matching the query box.

// Request-shape ceilings. Filters/sorts beyond these are operator error, not a
// real browsing need; bounding them keeps a single request's work predictable.
const (
	maxExploreFilters = 20
	maxExploreSorts   = 5
	maxExploreInList  = 200
)

// tableResponse mirrors one table for the explorer's left rail.
type tableResponse struct {
	Schema      string `json:"schema"`
	Name        string `json:"name"`
	RowEstimate int64  `json:"row_estimate"`
	SizeBytes   int64  `json:"size_bytes"`
}

// handleListTables returns the user tables of one database. Read-only.
func (s *Server) handleListTables(w http.ResponseWriter, r *http.Request) {
	tables, err := s.pg.ListTables(r.Context(), pathParam(r, "name"))
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]tableResponse, 0, len(tables))
	for _, t := range tables {
		out = append(out, tableResponse{
			Schema:      t.Schema,
			Name:        t.Name,
			RowEstimate: t.RowEstimate,
			SizeBytes:   t.SizeBytes,
		})
	}
	writeData(w, http.StatusOK, out)
}

// exploreFilter is one column predicate from the SPA's filter builder.
type exploreFilter struct {
	Column string   `json:"column"`
	Op     string   `json:"op"`
	Value  string   `json:"value"`
	Values []string `json:"values,omitempty"`
}

// exploreSort is one ORDER BY term.
type exploreSort struct {
	Column string `json:"column"`
	Desc   bool   `json:"desc"`
}

// tableRowsRequest is the body for POST /api/databases/{name}/table-rows.
type tableRowsRequest struct {
	Schema  string          `json:"schema"`
	Table   string          `json:"table"`
	Filters []exploreFilter `json:"filters"`
	Sort    []exploreSort   `json:"sort"`
	Limit   int             `json:"limit"`
	Offset  int             `json:"offset"`
}

// exploreColumn mirrors one catalog column for the grid header and the filter
// builder's column/type dropdowns.
type exploreColumn struct {
	Name     string `json:"name"`
	DataType string `json:"data_type"`
	NotNull  bool   `json:"not_null"`
	Default  string `json:"default,omitempty"`
}

// tableRowsResult is one page of a table. Total is honest about its precision:
// total_kind is "exact", "estimate" (planner reltuples), or "at_least" (a
// filtered count that hit the bounded-count cap).
type tableRowsResult struct {
	Columns    []exploreColumn `json:"columns"`
	Rows       [][]any         `json:"rows"`
	RowCount   int             `json:"row_count"`
	Total      int64           `json:"total"`
	TotalKind  string          `json:"total_kind"`
	DurationMS int64           `json:"duration_ms"`
}

// handleTableRows returns one filtered/sorted page of a table. Read-only: the
// SQL is built server-side from catalog-validated identifiers with every value
// parameter-bound, and runs on the read-only role with a statement timeout.
func (s *Server) handleTableRows(w http.ResponseWriter, r *http.Request) {
	var req tableRowsRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}
	if req.Schema == "" || req.Table == "" {
		writeError(w, core.ValidationError("schema and table are required"))
		return
	}
	if len(req.Filters) > maxExploreFilters {
		writeError(w, core.ValidationError("too many filters (%d > %d)", len(req.Filters), maxExploreFilters))
		return
	}
	if len(req.Sort) > maxExploreSorts {
		writeError(w, core.ValidationError("too many sort columns (%d > %d)", len(req.Sort), maxExploreSorts))
		return
	}

	pgReq := pg.RowsRequest{
		Schema: req.Schema,
		Table:  req.Table,
		Limit:  req.Limit,
		Offset: req.Offset,
	}
	for _, f := range req.Filters {
		if len(f.Values) > maxExploreInList {
			writeError(w, core.ValidationError("filter on %q lists too many values (%d > %d)", f.Column, len(f.Values), maxExploreInList))
			return
		}
		pgReq.Filters = append(pgReq.Filters, pg.RowFilter{
			Column: f.Column, Op: f.Op, Value: f.Value, Values: f.Values,
		})
	}
	for _, so := range req.Sort {
		pgReq.Sort = append(pgReq.Sort, pg.RowSort{Column: so.Column, Desc: so.Desc})
	}

	t0 := time.Now()
	page, err := s.pg.ExploreRows(r.Context(), pathParam(r, "name"), pgReq)
	if err != nil {
		writeError(w, err)
		return
	}

	cols := make([]exploreColumn, len(page.Columns))
	for i, c := range page.Columns {
		cols[i] = exploreColumn{Name: c.Name, DataType: c.DataType, NotNull: c.NotNull, Default: c.Default}
	}
	writeData(w, http.StatusOK, tableRowsResult{
		Columns:    cols,
		Rows:       page.Rows,
		RowCount:   page.RowCount,
		Total:      page.Total,
		TotalKind:  page.TotalKind,
		DurationMS: time.Since(t0).Milliseconds(),
	})
}

// pathParam returns a chi URL parameter percent-decoded. chi matches on the
// escaped path, so a database named "my db" arrives as "my%20db"; catalog
// names may legitimately contain such characters. Falls back to the raw value
// if the escape sequence is malformed (validation downstream rejects it).
func pathParam(r *http.Request, key string) string {
	raw := chi.URLParam(r, key)
	if dec, err := url.PathUnescape(raw); err == nil {
		return dec
	}
	return raw
}
