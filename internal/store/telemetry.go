package store

import (
	"context"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// InsertSample buffers a single telemetry sample for the in-panel dashboard.
func (s *Store) InsertSample(ctx context.Context, sample TelemetrySample) error {
	ts := nowRFC3339()
	if !sample.TS.IsZero() {
		ts = sample.TS.UTC().Format(time.RFC3339Nano)
	}
	labels := sample.Labels
	if labels == "" {
		labels = "{}"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO telemetry_buffer (ts, metric, value, labels) VALUES (?, ?, ?, ?)`,
		ts, sample.Metric, sample.Value, labels)
	if err != nil {
		return core.InternalError("insert telemetry sample").Wrap(err)
	}
	return nil
}

// RecentSamples returns buffered samples for a metric since the given time,
// oldest first. A zero since returns all buffered samples for the metric.
func (s *Store) RecentSamples(ctx context.Context, metric string, since time.Time) ([]TelemetrySample, error) {
	query := `SELECT id, ts, metric, value, labels FROM telemetry_buffer
		WHERE metric = ? AND ts >= ? ORDER BY ts ASC`
	sinceArg := "0000-01-01T00:00:00Z"
	if !since.IsZero() {
		sinceArg = since.UTC().Format(time.RFC3339Nano)
	}

	r, err := s.db.QueryContext(ctx, query, metric, sinceArg)
	if err != nil {
		return nil, core.InternalError("query telemetry").Wrap(err)
	}
	defer r.Close()

	var out []TelemetrySample
	for r.Next() {
		var sample TelemetrySample
		var ts string
		if err := r.Scan(&sample.ID, &ts, &sample.Metric, &sample.Value, &sample.Labels); err != nil {
			return nil, core.InternalError("scan telemetry").Wrap(err)
		}
		if sample.TS, err = parseTime(ts); err != nil {
			return nil, err
		}
		out = append(out, sample)
	}
	if err := r.Err(); err != nil {
		return nil, core.InternalError("iterate telemetry").Wrap(err)
	}
	return out, nil
}

// AggregateSamples returns compact time buckets for a metric since the given
// time, oldest first. Bucketing is done in SQLite so a 30-day analytics view can
// stay small even when the collector samples every few seconds.
func (s *Store) AggregateSamples(ctx context.Context, metric string, since time.Time, bucket time.Duration) ([]TelemetryPoint, error) {
	if bucket <= 0 {
		return nil, core.ValidationError("telemetry bucket must be positive")
	}
	bucketSeconds := int64(bucket.Seconds())
	if bucketSeconds <= 0 {
		return nil, core.ValidationError("telemetry bucket must be at least one second")
	}
	sinceArg := "0000-01-01T00:00:00Z"
	if !since.IsZero() {
		sinceArg = since.UTC().Format(time.RFC3339Nano)
	}

	r, err := s.db.QueryContext(ctx, `
		SELECT bucket, AVG(value), MIN(value), MAX(value), COUNT(*)
		FROM (
			SELECT ((CAST(strftime('%s', ts) AS INTEGER) / ?) * ?) AS bucket, value
			FROM telemetry_buffer
			WHERE metric = ? AND ts >= ? AND strftime('%s', ts) IS NOT NULL
		)
		GROUP BY bucket
		ORDER BY bucket ASC`,
		bucketSeconds, bucketSeconds, metric, sinceArg)
	if err != nil {
		return nil, core.InternalError("aggregate telemetry").Wrap(err)
	}
	defer r.Close()

	var out []TelemetryPoint
	for r.Next() {
		var bucketUnix int64
		var point TelemetryPoint
		if err := r.Scan(&bucketUnix, &point.Value, &point.Min, &point.Max, &point.Count); err != nil {
			return nil, core.InternalError("scan telemetry aggregate").Wrap(err)
		}
		point.TS = time.Unix(bucketUnix, 0).UTC()
		out = append(out, point)
	}
	if err := r.Err(); err != nil {
		return nil, core.InternalError("iterate telemetry aggregate").Wrap(err)
	}
	return out, nil
}

// PruneTelemetry deletes buffered samples older than the cutoff and returns the
// number of rows removed. Used by the scheduler to bound buffer growth.
func (s *Store) PruneTelemetry(ctx context.Context, olderThan time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM telemetry_buffer WHERE ts < ?`,
		olderThan.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, core.InternalError("prune telemetry").Wrap(err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}
