package admin

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

func TestReassignObjectsQuery(t *testing.T) {
	t.Run("connecting role by default", func(t *testing.T) {
		q, err := ReassignObjectsQuery("", "o'wner")
		require.NoError(t, err)
		require.Contains(t, q, "WHERE rolname = current_user")
		require.Contains(t, q, "'o''wner'", "the owner reaches SQL only as an escaped literal fed to format(%I)")
		require.Contains(t, q, "deptype = 'e'", "extension members keep their owner")
		require.Contains(t, q, "left(n.nspname, 3) <> 'pg_'", "system schemas are skipped")
		require.Contains(t, q, "<> 'information_schema'")
		require.Contains(t, q, "format('ALTER SCHEMA %I OWNER TO %I'", "format verbs survive Sprintf")
		require.NotContains(t, q, "%!", "no Sprintf formatting errors")
	})
	t.Run("named source role", func(t *testing.T) {
		q, err := ReassignObjectsQuery("postgres", "app")
		require.NoError(t, err)
		require.Contains(t, q, "WHERE rolname = 'postgres'")
		require.NotContains(t, q, "current_user")
	})
	t.Run("rejects bad names and a no-op", func(t *testing.T) {
		for _, c := range [][2]string{{"", ""}, {"bad\nrole", "app"}, {"", "bad\x00"}, {"app", "app"}} {
			_, err := ReassignObjectsQuery(c[0], c[1])
			require.Error(t, err, "%q -> %q", c[0], c[1])
			require.Equal(t, core.CodeValidation, core.CodeOf(err))
		}
	})
}

func TestReassignObjects(t *testing.T) {
	do, err := ReassignObjects("postgres", "my-app")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(do, "DO "+reassignTag))
	require.True(t, strings.HasSuffix(do, reassignTag+";"))
	require.Contains(t, do, "set_config('search_path', 'pg_catalog', true)",
		"search_path is pinned before the catalog is read")
	require.Contains(t, do, "WHERE rolname = 'postgres'", "only postgres-owned objects move")
	require.Contains(t, do, "'my-app'")
	require.Contains(t, do, "EXECUTE s;")
	require.Equal(t, 2, strings.Count(do, reassignTag), "the body is delimited exactly once")

	_, err = ReassignObjects("", "app")
	require.Error(t, err, "the DO form always names its source role")
	_, err = ReassignObjects("postgres", "a"+reassignTag+"b")
	require.Error(t, err)
	require.Equal(t, core.CodeValidation, core.CodeOf(err))
}
