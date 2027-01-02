package aquarun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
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
	LogWriter        io.Writer
	Now              func() time.Time
	KeepAwake        KeepAwakeController
	RFBKeepalive     *RFBKeepaliveManager
	ScanRunnersFn    func() ([]RunnerView, []string, error)
	AquaProbeFn      func(mode, user string) (bool, string)
	StopRunnerFn     func(id, mode, user string) (RunnerReceipt, error)
	StartRunnerFn    func(id, mode, user string) (RunnerReceipt, error)
	NotifyFn         func(runner RunnerView, title, message string) error

	runCtx     context.Context
	state      WatchdogState
	probeCache *watchdogProbeCache
}

func (e *WatchdogEngine) logf(format string, args ...any) {
	w := e.LogWriter
	if w == nil {
		w = os.Stderr
	}
	ts := e.now().UTC().Format(time.RFC3339)
	_, _ = fmt.Fprintf(w, "[aquarun watchdog] %s %s\n", ts, fmt.Sprintf(format, args...))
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
	_ = osascriptRunFn(osascriptTimeout, script...)
}

func (e *WatchdogEngine) Step() error {
	now := e.now().UTC()
	nowStr := now.Format(time.RFC3339)
	if e.Manager != nil && strings.TrimSpace(e.Manager.ConfigPath) != "" && fileExists(e.Manager.ConfigPath) {
		e.Manager.Config = LoadConfig(e.Manager.ConfigPath)
	}
	var headlessUsers []string
	if e.AquaWatchdog {
		headlessUsers = e.offscreenKeepaliveUsers()
	}
	e.syncStateHeader(now, headlessUsers)

	if e.RFBKeepalive != nil && e.AquaWatchdog {
		rfbCtx := e.runCtx
		if rfbCtx == nil {
			rfbCtx = context.Background()
		}
		clearedRetry := false
		for u, hs := range e.state.HeadlessKeepalive {
			if hs.State == HeadlessStateAuthErr && !e.RFBKeepalive.IsAuthBlocked(u) {
				delete(e.state.HeadlessKeepalive, u)
				clearedRetry = true
			}
		}
		if clearedRetry {
			e.saveState()
		}
		prevActive := map[string]bool{}
		for u, st := range e.state.HeadlessKeepalive {
			prevActive[u] = st.Active
		}
		nextKeepalive := e.RFBKeepalive.EnsureUsers(rfbCtx, headlessUsers)
		e.state.HeadlessKeepalive = nextKeepalive
		for u, st := range nextKeepalive {
			if st.Active && !prevActive[u] {
				e.probeCache = nil
				break
			}
		}
	} else {
		e.state.HeadlessKeepalive = nil
	}

	var views []RunnerView
	var cachedProbes map[string]watchdogProbeResult
	scanHealthy := true
	if e.ScanRunnersFn != nil || e.Manager != nil {
		scanned, probeMap, scanWarnings, scanErr := e.scanForTick()
		if scanErr != nil {
			scanHealthy = false
			e.probeCache = nil
			e.logf("scan runners failed: %v", scanErr)
			e.saveState()
			return nil
		}
		if len(scanWarnings) > 0 {
			scanHealthy = false
			e.logf("scan warnings: %s", strings.Join(scanWarnings, "; "))
		}
		views = scanned
		cachedProbes = probeMap
	}

	ka := e.keepAwake()
	if e.KeepAwakeEnabled && (len(views) > 0 || (!scanHealthy && len(e.state.Runners) > 0)) {
		pid, err := ka.EnsureRunning()
		if err == nil && pid > 0 {
			e.state.KeepAwakeActive = true
			e.state.CaffeinatePID = pid
		} else {
			if err != nil {
				e.logf("keep-awake caffeinate failed: %v", err)
			}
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

	probeCache := map[string]watchdogProbeResult{}
	for k, v := range cachedProbes {
		probeCache[k] = v
	}
	probe := func(mode, user string) (bool, string) {
		pk := watchdogHostCacheKey(mode, user)
		if cached, ok := probeCache[pk]; ok {
			return cached.ready, cached.detail
		}
		if probeFn == nil {
			return true, ""
		}
		r, d := probeFn(mode, user)
		probeCache[pk] = watchdogProbeResult{ready: r, detail: d}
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
			rs.PendingAquaResume = false
			rs.ManualStopped = false
			rs.ExplicitManualStop = false
			rs.PendingDrain = false
			rs.NotifiedLocked = false
			e.state.Runners[key] = rs
			continue
		}

		if !v.ManualStopped && rs.ExplicitManualStop {
			rs.ExplicitManualStop = false
			rs.ManualStopped = false
			if !isRunningState(v.State) && v.State != RunnerStateDegraded {
				rs.PendingAquaResume = true
			}
		}

		ready, detail := probe(v.Mode, v.User)
		if !ready {
			switch {
			case v.State == RunnerStateRunningBusy:
				rs.State = RunnerStateRunningBusy
				rs.ManualStopped = false
				rs.ExplicitManualStop = false
				if !rs.PendingDrain {
					rs.PendingDrain = true
					rs.LastTransitionReason = "screen locked while job busy; draining before pause"
					rs.LastTransitionAt = nowStr
					e.state.LastTransitionReason = fmt.Sprintf("runner %s: %s", v.ID, rs.LastTransitionReason)
					e.state.LastTransitionAt = nowStr
					e.logf("runner %s (%s/%s): %s", v.ID, v.Mode, v.User, rs.LastTransitionReason)
				}
			case v.State == RunnerStateRunningIdle || (rs.PendingDrain && isRunningState(v.State)):
				rs.ManualStopped = false
				rs.ExplicitManualStop = false
				if stopFn != nil {
					rec, stopErr := stopFn(v.ID, v.Mode, v.User)
					if errors.Is(stopErr, ErrRunnerBusy) || rec.Code == "runner_busy" {
						rs.State = RunnerStateRunningBusy
						rs.PendingDrain = true
						rs.LastTransitionReason = "screen locked while job busy; draining before pause"
						rs.LastTransitionAt = nowStr
						e.logf("runner %s (%s/%s): %s", v.ID, v.Mode, v.User, rs.LastTransitionReason)
					} else if stopErr == nil && rec.OK {
						rs.PausedScreenLocked = true
						rs.PendingAquaResume = false
						rs.PendingDrain = false
						rs.State = RunnerStatePausedScreenLocked
						rs.LastTransitionReason = "paused due to locked Aqua session: " + firstLine(detail)
						rs.LastTransitionAt = nowStr
						e.state.LastTransitionReason = fmt.Sprintf("runner %s: %s", v.ID, rs.LastTransitionReason)
						e.state.LastTransitionAt = nowStr
						e.recordEvent("watchdog_pause", v.ID, v.Mode, v.User, RunnerStatePausedScreenLocked, rs.LastTransitionReason)
						e.logf("runner %s (%s/%s): %s", v.ID, v.Mode, v.User, rs.LastTransitionReason)
						if !rs.NotifiedLocked {
							e.sendNotification(v, detail)
							rs.NotifiedLocked = true
						}
					} else if stopErr != nil {
						e.logf("pause runner %s (%s/%s) failed: %v", v.ID, v.Mode, v.User, stopErr)
					}
				}
			case v.State == RunnerStateDegraded:
				rs.State = RunnerStateDegraded
				rs.PendingAquaResume = false
				rs.PausedScreenLocked = false
				rs.PendingDrain = false
			case v.ManualStopped:
				rs.ManualStopped = true
				rs.ExplicitManualStop = true
				rs.PendingAquaResume = false
				rs.PausedScreenLocked = false
				rs.PendingDrain = false
				rs.State = v.State
			case rs.PausedScreenLocked:
				rs.State = RunnerStatePausedScreenLocked
			case rs.PendingDrain && !isRunningState(v.State):
				rs.PausedScreenLocked = true
				rs.PendingAquaResume = false
				rs.PendingDrain = false
				rs.State = RunnerStatePausedScreenLocked
				rs.LastTransitionReason = "paused after active job finished while screen locked"
				rs.LastTransitionAt = nowStr
				e.state.LastTransitionReason = fmt.Sprintf("runner %s: %s", v.ID, rs.LastTransitionReason)
				e.state.LastTransitionAt = nowStr
				e.recordEvent("watchdog_pause", v.ID, v.Mode, v.User, RunnerStatePausedScreenLocked, rs.LastTransitionReason)
				e.logf("runner %s (%s/%s): %s", v.ID, v.Mode, v.User, rs.LastTransitionReason)
				if !rs.NotifiedLocked {
					e.sendNotification(v, detail)
					rs.NotifiedLocked = true
				}
			case v.State == RunnerStatePendingAqua && !rs.ManualStopped:
				rs.State = RunnerStatePendingAqua
				if !rs.PendingAquaResume {
					rs.PendingAquaResume = true
					rs.LastTransitionReason = "pending Aqua unlock before auto-start: " + firstLine(detail)
					rs.LastTransitionAt = nowStr
					e.state.LastTransitionReason = fmt.Sprintf("runner %s: %s", v.ID, rs.LastTransitionReason)
					e.state.LastTransitionAt = nowStr
					e.logf("runner %s (%s/%s): %s", v.ID, v.Mode, v.User, rs.LastTransitionReason)
				}
			default:
				rs.State = v.State
			}
			e.state.Runners[key] = rs
			continue
		}

		if isRunningState(v.State) {
			rs.ManualStopped = false
			rs.ExplicitManualStop = false
			rs.PausedScreenLocked = false
			rs.PendingAquaResume = false
			if rs.PendingDrain || rs.NotifiedLocked {
				rs.PendingDrain = false
				rs.NotifiedLocked = false
				rs.LastTransitionReason = "Aqua session unlocked"
				rs.LastTransitionAt = nowStr
				e.logf("runner %s (%s/%s): %s", v.ID, v.Mode, v.User, rs.LastTransitionReason)
			}
			rs.State = v.State
			e.state.Runners[key] = rs
			continue
		}

		if v.State == RunnerStateDegraded {
			rs.PausedScreenLocked = false
			rs.PendingAquaResume = false
			rs.PendingDrain = false
			rs.NotifiedLocked = false
			rs.State = RunnerStateDegraded
			e.state.Runners[key] = rs
			continue
		}

		if v.ManualStopped {
			rs.ManualStopped = true
			rs.ExplicitManualStop = true
			rs.PausedScreenLocked = false
			rs.PendingAquaResume = false
			rs.PendingDrain = false
			rs.NotifiedLocked = false
			rs.State = v.State
			e.state.Runners[key] = rs
			continue
		}

		if (rs.PausedScreenLocked || rs.PendingAquaResume || v.State == RunnerStatePendingAqua) && !rs.ManualStopped {
			if startFn != nil {
				rec, startErr := startFn(v.ID, v.Mode, v.User)
				if startErr == nil && rec.OK {
					rs.PausedScreenLocked = false
					rs.PendingAquaResume = false
					rs.ManualStopped = false
					rs.ExplicitManualStop = false
					rs.PendingDrain = false
					rs.NotifiedLocked = false
					rs.State = RunnerStateRunningIdle
					rs.LastTransitionReason = "resumed after Aqua session unlocked"
					rs.LastTransitionAt = nowStr
					e.state.LastTransitionReason = fmt.Sprintf("runner %s: %s", v.ID, rs.LastTransitionReason)
					e.state.LastTransitionAt = nowStr
					e.recordEvent("watchdog_resume", v.ID, v.Mode, v.User, RunnerStateRunningIdle, rs.LastTransitionReason)
					e.logf("runner %s (%s/%s): %s", v.ID, v.Mode, v.User, rs.LastTransitionReason)
				} else if startErr != nil {
					e.logf("resume runner %s (%s/%s) failed: %v", v.ID, v.Mode, v.User, startErr)
				}
			}
			e.state.Runners[key] = rs
			continue
		}

		if v.State == RunnerStateStopped {
			rs.ManualStopped = true
			rs.PausedScreenLocked = false
			rs.PendingAquaResume = false
		}
		if rs.PendingDrain || rs.NotifiedLocked {
			rs.PendingDrain = false
			rs.NotifiedLocked = false
			rs.LastTransitionReason = "Aqua session unlocked"
			rs.LastTransitionAt = nowStr
		}
		rs.State = v.State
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

func (e *WatchdogEngine) offscreenKeepaliveUsers() []string {
	seen := map[string]bool{}
	var users []string
	add := func(u string) {
		trimmed := strings.TrimSpace(u)
		if trimmed == "" || seen[trimmed] || !isValidOffscreenKeepaliveUser(trimmed) {
			return
		}
		seen[trimmed] = true
		users = append(users, trimmed)
	}
	if e.Manager != nil {
		add(e.Manager.offscreenUser())
		for _, u := range e.Manager.Config.AllOffscreenUsers() {
			add(u.User)
		}
		add(e.Manager.FlagUser)
		add(e.Manager.EnvUser)
	}
	for _, rs := range e.state.Runners {
		if rs.Mode == RunnerModeOffscreen {
			add(rs.User)
		}
	}
	return users
}

func (e *WatchdogEngine) Shutdown() {
	if e.RFBKeepalive != nil {
		e.RFBKeepalive.CloseAll()
	}
	if e.KeepAwake != nil {
		_ = e.KeepAwake.Stop()
	}
	e.state.PID = 0
	e.state.KeepAwakeActive = false
	e.state.CaffeinatePID = 0
	e.state.HeadlessUsers = nil
	e.state.HeadlessKeepalive = nil
	e.state.UpdatedAt = e.now().UTC().Format(time.RFC3339)
	e.saveState()
}

func (e *WatchdogEngine) syncStateHeader(now time.Time, headlessUsers []string) {
	intervalSec := int(e.Interval.Seconds())
	if intervalSec <= 0 {
		intervalSec = DefaultWatchdogIntervalSec
	}
	if e.state.Runners == nil {
		e.state.Runners = map[string]WatchdogRunnerState{}
	}
	e.state.PID = os.Getpid()
	e.state.BinaryVersion = Version
	e.state.UpdatedAt = now.UTC().Format(time.RFC3339)
	e.state.IntervalSec = intervalSec
	e.state.KeepAwakeEnabled = e.KeepAwakeEnabled
	e.state.AquaWatchdogEnabled = e.AquaWatchdog
	e.state.NotifyCmd = strings.TrimSpace(e.NotifyCmd)
	if e.AquaWatchdog {
		e.state.HeadlessUsers = headlessUsers
	} else {
		e.state.HeadlessUsers = nil
	}
}

func (e *WatchdogEngine) publishStartupState() {
	if e.Manager != nil && strings.TrimSpace(e.Manager.ConfigPath) != "" && fileExists(e.Manager.ConfigPath) {
		e.Manager.Config = LoadConfig(e.Manager.ConfigPath)
	}
	var headlessUsers []string
	if e.AquaWatchdog {
		headlessUsers = e.offscreenKeepaliveUsers()
	}
	e.syncStateHeader(e.now(), headlessUsers)
	e.saveState()
}

func (e *WatchdogEngine) Run(ctx context.Context, once bool) error {
	e.runCtx = ctx
	e.LoadInitialState()
	wakeCh := make(chan os.Signal, 1)
	softWakeCh := make(chan os.Signal, 1)
	if !once {
		signal.Notify(wakeCh, syscall.SIGUSR1)
		signal.Notify(softWakeCh, syscall.SIGUSR2)
		defer signal.Stop(wakeCh)
		defer signal.Stop(softWakeCh)
	}
	e.publishStartupState()
	e.logf("started pid=%d version=%s interval=%ds keep_awake=%t aqua_watchdog=%t", os.Getpid(), Version, int(e.Interval.Seconds()), e.KeepAwakeEnabled, e.AquaWatchdog)
	defer func() {
		e.logf("shutting down pid=%d", os.Getpid())
		e.Shutdown()
	}()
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
		case <-wakeCh:
			if e.RFBKeepalive != nil {
				e.RFBKeepalive.ResetBackoff()
			}
			e.probeCache = nil
			_ = e.Step()
		case <-softWakeCh:
			if e.RFBKeepalive != nil {
				e.RFBKeepalive.ResetTransientBackoff()
			}
			e.probeCache = nil
			_ = e.Step()
		case <-ticker.C:
			_ = e.Step()
		}
	}
}
