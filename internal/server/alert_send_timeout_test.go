package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/venkatesh-sekar/indiepg/internal/alert"
)

// blockingNotifier never returns until its ctx is done, emulating a hung channel.
type blockingNotifier struct{}

func (blockingNotifier) Name() string { return "blocking" }
func (blockingNotifier) Send(ctx context.Context, _ alert.Event) error {
	<-ctx.Done()
	return ctx.Err()
}
func (blockingNotifier) SendTest(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// A hung channel must be cut off by its own per-send timeout, so it cannot
// starve the channels dispatched after it, even when the parent ctx has none.
func TestSendAlertWithTimeout_BoundsHungChannel(t *testing.T) {
	start := time.Now()
	err := sendAlertWithTimeout(context.Background(), blockingNotifier{}, alert.Event{}, 100*time.Millisecond)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)
}
