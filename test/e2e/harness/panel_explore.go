//go:build e2e

package harness

import "net/url"

// TableRows is one page from POST /api/databases/{db}/table-rows (the Data
// page). The panel serves it over its dedicated read-only Postgres role, so a
// successful read proves that role holds SELECT on the table — the grant the
// panel-read heal and creator default privileges are responsible for.
type TableRows struct {
	Rows      [][]any `json:"rows"`
	RowCount  int     `json:"row_count"`
	Total     int64   `json:"total"`
	TotalKind string  `json:"total_kind"`
}

// TableRows reads the first page (up to the panel's 500-row cap) of
// schema.table in database db through the panel's Data API.
func (p *Panel) TableRows(db, schema, table string) (TableRows, error) {
	var out TableRows
	err := p.POST("/api/databases/"+url.PathEscape(db)+"/table-rows",
		map[string]any{"schema": schema, "table": table, "limit": 500}, &out)
	return out, err
}
