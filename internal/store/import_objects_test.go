package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestImportObjects(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	list := func() []ImportObject {
		t.Helper()
		out, err := s.ListImportObjects(ctx)
		require.NoError(t, err)
		for i := range out {
			require.False(t, out[i].CreatedAt.IsZero())
			out[i].CreatedAt = out[i].CreatedAt.Truncate(0)
		}
		return out
	}
	first := ImportObject{MigrationID: 1, Token: "a", Kind: "database", Name: "shop", Cluster: "7/1", Source: "system 9"}
	require.NoError(t, s.RecordImportObject(ctx, first))
	require.Zero(t, list()[0].OID, "announced before it exists")
	first.OID = 500
	require.NoError(t, s.RecordImportObject(ctx, first))
	require.Len(t, list(), 1)
	require.Equal(t, int64(500), list()[0].OID)

	// A later import that takes the object over is the only one that has it.
	second := first
	second.MigrationID, second.Token = 2, "b"
	require.NoError(t, s.RecordImportObject(ctx, second))
	require.Len(t, list(), 1)
	require.Equal(t, int64(2), list()[0].MigrationID)

	// The same number names something else as a role, or on another server.
	role, other := second, second
	role.Token, role.Kind = "c", "role"
	other.Token, other.Cluster = "d", "7/2"
	require.NoError(t, s.RecordImportObject(ctx, role))
	require.NoError(t, s.RecordImportObject(ctx, other))
	require.Len(t, list(), 3)

	require.NoError(t, s.ForgetImportObject(ctx, "b", "database", "shop"))
	require.NoError(t, s.ForgetImportObject(ctx, "b", "database", "shop"), "forgetting twice is harmless")
	require.Len(t, list(), 2)
}

// What an import sets aside or makes is on disk before PostgreSQL acts on it, so a power
// failure can't leave a changed server and a list that says nothing of it.
func TestCommitsReachTheDisk(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	defer s.Close()
	for range 3 { // on every connection of the pool
		var mode int
		require.NoError(t, s.db.QueryRow("PRAGMA synchronous").Scan(&mode))
		require.Equal(t, 2, mode, "2 is FULL")
	}
}
