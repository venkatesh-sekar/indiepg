//go:build integration

// Live test for overwrite crash recovery against a real target server: the
// catalog lookups (OID, validity) and RecoverSwap's drop/rename, plus the
// ambiguous case where nothing may be dropped. Run with `make test-integration`
// (migrate stage); see migrate_integration_test.go for the environment.
package migrate

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

func TestSwapRecoveryIntegration(t *testing.T) {
	env := newLiveEnv(t)
	ctx := context.Background()
	log := core.Discard()
	eng := NewEngine(exec.NewOSRunner(log, false), log)
	name := fmt.Sprintf("swaprec_%d", time.Now().UnixNano()%1_000_000)
	backup := ReplacedName(name)

	admin := env.connect(t, env.tgt, "postgres", env.pw, "postgres")
	t.Cleanup(func() {
		for _, db := range []string{name, backup} {
			_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+core.QuoteIdent(db)+" WITH (FORCE)")
		}
	})
	execAll(t, admin, "CREATE DATABASE "+core.QuoteIdent(name))
	orig := env.connect(t, env.tgt, "postgres", env.pw, name)
	execAll(t, orig, `CREATE TABLE kept (v text)`, `INSERT INTO kept VALUES ('original')`)
	require.NoError(t, orig.Close(ctx))

	origID, err := eng.DatabaseIdentity(ctx, env.tgt, name)
	require.NoError(t, err)
	require.True(t, origID.Exists)
	require.True(t, origID.Valid)
	missing, err := eng.DatabaseIdentity(ctx, env.tgt, backup)
	require.NoError(t, err)
	require.False(t, missing.Exists)

	// Crash mid-restore: original renamed aside, the import's copy created and
	// recorded, a partial table restored into it.
	require.NoError(t, eng.RenameDatabase(ctx, env.tgt, name, backup))
	require.NoError(t, eng.CreateDatabase(ctx, env.tgt, name, ""))
	copyID, err := eng.DatabaseIdentity(ctx, env.tgt, name)
	require.NoError(t, err)
	require.NotEqual(t, origID.OID, copyID.OID)
	moved, err := eng.DatabaseIdentity(ctx, env.tgt, backup)
	require.NoError(t, err)
	require.Equal(t, origID.OID, moved.OID, "a rename keeps the OID")
	partial := env.connect(t, env.tgt, "postgres", env.pw, name)
	execAll(t, partial, `CREATE TABLE half (v int)`)
	require.NoError(t, partial.Close(ctx))

	rec := SwapRecord{Name: name, Backup: backup, OriginalOID: origID.OID, CreatedOID: copyID.OID}
	out := RecoverSwap(ctx, eng, env.tgt, rec)
	require.True(t, out.Restored, out.Note)
	back := env.connect(t, env.tgt, "postgres", env.pw, name)
	require.Equal(t, "original", scalar[string](t, back, `SELECT v FROM kept`))
	require.NoError(t, back.Close(ctx))
	gone, err := eng.DatabaseIdentity(ctx, env.tgt, backup)
	require.NoError(t, err)
	require.False(t, gone.Exists)

	// Ambiguous: the original is aside again and a database this job never
	// recorded holds the name. Recovery must not drop or rename anything.
	require.NoError(t, eng.RenameDatabase(ctx, env.tgt, name, backup))
	require.NoError(t, eng.CreateDatabase(ctx, env.tgt, name, ""))
	out = RecoverSwap(ctx, eng, env.tgt, SwapRecord{Name: name, Backup: backup, OriginalOID: origID.OID})
	require.True(t, out.Done)
	require.False(t, out.Restored)
	require.Contains(t, out.Note, "changed nothing")
	for _, db := range []string{name, backup} {
		id, err := eng.DatabaseIdentity(ctx, env.tgt, db)
		require.NoError(t, err)
		require.True(t, id.Exists, "%s is kept", db)
	}
}
