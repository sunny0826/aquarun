package aquarun

import (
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
		if strings.TrimSpace(label) != "" {
			if status, printErr := host.LaunchctlPrint(label); printErr == nil && status.Running() {
				return nil
			}
		}
		if attempt < len(delays) {
			sleepFn(delays[attempt])
		}
	}
	return lastErr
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
		if shouldStart && strings.TrimSpace(label) != "" {
			for attempt := 0; attempt < 5; attempt++ {
				status, err := host.LaunchctlPrint(label)
				if err != nil || !status.Loaded {
					break
				}
				sleepFn(150 * time.Millisecond)
			}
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
