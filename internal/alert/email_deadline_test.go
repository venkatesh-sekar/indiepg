package alert

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// silentSMTPServer accepts TCP connections and never writes a byte, emulating
// an SMTP server that hangs before its greeting.
func silentSMTPServer(t *testing.T) (host string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	h, p, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	pn, err := strconv.Atoi(p)
	require.NoError(t, err)
	return h, pn
}

func TestEmailNotifier_HungServerTimesOut(t *testing.T) {
	host, port := silentSMTPServer(t)
	e := NewEmail(host, port, "user", "s3cret-pass", "from@example.com", "to@example.com")
	e.timeout = 200 * time.Millisecond

	start := time.Now()
	err := e.SendTest(context.Background())
	require.Error(t, err)
	require.Less(t, time.Since(start), 2*time.Second, "send must be bounded by the notifier timeout")
	require.NotContains(t, err.Error(), "s3cret-pass")
}

func TestEmailNotifier_HungServerHonorsContextCancel(t *testing.T) {
	host, port := silentSMTPServer(t)
	e := NewEmail(host, port, "user", "s3cret-pass", "from@example.com", "to@example.com")
	e.timeout = time.Minute // the ctx, not the I/O deadline, must end this send

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := e.SendTest(ctx)
	require.Error(t, err)
	require.Less(t, time.Since(start), 2*time.Second, "send must stop when ctx is cancelled")
	require.NotContains(t, err.Error(), "s3cret-pass")
}
