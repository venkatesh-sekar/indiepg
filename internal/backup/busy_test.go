package backup

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
)

// A held single-flight guard is reported as ErrBackupBusy on every path, so
// callers can tell "another backup is running" (a benign skip) apart from any
// other CodeConflict, such as a hand-edited pgbackrest.conf, which is a real
// failure.
func TestBackupGuardBusyIsDistinguishable(t *testing.T) {
	m := New(Options{Runner: exec.NewFakeRunner(), Store: newTestStore(t), Config: testConfig(), Logger: core.Discard()})
	ctx := context.Background()

	require.NoError(t, m.WithBackupGuard(ctx, func(ctx context.Context) error {
		_, err := m.BackupPrepared(ctx, TypeFull, nil)
		require.ErrorIs(t, err, ErrBackupBusy)
		require.Equal(t, core.CodeConflict, core.CodeOf(err))

		_, err = m.StartBackupPrepared(ctx, TypeFull, nil)
		require.ErrorIs(t, err, ErrBackupBusy)

		err = m.WithBackupGuard(ctx, func(context.Context) error { return nil })
		require.ErrorIs(t, err, ErrBackupBusy)
		return nil
	}))

	other := core.ConflictError("refusing to overwrite existing pgBackRest config")
	_, err := m.BackupPrepared(ctx, TypeFull, func(context.Context) error { return other })
	require.Equal(t, core.CodeConflict, core.CodeOf(err))
	require.False(t, errors.Is(err, ErrBackupBusy), "a non-guard conflict must not look like a busy guard")
}
