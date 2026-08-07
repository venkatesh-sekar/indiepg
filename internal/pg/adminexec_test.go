package pg

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/exec"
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
	require.Len(t, calls, 1)
	call := calls[0]
	require.Equal(t, "postgres", call.AsUser,
		"ownership transfer must work when postgres owns the existing database")
	require.Contains(t, call.Args, "--single-transaction")
	require.Contains(t, call.Stdin, `ALTER DATABASE "appdb" OWNER TO "app_owner";`)
	require.Contains(t, call.Stdin, `ALTER SCHEMA "public" OWNER TO "app_owner";`)
}
