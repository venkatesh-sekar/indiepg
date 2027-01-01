package admin

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
)

var errBusy = errors.New("ERROR: 55006")

func isBusy(err error) bool { return errors.Is(err, errBusy) }

func nobody() ([]TemplateSession, error) { return nil, nil }

func TestCreateFromTemplate_waitsForTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := CreateFromTemplate(t.Context(), "myapp", func() error {
			if time.Since(start) < 20*time.Second {
				time.Sleep(5 * time.Second) // as PostgreSQL does
				return errBusy
			}
			return nil
		}, isBusy, nobody)
		require.NoError(t, err)
	})
}

func TestCreateFromTemplate_namesWhoIsInTheWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := CreateFromTemplate(t.Context(), "myapp", func() error {
			time.Sleep(5 * time.Second)
			return errBusy
		}, isBusy, func() ([]TemplateSession, error) {
			return []TemplateSession{
				{Login: "report", Application: "a tool", Address: "192.0.2.7", PID: 42, Since: "2026-01-02 03:04"},
				{PID: 43, Since: "2026-01-02 03:05"}, {PID: 44}, {PID: 45}, {PID: 46}, {PID: 47}, {PID: 48},
			}, nil
		})
		require.ErrorIs(t, err, errBusy)
		require.Equal(t, oplock.CodeBusy, core.CodeOf(err))
		require.ErrorContains(t, err, `database "myapp" was not created`)
		require.ErrorContains(t, err, `login "report" ("a tool", from 192.0.2.7, process 42, since 2026-01-02 03:04 UTC)`)
		require.ErrorContains(t, err, `a server process (from this server, process 43, since 2026-01-02 03:05 UTC)`)
		require.ErrorContains(t, err, "process 46")
		require.NotContains(t, err.Error(), "process 47")
		require.ErrorContains(t, err, "and 2 more")
		require.LessOrEqual(t, time.Since(start), templateWait+5*time.Second)
	})
}

func TestCreateFromTemplate_otherErrorsAreFinal(t *testing.T) {
	calls := 0
	other := errors.New("disk full")
	err := CreateFromTemplate(t.Context(), "myapp", func() error { calls++; return other }, isBusy, nobody)
	require.Equal(t, other, err)
	require.Equal(t, 1, calls)
}

func TestCreateFromTemplate_stopsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		start := time.Now()
		err := CreateFromTemplate(ctx, "myapp", func() error { return errBusy }, isBusy, nobody)
		require.ErrorIs(t, err, errBusy)
		require.Equal(t, 3*time.Second, time.Since(start))
	})
}
