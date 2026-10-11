package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

func TestMigrationSwapJournalLifecycle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	list, err := s.ListMigrationSwaps(ctx)
	require.NoError(t, err)
	require.Empty(t, list)

	require.NoError(t, s.BeginMigrationSwap(ctx, MigrationSwap{
		MigrationID: 7, TargetDatabase: "app", ReplacedDatabase: "indiepg_replaced_x", OriginalOID: 16384,
	}))
	require.NoError(t, s.BeginMigrationSwap(ctx, MigrationSwap{
		MigrationID: 7, TargetDatabase: "other", ReplacedDatabase: "indiepg_replaced_y", OriginalOID: 16390,
	}))
	require.NoError(t, s.SetMigrationSwapCreated(ctx, 7, "app", 16500))

	list, err = s.ListMigrationSwaps(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.Equal(t, "app", list[0].TargetDatabase)
	require.Equal(t, "indiepg_replaced_x", list[0].ReplacedDatabase)
	require.Equal(t, int64(16384), list[0].OriginalOID)
	require.Equal(t, int64(16500), list[0].CreatedOID)
	require.False(t, list[0].CreatedAt.IsZero())
	require.Equal(t, int64(0), list[1].CreatedOID, "created OID stays unknown until recorded")

	// Re-journaling the same pair replaces the row (and forgets the created OID).
	require.NoError(t, s.BeginMigrationSwap(ctx, MigrationSwap{
		MigrationID: 7, TargetDatabase: "app", ReplacedDatabase: "indiepg_replaced_x", OriginalOID: 16384,
	}))
	list, err = s.ListMigrationSwaps(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)

	require.NoError(t, s.EndMigrationSwap(ctx, 7, "app"))
	require.NoError(t, s.EndMigrationSwap(ctx, 7, "app"), "ending twice is harmless")
	list, err = s.ListMigrationSwaps(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "other", list[0].TargetDatabase)

	err = s.SetMigrationSwapCreated(ctx, 7, "app", 1)
	require.Error(t, err, "an unjournaled swap cannot record a created database")
	require.Equal(t, core.CodeNotFound, core.CodeOf(err))
}

func TestAppendMigrationNote(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	id, err := s.InsertMigration(ctx, MigrationRecord{Mode: "single-db", Status: "failed", Error: "interrupted by panel restart"})
	require.NoError(t, err)

	require.NoError(t, s.AppendMigrationNote(ctx, id, "the original was put back"))
	require.NoError(t, s.AppendMigrationNote(ctx, id, "  "))
	require.NoError(t, s.AppendMigrationNote(ctx, id, "the original was put back"), "a repeated note (recovery on every start) is not appended twice")
	got, err := s.GetMigration(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "interrupted by panel restart; the original was put back", got.Error)

	id2, err := s.InsertMigration(ctx, MigrationRecord{Mode: "single-db", Status: "failed"})
	require.NoError(t, err)
	require.NoError(t, s.AppendMigrationNote(ctx, id2, "note"))
	got, err = s.GetMigration(ctx, id2)
	require.NoError(t, err)
	require.Equal(t, "note", got.Error)

	require.Error(t, s.AppendMigrationNote(ctx, 9999, "x"))
}
