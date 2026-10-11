package pg

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

func TestAdminCreateReadonlyUser_UsesMixedOwnerSafeTransaction(t *testing.T) {
	r := exec.NewFakeRunner()
	m := newManager(r)

	res, err := m.AdminCreateReadonlyUser(
		context.Background(),
		"report_reader",
		"topsecret",
		"appdb",
		"public",
		"app_writer",
	)
	require.NoError(t, err)
	require.True(t, res.OK)
	require.NotContains(t, strings.Join(res.Statements, "\n"), "topsecret")

	calls := r.Calls()
	require.Len(t, calls, 1)
	call := calls[0]
	require.Equal(t, "postgres", call.AsUser,
		"the ACL transaction must handle existing objects owned by postgres")
	require.Contains(t, call.Args, "--single-transaction")
	require.Contains(t, call.Stdin,
		`GRANT SELECT ON ALL TABLES IN SCHEMA "public" TO "report_reader";`)
	require.Contains(t, call.Stdin,
		`ALTER DEFAULT PRIVILEGES FOR ROLE "app_writer" IN SCHEMA "public" GRANT SELECT ON TABLES TO "report_reader";`)
}

func TestAdminGrantOwner_UsesDatabaseOwnerSafeTransaction(t *testing.T) {
	r := exec.NewFakeRunner()
	m := newManager(r)

	res, err := m.AdminGrant(
		context.Background(),
		"owner",
		"app_owner",
		"appdb",
		"public",
		"",
	)
	require.NoError(t, err)
	require.True(t, res.OK)

	calls := r.Calls()
	require.Len(t, calls, 2, "the grant, then the panel read access")
	call := calls[0]
	require.Equal(t, "postgres", call.AsUser,
		"ownership transfer must work when postgres owns the existing database")
	require.Contains(t, call.Args, "--single-transaction")
	require.Contains(t, call.Stdin, `ALTER DATABASE "appdb" OWNER TO "app_owner";`)
	require.Contains(t, call.Stdin, `ALTER SCHEMA "public" OWNER TO "app_owner";`)
	reassign, err := admin.ReassignObjects("postgres", "app_owner")
	require.NoError(t, err)
	require.Contains(t, call.Stdin, reassign,
		"postgres-owned user objects change hands in the same transaction as the database")
}

// Owner access hands over every postgres-owned user object, so it is never
// applied to the maintenance database or the templates.
func TestAdminGrantOwner_refusesReservedDatabases(t *testing.T) {
	for _, db := range []string{"postgres", "template0", "template1"} {
		r := exec.NewFakeRunner()
		m := newManager(r)
		_, err := m.AdminGrant(context.Background(), admin.AccessOwner, "app_owner", db, "public", "")
		require.Error(t, err, db)
		require.Equal(t, core.CodeValidation, core.CodeOf(err))
		require.Empty(t, r.Calls(), "nothing runs for %s", db)
	}
}

// A database the panel provisions must be readable by the panel. Before this
// grant existed, AdminNewApp wired up the operator's own <db>_readonly
// credential but never the panel's internal read role, so the Data page listed
// the new database's tables (pg_catalog is world-readable) and then failed every
// row fetch with "permission denied for table ...".
func TestEnsurePanelRead_grantsPanelRoleReadAccess(t *testing.T) {
	r := exec.NewFakeRunner()
	m := newManager(r)

	res, err := m.EnsurePanelRead(context.Background(), "appdb")
	require.NoError(t, err)
	require.True(t, res.OK)

	calls := r.Calls()
	require.Len(t, calls, 1)
	call := calls[0]
	require.Equal(t, "postgres", call.AsUser,
		"objects may be owned by roles the panel admin cannot inherit")
	require.Contains(t, call.Args, "--single-transaction")
	require.Contains(t, call.Args, "appdb")

	require.Contains(t, call.Stdin, "SET LOCAL lock_timeout = '2s';")
	require.Contains(t, call.Stdin, "db text := 'appdb';")
	require.Contains(t, call.Stdin, "GRANT SELECT ON TABLE %s TO %I")
	require.Contains(t, call.Stdin, "ALTER DEFAULT PRIVILEGES FOR ROLE %I GRANT %s ON %s TO %I")

	// No write privilege and no role membership is handed to the panel's read
	// role.
	for _, forbidden := range []string{"INSERT", "UPDATE", "DELETE", "TRUNCATE"} {
		require.NotContains(t, call.Stdin, forbidden)
	}
}

func TestEnsurePanelRead_rejectsBadDatabaseName(t *testing.T) {
	r := exec.NewFakeRunner()
	m := newManager(r)

	_, err := m.EnsurePanelRead(context.Background(), "bad\nname")
	require.Error(t, err)
	require.Empty(t, r.Calls())
}

// Repair must work on any database the cluster holds, including adopted ones
// whose names are legal in Postgres but not panel-style identifiers.
func TestEnsurePanelRead_acceptsAnyCatalogName(t *testing.T) {
	r := exec.NewFakeRunner()
	m := newManager(r)

	_, err := m.EnsurePanelRead(context.Background(), "my-app")
	require.NoError(t, err)
	require.Len(t, r.Calls(), 1)
	require.Contains(t, r.Calls()[0].Stdin, "db text := 'my-app';")
}

func TestEnsurePanelRead_refusesTemplates(t *testing.T) {
	r := exec.NewFakeRunner()
	m := newManager(r)

	for _, db := range []string{"template0", "template1"} {
		_, err := m.EnsurePanelRead(context.Background(), db)
		require.Error(t, err)
	}
	require.Empty(t, r.Calls())
}

// The startup/post-restore self-heal walks every database; one that fails (a
// dropped-mid-walk database, a lock conflict) must not leave the rest unrepaired.
func TestEnsurePanelReadEach_continuesPastFailures(t *testing.T) {
	r := exec.NewFakeRunner()
	r.On("-d broken", exec.FakeResponse{Stderr: "FATAL: database \"broken\" does not exist", ExitCode: 2, Err: errors.New("exit status 2")})
	m := newManager(r)

	repaired, failed := m.ensurePanelReadEach(context.Background(), []string{"alpha", "broken", "gamma"})
	require.Equal(t, []string{"alpha", "gamma"}, repaired)
	require.Len(t, failed, 1)
	require.Contains(t, failed["broken"].Error(), "admin statement failed")
	require.Len(t, r.Calls(), 3)
}

// A database the panel just created already exists when the grant runs (CREATE
// DATABASE cannot share its transaction), so a grant failure is reported as a
// warning on a successful result rather than as "create failed".
func TestWithPanelRead_warnsInsteadOfFailing(t *testing.T) {
	r := exec.NewFakeRunner()
	r.Default = exec.FakeResponse{Stderr: "ERROR: role \"indiepg_readonly\" does not exist", ExitCode: 1, Err: errors.New("exit status 1")}
	m := newManager(r)

	base := core.Ok(`database "appdb" created`).WithStatements(`CREATE DATABASE "appdb";`)
	res := m.withPanelRead(context.Background(), base, "appdb", "app_owner")
	require.True(t, res.OK)
	require.Equal(t, base.Message, res.Message)
	require.Equal(t, base.Statements, res.Statements)
	require.Contains(t, res.Data["warning"], "Grant panel read access")
	require.Contains(t, res.Data["warning"], `role "indiepg_readonly" does not exist`)
}

func TestWithPanelRead_namesKnownCreators(t *testing.T) {
	r := exec.NewFakeRunner()
	m := newManager(r)

	base := core.Ok(`app "appdb" provisioned`).WithStatements(`CREATE DATABASE "appdb" OWNER "appdb_owner";`)
	res := m.withPanelRead(context.Background(), base, "appdb", "appdb_app", "appdb_owner")
	require.True(t, res.OK)
	require.Nil(t, res.Data)
	require.Equal(t, `CREATE DATABASE "appdb" OWNER "appdb_owner";`, res.Statements[0])
	require.Greater(t, len(res.Statements), 1, "the panel read grants are recorded")

	calls := r.Calls()
	require.Len(t, calls, 1)
	require.Equal(t, "postgres", calls[0].AsUser)
	require.Contains(t, calls[0].Args, "appdb")
	// Default privileges only fire for the role that creates an object; on a
	// fresh database the catalog knows no creator yet, so the app's roles are
	// named explicitly.
	require.Contains(t, calls[0].Stdin, "known text[] := ARRAY['postgres', 'appdb_app', 'appdb_owner']::text[];")
}

// Granting CREATE or ownership introduces a new object creator — typically the
// app role a migrated database (restored --no-owner, so owned by postgres) is
// handed to. The panel's read defaults for that role follow the grant, so the
// app's later tables stay browseable.
func TestAdminGrant_extendsPanelReadToNewCreators(t *testing.T) {
	tests := []struct {
		level   string
		creator string
		known   string
	}{
		{"create", "app_rw", "ARRAY['postgres', 'app_rw', 'app_user']"},
		{"owner", "", "ARRAY['postgres', 'app_user']"},
		{"readwrite", "app_rw", "ARRAY['postgres', 'app_rw']"},
	}
	for _, tc := range tests {
		t.Run(tc.level, func(t *testing.T) {
			r := exec.NewFakeRunner()
			m := newManager(r)

			lvl, err := admin.ParseAccessLevel(tc.level)
			require.NoError(t, err)
			_, err = m.AdminGrant(context.Background(), lvl, "app_user", "appdb", "public", tc.creator)
			require.NoError(t, err)

			calls := r.Calls()
			require.Len(t, calls, 2, "the operator's grant, then the panel read access")
			require.NotContains(t, calls[0].Stdin, "indiepg_readonly",
				"the panel read grants must not share the operator's grant transaction")
			require.Contains(t, calls[1].Args, "--single-transaction")
			require.Contains(t, calls[1].Stdin, "db text := 'appdb';")
			require.Contains(t, calls[1].Stdin, "known text[] := "+tc.known+"::text[];")
		})
	}
}

// Unrelated contention on the database (an app's open DDL transaction makes the
// panel read grants hit their lock timeout) must not roll back the grant the
// operator asked for: it is committed first and the result carries a warning.
func TestAdminGrant_panelReadFailureOnlyWarns(t *testing.T) {
	r := &failStdinRunner{FakeRunner: exec.NewFakeRunner(), needle: "indiepg_readonly"}
	m := newManager(r)

	res, err := m.AdminGrant(context.Background(), admin.AccessCreate, "app_user", "appdb", "public", "app_rw")
	require.NoError(t, err)
	require.True(t, res.OK)
	require.Contains(t, res.Message, `granted create on "appdb" to "app_user"`)
	require.Contains(t, res.Data["warning"], "lock timeout")
	require.Contains(t, res.Statements[0], `GRANT CONNECT ON DATABASE "appdb" TO "app_user";`)
}

// failStdinRunner fails (like a psql lock timeout) every call whose SQL script
// contains needle, and succeeds otherwise; every call is recorded.
type failStdinRunner struct {
	*exec.FakeRunner
	needle string
}

func (f *failStdinRunner) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	res, err := f.FakeRunner.Run(ctx, spec)
	if strings.Contains(spec.Stdin, f.needle) {
		res.Stderr, res.ExitCode = "ERROR:  canceling statement due to lock timeout", 3
		return res, core.ExecError("command failed (exit 3)").Wrap(errors.New("exit status 3"))
	}
	return res, err
}

// DROP ROLE first clears the panel's own default-privilege entries for the
// role in every connectable database (they would otherwise block the drop with
// "N objects in database ..."), then drops it on the admin pool.
func TestAdminDropRole_requiresConnection(t *testing.T) {
	r := exec.NewFakeRunner()
	m := newManager(r)
	_, err := m.AdminDropRole(context.Background(), "app_rw", "app_rw")
	require.Error(t, err)
	require.Empty(t, r.Calls(), "nothing runs before the database list is known")
}

func TestDropRoleError_namesDependentsAndFix(t *testing.T) {
	err := dropRoleError("app_rw", &pgconn.PgError{
		Code:    "2BP01",
		Message: `role "app_rw" cannot be dropped because some objects depend on it`,
		Detail:  "owner of table t\n1 object in database appdb",
	})
	require.Contains(t, err.Error(), "1 object in database appdb")
	pe, ok := core.AsError(err)
	require.True(t, ok)
	require.Contains(t, pe.Hint, `DROP OWNED BY "app_rw"`)
	require.Contains(t, pe.Hint, `REASSIGN OWNED BY "app_rw"`)

	other := dropRoleError("app_rw", errors.New("boom"))
	require.NotContains(t, other.Error(), "DROP OWNED")
}
