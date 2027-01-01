package admin

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

func TestMarkers(t *testing.T) {
	require.Equal(t, "indiepg:app v1 db=myapp state=creating", AppMarker("myapp", AppCreating))
	require.Equal(t, "indiepg:app v1 db=myapp state=ready", AppMarker("myapp", AppReady))
	require.Equal(t, "indiepg:login v1 db=myapp kind=app", LoginMarker("myapp", LoginApp))
	require.Equal(t, "indiepg:login v1 db=myapp kind=readonly", LoginMarker("myapp", LoginReadonly))

	// Names that look like part of a marker still come back whole.
	for _, db := range []string{"myapp", "my app", "x kind=app", "x state=ready", `q"uo'te`, `back\slash`} {
		gotDB, state, ok := ParseAppMarker(AppMarker(db, AppReady))
		require.True(t, ok, db)
		require.Equal(t, []string{db, AppReady}, []string{gotDB, state})
		gotDB, kind, ok := ParseLoginMarker(LoginMarker(db, LoginReadonly))
		require.True(t, ok, db)
		require.Equal(t, []string{db, LoginReadonly}, []string{gotDB, kind})
	}
	for _, c := range []string{"", "myapp", "indiepg:app v1 db= state=ready", "indiepg:app v1 db=myapp",
		"indiepg:app v1 db=myapp state=other", "indiepg:app v2 db=myapp state=ready",
		" indiepg:app v1 db=myapp state=ready", "indiepg:app v1 db=myapp state=ready "} {
		_, _, ok := ParseAppMarker(c)
		require.False(t, ok, "%q", c)
	}
	_, _, ok := ParseLoginMarker(AppMarker("myapp", AppReady))
	require.False(t, ok)
	_, _, ok = ParseLoginMarker("indiepg:login v1 db=myapp kind=owner")
	require.False(t, ok)
}

func TestCreateAppOwner_marksTheRoleAsUnfinished(t *testing.T) {
	stmts, err := CreateAppOwner("myapp", "myapp_owner", "indiepg_admin")
	require.NoError(t, err)
	require.Equal(t, []string{
		`CREATE ROLE "myapp_owner" NOLOGIN;`,
		`GRANT "myapp_owner" TO "indiepg_admin";`,
		`COMMENT ON ROLE "myapp_owner" IS 'indiepg:app v1 db=myapp state=creating';`,
	}, stmts)
	_, err = CreateAppOwner(`my"app`, "myapp_owner", "indiepg_admin")
	require.Error(t, err)
}

func TestAppGrants(t *testing.T) {
	a := AppAccess{Database: "myapp", Owner: "myapp_owner", App: "myapp_app", Readonly: "myapp_readonly",
		AppSchemas: true, PanelRoles: []string{"indiepg_admin", "indiepg_readonly"}}
	stmts, err := AppGrants(a)
	require.NoError(t, err)
	sql := strings.Join(stmts, "\n")
	for _, want := range []string{
		`REVOKE CONNECT, TEMPORARY ON DATABASE "myapp" FROM PUBLIC;`,
		`GRANT CONNECT, TEMPORARY, CREATE ON DATABASE "myapp" TO "myapp_app";`,
		`GRANT CONNECT ON DATABASE "myapp" TO "indiepg_admin";`,
		`GRANT CONNECT ON DATABASE "myapp" TO "indiepg_readonly";`,
		`GRANT CREATE ON SCHEMA "public" TO "myapp_app";`,
		`ro text := 'myapp_readonly';`,
		`known text[] := ARRAY['postgres', 'myapp_app', 'myapp_owner']::text[];`,
	} {
		require.Contains(t, sql, want)
	}
	a.AppSchemas = false
	stmts, err = AppGrants(a)
	require.NoError(t, err)
	require.Contains(t, strings.Join(stmts, "\n"), `GRANT CONNECT, TEMPORARY ON DATABASE "myapp" TO "myapp_app";`)
}

func TestSetRoleVerifier(t *testing.T) {
	const verifier = "SCRAM-SHA-256$4096:c2FsdA==$a2V5:a2V5"
	const old = "SCRAM-SHA-256$4096:b2xk$b2xk:b2xk"
	stmts, err := SetRoleVerifier(`odd "role`, old, verifier)
	require.NoError(t, err)
	require.Len(t, stmts, 2)
	require.Contains(t, stmts[0], `who text := 'odd "role';`)
	require.Contains(t, stmts[0], "FOR UPDATE")
	require.Contains(t, stmts[0], fmt.Sprintf("'%x'", sha256.Sum256([]byte(old))))
	require.NotContains(t, strings.Join(stmts, "\n"), old)
	require.Equal(t, `ALTER ROLE "odd ""role" PASSWORD '`+verifier+`';`, stmts[1])

	for _, plain := range []string{"", "hunter2", "md5a3556571e93b0d20722ba62be61e8c2d"} {
		_, err := SetRoleVerifier("myapp_app", old, plain)
		require.Error(t, err, "only a verifier may reach the server")
		if plain != "" {
			require.NotContains(t, err.Error(), plain)
		}
	}
	_, err = SetRoleVerifier("x"+roleGuardTag, old, verifier)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}

func TestSetConnectionLimit(t *testing.T) {
	for limit, want := range map[int]string{
		-1: `ALTER DATABASE "my-app" CONNECTION LIMIT -1;`, 25: `ALTER DATABASE "my-app" CONNECTION LIMIT 25;`} {
		got, err := SetConnectionLimit("my-app", limit)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	for _, limit := range []int{0, -2, -100} { // -2 marks a broken database
		_, err := SetConnectionLimit("myapp", limit)
		require.Equal(t, core.CodeValidation, core.CodeOf(err), "%d", limit)
	}
}

func TestSetCreateOnDatabase(t *testing.T) {
	on, err := SetCreateOnDatabase("myapp", "myapp_app", true)
	require.NoError(t, err)
	require.Equal(t, `GRANT CREATE ON DATABASE "myapp" TO "myapp_app";`, on)
	off, err := SetCreateOnDatabase("myapp", "myapp_app", false)
	require.NoError(t, err)
	require.Equal(t, `REVOKE CREATE ON DATABASE "myapp" FROM "myapp_app";`, off)
}

func TestGuards(t *testing.T) {
	g, err := RequireComment("myapp_owner", AppMarker("myapp", AppCreating))
	require.NoError(t, err)
	require.Contains(t, g, `who text := 'myapp_owner';`)
	require.Contains(t, g, `IS DISTINCT FROM 'indiepg:app v1 db=myapp state=creating'`)
	require.Contains(t, g, "FOR UPDATE")
	n, err := RequireNoCreate("myapp", "myapp_app")
	require.NoError(t, err)
	require.Contains(t, n, `has_database_privilege(r.oid, 'myapp', 'CREATE')`)
	_, err = RequireNoCreate("x"+roleGuardTag, "myapp_app")
	require.Equal(t, core.CodeValidation, core.CodeOf(err))

	for _, s := range append(LogGuards(), g, n, SetLocalRole("indiepg_admin"), SetLocalRole("")) {
		require.True(t, IsGuard(s), s)
	}
	for _, s := range []string{`CREATE ROLE "x" NOLOGIN;`, `COMMENT ON ROLE "x" IS '';`, "SET LOCAL lock_timeout = '2s';"} {
		require.False(t, IsGuard(s), s)
	}
}

func TestCreateExtensionIn(t *testing.T) {
	got, err := CreateExtensionIn("pg_trgm", "public")
	require.NoError(t, err)
	require.Equal(t, `CREATE EXTENSION IF NOT EXISTS "pg_trgm" SCHEMA "public";`, got)
}
