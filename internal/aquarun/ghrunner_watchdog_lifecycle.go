package aquarun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func watchdogOptionsFromExisting(host RunnerHost, home string, ws *WatchdogStatus, defaultKeepAwake, defaultAquaWatchdog bool) WatchdogOptions {
	var opts WatchdogOptions
	if host != nil && strings.TrimSpace(home) != "" {
		if raw, err := host.ReadFile(WatchdogPlistPath(home)); err == nil {
			if parsed, parseErr := parsePlistXML(raw); parseErr == nil {
				if dict, ok := parsed.(map[string]any); ok {
					if args, ok := dict["ProgramArguments"].([]any); ok {
						for i := 0; i < len(args); i++ {
							arg, _ := args[i].(string)
							switch arg {
							case "--interval":
								if i+1 < len(args) {
									if val, ok := args[i+1].(string); ok {
										if n, convErr := strconv.Atoi(strings.TrimSpace(val)); convErr == nil && n > 0 {
											opts.IntervalSec = n
										}
									}
									i++
								}
							case "--notify-cmd":
								if i+1 < len(args) {
									if val, ok := args[i+1].(string); ok {
										opts.NotifyCmd = strings.TrimSpace(val)
									}
									i++
								}
							case "--keep-awake":
								v := true
								opts.KeepAwake = &v
							case "--no-keep-awake":
								v := false
								opts.KeepAwake = &v
							case "--aqua-watchdog":
								v := true
								opts.AquaWatchdog = &v
							case "--no-aqua-watchdog":
								v := false
								opts.AquaWatchdog = &v
							}
						}
					}
				}
			}
		}
	}
	if ws != nil {
		if opts.IntervalSec <= 0 && ws.IntervalSec > 0 {
			opts.IntervalSec = ws.IntervalSec
		}
		if opts.NotifyCmd == "" && strings.TrimSpace(ws.NotifyCmd) != "" {
			opts.NotifyCmd = strings.TrimSpace(ws.NotifyCmd)
		}
		if opts.KeepAwake == nil && ws.Installed {
			v := ws.KeepAwakeEnabled
			opts.KeepAwake = &v
		}
		if opts.AquaWatchdog == nil && ws.Installed {
			v := ws.AquaWatchdogEnabled
			opts.AquaWatchdog = &v
		}
	}
	if opts.KeepAwake == nil {
		v := defaultKeepAwake
		opts.KeepAwake = &v
	}
	if opts.AquaWatchdog == nil {
		v := defaultAquaWatchdog
		opts.AquaWatchdog = &v
	}
	return opts
}

func watchdogSpecFromExistingPlist(raw []byte, home string, ws *WatchdogStatus) (WatchdogPlistSpec, bool) {
	parsed, err := parsePlistXML(raw)
	if err != nil {
		return WatchdogPlistSpec{}, false
	}
	dict, ok := parsed.(map[string]any)
	if !ok {
		return WatchdogPlistSpec{}, false
	}
	args, ok := dict["ProgramArguments"].([]any)
	if !ok || len(args) == 0 {
		return WatchdogPlistSpec{}, false
	}
	spec := WatchdogPlistSpec{
		HomeDir:     home,
		IntervalSec: DefaultWatchdogIntervalSec,
		LogPath:     WatchdogLogPath(home),
	}
	if logPath, ok := dict["StandardOutPath"].(string); ok && strings.TrimSpace(logPath) != "" {
		spec.LogPath = strings.TrimSpace(logPath)
	}
	if ws != nil {
		if ws.IntervalSec > 0 {
			spec.IntervalSec = ws.IntervalSec
		}
		spec.KeepAwake = ws.KeepAwakeEnabled
		spec.AquaWatchdog = ws.AquaWatchdogEnabled
		spec.NotifyCmd = strings.TrimSpace(ws.NotifyCmd)
	}
	for i := 1; i < len(args); i++ {
		arg, _ := args[i].(string)
		switch arg {
		case "--interval":
			if i+1 < len(args) {
				if val, ok := args[i+1].(string); ok {
					if n, convErr := strconv.Atoi(strings.TrimSpace(val)); convErr == nil && n > 0 {
						spec.IntervalSec = n
					}
				}
				i++
			}
		case "--config":
			if i+1 < len(args) {
				if val, ok := args[i+1].(string); ok {
					spec.ConfigPath = strings.TrimSpace(val)
				}
				i++
			}
		case "--user":
			if i+1 < len(args) {
				if val, ok := args[i+1].(string); ok {
					spec.User = strings.TrimSpace(val)
				}
				i++
			}
		case "--ssh-key":
			if i+1 < len(args) {
				if val, ok := args[i+1].(string); ok {
					spec.SSHKey = strings.TrimSpace(val)
				}
				i++
			}
		case "--notify-cmd":
			if i+1 < len(args) {
				if val, ok := args[i+1].(string); ok {
					spec.NotifyCmd = strings.TrimSpace(val)
				}
				i++
			}
		case "--keep-awake":
			spec.KeepAwake = true
		case "--no-keep-awake":
			spec.KeepAwake = false
		case "--aqua-watchdog":
			spec.AquaWatchdog = true
		case "--no-aqua-watchdog":
			spec.AquaWatchdog = false
		}
	}
	return spec, true
}

func (m *RunnerManager) repairWatchdogPlistBinary(host RunnerHost, home string, ws *WatchdogStatus, startIfStopped bool) (bool, error) {
	if host == nil || strings.TrimSpace(home) == "" {
		return false, errors.New("primary host unavailable for watchdog LaunchAgent")
	}
	plistPath := WatchdogPlistPath(home)
	existingBytes, readErr := host.ReadFile(plistPath)
	if readErr != nil {
		return false, readErr
	}
	spec, parsedOK := watchdogSpecFromExistingPlist(existingBytes, home, ws)
	if !parsedOK {
		wdOpts := watchdogOptionsFromExisting(host, home, ws, true, true)
		interval := wdOpts.IntervalSec
		if interval <= 0 {
			interval = DefaultWatchdogIntervalSec
		}
		keepAwake, aquaWatchdog := m.resolveWatchdogBooleans(wdOpts)
		wdUser := strings.TrimSpace(m.FlagUser)
		if wdUser != "" && strings.TrimSpace(m.ConfigPath) != "" {
			if info, statErr := os.Stat(m.ConfigPath); statErr == nil && !info.IsDir() {
				for _, u := range m.Config.AllOffscreenUsers() {
					if u.User == wdUser {
						wdUser = ""
						break
					}
				}
			}
		}
		spec = WatchdogPlistSpec{
			HomeDir:      home,
			ConfigPath:   m.ConfigPath,
			User:         wdUser,
			SSHKey:       strings.TrimSpace(m.SSHKey),
			IntervalSec:  interval,
			KeepAwake:    keepAwake,
			AquaWatchdog: aquaWatchdog,
			NotifyCmd:    strings.TrimSpace(wdOpts.NotifyCmd),
			LogPath:      WatchdogLogPath(home),
		}
	}
	binPath, stagedChanged, binErr := resolveWatchdogBinary(host, home, m.AquarunBin, false)
	if binErr != nil {
		return false, binErr
	}
	spec.BinaryPath = binPath
	plistBytes := BuildWatchdogLaunchAgentPlist(spec)
	existingStatus, _ := host.LaunchctlPrint(WatchdogLabel)
	samePlist := string(existingBytes) == string(plistBytes)
	if samePlist && !stagedChanged && (existingStatus.Running() || !startIfStopped) {
		return false, nil
	}
	if err := host.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return false, fmt.Errorf("create LaunchAgents directory: %w", err)
	}
	if strings.TrimSpace(spec.LogPath) != "" {
		if err := host.MkdirAll(filepath.Dir(spec.LogPath), 0o700); err != nil {
			return false, fmt.Errorf("create watchdog log directory: %w", err)
		}
	}
	if err := host.WriteFile(plistPath, plistBytes, 0o644); err != nil {
		return false, fmt.Errorf("write watchdog plist: %w", err)
	}
	wasLoaded := existingStatus.Loaded || existingStatus.Running()
	shouldStart := wasLoaded || startIfStopped
	changes := []RunnerChange{{Kind: "plist", Action: "write", Target: plistPath, Summary: "Repaired watchdog LaunchAgent plist binary"}}
	if wasLoaded || shouldStart {
		bootedOut, started, err := rebootstrapLaunchAgent(host, WatchdogLabel, plistPath, wasLoaded, shouldStart, m.sleep)
		if bootedOut {
			changes = append(changes, RunnerChange{Kind: "launchd", Action: "stop", Target: WatchdogLabel, Summary: "Booted out watchdog LaunchAgent"})
		}
		if err != nil {
			return false, fmt.Errorf("bootstrap watchdog LaunchAgent: %w", err)
		}
		if started {
			changes = append(changes, RunnerChange{Kind: "launchd", Action: "start", Target: WatchdogLabel, Summary: "Bootstrapped watchdog LaunchAgent"})
		}
	}
	statePath := m.watchdogStatePath(home)
	st := readWatchdogStateFromHost(host, statePath)
	st.IntervalSec = spec.IntervalSec
	st.KeepAwakeEnabled = spec.KeepAwake
	st.AquaWatchdogEnabled = spec.AquaWatchdog
	st.NotifyCmd = spec.NotifyCmd
	st.UpdatedAt = m.now().UTC().Format(time.RFC3339)
	if raw, marshalErr := jsonMarshalIndentNewline(st); marshalErr == nil {
		_ = host.WriteFile(statePath, raw, 0o600)
	}
	rec := RunnerReceipt{Action: "watchdog_repair", Actor: m.actor(), Mode: host.Mode(), User: host.User(), Changes: changes}
	m.appendEvent(&rec, RunnerEvent{
		Action:  "watchdog_repair",
		Mode:    host.Mode(),
		User:    host.User(),
		Status:  "ok",
		Message: fmt.Sprintf("Repaired %s plist binary (%s)", WatchdogLabel, binPath),
	})
	return true, nil
}

func (m *RunnerManager) resolveWatchdogBooleans(opts WatchdogOptions) (keepAwake, aquaWatchdog bool) {
	mode, _ := m.resolveMode()
	existing := m.InspectWatchdogStatus()
	if opts.KeepAwake != nil {
		keepAwake = *opts.KeepAwake
	} else if existing != nil && existing.Installed {
		keepAwake = existing.KeepAwakeEnabled
	} else {
		keepAwake = mode == RunnerModeOffscreen
	}
	if opts.AquaWatchdog != nil {
		aquaWatchdog = *opts.AquaWatchdog
	} else if existing != nil && existing.Installed {
		aquaWatchdog = existing.AquaWatchdogEnabled
	} else {
		aquaWatchdog = true
	}
	return keepAwake, aquaWatchdog
}

func (m *RunnerManager) WatchdogStart(opts WatchdogOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "watchdog_start", DryRun: opts.DryRun, Actor: m.actor()}
	host, ok := m.watchdogHost()
	if !ok || host == nil {
		return failRunnerReceipt(rec, errors.New("primary host unavailable for watchdog LaunchAgent"), 1)
	}
	home, err := host.HomeDir()
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	rec.Mode = host.Mode()
	rec.User = host.User()
	rec.UID = host.UID()
	rec.HomeDir = home

	interval := opts.IntervalSec
	if interval <= 0 {
		interval = DefaultWatchdogIntervalSec
	}
	keepAwake, aquaWatchdog := m.resolveWatchdogBooleans(opts)
	plistPath := WatchdogPlistPath(home)
	logPath := WatchdogLogPath(home)

	binPath, stagedChanged, binErr := resolveWatchdogBinary(host, home, m.AquarunBin, opts.DryRun)
	if binErr != nil {
		return failRunnerReceipt(rec, binErr, 1)
	}

	wdUser := strings.TrimSpace(m.FlagUser)
	if wdUser != "" && strings.TrimSpace(m.ConfigPath) != "" {
		if info, statErr := os.Stat(m.ConfigPath); statErr == nil && !info.IsDir() {
			for _, u := range m.Config.AllOffscreenUsers() {
				if u.User == wdUser {
					wdUser = ""
					break
				}
			}
		}
	}
	plistBytes := BuildWatchdogLaunchAgentPlist(WatchdogPlistSpec{
		BinaryPath:   binPath,
		HomeDir:      home,
		ConfigPath:   m.ConfigPath,
		User:         wdUser,
		SSHKey:       strings.TrimSpace(m.SSHKey),
		IntervalSec:  interval,
		KeepAwake:    keepAwake,
		AquaWatchdog: aquaWatchdog,
		NotifyCmd:    strings.TrimSpace(opts.NotifyCmd),
		LogPath:      logPath,
	})
	rec.RollbackCommand = "aquarun runner watchdog stop"

	if opts.DryRun {
		rec.PlannedChanges = []RunnerChange{
			{Kind: "plist", Action: "write", Target: plistPath, Summary: fmt.Sprintf("Would write primary-user Aqua watchdog LaunchAgent (interval=%ds, keep_awake=%t, aqua_watchdog=%t)", interval, keepAwake, aquaWatchdog)},
			{Kind: "launchd", Action: "start", Target: WatchdogLabel, Summary: fmt.Sprintf("Would bootstrap %s in gui/%d", WatchdogLabel, host.UID())},
		}
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = fmt.Sprintf("dry-run: would install and start %s (keep_awake=%t, aqua_watchdog=%t)", WatchdogLabel, keepAwake, aquaWatchdog)
		return rec, nil
	}

	changes := make([]RunnerChange, 0, 3)
	if err := host.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return m.failWithEvent(rec, fmt.Errorf("create LaunchAgents directory: %w", err), 1)
	}
	if err := host.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return m.failWithEvent(rec, fmt.Errorf("create watchdog log directory: %w", err), 1)
	}
	existingStatus, _ := host.LaunchctlPrint(WatchdogLabel)
	existingBytes, readErr := host.ReadFile(plistPath)
	samePlist := readErr == nil && string(existingBytes) == string(plistBytes)
	if samePlist && !stagedChanged && existingStatus.Running() {
		ws := m.InspectWatchdogStatus()
		rec.Watchdog = ws
		if ws != nil {
			ka := ws.KeepAwakeActive
			rec.KeepAwakeActive = &ka
		}
		rec.OK = true
		rec.ExitCode = 0
		rec.Status = "running"
		rec.Summary = fmt.Sprintf("Watchdog %s is already running with matching configuration", WatchdogLabel)
		return rec, nil
	}

	if err := host.WriteFile(plistPath, plistBytes, 0o644); err != nil {
		return m.failWithEvent(rec, fmt.Errorf("write watchdog plist: %w", err), 1)
	}
	changes = append(changes, RunnerChange{Kind: "plist", Action: "write", Target: plistPath, Summary: fmt.Sprintf("Wrote watchdog LaunchAgent plist (keep_awake=%t, aqua_watchdog=%t)", keepAwake, aquaWatchdog)})

	wasLoaded := existingStatus.Loaded || existingStatus.Running()
	if _, _, err := rebootstrapLaunchAgent(host, WatchdogLabel, plistPath, wasLoaded, true, m.sleep); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, fmt.Errorf("bootstrap watchdog LaunchAgent: %w", err), 1)
	}
	changes = append(changes, RunnerChange{Kind: "launchd", Action: "start", Target: WatchdogLabel, Summary: "Bootstrapped primary-user Aqua watchdog LaunchAgent"})

	statePath := m.watchdogStatePath(home)
	st := readWatchdogStateFromHost(host, statePath)
	st.IntervalSec = interval
	st.KeepAwakeEnabled = keepAwake
	st.AquaWatchdogEnabled = aquaWatchdog
	st.NotifyCmd = strings.TrimSpace(opts.NotifyCmd)
	st.UpdatedAt = m.now().UTC().Format(time.RFC3339)
	if raw, marshalErr := jsonMarshalIndentNewline(st); marshalErr == nil {
		_ = host.WriteFile(statePath, raw, 0o600)
	}

	ws := m.InspectWatchdogStatus()
	rec.Watchdog = ws
	if ws != nil {
		ka := ws.KeepAwakeActive
		rec.KeepAwakeActive = &ka
	}
	rec.Changes = changes
	rec.OK = true
	rec.ExitCode = 0
	rec.Status = "running"
	rec.Summary = fmt.Sprintf("Watchdog %s started (interval=%ds, keep_awake=%t, aqua_watchdog=%t)", WatchdogLabel, interval, keepAwake, aquaWatchdog)
	m.appendEvent(&rec, RunnerEvent{Action: "watchdog_start", Mode: host.Mode(), User: host.User(), Status: "running", Message: rec.Summary})
	return rec, nil
}

func (m *RunnerManager) WatchdogStop(dryRun bool) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "watchdog_stop", DryRun: dryRun, Actor: m.actor()}
	host, ok := m.watchdogHost()
	if !ok || host == nil {
		return failRunnerReceipt(rec, errors.New("primary host unavailable for watchdog LaunchAgent"), 1)
	}
	home, err := host.HomeDir()
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	rec.Mode = host.Mode()
	rec.User = host.User()
	rec.UID = host.UID()
	rec.HomeDir = home

	plistPath := WatchdogPlistPath(home)
	statePath := m.watchdogStatePath(home)
	rec.RollbackCommand = "aquarun runner watchdog start"

	if dryRun {
		rec.PlannedChanges = []RunnerChange{
			{Kind: "launchd", Action: "stop", Target: WatchdogLabel, Summary: fmt.Sprintf("Would bootout %s", WatchdogLabel)},
			{Kind: "plist", Action: "delete", Target: plistPath, Summary: "Would remove watchdog LaunchAgent plist"},
		}
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = fmt.Sprintf("dry-run: would stop and remove %s", WatchdogLabel)
		return rec, nil
	}

	changes := make([]RunnerChange, 0, 2)
	status, _ := host.LaunchctlPrint(WatchdogLabel)
	plistExists, _, _ := host.PathExists(plistPath)
	if status.Loaded || status.Running() || plistExists {
		if _, _, err := bootoutLaunchAgentAndWait(host, WatchdogLabel, plistPath, m.sleep); err != nil {
			return m.failWithEvent(rec, err, 1)
		}
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "stop", Target: WatchdogLabel, Summary: "Booted out watchdog LaunchAgent"})
	}
	if plistExists {
		if err := host.Remove(plistPath); err != nil {
			rec.Changes = changes
			return m.failWithEvent(rec, err, 1)
		}
		changes = append(changes, RunnerChange{Kind: "plist", Action: "delete", Target: plistPath, Summary: "Removed watchdog LaunchAgent plist"})
	}
	st := readWatchdogStateFromHost(host, statePath)
	st.PID = 0
	st.KeepAwakeActive = false
	st.CaffeinatePID = 0
	st.UpdatedAt = m.now().UTC().Format(time.RFC3339)
	if raw, marshalErr := jsonMarshalIndentNewline(st); marshalErr == nil {
		_ = host.WriteFile(statePath, raw, 0o600)
	}
	ws := m.InspectWatchdogStatus()
	rec.Watchdog = ws
	ka := false
	rec.KeepAwakeActive = &ka
	rec.Changes = changes
	rec.OK = true
	rec.ExitCode = 0
	rec.Status = RunnerStateStopped
	rec.Summary = fmt.Sprintf("Watchdog %s stopped", WatchdogLabel)
	m.appendEvent(&rec, RunnerEvent{Action: "watchdog_stop", Mode: host.Mode(), User: host.User(), Status: RunnerStateStopped, Message: rec.Summary})
	return rec, nil
}

func (m *RunnerManager) WatchdogRestart(dryRun bool) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "watchdog_restart", DryRun: dryRun, Actor: m.actor()}
	host, ok := m.watchdogHost()
	if !ok || host == nil {
		return failRunnerReceipt(rec, errors.New("primary host unavailable for watchdog LaunchAgent"), 1)
	}
	home, err := host.HomeDir()
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	rec.Mode = host.Mode()
	rec.User = host.User()
	rec.UID = host.UID()
	rec.HomeDir = home

	plistPath := WatchdogPlistPath(home)
	plistExists, _, _ := host.PathExists(plistPath)
	before, _ := host.LaunchctlPrint(WatchdogLabel)
	if !plistExists && !before.Loaded && !before.Running() {
		return failRunnerReceipt(rec, errors.New("watchdog is not installed; run 'aquarun runner watchdog start'"), 1)
	}
	rec.RollbackCommand = "aquarun runner watchdog status"

	if dryRun {
		action := "kickstart"
		summary := fmt.Sprintf("Would reload %s in place via launchctl kickstart -k (preserving plist)", WatchdogLabel)
		if !before.Loaded && !before.Running() {
			action = "start"
			summary = fmt.Sprintf("Would bootstrap existing %s plist in gui/%d", WatchdogLabel, host.UID())
		}
		rec.PlannedChanges = []RunnerChange{
			{Kind: "launchd", Action: action, Target: WatchdogLabel, Summary: summary},
		}
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = "dry-run: " + summary
		return rec, nil
	}

	var changes []RunnerChange
	if before.Loaded || before.Running() {
		if err := host.LaunchctlKickstart(WatchdogLabel); err != nil {
			return m.failWithEvent(rec, fmt.Errorf("reload watchdog LaunchAgent: %w", err), 1)
		}
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "kickstart", Target: WatchdogLabel, Summary: fmt.Sprintf("Reloaded %s in place (old pid=%d)", WatchdogLabel, before.PID)})
	} else {
		if _, _, err := rebootstrapLaunchAgent(host, WatchdogLabel, plistPath, false, true, m.sleep); err != nil {
			return m.failWithEvent(rec, fmt.Errorf("bootstrap watchdog LaunchAgent: %w", err), 1)
		}
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "start", Target: WatchdogLabel, Summary: fmt.Sprintf("Bootstrapped existing %s LaunchAgent", WatchdogLabel)})
	}

	var afterStatus LaunchdStatus
	for i := 0; i < 5; i++ {
		afterStatus, _ = host.LaunchctlPrint(WatchdogLabel)
		if afterStatus.Running() {
			break
		}
		if afterStatus.HasLastExit && afterStatus.LastExitCode != 0 && !afterStatus.Running() {
			break
		}
		if i < 4 {
			m.sleep(100 * time.Millisecond)
		}
	}

	ws := m.InspectWatchdogStatus()
	rec.Watchdog = ws
	rec.Changes = changes
	if ws != nil {
		ka := ws.KeepAwakeActive
		rec.KeepAwakeActive = &ka
	}
	if ws == nil || !ws.Running {
		detail := strings.TrimSpace(afterStatus.State)
		if detail == "" {
			detail = RunnerStateStopped
		}
		if afterStatus.HasLastExit && afterStatus.LastExitCode != 0 {
			detail = fmt.Sprintf("%s (last_exit=%d)", detail, afterStatus.LastExitCode)
		}
		return m.failWithEvent(rec, fmt.Errorf("watchdog %s failed to stay running after restart (%s)", WatchdogLabel, detail), 1)
	}
	newPID := ws.PID
	rec.OK = true
	rec.ExitCode = 0
	rec.Status = "running"
	rec.Summary = fmt.Sprintf("Watchdog %s reloaded (pid %d -> %d)", WatchdogLabel, before.PID, newPID)
	m.appendEvent(&rec, RunnerEvent{Action: "watchdog_restart", Mode: host.Mode(), User: host.User(), Status: "running", Message: rec.Summary})
	return rec, nil
}

func (m *RunnerManager) WatchdogStatusReceipt() (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "watchdog_status", Actor: m.actor()}
	ws := m.InspectWatchdogStatus()
	if ws == nil {
		return failRunnerReceipt(rec, errors.New("watchdog status unavailable"), 1)
	}
	rec.Watchdog = ws
	ka := ws.KeepAwakeActive
	rec.KeepAwakeActive = &ka
	rec.LastTransitionReason = ws.LastTransitionReason
	rec.OK = true
	rec.ExitCode = 0
	if ws.Running {
		rec.Status = "running"
		rec.Summary = fmt.Sprintf("Watchdog %s is running (pid=%d, keep_awake_active=%t, aqua_watchdog=%t)", ws.Label, ws.PID, ws.KeepAwakeActive, ws.AquaWatchdogEnabled)
	} else {
		rec.Status = RunnerStateStopped
		rec.Summary = fmt.Sprintf("Watchdog %s is stopped (installed=%t)", ws.Label, ws.Installed)
	}
	return rec, nil
}
