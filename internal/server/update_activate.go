package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/config"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/exec"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

const (
	// answerWait bounds how long a started panel may take until it answers. A
	// start that first has to put back the original of an interrupted import takes
	// minutes, so this is longer than its startupRecoveryTimeout. A version that cannot
	// start is noticed long before, by its restarts.
	answerWait = 7 * time.Minute
	// panelSteadyTime is how long the panel must answer without a break. It is as long
	// as systemd's pause before it restarts a crashed panel, see renderSystemdUnit.
	panelSteadyTime = 5 * time.Second
	// panelStartPoll is the pause between two looks at the panel.
	panelStartPoll = 500 * time.Millisecond
	// panelStartAttempts is how many restarts by systemd mean that the panel cannot
	// start. One alone can be a passing problem.
	panelStartAttempts = 2
)

// binarySwap is an update whose new binary is on disk and not running yet.
type binarySwap struct {
	runner exec.Runner
	// binary is the installed file, previous the copy of the one it replaced.
	binary   string
	previous keptBinary
	from, to string
	// answers reports whether the panel answers on its address.
	answers func(ctx context.Context) error
}

// activate restarts the service on the new binary and waits until the panel answers.
// When it does not, the previous binary is put back and started again, and the error
// says both.
func (b binarySwap) activate(ctx context.Context) error {
	installed, sumErr := sumOf(b.binary)
	failure := b.start(ctx)
	if failure == nil {
		b.previous.discardAll(b.binary)
		return nil
	}
	outcome := fmt.Sprintf("indiepg %s does not run (%s)", b.to, reasonOf(failure))
	if ctx.Err() != nil {
		outcome = "stopped before indiepg " + b.to + " answered"
	}
	if now, err := sumOf(b.binary); err == nil && sumErr == nil && now != installed {
		return core.ExecError("update: %s. Something else has replaced it since, so the previous version %s was not put back",
			outcome, b.from).
			WithHint("check it: systemctl status " + systemdServiceName + "; the previous version is still there as " + b.previous.path)
	}
	const logs = "see why: journalctl -u " + systemdServiceName + " -n 50"
	if err := b.previous.putBack(b.binary); err != nil {
		return core.ExecError("update: %s, and the previous version %s could not be put back", outcome, b.from).
			WithHint(fmt.Sprintf("put it back by hand: mv %s %s && systemctl restart %s", b.previous.path, b.binary, systemdServiceName)).Wrap(err)
	}
	switch err := b.start(ctx); {
	case err == nil:
		return core.ExecError("update: %s. The previous version %s was put back and is running", outcome, b.from).WithHint(logs)
	case errors.Is(err, context.Canceled):
		return core.ExecError("update: %s. The previous version %s was put back and started, but the updater did not wait for its answer",
			outcome, b.from).WithHint("check it: systemctl status " + systemdServiceName)
	default:
		return core.ExecError("update: %s. The previous version %s was put back, but does not run either (%s)",
			outcome, b.from, reasonOf(err)).WithHint(logs)
	}
}

// start restarts the service and returns nil once the panel answers steadily. Whoever
// stops the updater ends the wait, not the restart.
func (b binarySwap) start(ctx context.Context) error {
	if _, err := b.runner.Run(context.WithoutCancel(ctx), exec.RunSpec{
		Name: "systemctl", Args: []string{"restart", systemdServiceName}, Timeout: 60 * time.Second,
	}); err != nil {
		return core.ExecError("the service could not be restarted: %s", reasonOf(err)).Wrap(err)
	}
	restartsBefore, _ := b.serviceState(ctx)

	deadline := time.Now().Add(answerWait)
	var steadySince time.Time
	for {
		asked := time.Now()
		err := b.answers(ctx)
		if err != nil {
			steadySince = time.Time{}
		} else if steadySince.IsZero() {
			steadySince = asked
		}

		restarts, state := b.serviceState(ctx)
		switch {
		case state == "inactive" || state == "failed":
			return core.ExecError("the panel stopped right after its start")
		case restarts-restartsBefore >= panelStartAttempts:
			return core.ExecError("the panel stops again and again while it starts")
		case !steadySince.IsZero() && time.Since(steadySince) >= panelSteadyTime:
			return nil
		case time.Now().After(deadline):
			return core.ExecError("the panel did not answer within %s: %v", answerWait, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(panelStartPoll):
		}
	}
}

// reasonOf is the text of err without the code that core.Error puts before it.
func reasonOf(err error) string {
	var e *core.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return err.Error()
}

// serviceState asks systemd how often it has restarted the crashed panel and what
// state the service is in. Both are empty when systemd does not say.
func (b binarySwap) serviceState(ctx context.Context) (restarts int, state string) {
	res, err := b.runner.Run(ctx, exec.RunSpec{
		Name: "systemctl", Args: []string{"show", systemdServiceName, "--property=NRestarts,ActiveState"}, Timeout: 10 * time.Second,
	})
	if err != nil {
		return 0, ""
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		switch key, value, _ := strings.Cut(strings.TrimSpace(line), "="); key {
		case "NRestarts":
			restarts, _ = strconv.Atoi(value)
		case "ActiveState":
			state = value
		}
	}
	return restarts, state
}

// serviceInstalled reports whether systemd knows the panel's service. It does not
// after `indiepg install --no-service`.
func serviceInstalled(ctx context.Context, runner exec.Runner) bool {
	res, err := runner.Run(ctx, exec.RunSpec{
		Name: "systemctl", Args: []string{"show", systemdServiceName, "--property=LoadState"}, Timeout: 10 * time.Second,
	})
	return err != nil || strings.TrimSpace(res.Stdout) != "LoadState=not-found"
}

// unitStateFlag finds the state file in the unit that renderSystemdUnit writes.
var unitStateFlag = regexp.MustCompile(`(?m)^ExecStart=.*--state "([^"]+)"`)

// panelAnswers returns a check whether the panel that the service runs answers. The
// address comes from the state file named in the unit, or else from statePath.
func panelAnswers(ctx context.Context, unitPath, statePath string) (func(context.Context) error, error) {
	statePath = serviceStatePath(unitPath, statePath)
	// Open would create a missing file.
	if _, err := os.Stat(statePath); err != nil {
		return nil, core.ExecError("the panel's state file cannot be read").Wrap(err)
	}
	st, err := store.Open(statePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	cfg, err := config.Load(ctx, st)
	if err != nil {
		return nil, err
	}

	// Without a proxy: the address is this server's own.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	url := "http://" + cfg.BindAddr + "/healthz"
	return func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return core.ExecError("the panel answers with HTTP %d", resp.StatusCode)
		}
		return nil
	}, nil
}

// serviceStatePath returns the state file the systemd unit names, or else statePath.
func serviceStatePath(unitPath, statePath string) string {
	if unit, err := os.ReadFile(unitPath); err == nil {
		if m := unitStateFlag.FindSubmatch(unit); m != nil {
			return filepath.Join("/", string(m[1])) // where systemd starts the service
		}
	}
	return statePath
}
