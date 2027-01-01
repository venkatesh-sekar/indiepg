package dbadmin

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/pgbouncer"
)

// Pooler is what the service needs from PgBouncer.
type Pooler interface {
	Status(ctx context.Context) (pgbouncer.RouteStatus, error)
	PreviewRoute(ctx context.Context, p pgbouncer.RouteParams) (pgbouncer.PoolPreview, error)
	ApplyRoute(ctx context.Context, p pgbouncer.RouteParams) (pgbouncer.PoolPreview, error)
	PreviewReapply(ctx context.Context, pending ...string) (warnings []string, err error)
	Reapply(ctx context.Context, proofs ...pgbouncer.Proof) (changed bool, err error)
}

// NewPooler binds a pgbouncer.Manager to the Postgres and the state database it
// works for.
func NewPooler(m *pgbouncer.Manager, src pgbouncer.RouteSource, state pgbouncer.PoolerState) Pooler {
	return pooler{m, src, state}
}

type pooler struct {
	m     *pgbouncer.Manager
	src   pgbouncer.RouteSource
	state pgbouncer.PoolerState
}

func (p pooler) Status(ctx context.Context) (pgbouncer.RouteStatus, error) {
	return p.m.Routes(ctx, p.state)
}

func (p pooler) PreviewRoute(ctx context.Context, r pgbouncer.RouteParams) (pgbouncer.PoolPreview, error) {
	return p.m.PreviewRoute(ctx, p.src, p.state, r)
}

func (p pooler) ApplyRoute(ctx context.Context, r pgbouncer.RouteParams) (pgbouncer.PoolPreview, error) {
	return p.m.ApplyRoute(ctx, p.src, p.state, r)
}

func (p pooler) PreviewReapply(ctx context.Context, pending ...string) ([]string, error) {
	return p.m.PreviewReapply(ctx, p.src, p.state, pending...)
}

func (p pooler) Reapply(ctx context.Context, proofs ...pgbouncer.Proof) (bool, error) {
	return p.m.Reapply(ctx, p.src, p.state, proofs...)
}

// SessionsFromPool counts a login's open connections over the given pool, for
// Options.Sessions.
func SessionsFromPool(pool func() *pgxpool.Pool) func(context.Context, string) (int, error) {
	return func(ctx context.Context, login string) (int, error) {
		p := pool()
		if p == nil {
			return 0, core.ExecError("postgres is not connected")
		}
		var n int
		err := p.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE usename = $1`, login).Scan(&n)
		if err != nil {
			return 0, core.ExecError("count the open connections of %q", login).Wrap(err)
		}
		return n, nil
	}
}
