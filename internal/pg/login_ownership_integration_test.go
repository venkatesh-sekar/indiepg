//go:build integration

package pg

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbmodel"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// requireNotReader checks that login is nobody's reader in database: it is not
// taken for one, repairing read access passes it by, and it can read nothing.
func requireNotReader(t *testing.T, m *Manager, database, login, table string) {
	t.Helper()
	ctx := testContext(t)
	state, _, err := m.InspectReadonly(ctx, database, login, nil)
	require.NoError(t, err)
	require.Equal(t, dbmodel.StateForeign, state)
	_, err = m.EnsureReadonly(ctx, database, login, "reader-password")
	requireCode(t, core.CodeConflict, err)
	steps, _, err := m.RepairReadAccess(ctx, database, false)
	require.NoError(t, err)
	for _, s := range steps {
		if s.Detail != "" && s.Status != statusSkipped {
			require.NotContains(t, s.Detail, login)
		}
	}
	require.False(t, one[bool](t, connectNamed(t, "postgres", database),
		`SELECT has_schema_privilege($1::name, split_part($2, '.', 1), 'USAGE') AND has_table_privilege($1::name, $2, 'SELECT')`, login, table))
}

func shopDatabase(t *testing.T, name string) {
	t.Helper()
	mustExec(t, connectAs(t, "postgres", "postgres"), "CREATE DATABASE "+name)
	mustExec(t, connectAs(t, "postgres", name), "CREATE SCHEMA shop", "CREATE TABLE shop.orders (id int)")
}

// A login reads the database it was made for. A database that later takes the
// same name is another database, however it got there.
func TestReader_StaysWithItsDatabase_Integration(t *testing.T) {
	m, super := integrationManager(t), connectAs(t, "postgres", "postgres")
	ctx := testContext(t)
	setup := func(t *testing.T) (db, login string) {
		db = "shop" + uniqueSuffix()
		login = db + "_readonly"
		dropAfter(t, []string{db, db + "_new", db + "_old"}, []string{login})
		shopDatabase(t, db)
		_, err := m.EnsureReadonly(ctx, db, login, "reader-password")
		require.NoError(t, err)
		mustExec(t, connectAs(t, login, db), "SELECT * FROM shop.orders")
		return db, login
	}
	drop := func(t *testing.T, db string) { mustExec(t, super, "DROP DATABASE "+db+" WITH (FORCE)") }

	t.Run("deleted and created again", func(t *testing.T) {
		db, login := setup(t)
		drop(t, db)
		shopDatabase(t, db)
		requireNotReader(t, m, db, login, "shop.orders")

		// Taking it over is a deliberate step, and works more than once.
		step, err := m.AdoptReadonly(ctx, db, login, true)
		require.NoError(t, err)
		require.Equal(t, statusPlanned, step.Status)
		requireNotReader(t, m, db, login, "shop.orders")
		for _, want := range []string{statusDone, statusUnchanged} {
			step, err = m.AdoptReadonly(ctx, db, login, false)
			require.NoError(t, err)
			require.Equal(t, want, step.Status)
		}
		mustExec(t, connectAs(t, login, db), "SELECT * FROM shop.orders")
		state, _, err := m.InspectReadonly(ctx, db, login, nil)
		require.NoError(t, err)
		require.Equal(t, dbmodel.StateReady, state)
	})
	t.Run("another database renamed into its place", func(t *testing.T) {
		db, login := setup(t)
		shopDatabase(t, db+"_new")
		mustExec(t, super, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname LIKE '"+db+"%'",
			"ALTER DATABASE "+db+" RENAME TO "+db+"_old", "ALTER DATABASE "+db+"_new RENAME TO "+db)
		requireNotReader(t, m, db, login, "shop.orders")
		// The old database still has its reader, so nobody else may take it over.
		_, err := m.AdoptReadonly(ctx, db, login, false)
		requireCode(t, core.CodeConflict, err)
	})
	t.Run("dump and restore of the same database", func(t *testing.T) {
		db, login := setup(t)
		file := "/tmp/" + db + ".sql"
		out, err := inContainer(t, "pg_dump", "-U", "postgres", "--create", "-f", file, db)
		require.NoError(t, err, out)
		drop(t, db)
		out, err = inContainer(t, "psql", "-qXU", "postgres", "-v", "ON_ERROR_STOP=1", "-f", file)
		require.NoError(t, err, out)
		state, _, err := m.InspectReadonly(ctx, db, login, nil)
		require.NoError(t, err)
		require.Equal(t, dbmodel.StateReady, state)
	})
	t.Run("the login cannot change where it belongs", func(t *testing.T) {
		db, login := setup(t)
		conn := connectAs(t, login, db)
		_, err := conn.Exec(ctx, fmt.Sprintf("ALTER ROLE %s IN DATABASE %s SET indiepg.login = 'v1'", login, db))
		require.Error(t, err)
		_, err = conn.Exec(ctx, fmt.Sprintf("ALTER ROLE %s SET indiepg.login = 'v1'", login))
		require.Error(t, err)
	})
}

// One database's reader is never given another database, whatever it is called.
func TestReader_OfOneDatabaseOnly_Integration(t *testing.T) {
	m, ctx := integrationManager(t), testContext(t)
	db := "shop" + uniqueSuffix()
	other := db + "_other"
	login := other + "_readonly" // the usual name in the other database
	dropAfter(t, []string{db, other}, []string{login})
	shopDatabase(t, db)
	shopDatabase(t, other)
	_, err := m.EnsureReadonly(ctx, db, login, "reader-password")
	require.NoError(t, err)

	requireNotReader(t, m, other, login, "shop.orders")
	_, err = m.AdoptReadonly(ctx, other, login, false)
	requireCode(t, core.CodeConflict, err)
	d, err := m.DatabaseDetail(ctx, other)
	require.NoError(t, err)
	require.False(t, slices.ContainsFunc(d.Logins, func(l dbmodel.Login) bool { return l.Name == login }), "%+v", d.Logins)
	mustExec(t, connectAs(t, login, db), "SELECT * FROM shop.orders")
}

// Logins that v0.20.0 or somebody else made carry no proof. They stay as they
// are, are listed under their database, and are taken over only on request.
func TestReader_WithoutMarker_Integration(t *testing.T) {
	m, ctx, super := integrationManager(t), testContext(t), connectAs(t, "postgres", "postgres")
	db := "shop" + uniqueSuffix()
	login, writer, stranger := db+"_readonly", db+"_writer", db+"_readwrite"
	dropAfter(t, []string{db}, []string{login, writer, stranger})
	shopDatabase(t, db)
	mustExec(t, super, "CREATE ROLE "+login+" LOGIN", "COMMENT ON ROLE "+login+" IS 'for the reports'",
		fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s", db, login),
		"CREATE ROLE "+writer+" LOGIN", fmt.Sprintf("GRANT CONNECT, CREATE ON DATABASE %s TO %s", db, writer),
		"CREATE ROLE "+stranger+" LOGIN")

	requireNotReader(t, m, db, login, "shop.orders")
	d, err := m.DatabaseDetail(ctx, db)
	require.NoError(t, err)
	i := slices.IndexFunc(d.Logins, func(l dbmodel.Login) bool { return l.Name == login })
	require.GreaterOrEqual(t, i, 0, "%+v", d.Logins)
	require.Equal(t, admin.LoginReadonly, d.Logins[i].Kind)
	require.False(t, d.Logins[i].Managed)
	// A name alone, without the right to connect that came with it, says nothing.
	require.False(t, slices.ContainsFunc(d.Logins, func(l dbmodel.Login) bool { return l.Name == stranger }), "%+v", d.Logins)

	_, err = m.AdoptReadonly(ctx, db, writer, false)
	requireCode(t, core.CodeConflict, err)
	_, err = m.AdoptReadonly(ctx, db, db+"_nobody", false)
	requireCode(t, core.CodeNotFound, err)
	step, err := m.AdoptReadonly(ctx, db, login, false)
	require.NoError(t, err)
	require.Equal(t, statusDone, step.Status)
	mustExec(t, connectAs(t, login, db), "SELECT * FROM shop.orders")
	steps, _, err := m.RepairReadAccess(ctx, db, false)
	require.NoError(t, err)
	for _, s := range steps {
		require.Equal(t, statusUnchanged, s.Status, s.Detail)
	}
}

// Rights that a login gets only after SET ROLE are rights all the same.
func TestSetAppSchemas_CountsEveryRole_Integration(t *testing.T) {
	m, ctx, super := integrationManager(t), testContext(t), connectAs(t, "postgres", "postgres")
	s, pw := testApp(t)
	_, err := m.EnsureApp(ctx, s, pw)
	require.NoError(t, err)
	group := s.Database + "_group"
	dropAfter(t, nil, []string{group})
	mustExec(t, super, "CREATE ROLE "+group, fmt.Sprintf("GRANT CREATE ON DATABASE %s TO %s", s.Database, group),
		fmt.Sprintf("ALTER ROLE %s NOINHERIT", s.App), fmt.Sprintf("GRANT %s TO %s", group, s.App))
	for range 2 {
		_, err = m.SetAppSchemas(ctx, s.Database, s.App, false)
		requireCode(t, core.CodeSafety, err)
	}
	mustExec(t, super, fmt.Sprintf("REVOKE CREATE ON DATABASE %s FROM %s", s.Database, s.App)) // the direct right is gone already
	_, err = m.SetAppSchemas(ctx, s.Database, s.App, false)
	requireCode(t, core.CodeSafety, err)
	mustExec(t, super, fmt.Sprintf("REVOKE %s FROM %s", group, s.App))
	_, err = m.SetAppSchemas(ctx, s.Database, s.App, false)
	require.NoError(t, err)
}

// An app database can be read-only by default. Its access is still managed: what
// was asked for is done, and the default stays as it was.
func TestReader_OfAReadOnlyDatabase_Integration(t *testing.T) {
	m, ctx, super := integrationManager(t), testContext(t), connectAs(t, "postgres", "postgres")
	db := "shop" + uniqueSuffix()
	login, older, role := db+"_readonly", db+"_reports", db+"_readwrite"
	dropAfter(t, []string{db}, []string{login, older, role})
	shopDatabase(t, db)
	mustExec(t, super, "CREATE ROLE "+older+" LOGIN", fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s", db, older),
		"CREATE ROLE "+role+" LOGIN", "ALTER DATABASE "+db+" SET default_transaction_read_only = on")

	_, err := m.EnsureReadonly(ctx, db, login, "reader-password")
	require.NoError(t, err)
	_, err = m.AdoptReadonly(ctx, db, older, false)
	require.NoError(t, err)
	_, err = m.AdminGrant(ctx, admin.AccessReadwrite, role, db, "shop", "postgres")
	require.NoError(t, err)
	_, err = m.AddExtension(ctx, db, "citext")
	require.NoError(t, err)

	mustExec(t, super, fmt.Sprintf("ALTER ROLE postgres IN DATABASE %s SET default_transaction_read_only = off", db))
	mustExec(t, connectAs(t, "postgres", db), "CREATE SCHEMA later", "CREATE TABLE later.notes (id int)")
	mustExec(t, super, fmt.Sprintf("ALTER ROLE postgres IN DATABASE %s RESET default_transaction_read_only", db))
	_, _, err = m.RepairReadAccess(ctx, db, false)
	require.NoError(t, err)

	for _, reader := range []string{login, older} {
		c := connectNamed(t, reader, db)
		mustExec(t, c, "SELECT * FROM shop.orders", "SELECT * FROM later.notes")
		require.Equal(t, "on", one[string](t, c, "SHOW default_transaction_read_only"))
	}
}
