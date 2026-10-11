//go:build e2e

package e2e

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/test/e2e/harness"
)

// Shared assertions for the panel read-only role and app-role ownership. They
// go through the panel's Data API (served over its dedicated read-only Postgres
// role) and through REAL authenticated connections as the app's login role, so
// the database's own privilege checks decide the outcome, not the panel.

// requirePanelReads asserts the panel's Data page reads every row of
// schema.table in db: the panel's read-only role must hold SELECT on it.
func requirePanelReads(t *testing.T, env *harness.Env, db, schema, table string, want int) {
	t.Helper()
	page, err := env.Panel.TableRows(db, schema, table)
	require.NoErrorf(t, err, "the panel must read %s.%s in %s through its read-only role", schema, table, db)
	require.Equalf(t, "exact", page.TotalKind, "a small table's total must be exact (%s.%s in %s)", schema, table, db)
	require.EqualValuesf(t, want, page.Total, "panel total for %s.%s in %s", schema, table, db)
	require.Equalf(t, want, page.RowCount, "panel row count for %s.%s in %s", schema, table, db)
}

// createLoginRole creates a login role through the panel and returns its
// generated password (shown exactly once).
func createLoginRole(t *testing.T, env *harness.Env, role string) string {
	t.Helper()
	var res credentialEnvelope
	require.NoError(t, env.Panel.PostLong("/api/roles", map[string]any{
		"username":          role,
		"can_login":         true,
		"generate_password": true,
	}, &res), "POST /api/roles (%s) should succeed", role)
	require.NotEmpty(t, res.Secrets[role], "a login role must return a generated secret")
	return res.Secrets[role]
}

// createAppOwnedDB creates a login role and an (empty) database owned by it,
// both through the panel — how an operator prepares a migration target so the
// imported objects are handed to their app's role. It returns the password.
func createAppOwnedDB(t *testing.T, env *harness.Env, role, db string) string {
	t.Helper()
	pw := createLoginRole(t, env, role)
	var res resultEnvelope
	require.NoError(t, env.Panel.PostLong("/api/databases",
		map[string]string{"name": db, "owner": role}, &res),
		"POST /api/databases (%s owned by %s) should succeed", db, role)
	require.True(t, res.OK)
	owner, err := env.PG.Scalar("SELECT r.rolname FROM pg_database d JOIN pg_roles r ON d.datdba = r.oid WHERE d.datname = '" + db + "'")
	require.NoError(t, err)
	require.Equal(t, role, owner, "the target database must be owned by the app role")
	return pw
}

// requireAppReadWrite connects AS role and proves it can read table (want rows)
// and write to it (insertSQL must add exactly one row).
func requireAppReadWrite(t *testing.T, env *harness.Env, role, pw, db, table string, want int, insertSQL string) {
	t.Helper()
	got, err := env.PG.PsqlAsRole(role, pw, db, "SELECT count(*) FROM "+table)
	require.NoErrorf(t, err, "%s must be able to SELECT its table %s in %s", role, table, db)
	require.Equalf(t, strconv.Itoa(want), got, "%s's view of %s in %s", role, table, db)

	_, err = env.PG.PsqlAsRole(role, pw, db, insertSQL)
	require.NoErrorf(t, err, "%s must be able to INSERT into its table %s in %s", role, table, db)
	got, err = env.PG.PsqlAsRole(role, pw, db, "SELECT count(*) FROM "+table)
	require.NoError(t, err)
	require.Equalf(t, strconv.Itoa(want+1), got, "%s's insert into %s must land", role, table)
}

// requireAppCreatesPanelReadable connects AS role, creates and seeds a NEW table
// in public (the app's own later migration), and asserts the panel can read it:
// the creator default privileges must cover tables made after the grant ran.
func requireAppCreatesPanelReadable(t *testing.T, env *harness.Env, role, pw, db, table string) {
	t.Helper()
	_, err := env.PG.PsqlAsRole(role, pw, db,
		"CREATE TABLE public."+table+"(id int PRIMARY KEY, note text)")
	require.NoErrorf(t, err, "%s must be able to CREATE TABLE in public of %s", role, db)
	_, err = env.PG.PsqlAsRole(role, pw, db,
		"INSERT INTO public."+table+" SELECT g, 'n-'||g FROM generate_series(1,3) g")
	require.NoError(t, err)
	requirePanelReads(t, env, db, "public", table, 3)
}
