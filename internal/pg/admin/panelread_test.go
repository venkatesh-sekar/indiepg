package admin

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/core"
)

func TestPanelReadAccess(t *testing.T) {
	got, err := PanelReadAccess("appdb", "indiepg_readonly")
	require.NoError(t, err)
	joined := strings.Join(got, "\n")

	// Lock waits are capped for the whole (single-transaction) run, before any
	// grant can queue behind an app's open DDL transaction.
	require.Equal(t, "SET LOCAL lock_timeout = '2s';", got[0])

	// CONNECT on the named database, as a literal applied through %I.
	require.Contains(t, joined, "db text := 'appdb';")
	require.Contains(t, joined, "GRANT CONNECT ON DATABASE %I TO %I")

	// Existing objects, in every schema — not just public. A database whose
	// tables live in an app schema (drizzle, pgboss, ...) must be browseable too.
	require.Contains(t, joined, "GRANT USAGE ON SCHEMA %s TO %I")
	require.Contains(t, joined, "GRANT SELECT ON TABLE %s TO %I")
	require.Contains(t, joined, "GRANT SELECT ON SEQUENCE %s TO %I")
	require.Contains(t, joined, "c.relkind IN ('r', 'p', 'v', 'm', 'f')")
	// ...but only objects whose stored ACL lacks the entry, so a re-run rewrites
	// no catalog row (no xmin churn, no relcache invalidation, no lock waits).
	require.NotContains(t, joined, "ON ALL TABLES")
	require.NotContains(t, joined, "ON ALL SEQUENCES")
	for _, acl := range []string{
		"coalesce(d.datacl, acldefault('d', d.datdba))",
		"coalesce(n.nspacl, acldefault('n', n.nspowner))",
		"coalesce(c.relacl, acldefault('r', c.relowner))",
		"coalesce(c.relacl, acldefault('s', c.relowner))",
	} {
		require.Contains(t, joined, acl)
	}

	// Future objects: database-wide creator defaults, including new schemas, so
	// a schema the app adds later (and its tables) stays readable — and only
	// when pg_default_acl does not already hold the entry.
	require.Contains(t, joined, "ALTER DEFAULT PRIVILEGES FOR ROLE %I GRANT %s ON %s TO %I")
	require.Contains(t, joined, "('n'::\"char\", 'USAGE', 'SCHEMAS')")
	require.Contains(t, joined, "('r'::\"char\", 'SELECT', 'TABLES')")
	require.Contains(t, joined, "('S'::\"char\", 'SELECT', 'SEQUENCES')")
	require.Contains(t, joined, "d.defaclnamespace = 0")
	require.NotContains(t, joined, "IN SCHEMA", "defaults must not be schema-scoped")

	// pg_database_owner owns public on PG15+ but never creates anything; it is
	// resolved to the database's real owner so a fresh database gets defaults
	// for the role that will actually create its tables.
	require.Contains(t, joined, "pg_database_owner")
	require.Contains(t, joined, "datdba")
	// Roles granted CREATE on a schema are creators too.
	require.Contains(t, joined, "aclexplode(n.nspacl)")
	// The local superuser is always a known creator.
	require.Contains(t, joined, "known text[] := ARRAY['postgres']::text[];")

	// System schemas stay out of the loop, without a LIKE whose "_" is a
	// wildcard (NOT LIKE 'pg_%' also excluded "pgboss").
	require.Contains(t, joined, "n.nspname <> 'information_schema' AND left(n.nspname, 3) <> 'pg_'")
	require.NotContains(t, joined, "LIKE")

	// Builtins cannot be shadowed by objects in the (possibly migrated) database.
	require.Equal(t, 2, strings.Count(joined, "PERFORM pg_catalog.set_config('search_path', 'pg_catalog', true);"))

	// The role reaches the dynamic SQL as a bound literal fed through %I.
	require.Contains(t, joined, "ro text := 'indiepg_readonly';")

	assertReadOnlyGrants(t, joined)
	require.NotContains(t, joined, "REVOKE")
}

// assertReadOnlyGrants fails if any GRANT in sql confers more than
// SELECT/USAGE/CONNECT, carries a grant option, or grants role membership.
func assertReadOnlyGrants(t *testing.T, sql string) {
	t.Helper()
	grants := regexp.MustCompile(`GRANT ([A-Z, ]+?) ON `).FindAllStringSubmatch(sql, -1)
	require.NotEmpty(t, grants)
	for _, g := range grants {
		for _, priv := range strings.Split(g[1], ",") {
			require.Contains(t, []string{"SELECT", "USAGE", "CONNECT"}, strings.TrimSpace(priv),
				"panel read grants must stay read-only: %q", g[0])
		}
	}
	require.NotContains(t, sql, "GRANT OPTION")
	require.NotRegexp(t, `GRANT %I TO`, sql, "no role membership")
	for _, forbidden := range []string{"INSERT", "UPDATE", "DELETE", "TRUNCATE", "ALL PRIVILEGES"} {
		require.NotContains(t, sql, forbidden)
	}
}

func TestPanelReadAccessKnownCreators(t *testing.T) {
	got, err := PanelReadAccess("appdb", "indiepg_readonly", "app_rw", "", "postgres", "o'brien")
	require.NoError(t, err)
	joined := strings.Join(got, "\n")
	// Explicit creators are literals (escaped), deduplicated against postgres.
	require.Contains(t, joined, "known text[] := ARRAY['postgres', 'app_rw', 'o''brien']::text[];")
}

func TestPanelReadAccessValidation(t *testing.T) {
	tests := []struct {
		name           string
		database, role string
		creators       []string
	}{
		{"bad database", "bad\nname", "indiepg_readonly", nil},
		{"empty database", "", "indiepg_readonly", nil},
		{"bad role", "appdb", "bad\nrole", nil},
		{"empty role", "appdb", "", nil},
		{"bad creator", "appdb", "indiepg_readonly", []string{"x\ny"}},
		// A legal role name that would close the dollar-quoted DO body early.
		{"creator closes the DO body", "appdb", "indiepg_readonly", []string{"x$indiepg_panel_read$; DROP TABLE t; --"}},
		{"database closes the DO body", "x$indiepg_panel_read$; DROP TABLE t; --", "indiepg_readonly", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PanelReadAccess(tc.database, tc.role, tc.creators...)
			require.Error(t, err)
			require.Equal(t, core.CodeValidation, core.CodeOf(err))
		})
	}
}

// Repair has to work on whatever databases the cluster actually holds, including
// adopted ones whose names are legal in Postgres but not panel-style identifiers.
func TestPanelReadAccessAcceptsAnyCatalogName(t *testing.T) {
	got, err := PanelReadAccess("my-app", "indiepg_readonly", "User")
	require.NoError(t, err)
	require.Contains(t, strings.Join(got, "\n"), "db text := 'my-app';")
}

// The statements must be safe to re-run: adopting an existing database and
// re-provisioning one both land on the same code path.
func TestPanelReadAccessIsIdempotentSQL(t *testing.T) {
	got, err := PanelReadAccess("appdb", "indiepg_readonly")
	require.NoError(t, err)
	for _, stmt := range got {
		require.True(t,
			strings.HasPrefix(stmt, "SET LOCAL ") || strings.HasPrefix(stmt, "DO "),
			"every statement must be a transaction-local SET or an idempotent DO block, got: %s", stmt)
	}
}

func TestRevokePanelReadDefaults(t *testing.T) {
	got, err := RevokePanelReadDefaults("app_rw", "indiepg_readonly")
	require.NoError(t, err)
	require.Contains(t, got, "who text := 'app_rw';")
	require.Contains(t, got, "ro text := 'indiepg_readonly';")
	// Database-wide entries (what PanelReadAccess installs) and per-schema ones.
	require.Contains(t, got, "ALTER DEFAULT PRIVILEGES FOR ROLE %I REVOKE ALL ON %s FROM %I")
	require.Contains(t, got, "ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA %I REVOKE ALL ON %s FROM %I")
	// Only entries naming the panel role are touched; nothing is granted.
	require.Contains(t, got, "a.grantee = (SELECT oid FROM pg_roles WHERE rolname = ro)")
	require.NotRegexp(t, `\bGRANT\b`, got)
	require.Contains(t, got, "PERFORM pg_catalog.set_config('search_path', 'pg_catalog', true);")

	for _, bad := range [][2]string{
		{"x\ny", "indiepg_readonly"},
		{"app_rw", ""},
		{"x$indiepg_panel_read$; DROP TABLE t; --", "indiepg_readonly"},
	} {
		_, err := RevokePanelReadDefaults(bad[0], bad[1])
		require.Error(t, err)
		require.Equal(t, core.CodeValidation, core.CodeOf(err))
	}
}
