//go:build e2e

package e2e

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/test/e2e/harness"
)

// TestMigrateDirectPull is scenario 10: the two DIRECT-PULL migration modes, which
// need NO S3. A second Postgres container is the source; the panel runs pg_dump
// against it over TCP and pg_restore into its OWN local Postgres, then verifies
// row counts. The test drives the real HTTP API (POST /api/migrate/single-db and
// /api/migrate/cluster), polls the worker to completion, and asserts GROUND TRUTH:
// the target databases exist on the panel's Postgres with exact row parity to the
// source (read directly via env.PG.CountRowsDB, bypassing the API). A source with
// an object that needs superuser rights is refused, unless the operator says for
// this one import that the source is trusted.
//
// Determinism: fixed seeded row counts; bounded Await polling (no time.Sleep).
func TestMigrateDirectPull(t *testing.T) {
	t.Parallel()

	env := harness.Up(t, harness.Options{Image: harness.ImagePreinstalled})
	require.NoError(t, env.Panel.Login(harness.AdminPassword))

	// Bring up the source Postgres on the panel's compose network and seed a fixed,
	// deterministic schema in two databases: one for the single-db pull, one extra
	// so the whole-cluster pull provably moves more than a single database.
	src := harness.StartSourcePG(t, env)

	require.NoError(t, src.CreateDatabase("e2e_src_single"))
	src.MustExec("e2e_src_single", "CREATE TABLE orders(id int PRIMARY KEY, note text)")
	src.MustExec("e2e_src_single", "INSERT INTO orders SELECT g, 'o-'||g FROM generate_series(1,120) g")
	src.MustExec("e2e_src_single", "CREATE TABLE items(id int PRIMARY KEY)")
	src.MustExec("e2e_src_single", "INSERT INTO items SELECT generate_series(1,45)")

	// The cluster database belongs to an app LOGIN role on the source (database and
	// table), so the cluster move must carry the role (with its password hash) and
	// preserve that ownership.
	require.NoError(t, src.CreateDatabase("e2e_cluster_a"))
	src.MustExec("postgres", "CREATE ROLE "+clusterAppRole+" LOGIN PASSWORD '"+clusterAppPass+"'")
	src.MustExec("postgres", "ALTER DATABASE e2e_cluster_a OWNER TO "+clusterAppRole)
	src.MustExec("e2e_cluster_a", "CREATE TABLE widgets(id int PRIMARY KEY, kind text)")
	src.MustExec("e2e_cluster_a", "INSERT INTO widgets SELECT g, 'w-'||g FROM generate_series(1,33) g")
	src.MustExec("e2e_cluster_a", "ALTER TABLE widgets OWNER TO "+clusterAppRole)

	// Sanity: the source counts are what we seeded.
	requireSourceCount(t, src, "e2e_src_single", "orders", 120)
	requireSourceCount(t, src, "e2e_src_single", "items", 45)
	requireSourceCount(t, src, "e2e_cluster_a", "widgets", 33)

	// ---- single-database direct pull -------------------------------------
	t.Run("single-db", func(t *testing.T) {
		// The operator prepares the target as an empty database owned by the app's
		// login role, so the import hands every restored object to that role.
		const appRole = "e2e_single_app"
		appPass := createAppOwnedDB(t, env, appRole, "e2e_tgt_single")

		id, err := env.Panel.MigrateSingleDB(src.Conn("e2e_src_single"), "e2e_tgt_single")
		require.NoError(t, err, "POST /api/migrate/single-db should be accepted")
		require.NotZero(t, id)

		rec := env.Panel.AwaitMigration(t, id, 4*time.Minute)
		require.Equalf(t, "completed", rec.Status,
			"single-db migration must complete; phase=%q error=%q", rec.Phase, rec.Error)
		require.Equal(t, "single-db", rec.Mode)

		// Ground truth: the target database exists with exact row parity.
		requireTargetCount(t, env, "e2e_tgt_single", "orders", 120)
		requireTargetCount(t, env, "e2e_tgt_single", "items", 45)

		// The panel's own verified row counts (recorded on success) must agree.
		require.Equal(t, int64(120), rec.RowCountsTgt["public.orders"], "recorded target count for orders")
		require.Equal(t, rec.RowCountsSrc["public.orders"], rec.RowCountsTgt["public.orders"],
			"verified source and target counts must match")

		// The panel's Data page reads the migrated rows (its read-only role was
		// granted on the restored database).
		requirePanelReads(t, env, "e2e_tgt_single", "public", "orders", 120)
		requirePanelReads(t, env, "e2e_tgt_single", "public", "items", 45)

		// The target database's owner (the app role) owns the restored tables, so it
		// can read and write them over a real connection, and a table it creates
		// afterwards is readable by the panel.
		requireAppReadWrite(t, env, appRole, appPass, "e2e_tgt_single", "public.orders", 120,
			"INSERT INTO public.orders VALUES (100000, 'app')")
		requireAppReadWrite(t, env, appRole, appPass, "e2e_tgt_single", "public.items", 45,
			"INSERT INTO public.items VALUES (100000)")
		requireAppCreatesPanelReadable(t, env, appRole, appPass, "e2e_tgt_single", "app_after_single")
	})

	// ---- whole-cluster direct pull (pg_dumpall globals + per-db) ---------
	t.Run("cluster", func(t *testing.T) {
		id, err := env.Panel.MigrateCluster(src.Conn(""))
		require.NoError(t, err, "POST /api/migrate/cluster should be accepted")
		require.NotZero(t, id)

		rec := env.Panel.AwaitMigration(t, id, 5*time.Minute)
		require.Equalf(t, "completed", rec.Status,
			"cluster migration must complete; phase=%q error=%q", rec.Phase, rec.Error)
		require.Equal(t, "cluster", rec.Mode)

		// Ground truth: every non-template source database is recreated locally with
		// row parity (the cluster move drops/recreates databases by name via --create).
		requireTargetCount(t, env, "e2e_src_single", "orders", 120)
		requireTargetCount(t, env, "e2e_src_single", "items", 45)
		requireTargetCount(t, env, "e2e_cluster_a", "widgets", 33)

		// The recorded counts are merged across databases under a "<db>.<schema>.<table>"
		// key; the extra database proves the cluster moved more than one DB.
		require.Equal(t, int64(33), rec.RowCountsTgt["e2e_cluster_a.public.widgets"],
			"recorded target count for the second database's table")

		// Ownership is preserved: the app role (recreated from the source globals)
		// still owns its database and table on the target.
		owner, err := env.PG.ScalarDB("e2e_cluster_a",
			"SELECT tableowner FROM pg_tables WHERE schemaname = 'public' AND tablename = 'widgets'")
		require.NoError(t, err)
		require.Equal(t, clusterAppRole, owner, "the cluster move must preserve table ownership")
		dbOwner, err := env.PG.Scalar("SELECT r.rolname FROM pg_database d JOIN pg_roles r ON d.datdba = r.oid WHERE d.datname = 'e2e_cluster_a'")
		require.NoError(t, err)
		require.Equal(t, clusterAppRole, dbOwner, "the cluster move must preserve database ownership")

		// The panel reads the migrated rows; the app role logs in with its migrated
		// password and reads/writes its tables; a table it creates afterwards is
		// readable by the panel.
		requirePanelReads(t, env, "e2e_cluster_a", "public", "widgets", 33)
		requirePanelReads(t, env, "e2e_src_single", "public", "orders", 120)
		requireAppReadWrite(t, env, clusterAppRole, clusterAppPass, "e2e_cluster_a", "public.widgets", 33,
			"INSERT INTO public.widgets VALUES (100000, 'app')")
		requireAppCreatesPanelReadable(t, env, clusterAppRole, clusterAppPass, "e2e_cluster_a", "app_after_cluster")
	})

	// ---- a source that needs superuser rights: refused, then trusted -----
	// Last, because the whole-cluster pull would be refused for this source too.
	t.Run("trusted-source", func(t *testing.T) {
		const source, target, second = "e2e_src_trusted", "e2e_tgt_trusted", "e2e_tgt_second"
		require.NoError(t, src.CreateDatabase(source))
		src.MustExec(source, "CREATE TABLE orders(id int PRIMARY KEY)")
		src.MustExec(source, "INSERT INTO orders SELECT generate_series(1,20)")
		src.MustExec(source, "CREATE FUNCTION on_ddl() RETURNS event_trigger LANGUAGE plpgsql AS 'BEGIN END'")
		src.MustExec(source, "CREATE EVENT TRIGGER e2e_on_ddl ON ddl_command_end EXECUTE FUNCTION on_ddl()")
		createAppOwnedDB(t, env, "e2e_trusted_app", target)
		createAppOwnedDB(t, env, "e2e_second_app", second)
		tables := "SELECT count(*) FROM pg_tables WHERE schemaname = 'public'"
		triggers := "SELECT count(*) FROM pg_event_trigger WHERE evtname = 'e2e_on_ddl'"

		refused := func(when, target string) {
			t.Helper()
			id, err := env.Panel.MigrateSingleDB(src.Conn(source), target)
			require.NoError(t, err)
			rec := env.Panel.AwaitMigration(t, id, 4*time.Minute)
			require.Equalf(t, "failed", rec.Status, "%s: an event trigger needs superuser rights", when)
			require.Regexp(t, `\n- .*e2e_on_ddl`, rec.Error, "the refusal lists what it found")
			require.NotContains(t, rec.SourceSummary, "trusted source")
		}
		refused("without the option", target)
		for _, query := range []string{tables, triggers} {
			n, err := env.PG.ScalarDB(target, query)
			require.NoError(t, err)
			require.Equal(t, "0", n, "a refused import leaves the target untouched")
		}
		leftovers, err := env.PG.Scalar("SELECT (SELECT count(*) FROM pg_database WHERE datname LIKE 'indiepg\\_check\\_%')" +
			" + (SELECT count(*) FROM pg_roles WHERE rolname LIKE 'indiepg\\_restore\\_%')")
		require.NoError(t, err)
		require.Equal(t, "0", leftovers, "a refused import leaves no check database and no restore role")

		id, err := env.Panel.MigrateSingleDBTrusted(src.Conn(source), target)
		require.NoError(t, err)
		rec := env.Panel.AwaitMigration(t, id, 4*time.Minute)
		require.Equalf(t, "completed", rec.Status, "trusted import must complete; phase=%q error=%q", rec.Phase, rec.Error)
		require.Contains(t, rec.SourceSummary, "(trusted source)", "the history shows the option")
		requireTargetCount(t, env, target, "orders", 20)
		n, err := env.PG.ScalarDB(target, triggers)
		require.NoError(t, err)
		require.Equal(t, "1", n, "a trusted import restores what needs superuser rights")

		// The first target has data now, so this one needs an empty target.
		refused("after a trusted import", second)
	})
}

// The source-side app role that owns the cluster scenario's database.
const (
	clusterAppRole = "e2e_cluster_app"
	clusterAppPass = "E2eClusterAppPw-1"
)

// requireSourceCount asserts a row count on the source database (ground truth in).
func requireSourceCount(t *testing.T, src *harness.SourcePG, db, table string, want int) {
	t.Helper()
	got, err := src.CountRows(db, table)
	require.NoError(t, err)
	require.Equalf(t, want, got, "source %s.%s row count", db, table)
}

// requireTargetCount asserts a row count on the panel's local Postgres (ground
// truth out), read directly over the socket — bypassing the API.
func requireTargetCount(t *testing.T, env *harness.Env, db, table string, want int) {
	t.Helper()
	got, err := env.PG.CountRowsDB(db, table)
	require.NoErrorf(t, err, "count %s.%s on the panel target", db, table)
	require.Equalf(t, want, got, "target %s.%s row count", db, table)
}
