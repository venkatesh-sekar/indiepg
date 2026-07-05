package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/store"
	"github.com/venkatesh-sekar/indiepg/internal/telemetry"
)

type analyticsRange struct {
	Key    string
	Label  string
	Window time.Duration
	Bucket time.Duration
}

var analyticsRanges = []analyticsRange{
	{Key: "1h", Label: "1 hour", Window: time.Hour, Bucket: time.Minute},
	{Key: "6h", Label: "6 hours", Window: 6 * time.Hour, Bucket: 5 * time.Minute},
	{Key: "24h", Label: "24 hours", Window: 24 * time.Hour, Bucket: 15 * time.Minute},
	{Key: "7d", Label: "7 days", Window: 7 * 24 * time.Hour, Bucket: 2 * time.Hour},
	{Key: "30d", Label: "30 days", Window: 30 * 24 * time.Hour, Bucket: 8 * time.Hour},
}

type analyticsData struct {
	Range       string                  `json:"range"`
	RangeLabel  string                  `json:"range_label"`
	From        time.Time               `json:"from"`
	To          time.Time               `json:"to"`
	BucketSecs  int64                   `json:"bucket_seconds"`
	Series      []analyticsSeries       `json:"series"`
	SlowQueries analyticsSlowQueryBlock `json:"slow_queries"`
}

type analyticsSeries struct {
	Metric string                 `json:"metric"`
	Label  string                 `json:"label"`
	Unit   string                 `json:"unit"`
	Points []store.TelemetryPoint `json:"points"`
	Latest float64                `json:"latest"`
	Avg    float64                `json:"avg"`
	Min    float64                `json:"min"`
	Max    float64                `json:"max"`
}

type analyticsSlowQueryBlock struct {
	Available bool                 `json:"available"`
	Reason    string               `json:"reason,omitempty"`
	Rows      []analyticsSlowQuery `json:"rows"`
}

type analyticsSlowQuery struct {
	QueryID    string  `json:"query_id"`
	Query      string  `json:"query"`
	Calls      int64   `json:"calls"`
	TotalMS    float64 `json:"total_ms"`
	MeanMS     float64 `json:"mean_ms"`
	MaxMS      float64 `json:"max_ms"`
	Rows       int64   `json:"rows"`
	SharedRead int64   `json:"shared_blks_read"`
}

var analyticsMetricSpecs = []struct {
	metric string
	label  string
	unit   string
}{
	{telemetry.MetricCPUPercent, "CPU", "%"},
	{telemetry.MetricConnections, "Connections", "connections"},
	{telemetry.MetricTPS, "Transactions", "tx/s"},
	{telemetry.MetricCacheHitRatio, "Cache hit", "ratio"},
}

func (s *Server) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	ar, err := parseAnalyticsRange(r.URL.Query().Get("range"))
	if err != nil {
		writeError(w, err)
		return
	}

	to := time.Now().UTC()
	from := to.Add(-ar.Window)
	series := make([]analyticsSeries, 0, len(analyticsMetricSpecs))
	for _, spec := range analyticsMetricSpecs {
		points, err := s.store.AggregateSamples(r.Context(), spec.metric, from, ar.Bucket)
		if err != nil {
			writeError(w, err)
			return
		}
		series = append(series, buildAnalyticsSeries(spec.metric, spec.label, spec.unit, points))
	}

	writeData(w, http.StatusOK, analyticsData{
		Range:       ar.Key,
		RangeLabel:  ar.Label,
		From:        from,
		To:          to,
		BucketSecs:  int64(ar.Bucket.Seconds()),
		Series:      series,
		SlowQueries: s.slowQueries(r.Context()),
	})
}

func parseAnalyticsRange(raw string) (analyticsRange, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		key = "24h"
	}
	for _, ar := range analyticsRanges {
		if ar.Key == key {
			return ar, nil
		}
	}
	return analyticsRange{}, core.ValidationError("unsupported analytics range %q", raw).
		WithHint("choose one of 1h, 6h, 24h, 7d, or 30d")
}

func buildAnalyticsSeries(metric, label, unit string, points []store.TelemetryPoint) analyticsSeries {
	out := analyticsSeries{Metric: metric, Label: label, Unit: unit, Points: points}
	if len(points) == 0 {
		return out
	}
	out.Latest = points[len(points)-1].Value
	out.Min = points[0].Min
	out.Max = points[0].Max
	var weighted float64
	var count int
	for _, p := range points {
		if p.Min < out.Min {
			out.Min = p.Min
		}
		if p.Max > out.Max {
			out.Max = p.Max
		}
		weighted += p.Value * float64(p.Count)
		count += p.Count
	}
	if count > 0 {
		out.Avg = weighted / float64(count)
	}
	return out
}

func (s *Server) slowQueries(ctx context.Context) analyticsSlowQueryBlock {
	pool := s.pg.ReadPool()
	if pool == nil {
		return analyticsSlowQueryBlock{Available: false, Reason: "Postgres is not connected."}
	}

	var installed bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_stat_statements')`).Scan(&installed); err != nil {
		return analyticsSlowQueryBlock{Available: false, Reason: "Could not check pg_stat_statements."}
	}
	if !installed {
		return analyticsSlowQueryBlock{Available: false, Reason: "pg_stat_statements is not enabled in this database."}
	}

	const q = `
SELECT queryid::text,
       left(regexp_replace(query, '\s+', ' ', 'g'), 500) AS query,
       calls::bigint,
       total_exec_time::float8,
       mean_exec_time::float8,
       max_exec_time::float8,
       rows::bigint,
       shared_blks_read::bigint
FROM pg_stat_statements
WHERE calls > 0
  AND query NOT ILIKE '%pg_stat_statements%'
ORDER BY mean_exec_time DESC
LIMIT 10`
	rows, err := pool.Query(ctx, q)
	if err != nil {
		if isUndefinedPGStatStatements(err) {
			return analyticsSlowQueryBlock{Available: false, Reason: "pg_stat_statements stats are not readable yet."}
		}
		return analyticsSlowQueryBlock{Available: false, Reason: "Could not read slow-query stats."}
	}
	defer rows.Close()

	out := analyticsSlowQueryBlock{Available: true}
	for rows.Next() {
		var row analyticsSlowQuery
		if err := rows.Scan(&row.QueryID, &row.Query, &row.Calls, &row.TotalMS, &row.MeanMS, &row.MaxMS, &row.Rows, &row.SharedRead); err != nil {
			return analyticsSlowQueryBlock{Available: false, Reason: "Could not scan slow-query stats."}
		}
		out.Rows = append(out.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return analyticsSlowQueryBlock{Available: false, Reason: "Could not read slow-query stats."}
	}
	return out
}

func isUndefinedPGStatStatements(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42703")
}
