package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/store"
	"github.com/venkatesh-sekar/indiepg/internal/telemetry"
)

func TestAnalyticsReturnsCompactedTelemetry(t *testing.T) {
	srv, st := newTestServer(t)
	token := login(t, srv, testPassword)
	ctx := t.Context()

	now := time.Now().UTC()
	for i, v := range []float64{10, 20, 30} {
		require.NoError(t, st.InsertSample(ctx, store.TelemetrySample{
			TS:     now.Add(time.Duration(-20+i) * time.Minute),
			Metric: telemetry.MetricCPUPercent,
			Value:  v,
		}))
	}
	require.NoError(t, st.InsertSample(ctx, store.TelemetrySample{
		TS:     now.Add(-10 * time.Minute),
		Metric: telemetry.MetricConnections,
		Value:  7,
	}))

	rec := authedRequest(t, srv, http.MethodGet, "/api/analytics?range=1h", token, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var env struct {
		Data analyticsData `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	require.Equal(t, "1h", env.Data.Range)
	require.Equal(t, int64(60), env.Data.BucketSecs)
	require.Len(t, env.Data.Series, 4)
	require.False(t, env.Data.SlowQueries.Available)
	require.Equal(t, "Postgres is not connected.", env.Data.SlowQueries.Reason)

	cpu := env.Data.Series[0]
	require.Equal(t, telemetry.MetricCPUPercent, cpu.Metric)
	require.NotEmpty(t, cpu.Points)
	require.Equal(t, 30.0, cpu.Latest)
	require.Equal(t, 20.0, cpu.Avg)
	require.Equal(t, 10.0, cpu.Min)
	require.Equal(t, 30.0, cpu.Max)
}

func TestAnalyticsRejectsUnknownRange(t *testing.T) {
	srv, _ := newTestServer(t)
	token := login(t, srv, testPassword)

	rec := authedRequest(t, srv, http.MethodGet, "/api/analytics?range=90d", token, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}
