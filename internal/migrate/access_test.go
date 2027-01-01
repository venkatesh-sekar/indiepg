package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAccessNote(t *testing.T) {
	require.Contains(t, access{Owner: "app"}.note("shop"), `it holds no tables`)
	require.Equal(t, `Who may use the 3 table(s) in "shop": Only "app", the owner. No other login was given a right on them.`,
		access{Owner: "app", Tables: 3}.note("shop"))
	n := access{Owner: "app", Tables: 3, Closed: 2, Without: []string{"partner"},
		Grants: []accessGrant{{Role: "", Reads: 1}, {Role: "staff", Reads: 3, Writes: 3}, {Role: "odd", Reads: 2, Writes: 1}}}.note("shop")
	require.Contains(t, n, `Besides the owner "app": everyone (reads 1), "staff" (reads and changes 3), "odd" (reads 2, changes 1).`)
	require.Contains(t, n, "2 function(s) are closed to other logins")
	require.Contains(t, n, `"partner" may create tables here but can't use the imported ones.`)
}

// Which functions the source closed is known from the dump alone. A single database
// takes that over and nothing else about rights.
func TestParsePlan_closedFunctions(t *testing.T) {
	ddl := `REVOKE ALL ON FUNCTION public.secret(a integer) FROM PUBLIC;
REVOKE ALL ON PROCEDURE public.tidy() FROM PUBLIC;
REVOKE ALL ON TYPE public.kind FROM PUBLIC;
REVOKE USAGE ON SCHEMA public FROM PUBLIC;
REVOKE ALL ON FUNCTION public.f(a integer) FROM app;
GRANT ALL ON FUNCTION public.secret(a integer) TO app;
REVOKE ALL ON FUNCTION pg_catalog.pg_read_file(text) FROM PUBLIC;
`
	single, cluster := parsePlan("", ddl, false), parsePlan("", ddl, true)
	require.Len(t, single.closed, 3, single.closed)
	require.Equal(t, single.closed, cluster.closed)
	require.Empty(t, append(single.blockers, append(single.grants, single.defaultACLs...)...))
	require.NotEmpty(t, cluster.blockers, "a whole server's grants all have to be understood")
}
