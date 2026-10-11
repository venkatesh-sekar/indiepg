//go:build integration

package migrate

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// reconnectingClients keeps n connections to database open, reconnecting at
// once whenever one is terminated or refused — what an app's pool, the panel's
// Data page pools, or its background grants do while a migration swaps the
// database. It returns how many connections succeeded and a stop func.
func reconnectingClients(env liveEnv, c ConnInfo, database string, n int) (*atomic.Int64, func()) {
	var connected atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	dsn := fmt.Sprintf("host=%s port=%s user=postgres password=%s dbname=%s sslmode=disable connect_timeout=5",
		c.Host, c.Port, env.pw, core.QuoteLiteral(database))
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				conn, err := pgx.Connect(ctx, dsn)
				if err != nil {
					time.Sleep(2 * time.Millisecond)
					continue
				}
				connected.Add(1)
				// Hold the session like a pool does, until it is terminated.
				for ctx.Err() == nil {
					if _, err := conn.Exec(ctx, "SELECT 1"); err != nil {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				_ = conn.Close(context.Background())
			}
		}()
	}
	return &connected, func() { cancel(); wg.Wait() }
}

func awaitConnections(t *testing.T, connected *atomic.Int64, atLeast int64) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for connected.Load() < atLeast {
		require.True(t, time.Now().Before(deadline), "the clients never connected")
		time.Sleep(10 * time.Millisecond)
	}
}

// Renaming and dropping a database with clients that reconnect the moment they
// are terminated: terminate-then-rename in two steps failed with "being
// accessed by other users". Connections are refused for the rename, which then
// always allows them again (also when it fails), and the drop terminates and
// drops in one step.
func TestSwapUnderReconnectingClientsIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	o := env.orch(t)
	eng := o.engine
	sfx := time.Now().UnixNano() % 1_000_000
	name, taken, srcDB := fmt.Sprintf("reconn_%d", sfx), fmt.Sprintf("reconn_taken_%d", sfx), fmt.Sprintf("reconn_src_%d", sfx)
	backup := ReplacedName(name)

	admin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	srcAdmin := env.connect(t, env.src, "postgres", env.pw, "postgres")
	t.Cleanup(func() {
		for _, db := range []string{name, backup, taken} {
			_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+core.QuoteIdent(db)+" WITH (FORCE)")
		}
		_, _ = srcAdmin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+core.QuoteIdent(srcDB)+" WITH (FORCE)")
	})
	execAll(t, admin, "CREATE DATABASE "+core.QuoteIdent(name), "CREATE DATABASE "+core.QuoteIdent(taken))
	allowConn := func(db string) bool {
		return scalar[bool](t, admin, `SELECT datallowconn FROM pg_database WHERE datname = $1`, db)
	}

	connected, stop := reconnectingClients(env, env.tgt, name, 4)
	defer stop()
	awaitConnections(t, connected, 4)

	// Move aside and back, as an overwrite and its rollback do.
	require.NoError(t, eng.RenameDatabase(ctx, env.tgt, name, backup))
	require.True(t, allowConn(backup), "connections are allowed again after the rename")
	require.NoError(t, eng.RenameDatabase(ctx, env.tgt, backup, name))
	require.True(t, allowConn(name))
	before := connected.Load()
	awaitConnections(t, connected, before+1) // the clients are back on it

	// A rename that fails still leaves the database accepting connections.
	require.Error(t, eng.RenameDatabase(ctx, env.tgt, name, taken))
	require.True(t, allowConn(name), "a failed rename must allow connections again")

	// The drop of a database the clients keep reconnecting to.
	require.NoError(t, eng.DropDatabase(ctx, env.tgt, taken))
	execAll(t, admin, "CREATE DATABASE "+core.QuoteIdent(taken))
	takenClients, stopTakenClients := reconnectingClients(env, env.tgt, taken, 4)
	awaitConnections(t, takenClients, 4)
	require.NoError(t, eng.DropDatabase(ctx, env.tgt, taken))
	stopTakenClients()
	require.False(t, scalar[bool](t, admin, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, taken))

	// End to end: an overwrite migration of the database the clients hammer.
	execAll(t, srcAdmin, "CREATE DATABASE "+core.QuoteIdent(srcDB))
	src := env.connect(t, env.src, "postgres", env.pw, srcDB)
	execAll(t, src, `CREATE TABLE items (id int)`, `INSERT INTO items SELECT generate_series(1, 100)`)
	srcConn := env.src
	srcConn.Database = srcDB
	rec := &notesRecorder{}
	require.NoError(t, o.Direct(ctx, Job{Mode: ModeSingleDB, Source: srcConn, Target: env.tgt, TargetDatabase: name, Overwrite: true}, rec),
		"failed: %v", rec.failed)
	require.True(t, allowConn(name))
	require.False(t, scalar[bool](t, admin, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, backup),
		"the replaced original was dropped under reconnecting clients")
	tgt := env.connect(t, env.tgt, "postgres", env.pw, name)
	require.Equal(t, int64(100), scalar[int64](t, tgt, `SELECT count(*) FROM items`))
}

// Handing thousands of restored objects to the owner: the statements once
// travelled in one psql argument, which the kernel caps at 128 KiB, so a
// database with ~2000+ tables silently stayed owned by postgres.
func TestReassignManyObjectsIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	eng := env.orch(t).engine
	sfx := time.Now().UnixNano() % 1_000_000
	db, owner := fmt.Sprintf("reassign_many_%d", sfx), fmt.Sprintf("reassign_owner_%d", sfx)
	admin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+core.QuoteIdent(db)+" WITH (FORCE)")
		_, _ = admin.Exec(context.Background(), "DROP ROLE IF EXISTS "+core.QuoteIdent(owner))
	})
	execAll(t, admin, "CREATE ROLE "+core.QuoteIdent(owner), "CREATE DATABASE "+core.QuoteIdent(db)+" OWNER "+core.QuoteIdent(owner))
	conn := env.connect(t, env.tgt, "postgres", env.pw, db)
	execAll(t, conn, `DO $$ BEGIN FOR i IN 1..3000 LOOP
		EXECUTE format('CREATE TABLE public.%I (id int)', 'a_rather_long_table_name_' || i);
	END LOOP; END $$`)

	require.NoError(t, eng.ReassignRestoredObjects(ctx, env.tgt, db, owner))
	require.Zero(t, scalar[int64](t, conn, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tableowner = 'postgres'`))
	require.Equal(t, int64(3000), scalar[int64](t, conn, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tableowner = $1`, owner))
}
