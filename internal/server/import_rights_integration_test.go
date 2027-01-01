//go:build integration

package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/pg/admin"
)

// The database's own login gets its rights on what the import brought, and on nothing else.
func TestImportInPlaceGrantsNothingThatWasThereIntegration(t *testing.T) {
	e := newKillEnv(t)
	p, _ := e.fresh(t, "in place")
	bind, err := admin.BindLogin("kill_a", "kill_login")
	require.NoError(t, err)
	sqlAll(t, e.tgt, `CREATE ROLE kill_login LOGIN`, `CREATE ROLE kill_partner`, `COMMENT ON ROLE kill_login IS '`+admin.LoginMarker("kill_a", admin.LoginApp)+`'`, bind)
	d := tgtDB(t, "postgres", "kill_a")
	defer d.Close(t.Context())
	sqlAll(t, d, `CREATE SEQUENCE public.partner_seq`, `ALTER SEQUENCE public.partner_seq OWNER TO kill_partner`,
		`CREATE VIEW public.partner_view AS SELECT 1 AS secret`, `ALTER VIEW public.partner_view OWNER TO kill_partner`)
	kind := kindOf("in place")
	m := p.run(t, kind.path, kind.body(e))
	require.Equal(t, "completed", m.Status, m.Error)
	require.Equal(t, "items true, sequence false, view false", one[string](t, d, `SELECT format('items %s, sequence %s, view %s',
		has_table_privilege('kill_login', 'public.items', 'DELETE')::text, has_sequence_privilege('kill_login', 'public.partner_seq', 'USAGE, SELECT, UPDATE')::text,
		has_table_privilege('kill_login', 'public.partner_view', 'SELECT, INSERT, UPDATE, DELETE')::text)`))
}

// A materialized view from the template that has rows by now is data, which only Replace may drop.
func TestTrustedImportNamesAFilledViewIntegration(t *testing.T) {
	e := newKillEnv(t)
	tpl := tgtDB(t, "postgres", "template1")
	sqlAll(t, tpl, `CREATE MATERIALIZED VIEW public.taken AS SELECT clock_timestamp() AS at WITH NO DATA`)
	require.NoError(t, tpl.Close(t.Context()))
	t.Cleanup(func() {
		c := tgtDB(t, "postgres", "template1")
		defer c.Close(context.Background())
		_, _ = c.Exec(context.Background(), `DROP MATERIALIZED VIEW public.taken`)
	})
	p, _ := e.fresh(t, "trusted empty")
	d := tgtDB(t, "postgres", "kill_a")
	sqlAll(t, d, `REFRESH MATERIALIZED VIEW public.taken`)
	at := one[string](t, d, `SELECT at::text FROM public.taken`)
	require.NoError(t, d.Close(t.Context()))
	kind := kindOf("trusted empty")
	m := p.run(t, kind.path, kind.body(e))
	require.Equal(t, "failed", m.Status)
	require.Contains(t, m.Error, "taken")
	settle(t, p.Server)
	require.Equal(t, "kill_a", one[string](t, e.tgt, databasesNow))
	d = tgtDB(t, "postgres", "kill_a")
	defer d.Close(t.Context())
	require.Equal(t, at, one[string](t, d, `SELECT at::text FROM public.taken`))
}
