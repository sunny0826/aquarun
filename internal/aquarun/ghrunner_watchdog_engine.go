package aquarun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

type WatchdogEngine struct {
	Manager          *RunnerManager
	Interval         time.Duration
	KeepAwakeEnabled bool
	AquaWatchdog     bool
	NotifyCmd        string
	StatePath        string
	EventsPath       string
	Now              func() time.Time
	KeepAwake        KeepAwakeController
	ScanRunnersFn    func() ([]RunnerView, []string, error)
	AquaProbeFn      func(mode, user string) (bool, string)
	StopRunnerFn     func(id, mode, user string) (RunnerReceipt, error)
	StartRunnerFn    func(id, mode, user string) (RunnerReceipt, error)
	NotifyFn         func(runner RunnerView, title, message string) error

	state WatchdogState
}

func (e *WatchdogEngine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *WatchdogEngine) eventsPath() string {
	if strings.TrimSpace(e.EventsPath) != "" {
		return e.EventsPath
	}
	if e.Manager != nil {
		return e.Manager.eventsPath()
	}
	return DefaultRunnerEventsPath()
}

func (e *WatchdogEngine) statePath() string {
	if strings.TrimSpace(e.StatePath) != "" {
		return e.StatePath
	}
	if e.Manager != nil {
		return e.Manager.watchdogStatePath("")
	}
	home, _ := os.UserHomeDir()
	return WatchdogStatePath(home)
}

func (e *WatchdogEngine) keepAwake() KeepAwakeController {
	if e.KeepAwake == nil {
		e.KeepAwake = NewOSKeepAwakeController()
	}
	return e.KeepAwake
}

func (e *WatchdogEngine) State() WatchdogState {
	return e.state
}

func (e *WatchdogEngine) LoadInitialState() {
	if st, err := ReadWatchdogState(e.statePath()); err == nil {
		e.state = st
	}
	if e.state.Runners == nil {
		e.state.Runners = map[string]WatchdogRunnerState{}
	}
}

func (e *WatchdogEngine) saveState() {
	if path := e.statePath(); path != "" {
		_ = WriteWatchdogState(path, e.state)
	}
}

func (e *WatchdogEngine) recordEvent(action, runnerID, mode, user, status, msg string) {
	_ = AppendRunnerEvent(e.eventsPath(), RunnerEvent{
		Time:     e.now().UTC().Format(time.RFC3339),
		Actor:    "watchdog",
		Action:   action,
		RunnerID: runnerID,
		Mode:     mode,
		User:     user,
		Status:   status,
		Message:  msg,
	})
}

func (e *WatchdogEngine) sendNotification(v RunnerView, detail string) {
	title := fmt.Sprintf("aquarun: runner %s paused (screen locked)", v.ID)
	connectCmd := "aquarun connect"
	if v.Mode == RunnerModeOffscreen && strings.TrimSpace(v.User) != "" {
		cfgPath := ""
		if e.Manager != nil {
			cfgPath = e.Manager.ConfigPath
		}
		connectCmd = BuildConnectCommand(v.User, cfgPath)
	}
	msg := fmt.Sprintf("Aqua session for %s is locked (%s). Run '%s' to unlock and auto-resume.", runnerDash(v.User), firstLine(detail), connectCmd)
	if e.NotifyFn != nil {
		_ = e.NotifyFn(v, title, msg)
		return
	}
	if cmdText := strings.TrimSpace(e.NotifyCmd); cmdText != "" {
		cmd := exec.Command("/bin/sh", "-c", cmdText)
		cmd.Env = append(os.Environ(),
			"AQUARUN_NOTIFY_TITLE="+title,
			"AQUARUN_NOTIFY_MESSAGE="+msg,
			"AQUARUN_RUNNER_ID="+v.ID,
			"AQUARUN_USER="+v.User,
		)
		_ = cmd.Run()
		return
	}
	script := []string{
		"-e", "on run argv",
		"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
		"-e", "end run",
		"--", title, msg,
	}
	_ = exec.Command("/usr/bin/osascript", script...).Run()
}

func (e *WatchdogEngine) Step() error {
	now := e.now().UTC()
	nowStr := now.Format(time.RFC3339)
	if e.state.Runners == nil {
		e.state.Runners = map[string]WatchdogRunnerState{}
	}
	intervalSec := int(e.Interval.Seconds())
	if intervalSec <= 0 {
		intervalSec = DefaultWatchdogIntervalSec
	}
	e.state.PID = os.Getpid()
	e.state.UpdatedAt = nowStr
	e.state.IntervalSec = intervalSec
	e.state.KeepAwakeEnabled = e.KeepAwakeEnabled
	e.state.AquaWatchdogEnabled = e.AquaWatchdog
	e.state.NotifyCmd = strings.TrimSpace(e.NotifyCmd)

	scanFn := e.ScanRunnersFn
	if scanFn == nil && e.Manager != nil {
		scanFn = func() ([]RunnerView, []string, error) {
			return e.Manager.scanRunners(false)
		}
	}
	var views []RunnerView
	scanHealthy := true
	if scanFn != nil {
		scanned, scanWarnings, scanErr := scanFn()
		if scanErr != nil {
			scanHealthy = false
			e.saveState()
			return nil
		}
		if len(scanWarnings) > 0 {
			scanHealthy = false
		}
		views = scanned
	}

	ka := e.keepAwake()
	if e.KeepAwakeEnabled && (len(views) > 0 || (!scanHealthy && len(e.state.Runners) > 0)) {
		pid, err := ka.EnsureRunning()
		if err == nil && pid > 0 {
			e.state.KeepAwakeActive = true
			e.state.CaffeinatePID = pid
		} else {
			e.state.KeepAwakeActive = ka.Active()
			e.state.CaffeinatePID = ka.PID()
		}
	} else {
		_ = ka.Stop()
		e.state.KeepAwakeActive = false
		e.state.CaffeinatePID = 0
	}

	if !e.AquaWatchdog {
		e.saveState()
		return nil
	}

	probeFn := e.AquaProbeFn
	if probeFn == nil && e.Manager != nil {
		probeFn = func(mode, user string) (bool, string) {
			return e.Manager.aquaReadyForTarget(mode, user)
		}
	}
	stopFn := e.StopRunnerFn
	if stopFn == nil && e.Manager != nil {
		stopFn = func(id, mode, user string) (RunnerReceipt, error) {
			copyMgr := *e.Manager
			copyMgr.Actor = "watchdog"
			return copyMgr.stopRunnerOn(id, mode, user, 0, false, false)
		}
	}
	startFn := e.StartRunnerFn
	if startFn == nil && e.Manager != nil {
		startFn = func(id, mode, user string) (RunnerReceipt, error) {
			copyMgr := *e.Manager
			copyMgr.Actor = "watchdog"
			return copyMgr.startRunnerOn(id, mode, user, false)
		}
	}

	type probeRes struct {
		ready  bool
		detail string
	}
	probeCache := map[string]probeRes{}
	probe := func(mode, user string) (bool, string) {
		pk := mode + ":" + user
		if cached, ok := probeCache[pk]; ok {
			return cached.ready, cached.detail
		}
		if probeFn == nil {
			return true, ""
		}
		r, d := probeFn(mode, user)
		probeCache[pk] = probeRes{ready: r, detail: d}
		return r, d
	}

	activeKeys := map[string]bool{}
	for _, v := range views {
		key := WatchdogRunnerKey(v.Mode, v.User, v.ID)
		activeKeys[key] = true
		rs := e.state.Runners[key]
		rs.ID = v.ID
		rs.Mode = v.Mode
		rs.User = v.User

		if normalizeRunnerSessionTypeValue(v.SessionType) != RunnerSessionAqua {
			rs.State = v.State
			rs.PausedScreenLocked = false
			rs.PendingDrain = false
			rs.NotifiedLocked = false
			e.state.Runners[key] = rs
			continue
		}

		ready, detail := probe(v.Mode, v.User)
		if !ready {
			switch {
			case v.State == RunnerStateRunningBusy:
				rs.State = RunnerStateRunningBusy
				if !rs.PendingDrain {
					rs.PendingDrain = true
					rs.LastTransitionReason = "screen locked while job busy; draining before pause"
					rs.LastTransitionAt = nowStr
					e.state.LastTransitionReason = fmt.Sprintf("runner %s: %s", v.ID, rs.LastTransitionReason)
					e.state.LastTransitionAt = nowStr
				}
			case v.State == RunnerStateRunningIdle || (rs.PendingDrain && isRunningState(v.State)):
				if stopFn != nil {
					rec, stopErr := stopFn(v.ID, v.Mode, v.User)
					if errors.Is(stopErr, ErrRunnerBusy) || rec.Code == "runner_busy" {
						rs.State = RunnerStateRunningBusy
						rs.PendingDrain = true
						rs.LastTransitionReason = "screen locked while job busy; draining before pause"
						rs.LastTransitionAt = nowStr
					} else if stopErr == nil && rec.OK {
						rs.PausedScreenLocked = true
						rs.PendingDrain = false
						rs.State = RunnerStatePausedScreenLocked
						rs.LastTransitionReason = "paused due to locked Aqua session: " + firstLine(detail)
						rs.LastTransitionAt = nowStr
						e.state.LastTransitionReason = fmt.Sprintf("runner %s: %s", v.ID, rs.LastTransitionReason)
						e.state.LastTransitionAt = nowStr
						e.recordEvent("watchdog_pause", v.ID, v.Mode, v.User, RunnerStatePausedScreenLocked, rs.LastTransitionReason)
						if !rs.NotifiedLocked {
							e.sendNotification(v, detail)
							rs.NotifiedLocked = true
						}
					}
				}
			case rs.PausedScreenLocked:
				rs.State = RunnerStatePausedScreenLocked
			case rs.PendingDrain && !isRunningState(v.State):
				rs.PausedScreenLocked = true
				rs.PendingDrain = false
				rs.State = RunnerStatePausedScreenLocked
				rs.LastTransitionReason = "paused after active job finished while screen locked"
				rs.LastTransitionAt = nowStr
				e.state.LastTransitionReason = fmt.Sprintf("runner %s: %s", v.ID, rs.LastTransitionReason)
				e.state.LastTransitionAt = nowStr
				e.recordEvent("watchdog_pause", v.ID, v.Mode, v.User, RunnerStatePausedScreenLocked, rs.LastTransitionReason)
				if !rs.NotifiedLocked {
					e.sendNotification(v, detail)
					rs.NotifiedLocked = true
				}
			default:
				rs.State = v.State
			}
			e.state.Runners[key] = rs
			continue
		}

		if rs.PausedScreenLocked {
			if startFn != nil {
				rec, startErr := startFn(v.ID, v.Mode, v.User)
				if startErr == nil && rec.OK {
					rs.PausedScreenLocked = false
					rs.PendingDrain = false
					rs.NotifiedLocked = false
					rs.State = RunnerStateRunningIdle
					rs.LastTransitionReason = "resumed after Aqua session unlocked"
					rs.LastTransitionAt = nowStr
					e.state.LastTransitionReason = fmt.Sprintf("runner %s: %s", v.ID, rs.LastTransitionReason)
					e.state.LastTransitionAt = nowStr
					e.recordEvent("watchdog_resume", v.ID, v.Mode, v.User, RunnerStateRunningIdle, rs.LastTransitionReason)
				}
			}
		} else {
			if rs.PendingDrain || rs.NotifiedLocked {
				rs.PendingDrain = false
				rs.NotifiedLocked = false
				rs.LastTransitionReason = "Aqua session unlocked"
				rs.LastTransitionAt = nowStr
			}
			rs.State = v.State
		}
		e.state.Runners[key] = rs
	}

	if scanHealthy {
		for key := range e.state.Runners {
			if !activeKeys[key] {
				delete(e.state.Runners, key)
			}
		}
	}
	e.saveState()
	return nil
}

func (e *WatchdogEngine) Shutdown() {
	if e.KeepAwake != nil {
		_ = e.KeepAwake.Stop()
	}
	e.state.PID = 0
	e.state.KeepAwakeActive = false
	e.state.CaffeinatePID = 0
	e.state.UpdatedAt = e.now().UTC().Format(time.RFC3339)
	e.saveState()
}

func (e *WatchdogEngine) Run(ctx context.Context, once bool) error {
	e.LoadInitialState()
	defer e.Shutdown()
	_ = e.Step()
	if once {
		return nil
	}
	interval := e.Interval
	if interval <= 0 {
		interval = time.Duration(DefaultWatchdogIntervalSec) * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_ = e.Step()
		}
	}
}
