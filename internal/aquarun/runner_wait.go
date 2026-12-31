package aquarun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var errWorkerDomainGone = errors.New("offscreen gui domain is gone")

func isLaunchdDomainMissingOutput(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "could not find domain") || strings.Contains(lower, "could not find specified domain")
}

func probeLaunchAgentOverSSH(ctx context.Context, user, sshKey string, uid int, label string) (LaunchdStatus, error) {
	target := fmt.Sprintf("gui/%d/%s", uid, label)
	out, err := sshRunContext(ctx, user, sshKey, "launchctl print "+ShellQuote(target), nil)
	if err != nil {
		text := string(out)
		if isLaunchdDomainMissingOutput(text) {
			return LaunchdStatus{}, fmt.Errorf("%w: %s", errWorkerDomainGone, firstLine(text))
		}
		if isLaunchdNotLoadedOutput(text) {
			return LaunchdStatus{}, nil
		}
		return LaunchdStatus{}, fmt.Errorf("launchctl print %s on %s: %w (%s)", target, user, err, firstLine(text))
	}
	return ParseLaunchctlPrint(string(out)), nil
}

type workerWaitOptions struct {
	User          string
	SSHKey        string
	UID           int
	Label         string
	LogPath       string
	ExitFile      string
	Timeout       int
	Output        io.Writer
	ProbeWorker   func(ctx context.Context, user, sshKey string, uid int, label string) (LaunchdStatus, error)
	PollInterval  time.Duration
	ProbeInterval time.Duration
	Now           func() time.Time
}

func readWorkerExitCode(exitFile string) (int, bool, error) {
	raw, err := os.ReadFile(exitFile)
	if err != nil {
		return 0, false, nil
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return 0, false, nil
	}
	rc, parseErr := strconv.Atoi(text)
	if parseErr != nil {
		return 0, false, fmt.Errorf("invalid exit code %q", text)
	}
	return rc, true, nil
}

func waitForWorker(opts workerWaitOptions) (int, error) {
	waitCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	outWriter := opts.Output
	if outWriter == nil {
		outWriter = os.Stdout
	}
	var offset int64
	drainLog := func() {
		f, err := os.Open(opts.LogPath)
		if err != nil {
			return
		}
		defer f.Close()
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return
		}
		n, _ := io.Copy(outWriter, f)
		offset += n
	}
	interrupted := func() (int, error) {
		drainLog()
		fmt.Fprintln(os.Stderr, "\n[aquarun] Interrupted; stopping offscreen Aqua job...")
		return 130, nil
	}

	deadline := opts.Now().Add(time.Duration(opts.Timeout) * time.Second)
	nextProbe := opts.Now().Add(opts.ProbeInterval)
	deadConfirmations := 0
	for {
		drainLog()
		rc, done, readErr := readWorkerExitCode(opts.ExitFile)
		if readErr != nil {
			drainLog()
			return 1, readErr
		}
		if done {
			drainLog()
			return rc, nil
		}
		now := opts.Now()
		if !now.Before(deadline) {
			drainLog()
			fmt.Fprintf(os.Stderr, "\n[aquarun] Timed out after %ds\n", opts.Timeout)
			return 124, nil
		}
		if !now.Before(nextProbe) {
			nextProbe = now.Add(opts.ProbeInterval)
			probeBudget := opts.ProbeInterval
			if remaining := deadline.Sub(now); remaining < probeBudget {
				probeBudget = remaining
			}
			probeCtx, cancelProbe := context.WithTimeout(waitCtx, probeBudget)
			status, probeErr := opts.ProbeWorker(probeCtx, opts.User, opts.SSHKey, opts.UID, opts.Label)
			cancelProbe()
			if waitCtx.Err() != nil {
				return interrupted()
			}
			if !opts.Now().Before(deadline) {
				drainLog()
				if rc, done, readErr := readWorkerExitCode(opts.ExitFile); readErr != nil {
					return 1, readErr
				} else if done {
					return rc, nil
				}
				fmt.Fprintf(os.Stderr, "\n[aquarun] Timed out after %ds\n", opts.Timeout)
				return 124, nil
			}
			if probeErr != nil && !errors.Is(probeErr, errWorkerDomainGone) {
				deadConfirmations = 0
			} else if probeErr == nil && status.Running() {
				deadConfirmations = 0
			} else {
				deadConfirmations++
				if deadConfirmations >= workerDeadConfirmations {
					drainLog()
					if rc, done, readErr := readWorkerExitCode(opts.ExitFile); readErr != nil {
						return 1, readErr
					} else if done {
						return rc, nil
					}
					return 1, fmt.Errorf("offscreen worker %s exited without writing exit code", opts.Label)
				}
			}
		}
		select {
		case <-waitCtx.Done():
			return interrupted()
		case <-time.After(opts.PollInterval):
		}
	}
}
