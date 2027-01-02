package aquarun

import (
	"fmt"
	"strings"
	"time"
)

func isTransientLaunchdBootstrapErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, marker := range []string{
		"exit status 5",
		"input/output error",
		"exit status 37",
		"operation already in progress",
		"service already loaded",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func bootstrapLaunchAgentWithRetry(host RunnerHost, label, plistPath string, sleepFn func(time.Duration)) error {
	if sleepFn == nil {
		sleepFn = time.Sleep
	}
	delays := []time.Duration{
		150 * time.Millisecond,
		300 * time.Millisecond,
		500 * time.Millisecond,
		750 * time.Millisecond,
		1000 * time.Millisecond,
		1500 * time.Millisecond,
	}
	var lastErr error
	for attempt := 0; attempt <= len(delays); attempt++ {
		err := host.LaunchctlBootstrap(plistPath)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isTransientLaunchdBootstrapErr(err) {
			return err
		}
		if attempt < len(delays) {
			sleepFn(delays[attempt])
		}
	}
	return lastErr
}

func waitLaunchAgentUnloaded(host RunnerHost, label string, sleepFn func(time.Duration)) (LaunchdStatus, error) {
	if sleepFn == nil {
		sleepFn = time.Sleep
	}
	trimmed := strings.TrimSpace(label)
	if trimmed == "" {
		return LaunchdStatus{}, nil
	}
	const drainAttempts = 25
	var (
		status  LaunchdStatus
		lastErr error
	)
	for attempt := 0; attempt < drainAttempts; attempt++ {
		status, lastErr = host.LaunchctlPrint(trimmed)
		if lastErr == nil && !status.Loaded && !status.Running() {
			return status, nil
		}
		if attempt < drainAttempts-1 {
			sleepFn(200 * time.Millisecond)
		}
	}
	if lastErr != nil {
		return status, fmt.Errorf("confirm launchctl bootout %s: %w", trimmed, lastErr)
	}
	if status.Running() {
		return status, fmt.Errorf("launch agent %s is still running after bootout", trimmed)
	}
	return status, fmt.Errorf("launch agent %s is still loaded after bootout", trimmed)
}

func bootoutLaunchAgentAndWait(host RunnerHost, label, plistPath string, sleepFn func(time.Duration)) (LaunchdStatus, error) {
	if err := host.LaunchctlBootout(label, plistPath); err != nil {
		return LaunchdStatus{}, err
	}
	return waitLaunchAgentUnloaded(host, label, sleepFn)
}

func rebootstrapLaunchAgent(host RunnerHost, label, plistPath string, wasLoaded, shouldStart bool, sleepFn func(time.Duration)) (bool, bool, error) {
	if sleepFn == nil {
		sleepFn = time.Sleep
	}
	bootedOut := false
	if wasLoaded {
		if err := host.LaunchctlBootout(label, plistPath); err != nil {
			return false, false, err
		}
		bootedOut = true
		if _, err := waitLaunchAgentUnloaded(host, label, sleepFn); err != nil {
			return true, false, err
		}
	}
	if !shouldStart {
		return bootedOut, false, nil
	}
	if err := bootstrapLaunchAgentWithRetry(host, label, plistPath, sleepFn); err != nil {
		return bootedOut, false, err
	}
	return bootedOut, true, nil
}
