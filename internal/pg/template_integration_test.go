//go:build integration

package pg

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
)

// PostgreSQL refuses to copy template1 while anybody is connected to it. Creating
// a database waits longer than the 5 seconds PostgreSQL itself waits, and
// then says who is connected. It never falls back to another template: what was
// installed into template1 has to be in the new database.
func TestCreateDatabaseWhileTemplate1IsInUse_Integration(t *testing.T) {
	m := integrationManager(t)
	name := "tpl" + uniqueSuffix()
	spec, passwords := testApp(t)
	app := spec.Database
	dropAfter(t, []string{name}, nil)
	ctx := context.Background()

	super := connectAs(t, "postgres", "template1")
	mustExec(t, super, "CREATE EXTENSION IF NOT EXISTS citext")
	t.Cleanup(func() { mustExec(t, connectAs(t, "postgres", "template1"), "DROP EXTENSION IF EXISTS citext") })
	mustExec(t, super, "SET application_name = 'a lost shell'")

	_, err := m.AdminCreateDatabase(ctx, name, "")
	require.Equal(t, oplock.CodeBusy, core.CodeOf(err), "%v", err)
	require.ErrorContains(t, err, `login "postgres" ("a lost shell", from this server, process `)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)

	steps, err := m.EnsureApp(ctx, spec, passwords)
	require.Equal(t, oplock.CodeBusy, core.CodeOf(err), "%v", err)
	require.Equal(t, statusFailed, steps[len(steps)-1].Status)

	left := make(chan struct{})
	go func() {
		defer close(left)
		time.Sleep(8 * time.Second)
		_ = super.Close(ctx)
	}()
	_, err = m.AdminCreateDatabase(ctx, name, "")
	<-left
	require.NoError(t, err)
	_, err = m.EnsureApp(ctx, spec, passwords)
	require.NoError(t, err)
	for _, db := range []string{name, app} {
		exts, err := m.addedExtensions(ctx, db)
		require.NoError(t, err)
		require.Contains(t, exts, "citext", db)
	}
}
