package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// sampleGlobals is shaped like real pg_dumpall -g output (PG 16/17), including
// the psql \restrict meta-commands newer releases emit, per-database role
// settings, PG16 "GRANTED BY" membership lines, and a tablespace.
const sampleGlobals = `\restrict abc123

--
-- PostgreSQL database cluster dump
--

SET default_transaction_read_only = off;

SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;

--
-- Roles
--

CREATE ROLE app;
ALTER ROLE app WITH NOSUPERUSER INHERIT NOCREATEROLE NOCREATEDB LOGIN NOREPLICATION NOBYPASSRLS PASSWORD 'SCRAM-SHA-256$4096:abc;def';
CREATE ROLE indiepg_admin;
ALTER ROLE indiepg_admin WITH SUPERUSER INHERIT CREATEROLE CREATEDB LOGIN;
CREATE ROLE "indiepg_readonly";
ALTER ROLE "indiepg_readonly" WITH SUPERUSER LOGIN;
CREATE ROLE postgres;
ALTER ROLE postgres WITH SUPERUSER INHERIT CREATEROLE CREATEDB LOGIN REPLICATION BYPASSRLS PASSWORD 'SCRAM-SHA-256$4096:zzz';
CREATE ROLE "Mixed Role";
ALTER ROLE "Mixed Role" WITH LOGIN;
COMMENT ON ROLE "indiepg_readonly" IS 'source panel role; see postgres';

--
-- User Configurations
--

ALTER ROLE app SET search_path TO 'app', 'public';
ALTER ROLE app IN DATABASE postgres SET work_mem TO '8MB';
ALTER ROLE Postgres SET statement_timeout TO '0';
ALTER ROLE indiepg_readonly SET default_transaction_read_only TO 'off';

--
-- Role memberships
--

GRANT app TO "Mixed Role" WITH INHERIT TRUE GRANTED BY postgres;
GRANT pg_write_all_data TO indiepg_readonly WITH INHERIT TRUE GRANTED BY postgres;
GRANT app TO bob, "indiepg_readonly" GRANTED BY postgres;
GRANT indiepg_admin TO app GRANTED BY postgres;
GRANT app TO indiepg_admin WITH ADMIN OPTION GRANTED BY postgres;
GRANT pg_read_all_data TO app GRANTED BY indiepg_admin;
GRANT SET ON PARAMETER work_mem TO indiepg_admin;

--
-- Tablespaces
--

CREATE TABLESPACE fast OWNER postgres LOCATION '/mnt/fast';
CREATE TABLESPACE evil OWNER indiepg_readonly LOCATION '/mnt/evil';

\unrestrict abc123
`

func TestFilterGlobals_dropsProtectedRoleStatements(t *testing.T) {
	out := filterGlobals(sampleGlobals)

	// Kept: ordinary roles, their settings and memberships, preamble, meta lines,
	// and references to postgres/panel roles only as grantor / database / owner-postgres.
	for _, keep := range []string{
		`\restrict abc123`,
		`\unrestrict abc123`,
		`SET default_transaction_read_only = off;`,
		`CREATE ROLE app;`,
		`ALTER ROLE app WITH NOSUPERUSER INHERIT NOCREATEROLE NOCREATEDB LOGIN NOREPLICATION NOBYPASSRLS PASSWORD 'SCRAM-SHA-256$4096:abc;def';`,
		`CREATE ROLE "Mixed Role";`,
		`ALTER ROLE "Mixed Role" WITH LOGIN;`,
		`ALTER ROLE app SET search_path TO 'app', 'public';`,
		`ALTER ROLE app IN DATABASE postgres SET work_mem TO '8MB';`,
		`GRANT app TO "Mixed Role" WITH INHERIT TRUE GRANTED BY postgres;`,
		`GRANT pg_read_all_data TO app GRANTED BY indiepg_admin;`,
		`CREATE TABLESPACE fast OWNER postgres LOCATION '/mnt/fast';`,
	} {
		require.Contains(t, out, keep)
	}

	// Dropped: anything that creates, alters, comments on, grants to, or grants
	// membership in postgres / indiepg_admin / indiepg_readonly (bare, quoted, or
	// case-folded), and ownership handed to a panel role.
	for _, drop := range []string{
		`CREATE ROLE indiepg_admin;`,
		`ALTER ROLE indiepg_admin WITH SUPERUSER`,
		`CREATE ROLE "indiepg_readonly";`,
		`ALTER ROLE "indiepg_readonly" WITH SUPERUSER LOGIN;`,
		`CREATE ROLE postgres;`,
		`ALTER ROLE postgres WITH SUPERUSER`,
		`SCRAM-SHA-256$4096:zzz`,
		`COMMENT ON ROLE "indiepg_readonly"`,
		`ALTER ROLE Postgres SET statement_timeout`,
		`ALTER ROLE indiepg_readonly SET default_transaction_read_only`,
		`GRANT pg_write_all_data TO indiepg_readonly`,
		`GRANT app TO bob, "indiepg_readonly"`,
		`GRANT indiepg_admin TO app`,
		`GRANT app TO indiepg_admin WITH ADMIN OPTION`,
		`GRANT SET ON PARAMETER work_mem TO indiepg_admin;`,
		`CREATE TABLESPACE evil`,
	} {
		require.NotContains(t, out, drop)
	}
}

func TestFilterGlobals_quotedLookalikesAreNotProtected(t *testing.T) {
	// Quoted identifiers are case-sensitive: "Postgres" is a different role from
	// postgres, and a role whose name merely contains a protected name is fine.
	in := `CREATE ROLE "Postgres";
ALTER ROLE "Postgres" WITH LOGIN;
CREATE ROLE "postgres_app";
GRANT "postgres_app" TO "Postgres";
`
	require.Equal(t, in, filterGlobals(in))
}

func TestFilterGlobals_quotedIdentifierWithEscapedQuote(t *testing.T) {
	// A doubled quote inside a quoted identifier must not end the identifier, and
	// a semicolon inside it must not split the statement.
	in := `CREATE ROLE "we""ird;postgres";
ALTER ROLE "we""ird;postgres" WITH LOGIN;
GRANT "we""ird;postgres" TO postgres;
`
	out := filterGlobals(in)
	require.Contains(t, out, `CREATE ROLE "we""ird;postgres";`)
	require.Contains(t, out, `ALTER ROLE "we""ird;postgres" WITH LOGIN;`)
	require.NotContains(t, out, `TO postgres;`)
}

func TestFilterGlobals_multiLineStatementDroppedWhole(t *testing.T) {
	in := "ALTER ROLE\n  postgres\n  WITH PASSWORD 'x';\nCREATE ROLE app;\n"
	out := filterGlobals(in)
	require.NotContains(t, out, "postgres")
	require.NotContains(t, out, "PASSWORD")
	require.Contains(t, out, "CREATE ROLE app;")
}

func TestFilterGlobals_stringContentIsIgnored(t *testing.T) {
	// A protected name inside a string literal is data, not a role reference.
	in := `COMMENT ON ROLE app IS 'managed by indiepg_admin; was postgres';` + "\n"
	require.Equal(t, in, filterGlobals(in))
}

func TestGlobalsCreatedRoles(t *testing.T) {
	got := globalsCreatedRoles(filterGlobals(sampleGlobals))
	require.Equal(t, []string{"app", "Mixed Role"}, got)
	require.Equal(t, []string{"we\"ird"}, globalsCreatedRoles(`CREATE ROLE "we""ird";`))
	require.Equal(t, []string{"app"}, globalsCreatedRoles(`create role APP;`))
}
