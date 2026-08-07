// Package pgbouncer computes host-sized PgBouncer pool settings, ported from the
// `sm` CLI (see scripts/ralph/DEFAULTS.md). PgBouncer is an OPT-IN pooler: it is
// off by default and only relevant when an indie hacker's app exhausts
// Postgres' own connection slots. This package holds the pure sizing math; it
// installs, configures, and applies nothing.
package pgbouncer

import (
	"fmt"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pg"
)

// Fixed safe defaults for the pooler — never computed, never weakened. SCRAM
// only (reject trust/plain); transaction pooling (the most efficient default,
// matching DEFAULTS.md); DISCARD ALL between leases so no session state leaks
// across apps sharing a pooled server connection.
const (
	AuthType         = "scram-sha-256"
	PoolMode         = "transaction"
	ServerResetQuery = "DISCARD ALL"

	// reservedForAdmin keeps a few Postgres connection slots free for the
	// operator/superuser (and the panel itself) so a saturated pool can never
	// lock the box's owner out. Matches `sm` RESERVED_FOR_ADMIN.
	reservedForAdmin = 5

	// defaultPoolFloor / poolSizeFloor keep a tiny box's pool usable rather
	// than collapsing to zero ready connections. Matches `sm`.
	defaultPoolFloor = 20
	poolSizeFloor    = 5
)

// poolUtilization is the fraction of Postgres' available (non-reserved)
// connections a single app pool may consume. OLTP packs more (short txns free
// slots fast); OLAP holds connections longer so it reserves fewer.
var poolUtilization = map[pg.WorkloadProfile]float64{
	pg.ProfileOLTP:  0.80,
	pg.ProfileOLAP:  0.60,
	pg.ProfileMixed: 0.70,
}

// multiplexRatio sets max_client_conn = default_pool_size × ratio: how many
// client connections the pooler accepts per pooled server connection. Short
// OLTP transactions multiplex heavily; long OLAP queries barely at all.
var multiplexRatio = map[pg.WorkloadProfile]int{
	pg.ProfileOLTP:  20,
	pg.ProfileOLAP:  5,
	pg.ProfileMixed: 10,
}

// idleTimeoutSeconds closes server connections idle this long. OLAP keeps them
// longer (expensive to re-establish for heavy work); OLTP/Mixed reclaim sooner.
var idleTimeoutSeconds = map[pg.WorkloadProfile]int{
	pg.ProfileOLTP:  300,
	pg.ProfileOLAP:  600,
	pg.ProfileMixed: 300,
}

// PoolRecommendation is the host-sized set of core PgBouncer pool settings
// derived from Postgres' max_connections and the workload profile. It is a pure
// value: computing it touches no host, no Postgres, and applies nothing.
type PoolRecommendation struct {
	Profile          pg.WorkloadProfile `json:"profile"`
	PgMaxConnections int                `json:"pg_max_connections"`
	DatabaseCount    int                `json:"database_count"`

	DefaultPoolSize        int `json:"default_pool_size"`   // server conns per user/database pair
	MaxDatabaseConnections int `json:"max_db_connections"`  // hard cap per database across users
	MinPoolSize            int `json:"min_pool_size"`       // kept warm
	ReservePoolSize        int `json:"reserve_pool_size"`   // burst overflow
	MaxClientConn          int `json:"max_client_conn"`     // client conns the pooler accepts
	ServerIdleTimeout      int `json:"server_idle_timeout"` // seconds
}

// RecommendPool computes host-sized PgBouncer pool settings from Postgres'
// max_connections and a workload profile, mirroring the `sm` CLI pool math (see
// scripts/ralph/DEFAULTS.md). It is pure and deterministic — sizing input in,
// recommendation out. An unrecognised profile falls back to Mixed and a
// nonsensical max_connections is clamped, so the result is always valid and
// panic-free.
//
// The sizing assumes it is paired with Postgres sized by RecommendTuning, whose
// max_connections floors at 30, so the defaultPoolFloor (20) never exceeds the
// box's real capacity in practice.
func RecommendPool(pgMaxConnections int, profile pg.WorkloadProfile) PoolRecommendation {
	if pgMaxConnections <= reservedForAdmin {
		// Keep this legacy, no-error preview helper total and deterministic. The
		// mutating path calls RecommendPoolForDatabases directly and refuses a
		// live server that cannot preserve the admin reserve.
		pgMaxConnections = reservedForAdmin + 1
	}
	p, _ := RecommendPoolForDatabases(pgMaxConnections, profile, 1)
	return p
}

// RecommendPoolForDatabases extends the trusted single-pool defaults across an
// explicit database allowlist. PgBouncer's default_pool_size is per
// user/database pair, so applying the old value unchanged to every selected
// database could multiply server connections far beyond PostgreSQL's budget.
// The defaults are divided across databases and max_db_connections hard-caps
// each database across all users, preserving five PostgreSQL slots for admin.
func RecommendPoolForDatabases(pgMaxConnections int, profile pg.WorkloadProfile, databaseCount int) (PoolRecommendation, error) {
	if _, ok := poolUtilization[profile]; !ok {
		profile = pg.ProfileMixed
	}
	if pgMaxConnections <= reservedForAdmin {
		return PoolRecommendation{}, core.ValidationError(
			"pgbouncer: PostgreSQL max_connections=%d cannot preserve the required %d admin connections",
			pgMaxConnections, reservedForAdmin,
		).WithHint("raise PostgreSQL max_connections through the tuning control before enabling PgBouncer")
	}
	if databaseCount < 1 {
		return PoolRecommendation{}, core.ValidationError("pgbouncer: at least one routed database is required to size the pool")
	}

	available := pgMaxConnections - reservedForAdmin
	if databaseCount > available {
		return PoolRecommendation{}, core.ValidationError(
			"pgbouncer: %d routed databases exceed the %d server connections available after reserving %d for administration",
			databaseCount, available, reservedForAdmin,
		).WithHint("route fewer databases or raise PostgreSQL max_connections through the tuning control")
	}

	// Preserve the original formula as an aggregate target, then distribute it
	// across routed databases. For one database this is byte-for-byte the trusted
	// sm default. Tiny/non-tuned boxes clamp to real capacity rather than rendering
	// a floor larger than PostgreSQL can serve.
	aggregateDefault := int(float64(available) * poolUtilization[profile])
	if aggregateDefault < defaultPoolFloor {
		aggregateDefault = defaultPoolFloor
	}
	if aggregateDefault > available {
		aggregateDefault = available
	}

	aggregateMin := aggregateDefault / 4 // 25% kept warm
	if aggregateMin < poolSizeFloor {
		aggregateMin = poolSizeFloor
	}
	if aggregateMin > aggregateDefault {
		aggregateMin = aggregateDefault
	}

	aggregateReserve := aggregateDefault / 5 // 20% burst overflow
	if aggregateReserve < poolSizeFloor {
		aggregateReserve = poolSizeFloor
	}
	if headroom := available - aggregateDefault; aggregateReserve > headroom {
		aggregateReserve = headroom
	}

	maxDatabase := available / databaseCount
	defaultPool := aggregateDefault / databaseCount
	if defaultPool < 1 {
		defaultPool = 1
	}
	if defaultPool > maxDatabase {
		defaultPool = maxDatabase
	}
	minPool := aggregateMin / databaseCount
	if minPool > defaultPool {
		minPool = defaultPool
	}
	reservePool := aggregateReserve / databaseCount
	if reservePool > maxDatabase-defaultPool {
		reservePool = maxDatabase - defaultPool
	}

	maxClient := aggregateDefault * multiplexRatio[profile]

	return PoolRecommendation{
		Profile:                profile,
		PgMaxConnections:       pgMaxConnections,
		DatabaseCount:          databaseCount,
		DefaultPoolSize:        defaultPool,
		MaxDatabaseConnections: maxDatabase,
		MinPoolSize:            minPool,
		ReservePoolSize:        reservePool,
		MaxClientConn:          maxClient,
		ServerIdleTimeout:      idleTimeoutSeconds[profile],
	}, nil
}

// SettingsMap renders the recommendation as pgbouncer.ini key=value pairs,
// including the fixed safe defaults, suitable for a read-only preview/audit
// surface. It applies nothing.
func (p PoolRecommendation) SettingsMap() map[string]string {
	return map[string]string{
		"default_pool_size":   fmt.Sprintf("%d", p.DefaultPoolSize),
		"max_db_connections":  fmt.Sprintf("%d", p.MaxDatabaseConnections),
		"min_pool_size":       fmt.Sprintf("%d", p.MinPoolSize),
		"reserve_pool_size":   fmt.Sprintf("%d", p.ReservePoolSize),
		"max_client_conn":     fmt.Sprintf("%d", p.MaxClientConn),
		"server_idle_timeout": fmt.Sprintf("%d", p.ServerIdleTimeout),
		"pool_mode":           PoolMode,
		"auth_type":           AuthType,
		"server_reset_query":  ServerResetQuery,
	}
}
