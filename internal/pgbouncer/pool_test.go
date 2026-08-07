package pgbouncer

import (
	"testing"

	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

func TestRecommendPool_Table(t *testing.T) {
	cases := []struct {
		name    string
		maxConn int
		profile pg.WorkloadProfile
		want    PoolRecommendation
	}{
		{
			// mixed, 100 conns: available 95, 95*0.70 -> 66.
			name:    "mixed-100",
			maxConn: 100,
			profile: pg.ProfileMixed,
			want: PoolRecommendation{
				Profile: pg.ProfileMixed, PgMaxConnections: 100, DatabaseCount: 1,
				DefaultPoolSize: 66, MaxDatabaseConnections: 95, MinPoolSize: 16, ReservePoolSize: 13,
				MaxClientConn: 660, ServerIdleTimeout: 300,
			},
		},
		{
			// oltp, 100 conns: available 95, 95*0.80 -> 76, multiplex 20.
			name:    "oltp-100",
			maxConn: 100,
			profile: pg.ProfileOLTP,
			want: PoolRecommendation{
				Profile: pg.ProfileOLTP, PgMaxConnections: 100, DatabaseCount: 1,
				DefaultPoolSize: 76, MaxDatabaseConnections: 95, MinPoolSize: 19, ReservePoolSize: 15,
				MaxClientConn: 1520, ServerIdleTimeout: 300,
			},
		},
		{
			// olap, 83 conns: available 78, 78*0.60 -> 46, multiplex 5, idle 600.
			name:    "olap-83",
			maxConn: 83,
			profile: pg.ProfileOLAP,
			want: PoolRecommendation{
				Profile: pg.ProfileOLAP, PgMaxConnections: 83, DatabaseCount: 1,
				DefaultPoolSize: 46, MaxDatabaseConnections: 78, MinPoolSize: 11, ReservePoolSize: 9,
				MaxClientConn: 230, ServerIdleTimeout: 600,
			},
		},
		{
			// A tiny non-tuned box clamps to its real five available slots rather
			// than emitting the old floor (20), which PostgreSQL could not serve.
			name:    "floor-mixed-10",
			maxConn: 10,
			profile: pg.ProfileMixed,
			want: PoolRecommendation{
				Profile: pg.ProfileMixed, PgMaxConnections: 10, DatabaseCount: 1,
				DefaultPoolSize: 5, MaxDatabaseConnections: 5, MinPoolSize: 5, ReservePoolSize: 0,
				MaxClientConn: 50, ServerIdleTimeout: 300,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RecommendPool(tc.maxConn, tc.profile)
			if got != tc.want {
				t.Fatalf("RecommendPool(%d, %q) = %+v; want %+v",
					tc.maxConn, tc.profile, got, tc.want)
			}
		})
	}
}

// TestRecommendPool_Invariants asserts the safety properties that must hold for
// every realistic input, independent of the exact magic numbers above.
func TestRecommendPool_Invariants(t *testing.T) {
	// Include small boxes (1..20) so the floor-activation paths are exercised
	// directly — including maxConn <= reservedForAdmin where available clamps to
	// 0 — rather than relying on the architectural coupling to RecommendTuning's
	// max_connections >= 30 floor.
	for _, maxConn := range []int{1, 5, 10, 20, 30, 50, 100, 200, 300, 500} {
		for _, profile := range []pg.WorkloadProfile{pg.ProfileOLTP, pg.ProfileOLAP, pg.ProfileMixed} {
			p := RecommendPool(maxConn, profile)

			if p.DefaultPoolSize < 1 {
				t.Errorf("%q@%d: default_pool_size %d is not positive", profile, maxConn, p.DefaultPoolSize)
			}
			if p.MinPoolSize < 0 || p.ReservePoolSize < 0 {
				t.Errorf("%q@%d: sub-pool is negative: min=%d reserve=%d", profile, maxConn, p.MinPoolSize, p.ReservePoolSize)
			}
			if p.MaxClientConn != p.DefaultPoolSize*multiplexRatio[profile] {
				t.Errorf("%q@%d: max_client_conn %d != default %d * multiplex %d",
					profile, maxConn, p.MaxClientConn, p.DefaultPoolSize, multiplexRatio[profile])
			}
			// The pool must never demand more server connections than Postgres
			// can give (available = max_connections - reserved), or the pooler
			// would itself saturate PG. Holds once the box is above the floor.
			available := p.PgMaxConnections - reservedForAdmin
			if p.MaxDatabaseConnections > available {
				t.Errorf("%q@%d: max_db_connections %d exceeds available %d", profile, maxConn, p.MaxDatabaseConnections, available)
			}
			if p.DefaultPoolSize+p.ReservePoolSize > p.MaxDatabaseConnections {
				t.Errorf("%q@%d: pool+reserve %d exceeds database cap %d", profile, maxConn, p.DefaultPoolSize+p.ReservePoolSize, p.MaxDatabaseConnections)
			}
			if p.ServerIdleTimeout != idleTimeoutSeconds[profile] {
				t.Errorf("%q@%d: idle timeout %d != %d", profile, maxConn, p.ServerIdleTimeout, idleTimeoutSeconds[profile])
			}
		}
	}
}

// TestRecommendPool_DegenerateAndUnknown proves no panic and a valid result on
// nonsensical input: max_connections <= 0 is clamped, an unknown profile falls
// back to Mixed (never a silent zero-sized or mis-typed pool).
func TestRecommendPool_DegenerateAndUnknown(t *testing.T) {
	for _, maxConn := range []int{0, -1, -1000} {
		p := RecommendPool(maxConn, pg.ProfileMixed)
		if p.DefaultPoolSize != 1 || p.MinPoolSize != 1 || p.ReservePoolSize != 0 || p.MaxDatabaseConnections != 1 {
			t.Errorf("degenerate maxConn=%d did not clamp to a one-slot safe pool: %+v", maxConn, p)
		}
		if p.PgMaxConnections != reservedForAdmin+1 {
			t.Errorf("degenerate maxConn=%d should clamp pg_max_connections above the admin reserve, got %d", maxConn, p.PgMaxConnections)
		}
	}

	unknown := RecommendPool(100, pg.WorkloadProfile("nonsense"))
	mixed := RecommendPool(100, pg.ProfileMixed)
	if unknown != mixed {
		t.Errorf("unknown profile should fall back to Mixed: got %+v, want %+v", unknown, mixed)
	}
}

func TestRecommendPoolForDatabasesBoundsAggregateConnections(t *testing.T) {
	p, err := RecommendPoolForDatabases(300, pg.ProfileMixed, 5)
	if err != nil {
		t.Fatal(err)
	}
	if p.DatabaseCount != 5 || p.DefaultPoolSize != 41 || p.MinPoolSize != 10 || p.ReservePoolSize != 8 {
		t.Fatalf("unexpected five-database sizing: %+v", p)
	}
	if p.MaxDatabaseConnections != 59 || p.MaxDatabaseConnections*p.DatabaseCount > 295 {
		t.Fatalf("database caps do not preserve the five admin slots: %+v", p)
	}
	if p.MaxClientConn != 2060 {
		t.Fatalf("global client capacity should remain based on aggregate pool target: %+v", p)
	}

	_, err = RecommendPoolForDatabases(30, pg.ProfileMixed, 26)
	if err == nil {
		t.Fatal("a database count larger than available PostgreSQL slots must be refused")
	}
	_, err = RecommendPoolForDatabases(5, pg.ProfileMixed, 1)
	if err == nil {
		t.Fatal("a live server with no room beyond the admin reserve must be refused")
	}
}

func TestPoolRecommendation_SettingsMap(t *testing.T) {
	p := RecommendPool(100, pg.ProfileMixed)
	m := p.SettingsMap()

	// Fixed safe defaults must be present and exactly the hardened values.
	if m["auth_type"] != "scram-sha-256" {
		t.Errorf("auth_type = %q; want scram-sha-256 (never trust/plain)", m["auth_type"])
	}
	if m["pool_mode"] != "transaction" {
		t.Errorf("pool_mode = %q; want transaction", m["pool_mode"])
	}
	if m["server_reset_query"] != "DISCARD ALL" {
		t.Errorf("server_reset_query = %q; want DISCARD ALL", m["server_reset_query"])
	}

	// Computed values must be rendered as their integer strings.
	want := map[string]string{
		"default_pool_size":   "66",
		"max_db_connections":  "95",
		"min_pool_size":       "16",
		"reserve_pool_size":   "13",
		"max_client_conn":     "660",
		"server_idle_timeout": "300",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("SettingsMap[%q] = %q; want %q", k, m[k], v)
		}
	}
}
