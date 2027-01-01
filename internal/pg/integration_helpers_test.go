//go:build integration

// Shared setup for the live-Postgres tests in this package. `make
// test-integration` starts a throwaway cluster per supported major version (see
// scripts/test-integration.sh) and points these tests at it with:
//
//	INDIEPG_TEST_SOCKET         the cluster's unix-socket directory
//	INDIEPG_TEST_SUPERUSER_DSN  a superuser DSN for the same cluster
//	INDIEPG_TEST_CONTAINER      the container, for psql run as the postgres OS user
//
// Never point them at a real cluster: the tests create and drop roles and
// databases.
package pg

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// TestMain provisions the panel roles (provisionSQL, exactly as Provision does)
// on the test cluster once, so every test can connect as them.
func TestMain(m *testing.M) {
	if sock := os.Getenv("INDIEPG_TEST_SOCKET"); sock != "" {
		if app := os.Getenv(childRunEnv); app != "" {
			os.Exit(runInChild(sock, app))
		}
		if err := provisionTestCluster(sock); err != nil {
			fmt.Fprintln(os.Stderr, "provisioning the integration cluster:", err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func provisionTestCluster(sock string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, socketDSN(sock, "postgres", defaultConnectDatabase))
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	stmts, err := provisionSQL()
	if err != nil {
		return err
	}
	for _, s := range stmts {
		if _, err := conn.Exec(ctx, s); err != nil {
			return fmt.Errorf("%s: %w", s, err)
		}
	}
	return nil
}

// testSocket returns INDIEPG_TEST_SOCKET or skips the test.
func testSocket(t *testing.T) string {
	t.Helper()
	sock := os.Getenv("INDIEPG_TEST_SOCKET")
	if sock == "" {
		t.Skip("set INDIEPG_TEST_SOCKET (or run `make test-integration`) to run the live Postgres tests")
	}
	return sock
}

// psqlAsPostgres stands in for "sudo -u postgres psql": the Manager's
// peer-authenticated superuser path. It runs psql inside the test container
// (same server version, local socket) or, without one, the host psql against
// the socket as the postgres user. Everything else goes to the real OS runner,
// so timeouts and process handling are the production ones.
type psqlAsPostgres struct {
	os        exec.Runner
	container string
	sock      string
}

func (r psqlAsPostgres) DryRun() bool { return false }

func (r psqlAsPostgres) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if spec.Name == "psql" && spec.AsUser == "postgres" {
		spec.AsUser = ""
		if r.container != "" {
			spec.Args = append([]string{"exec", "-i", "-u", "postgres", r.container, "psql"}, spec.Args...)
			spec.Name = "docker"
		} else {
			spec.Env = append(spec.Env, "PGHOST="+r.sock, "PGUSER=postgres")
		}
	}
	return r.os.Run(ctx, spec)
}

// integrationManager is a connected Manager on the test cluster whose psql
// superuser path works, closed when the test ends.
func integrationManager(t *testing.T) *Manager {
	t.Helper()
	m := testManager(testSocket(t))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, m.Connect(ctx))
	t.Cleanup(m.Close)
	return m
}

func testManager(sock string) *Manager {
	return New(Options{Runner: psqlAsPostgres{
		os:        exec.NewOSRunner(core.Discard(), false),
		container: os.Getenv("INDIEPG_TEST_CONTAINER"),
		sock:      sock,
	}, Config: config.Config{
		PGSocketDir:      sock,
		StatementTimeout: 5 * time.Second,
	}})
}

// connectAs opens a connection to database as user (trust auth on the test
// cluster), closed when the test ends.
func connectAs(t *testing.T, user, database string) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, socketDSN(testSocket(t), user, database))
	require.NoError(t, err, "connect as %s to %s", user, database)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// mustExec runs each statement on conn, failing the test on the first error.
func mustExec(t *testing.T, conn *pgx.Conn, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		_, err := conn.Exec(context.Background(), s)
		require.NoError(t, err, "statement:\n%s", s)
	}
}

// uniqueSuffix keeps fixtures from colliding with leftovers of earlier runs.
func uniqueSuffix() string {
	return fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)
}

// dropAfter removes databases and then roles when the test ends (best-effort).
func dropAfter(t *testing.T, databases, roles []string) {
	t.Helper()
	sock := testSocket(t)
	t.Cleanup(func() {
		ctx := context.Background()
		c, err := pgx.Connect(ctx, socketDSN(sock, "postgres", defaultConnectDatabase))
		if err != nil {
			return
		}
		defer c.Close(ctx)
		for _, db := range databases {
			_, _ = c.Exec(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %s WITH (FORCE)`, core.QuoteIdent(db)))
		}
		for _, r := range roles {
			_, _ = c.Exec(ctx, fmt.Sprintf(`DROP ROLE IF EXISTS %s`, core.QuoteIdent(r)))
		}
	})
}
