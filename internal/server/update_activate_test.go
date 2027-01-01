package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// fakeService stands in for systemd and the panel. What the panel does after a restart
// depends on the binary on disk.
type fakeService struct {
	binary   string
	starts   map[string]start // by the content of the binary
	started  time.Time
	now      start
	restarts int // of the service by the updater
}

// start describes how a version behaves: it answers after a while, or crashes every
// time, or crashes once.
type start struct {
	answersAfter time.Duration
	crashes      int // how often systemd restarts it; -1 is for ever
	exits        bool
}

func (f *fakeService) crashCount() int {
	n := int(time.Since(f.started) / (5 * time.Second))
	if f.now.crashes >= 0 {
		n = min(n, f.now.crashes)
	}
	return n
}

func (f *fakeService) answers(context.Context) error {
	if f.now.exits || f.now.crashes < 0 || f.crashCount() < f.now.crashes || time.Since(f.started) < f.now.answersAfter {
		return errors.New("connection refused")
	}
	return nil
}

func (f *fakeService) Run(ctx context.Context, spec exec.RunSpec) (exec.RunResult, error) {
	if err := ctx.Err(); err != nil {
		return exec.RunResult{}, err
	}
	if spec.Args[0] == "restart" {
		content, err := os.ReadFile(f.binary)
		if err != nil {
			return exec.RunResult{}, err
		}
		f.now, f.started = f.starts[string(content)], time.Now()
		f.restarts++
		return exec.RunResult{}, nil
	}
	state := "active"
	if f.now.exits {
		state = "inactive"
	}
	return exec.RunResult{Stdout: fmt.Sprintf("NRestarts=%d\nActiveState=%s\n", f.crashCount(), state)}, nil
}

func (f *fakeService) DryRun() bool { return false }

// TestActivateUpdate covers what an update reports and which binary it leaves behind.
func TestActivateUpdate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		next     start
		previous start
		wantErr  string
		wantOld  bool
		within   time.Duration
	}{
		{name: "answers", next: start{answersAfter: 2 * time.Second}, within: 10 * time.Second},
		{name: "answers after a crash", next: start{crashes: 1}, within: 15 * time.Second},
		{name: "starts slowly, with an import to put back", next: start{answersAfter: 5 * time.Minute}, within: 6 * time.Minute},
		{name: "crashes for ever", next: start{crashes: -1}, wantOld: true, within: 20 * time.Second,
			wantErr: "indiepg v2 does not run (the panel stops again and again while it starts). The previous version v1 was put back and is running"},
		{name: "ends without an error", next: start{exits: true}, wantOld: true, within: 10 * time.Second,
			wantErr: "indiepg v2 does not run (the panel stopped right after its start). The previous version v1 was put back and is running"},
		{name: "hangs", next: start{answersAfter: time.Hour}, wantOld: true, within: 8 * time.Minute,
			wantErr: "indiepg v2 does not run (the panel did not answer within 7m0s: connection refused). The previous version v1 was put back and is running"},
		{name: "neither version starts", next: start{crashes: -1}, previous: start{crashes: -1}, wantOld: true, within: 30 * time.Second,
			wantErr: "The previous version v1 was put back, but does not run either (the panel stops again and again while it starts)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				binary := filepath.Join(t.TempDir(), "indiepg")
				require.NoError(t, os.WriteFile(binary, []byte("old"), 0o755))
				previous, err := keepBinary(binary)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(binary, []byte("new"), 0o755))

				f := &fakeService{binary: binary, starts: map[string]start{"new": tc.next, "old": tc.previous}}
				begin := time.Now()
				err = binarySwap{runner: f, binary: binary, previous: previous, from: "v1", to: "v2", answers: f.answers}.activate(t.Context())
				require.LessOrEqual(t, time.Since(begin), tc.within)

				want := "new"
				if tc.wantOld {
					want = "old"
					require.ErrorContains(t, err, tc.wantErr)
					require.Equal(t, 2, f.restarts, "the previous version has to be started again")
				} else {
					require.NoError(t, err)
					require.Equal(t, 1, f.restarts)
				}
				got, err := os.ReadFile(binary)
				require.NoError(t, err)
				require.Equal(t, want, string(got))
				info, err := os.Stat(binary)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
				require.NoFileExists(t, previous.path)
			})
		})
	}
}

// Somebody who installs another version while the updater waits keeps it.
func TestActivateLeavesALaterBinary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		binary := newBinary(t, "old")
		previous, err := keepBinary(binary)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(binary, []byte("new"), 0o755))
		f := &fakeService{binary: binary, starts: map[string]start{"new": {answersAfter: time.Hour}}}
		time.AfterFunc(time.Minute, func() { _ = os.WriteFile(binary, []byte("theirs"), 0o755) })

		err = binarySwap{runner: f, binary: binary, previous: previous, from: "v1", to: "v2", answers: f.answers}.activate(t.Context())
		require.ErrorContains(t, err, "Something else has replaced it since, so the previous version v1 was not put back")
		requireContent(t, binary, "theirs")
		requireContent(t, previous.path, "old")
		require.Equal(t, 1, f.restarts)
	})
}

// Whoever stops the updater while it waits gets the previous version back, and running.
func TestActivateStoppedByTheOperator(t *testing.T) {
	for _, tc := range []struct {
		name string
		next start
		want string
	}{
		{"while the new version starts", start{answersAfter: time.Hour},
			"stopped before indiepg v2 answered. The previous version v1 was put back and started, but the updater did not wait for its answer"},
		{"while the previous version starts", start{exits: true},
			"indiepg v2 does not run (the panel stopped right after its start). The previous version v1 was put back and started, but the updater did not wait for its answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				binary := newBinary(t, "old")
				previous, err := keepBinary(binary)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(binary, []byte("new"), 0o755))
				f := &fakeService{binary: binary, starts: map[string]start{"new": tc.next, "old": {answersAfter: time.Hour}}}
				ctx, stop := context.WithCancel(t.Context())
				time.AfterFunc(time.Minute, stop)

				err = binarySwap{runner: f, binary: binary, previous: previous, from: "v1", to: "v2", answers: f.answers}.activate(ctx)
				require.ErrorContains(t, err, tc.want)
				requireContent(t, binary, "old")
				require.Equal(t, 2, f.restarts, "the previous version has to be started again")
			})
		})
	}
}

// TestPanelAnswers covers where the updater looks for the panel.
func TestPanelAnswers(t *testing.T) {
	status := http.StatusOK
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/healthz", r.URL.Path)
		w.WriteHeader(status)
	}))
	defer panel.Close()

	dir := t.TempDir()
	state := filepath.Join(dir, "state.db")
	st, err := store.Open(state)
	require.NoError(t, err)
	cfg := config.Default()
	cfg.BindAddr = panel.Listener.Addr().String()
	require.NoError(t, config.Save(t.Context(), st, cfg))
	require.NoError(t, st.Close())
	unit := filepath.Join(dir, "indiepg.service")
	require.NoError(t, os.WriteFile(unit, []byte(renderSystemdUnit("/usr/local/bin/indiepg", state)), 0o644))

	// The unit's state file counts, not the one of the command line.
	missing := filepath.Join(dir, "missing.db")
	answers, err := panelAnswers(t.Context(), unit, missing)
	require.NoError(t, err)
	require.NoError(t, answers(t.Context()))
	status = http.StatusInternalServerError
	require.ErrorContains(t, answers(t.Context()), "HTTP 500")
	panel.Close()
	require.Error(t, answers(t.Context()))

	// Without a unit the command line's counts, and a missing file is not created.
	_, err = panelAnswers(t.Context(), filepath.Join(dir, "no.service"), state)
	require.NoError(t, err)
	_, err = panelAnswers(t.Context(), filepath.Join(dir, "no.service"), missing)
	require.Error(t, err)
	require.NoFileExists(t, missing)
}
