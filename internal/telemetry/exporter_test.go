package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
)

func TestNewExporterNoOpWhenEndpointEmpty(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default() // OTLPEndpoint empty

	exp, err := NewExporter(ctx, Options{
		Config:     cfg,
		InstanceID: "inst-noop",
		Logger:     core.Discard(),
	})
	require.NoError(t, err)
	require.NotNil(t, exp)
	require.False(t, exp.Enabled())
	require.NotNil(t, exp.MeterProvider(), "no-op exporter must still expose a provider")

	// All lifecycle methods are harmless on a no-op exporter.
	require.NoError(t, exp.Start(ctx))
	exp.Record(ctx, sampleSnapshot()) // must not panic with no reader
	require.NoError(t, exp.Stop(ctx))
}

func TestNewExporterEnabledWithEndpoint(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.OTLPEndpoint = "127.0.0.1:1" // not the usual port: a collector of this machine could listen there
	cfg.OTLPInsecure = true

	exp, err := NewExporter(ctx, Options{
		Config:     cfg,
		InstanceID: "inst-enabled",
		Logger:     core.Discard(),
	})
	require.NoError(t, err)
	require.True(t, exp.Enabled())
	require.NotNil(t, exp.MeterProvider())

	// Start creates instruments; Record must not error or block even though no
	// collector is listening (the periodic reader pushes asynchronously).
	require.NoError(t, exp.Start(ctx))
	require.Len(t, exp.gauges, len(MetricKeys))
	exp.Record(ctx, sampleSnapshot())

	// Stop force-flushes and shuts the provider down. With no live collector the
	// flush export fails, which Stop surfaces as a typed error -- that is the
	// intended behavior (callers learn the export did not land). We only require
	// that Stop returns cleanly typed and does not hang.
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := exp.Stop(stopCtx); err != nil {
		require.Equal(t, core.CodeInternal, core.CodeOf(err))
	}
}

func TestExporterResourceHasDistinctInstanceID(t *testing.T) {
	ctx := context.Background()

	res, err := buildResource(ctx, "panel-web-02")
	require.NoError(t, err)

	set := res.Set()

	v, ok := set.Value(attribute.Key(attrServiceInstanceID))
	require.True(t, ok, "service.instance.id attribute must be set")
	require.Equal(t, "panel-web-02", v.AsString())

	name, ok := set.Value(attribute.Key(attrServiceName))
	require.True(t, ok)
	require.Equal(t, serviceName, name.AsString())
}

func TestExporterResourceDistinctPerInstance(t *testing.T) {
	ctx := context.Background()

	a, err := buildResource(ctx, "panel-a")
	require.NoError(t, err)
	b, err := buildResource(ctx, "panel-b")
	require.NoError(t, err)

	av, _ := a.Set().Value(attribute.Key(attrServiceInstanceID))
	bv, _ := b.Set().Value(attribute.Key(attrServiceInstanceID))
	require.NotEqual(t, av.AsString(), bv.AsString(),
		"two panels must export distinct service.instance.id so a collector never merges them")
}

func TestExporterResourceOmitsInstanceIDWhenEmpty(t *testing.T) {
	ctx := context.Background()
	res, err := buildResource(ctx, "")
	require.NoError(t, err)
	_, ok := res.Set().Value(attribute.Key(attrServiceInstanceID))
	require.False(t, ok, "instance id must be omitted (not blank) when not provided")
}

func TestExporterStartIsIdempotent(t *testing.T) {
	ctx := context.Background()
	exp, err := NewExporter(ctx, Options{Config: config.Default(), InstanceID: "x", Logger: core.Discard()})
	require.NoError(t, err)
	require.NoError(t, exp.Start(ctx))
	require.NoError(t, exp.Start(ctx)) // second call is a no-op
	require.Len(t, exp.gauges, len(MetricKeys), "one gauge per metric key")
	require.NoError(t, exp.Stop(ctx))
}

func TestExporterRecordWithoutStartCreatesInstruments(t *testing.T) {
	ctx := context.Background()
	exp, err := NewExporter(ctx, Options{Config: config.Default(), InstanceID: "x", Logger: core.Discard()})
	require.NoError(t, err)
	// Record before Start: instruments are lazily created.
	exp.Record(ctx, sampleSnapshot())
	require.Len(t, exp.gauges, len(MetricKeys))
	require.NoError(t, exp.Stop(ctx))
}

func TestExporterNilLoggerIsSafe(t *testing.T) {
	ctx := context.Background()
	exp, err := NewExporter(ctx, Options{Config: config.Default(), InstanceID: "x"})
	require.NoError(t, err)
	require.NotNil(t, exp.log)
	require.NoError(t, exp.Stop(ctx))
}

func TestMetricMetadataCoversEveryKey(t *testing.T) {
	for _, key := range MetricKeys {
		_, hasDesc := metricDescriptions[key]
		_, hasUnit := metricUnits[key]
		require.Truef(t, hasDesc, "missing description for %q", key)
		require.Truef(t, hasUnit, "missing unit for %q", key)
	}
}

func TestNewExporterFlushesToLiveHTTPCollectorAcrossEndpointFormats(t *testing.T) {
	cases := []struct {
		name         string
		endpoint     func(srvURL string) string
		insecure     bool
		expectedPath string
	}{
		{
			name:         "bare host:port with insecure",
			endpoint:     func(u string) string { return strings.TrimPrefix(u, "http://") },
			insecure:     true,
			expectedPath: "/v1/metrics",
		},
		{
			name:         "http URL without path (insecure flag false)",
			endpoint:     func(u string) string { return u },
			insecure:     false,
			expectedPath: "/v1/metrics",
		},
		{
			name:         "http URL with trailing slash",
			endpoint:     func(u string) string { return u + "/" },
			insecure:     false,
			expectedPath: "/v1/metrics",
		},
		{
			name:         "http URL with explicit /v1/metrics path",
			endpoint:     func(u string) string { return u + "/v1/metrics" },
			insecure:     true,
			expectedPath: "/v1/metrics",
		},
		{
			name:         "http URL with custom path",
			endpoint:     func(u string) string { return u + "/custom/otlp/metrics" },
			insecure:     false,
			expectedPath: "/custom/otlp/metrics",
		},
		{
			name:         "bare host:port with custom path and insecure",
			endpoint:     func(u string) string { return strings.TrimPrefix(u, "http://") + "/alt/metrics" },
			insecure:     true,
			expectedPath: "/alt/metrics",
		},
		{
			name:         "surrounding whitespace is trimmed",
			endpoint:     func(u string) string { return "  " + u + "  " },
			insecure:     false,
			expectedPath: "/v1/metrics",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			var gotPath atomic.Value
			var gotBodyLen atomic.Int64

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				gotPath.Store(r.URL.Path)
				body, _ := io.ReadAll(r.Body)
				gotBodyLen.Store(int64(len(body)))
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			ctx := context.Background()
			cfg := config.Default()
			cfg.OTLPEndpoint = tc.endpoint(srv.URL)
			cfg.OTLPInsecure = tc.insecure

			exp, err := NewExporter(ctx, Options{
				Config:     cfg,
				InstanceID: "inst-test-01",
				Logger:     core.Discard(),
			})
			require.NoError(t, err)
			require.True(t, exp.Enabled())

			require.NoError(t, exp.Start(ctx))
			exp.Record(ctx, sampleSnapshot())

			stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			require.NoError(t, exp.Stop(stopCtx))

			require.GreaterOrEqual(t, hits.Load(), int32(1), "collector must receive at least one OTLP POST")
			require.Equal(t, tc.expectedPath, gotPath.Load())
			require.Greater(t, gotBodyLen.Load(), int64(0), "OTLP request body must be non-empty")
		})
	}
}

func TestNewExporterEndpointEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("whitespace-only endpoint is no-op", func(t *testing.T) {
		cfg := config.Default()
		cfg.OTLPEndpoint = "   \t  "
		exp, err := NewExporter(ctx, Options{Config: cfg, InstanceID: "x", Logger: core.Discard()})
		require.NoError(t, err)
		require.False(t, exp.Enabled())
		require.NoError(t, exp.Stop(ctx))
	})

	t.Run("https URL constructs cleanly", func(t *testing.T) {
		cfg := config.Default()
		cfg.OTLPEndpoint = "https://otel.example.com:4318"
		exp, err := NewExporter(ctx, Options{Config: cfg, InstanceID: "x", Logger: core.Discard()})
		require.NoError(t, err)
		require.True(t, exp.Enabled())
		stopCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		_ = exp.Stop(stopCtx)
	})

	t.Run("unsupported scheme returns validation error", func(t *testing.T) {
		cfg := config.Default()
		cfg.OTLPEndpoint = "ftp://collector:4318"
		_, err := NewExporter(ctx, Options{Config: cfg, InstanceID: "x", Logger: core.Discard()})
		require.Error(t, err)
		require.Equal(t, core.CodeValidation, core.CodeOf(err))
	})

	t.Run("scheme with empty host returns validation error", func(t *testing.T) {
		cfg := config.Default()
		cfg.OTLPEndpoint = "http://"
		_, err := NewExporter(ctx, Options{Config: cfg, InstanceID: "x", Logger: core.Discard()})
		require.Error(t, err)
		require.Equal(t, core.CodeValidation, core.CodeOf(err))
	})
}
