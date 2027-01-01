package migrate

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

const (
	plainAttrs = "NOSUPERUSER INHERIT NOCREATEROLE NOCREATEDB LOGIN NOREPLICATION NOBYPASSRLS"
	sourceApp  = "CREATE ROLE app;\nALTER ROLE app WITH " + plainAttrs + " PASSWORD 'SCRAM-SHA-256$a' VALID UNTIL '2030-01-01 05:30:00+05:30';\n" +
		"ALTER ROLE app SET work_mem TO '8MB';\nCOMMENT ON ROLE app IS 'the shop; it''s ours';\n"
	sourceGroup = "CREATE ROLE staff;\nALTER ROLE staff WITH " + plainAttrs + ";\nGRANT staff TO app WITH INHERIT TRUE GRANTED BY boss;\n"
	// As a server in UTC prints the same role.
	hereApp = "CREATE ROLE app;\nALTER ROLE app WITH " + plainAttrs + " PASSWORD 'SCRAM-SHA-256$a' VALID UNTIL '2030-01-01 00:00:00+00';\n" +
		"ALTER ROLE app SET work_mem TO '8MB';\n"
	hereGroup = "CREATE ROLE staff;\nALTER ROLE staff WITH " + plainAttrs + ";\n"
)

const testToken, earlierToken = "00000000000000aa", "00000000000000bb"

func TestPlanRoles_newRolesGoInOneTransaction(t *testing.T) {
	source := sourceApp + sourceGroup + `CREATE ROLE tablespace;` + "\n" +
		`CREATE TABLESPACE fast OWNER app LOCATION '/a';` + "\n" + `GRANT CREATE ON TABLESPACE fast TO staff;` + "\n" +
		`CREATE TABLESPACE slow OWNER app LOCATION '/b';` + "\n" + `ALTER TABLESPACE slow SET (random_page_cost=1);` + "\n"
	p, left, err := planRoles(testToken, nil, source, "", ServerRoles{Tablespaces: []string{"slow"}}, []string{"appdb"}, nil)
	require.NoError(t, err)
	require.Empty(t, left)
	require.Equal(t, []string{"app", "staff", "tablespace"}, p.made)
	inTx, after, ok := strings.Cut(p.script, "COMMIT;\n")
	require.True(t, ok)
	require.Contains(t, inTx, "BEGIN;\nSET LOCAL log_statement = 'none';")
	require.Contains(t, inTx, `ALTER ROLE "app" WITH `+plainAttrs+` PASSWORD 'SCRAM-SHA-256$a' VALID UNTIL '2030-01-01 05:30:00+05:30';`)
	require.Contains(t, inTx, `ALTER ROLE "app" SET work_mem TO '8MB';`)
	require.Contains(t, inTx, `COMMENT ON ROLE "app" IS '`+roleComment(testToken)+`';`)
	require.Contains(t, inTx, `GRANT "staff" TO "app" WITH INHERIT TRUE;`, "the source's grantor is no superuser here")
	require.NotContains(t, p.script, "it''s ours", "the comment comes when the import is done")
	require.Equal(t, "CREATE TABLESPACE fast OWNER app LOCATION '/a';\nGRANT CREATE ON TABLESPACE fast TO staff;\n", after)
	require.Contains(t, p.finish, `COMMENT ON ROLE "app" IS 'the shop; it''s ours';`)
	require.Contains(t, p.finish, `COMMENT ON ROLE "staff" IS NULL;`)
}

// The list of what imports made says who made a role; the rest says that nobody has
// changed or used it since.
func TestPlanRoles_knowsItsOwnRoles(t *testing.T) {
	both := map[string]string{"app": earlierToken, "staff": earlierToken}
	panelIn := "GRANT app TO indiepg_admin WITH ADMIN OPTION, INHERIT FALSE, SET FALSE GRANTED BY postgres;\nGRANT staff TO indiepg_admin WITH ADMIN OPTION, INHERIT FALSE, SET FALSE GRANTED BY postgres;\n"
	source := sourceApp + sourceGroup
	here := hereApp + hereGroup + "GRANT staff TO app WITH INHERIT TRUE GRANTED BY postgres;\n"
	mark := roleComment(earlierToken)
	own := map[string]roleUse{"app": {Comment: mark}, "staff": {Comment: mark}}
	with := func(role string, change func(*roleUse)) map[string]roleUse {
		m := map[string]roleUse{"app": own["app"], "staff": own["staff"]}
		u := m[role]
		change(&u)
		m[role] = u
		return m
	}

	for name, tc := range map[string]struct {
		here  string
		roles map[string]roleUse
		taken []string
	}{
		"untouched":                     {here, own, nil},
		"owns a database of the import": {here, with("app", func(u *roleUse) { u.Databases = []string{"appdb"} }), nil},
		"managed by the panel":          {here + panelIn, own, nil},
		"the panel got its rights":      {here + "GRANT app TO indiepg_admin WITH ADMIN OPTION, INHERIT TRUE, SET TRUE GRANTED BY postgres;\n", own, []string{"app", "staff"}},
		"a login got the panel's kind":  {here + "GRANT app TO billing WITH ADMIN OPTION, INHERIT FALSE, SET FALSE GRANTED BY postgres;\n", own, []string{"app", "staff"}},
		"used in another database":      {here, with("app", func(u *roleUse) { u.Databases = []string{"appdb", "shop"} }), []string{"app"}},
		"finished":                      {here + "COMMENT ON ROLE app IS 'the shop; it''s ours';\n", map[string]roleUse{"app": {Comment: "the shop; it's ours"}, "staff": {}}, nil},
		"another comment":               {here + "COMMENT ON ROLE app IS 'mine';\n", with("app", func(u *roleUse) { u.Comment = "mine" }), []string{"app"}},
		"another password":              {strings.Replace(here, "$a'", "$b'", 1), own, []string{"app"}},
		"another right":                 {strings.Replace(here, "NOCREATEDB", "CREATEDB", 1), own, []string{"app"}},
		"another setting":               {strings.Replace(here, "8MB", "9MB", 1), own, []string{"app"}},
		"another expiry":                {strings.Replace(here, "2030-01-01 00", "2031-01-01 00", 1), own, []string{"app"}},
		"member of another role":        {here + "GRANT billing TO app;\n", own, []string{"app", "staff"}},
		"another member":                {here + "GRANT staff TO billing;\n", own, []string{"app", "staff"}},
		"may pass on the membership":    {strings.Replace(here, "WITH INHERIT TRUE", "WITH ADMIN OPTION, INHERIT TRUE", 1), own, []string{"app", "staff"}},
	} {
		t.Run(name, func(t *testing.T) {
			p, left, err := planRoles(testToken, both, source, tc.here, ServerRoles{Roles: tc.roles}, []string{"appdb"}, nil)
			if tc.taken == nil {
				require.NoError(t, err)
				require.Empty(t, left)
				require.Equal(t, []string{"app", "staff"}, p.made)
				require.Equal(t, both, p.tokens, "they keep the mark they have")
				require.NotContains(t, p.script, "CREATE ROLE")
				require.NotContains(t, p.script, "PASSWORD")
				return
			}
			require.Equal(t, core.CodeConflict, core.CodeOf(err))
			for _, r := range tc.taken {
				require.Contains(t, err.Error(), core.QuoteIdent(r)+" (")
			}
		})
	}
}

func TestPlanRoles_neverUsesAnAdministrator(t *testing.T) {
	_, _, err := planRoles(testToken, nil, sourceApp, hereApp, ServerRoles{Roles: map[string]roleUse{"app": {Admin: true}}}, nil, []string{"app"})
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.Contains(t, err.Error(), `administrators of this server, nothing was changed: "app"`)
}

// On a managed server postgres is no superuser. With superuser rights the restore would give
// what it owns there to the postgres of this server, who is one.
func TestDirect_cluster_trustedRefusesALesserPostgres(t *testing.T) {
	const super, plain = "CREATE ROLE postgres;\nALTER ROLE postgres WITH SUPERUSER CREATEROLE;\n", "CREATE ROLE postgres;\nALTER ROLE postgres WITH NOSUPERUSER CREATEROLE;\n"
	for _, tc := range []struct {
		source           string
		trusted, refused bool
	}{{plain, true, true}, {super, true, false}, {plain, false, false}, {sourceApp, true, false}} {
		eng := &fakeEngine{databases: []DatabaseSize{{Name: "appdb"}}, dumpInfo: DumpInfo{SizeBytes: 1}, globalsSQL: tc.source, localGlobals: super}
		o := newOrch(t, eng, nil, nil)
		o.SetTrustedSource(tc.trusted)
		err := o.Direct(context.Background(), Job{Mode: ModeCluster, Source: srcConn(""), Target: tgtConn()}, &fakeRecorder{})
		if !tc.refused {
			require.NoError(t, err)
			continue
		}
		require.Equal(t, core.CodeConflict, core.CodeOf(err))
		require.ErrorContains(t, err, `"postgres" is a superuser here but not on the source, nothing was changed`)
		require.Zero(t, eng.globalsRestore)
		require.Empty(t, eng.restoreOpts)
	}
}

func TestPlanRoles_leavesAChosenRoleAlone(t *testing.T) {
	source := sourceApp + sourceGroup + "CREATE TABLESPACE fast OWNER staff LOCATION '/a';\nGRANT CREATE ON TABLESPACE fast TO app;\n"
	p, left, err := planRoles(testToken, nil, source, strings.Replace(hereApp, "$a", "$b", 1), ServerRoles{Roles: map[string]roleUse{"app": {}}}, nil, []string{"app", "nobody"})
	require.NoError(t, err)
	require.Equal(t, []string{"staff"}, p.made)
	require.Equal(t, []string{"app"}, p.kept)
	require.Equal(t, []string{`GRANT "staff" TO "app" WITH INHERIT TRUE`, "GRANT CREATE ON TABLESPACE fast TO app"}, left)
	require.NotContains(t, p.script+p.finish, "app")
}

// Neither a password nor its hash is in what the operator reads.
func TestDescribeTaken(t *testing.T) {
	want := roleDefs(sourceApp + sourceGroup)["app"]
	have := roleDefs("ALTER ROLE app WITH NOSUPERUSER INHERIT NOCREATEROLE CREATEDB NOLOGIN NOREPLICATION NOBYPASSRLS PASSWORD 'SCRAM-SHA-256$it''s';\nGRANT billing TO app;\n")["app"]
	got := describeTaken("app", want, have, roleUse{Owns: []string{"shop"}})
	require.Contains(t, got, `"app" (another password; here CREATEDB NOLOGIN, on the source LOGIN VALID UNTIL '2030`)
	require.Contains(t, got, `here also a member of "billing"; owns here "shop")`)
	require.NotContains(t, got, "SCRAM")
	require.Equal(t, `"app" (same password and attributes)`, describeTaken("app", roleDefs(hereApp)["app"], roleDefs(hereApp)["app"], roleUse{}))
	// Only a superuser can read the passwords of the source.
	noPassword := roleDefs(strings.Replace(hereApp, rolePasswordRE.FindString(roleDefs(hereApp)["app"].attrs), "", 1))["app"]
	require.Equal(t, `"app" (a password here, none known from the source)`, describeTaken("app", noPassword, roleDefs(hereApp)["app"], roleUse{}))
	require.Equal(t, `"app" (no password here)`, describeTaken("app", roleDefs(hereApp)["app"], noPassword, roleUse{}))
}

// The word GRANTED ends a list of roles only in GRANTED BY: a role may be called that.
func TestPlanRoles_aRoleCalledGranted(t *testing.T) {
	source := "CREATE ROLE staff;\nALTER ROLE staff WITH NOLOGIN;\nCREATE ROLE granted;\nALTER ROLE granted WITH LOGIN;\nCREATE ROLE by;\nALTER ROLE by WITH LOGIN;\n" +
		"GRANT staff TO granted WITH ADMIN OPTION GRANTED BY postgres;\nGRANT granted TO by WITH INHERIT TRUE GRANTED BY postgres;\n" +
		"CREATE TABLESPACE fast OWNER staff LOCATION '/a';\nGRANT CREATE ON TABLESPACE fast TO granted;\n"
	p, left, err := planRoles(testToken, nil, source, "", ServerRoles{}, nil, nil)
	require.NoError(t, err)
	require.Empty(t, left)
	require.Contains(t, p.script, `GRANT "staff" TO "granted" WITH ADMIN OPTION;`)
	require.Contains(t, p.script, `GRANT "granted" TO "by" WITH INHERIT TRUE;`)
	granted, to, ok := membershipGrant(tokenizeStatement(`GRANT granted TO granted, other GRANTED BY postgres;`))
	require.True(t, ok)
	require.Equal(t, []string{"granted"}, granted)
	require.Equal(t, []string{"granted", "other"}, to)
}
