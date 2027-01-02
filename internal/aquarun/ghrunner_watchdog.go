package aquarun

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	WatchdogLabel              = "local.aquarun.watchdog"
	DefaultWatchdogIntervalSec = 30
)

func WatchdogPlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", WatchdogLabel+".plist")
}

func WatchdogStatePath(home string) string {
	return filepath.Join(home, ".local", "share", "aquarun", "watchdog-state.json")
}

func WatchdogLogPath(home string) string {
	return filepath.Join(home, ".local", "share", "aquarun", "watchdog.log")
}

func WatchdogRunnerKey(mode, user, id string) string {
	return strings.TrimSpace(mode) + ":" + strings.TrimSpace(user) + ":" + strings.TrimSpace(id)
}

type WatchdogRunnerState struct {
	ID                   string `json:"id"`
	Mode                 string `json:"mode,omitempty"`
	User                 string `json:"user,omitempty"`
	State                string `json:"state"`
	PausedScreenLocked   bool   `json:"paused_screen_locked,omitempty"`
	PendingAquaResume    bool   `json:"pending_aqua_resume,omitempty"`
	ManualStopped        bool   `json:"manual_stopped,omitempty"`
	ExplicitManualStop   bool   `json:"explicit_manual_stop,omitempty"`
	PendingDrain         bool   `json:"pending_drain,omitempty"`
	NotifiedLocked       bool   `json:"notified_locked,omitempty"`
	LastTransitionReason string `json:"last_transition_reason,omitempty"`
	LastTransitionAt     string `json:"last_transition_at,omitempty"`
}

type watchdogControlMode uint8

const (
	watchdogControlNone watchdogControlMode = iota
	watchdogControlDraining
	watchdogControlPausedLocked
	watchdogControlPendingAqua
	watchdogControlManualExplicit
	watchdogControlManualInferred
)

func (rs WatchdogRunnerState) controlMode() watchdogControlMode {
	switch {
	case rs.ExplicitManualStop:
		return watchdogControlManualExplicit
	case rs.ManualStopped:
		return watchdogControlManualInferred
	case rs.PendingDrain:
		return watchdogControlDraining
	case rs.PausedScreenLocked:
		return watchdogControlPausedLocked
	case rs.PendingAquaResume:
		return watchdogControlPendingAqua
	default:
		return watchdogControlNone
	}
}

func (rs *WatchdogRunnerState) setControlMode(mode watchdogControlMode) {
	rs.PausedScreenLocked = false
	rs.PendingAquaResume = false
	rs.ManualStopped = false
	rs.ExplicitManualStop = false
	rs.PendingDrain = false
	switch mode {
	case watchdogControlDraining:
		rs.PendingDrain = true
	case watchdogControlPausedLocked:
		rs.PausedScreenLocked = true
	case watchdogControlPendingAqua:
		rs.PendingAquaResume = true
	case watchdogControlManualExplicit:
		rs.ManualStopped = true
		rs.ExplicitManualStop = true
	case watchdogControlManualInferred:
		rs.ManualStopped = true
	}
}

type runnerStateSignals struct {
	dirExists     bool
	plistExists   bool
	hookFatal     bool
	printFailed   bool
	launchd       LaunchdStatus
	busy          bool
	sessionType   string
	aquaReady     bool
	manualStopped bool
	pausedLocked  bool
}

func classifyRunnerState(in runnerStateSignals) string {
	switch {
	case !in.dirExists:
		return RunnerStateDegraded
	case in.hookFatal && !in.busy:
		return RunnerStateDegraded
	case in.launchd.Running():
		if in.busy {
			return RunnerStateRunningBusy
		}
		return RunnerStateRunningIdle
	case !in.plistExists:
		return RunnerStateDegraded
	case in.printFailed:
		return RunnerStateDegraded
	case in.launchd.Loaded && in.launchd.HasLastExit && in.launchd.LastExitCode != 0:
		return RunnerStateDegraded
	case in.sessionType == RunnerSessionAqua && !in.aquaReady && in.manualStopped:
		return RunnerStateStopped
	case in.sessionType == RunnerSessionAqua && !in.aquaReady && in.pausedLocked:
		return RunnerStatePausedScreenLocked
	case in.sessionType == RunnerSessionAqua && !in.aquaReady:
		return RunnerStatePendingAqua
	default:
		return RunnerStateStopped
	}
}

type WatchdogState struct {
	PID                  int                                `json:"pid,omitempty"`
	BinaryVersion        string                             `json:"binary_version,omitempty"`
	UpdatedAt            string                             `json:"updated_at,omitempty"`
	IntervalSec          int                                `json:"interval_sec,omitempty"`
	KeepAwakeEnabled     bool                               `json:"keep_awake_enabled"`
	KeepAwakeActive      bool                               `json:"keep_awake_active"`
	CaffeinatePID        int                                `json:"caffeinate_pid,omitempty"`
	AquaWatchdogEnabled  bool                               `json:"aqua_watchdog_enabled"`
	NotifyCmd            string                             `json:"notify_cmd,omitempty"`
	LastTransitionReason string                             `json:"last_transition_reason,omitempty"`
	LastTransitionAt     string                             `json:"last_transition_at,omitempty"`
	HeadlessUsers        []string                           `json:"headless_users,omitempty"`
	HeadlessKeepalive    map[string]HeadlessKeepaliveStatus `json:"headless_keepalive,omitempty"`
	Runners              map[string]WatchdogRunnerState     `json:"runners,omitempty"`
}

type WatchdogStatus struct {
	Installed            bool                               `json:"installed"`
	Running              bool                               `json:"running"`
	PID                  int                                `json:"pid,omitempty"`
	BinaryVersion        string                             `json:"binary_version,omitempty"`
	Label                string                             `json:"label"`
	PlistPath            string                             `json:"plist_path,omitempty"`
	StatePath            string                             `json:"state_path,omitempty"`
	IntervalSec          int                                `json:"interval_sec,omitempty"`
	KeepAwakeEnabled     bool                               `json:"keep_awake_enabled"`
	KeepAwakeActive      bool                               `json:"keep_awake_active"`
	CaffeinatePID        int                                `json:"caffeinate_pid,omitempty"`
	AquaWatchdogEnabled  bool                               `json:"aqua_watchdog_enabled"`
	NotifyCmd            string                             `json:"notify_cmd,omitempty"`
	LastTransitionReason string                             `json:"last_transition_reason,omitempty"`
	LastTransitionAt     string                             `json:"last_transition_at,omitempty"`
	UpdatedAt            string                             `json:"updated_at,omitempty"`
	HeadlessUsers        []string                           `json:"headless_users,omitempty"`
	HeadlessKeepalive    map[string]HeadlessKeepaliveStatus `json:"headless_keepalive,omitempty"`
	Runners              map[string]WatchdogRunnerState     `json:"runners,omitempty"`
}

type WatchdogOptions struct {
	IntervalSec       int
	KeepAwake         *bool
	AquaWatchdog      *bool
	NotifyCmd         string
	NotifyCmdExplicit bool
	DryRun            bool
}

type WatchdogPlistSpec struct {
	BinaryPath   string
	HomeDir      string
	ConfigPath   string
	User         string
	SSHKey       string
	IntervalSec  int
	KeepAwake    bool
	AquaWatchdog bool
	NotifyCmd    string
	LogPath      string
}

func BuildCaffeinateArgs(watchPID int) []string {
	if watchPID > 0 {
		return []string{"-i", "-w", strconv.Itoa(watchPID)}
	}
	return []string{"-i"}
}

func BuildWatchdogLaunchAgentPlist(spec WatchdogPlistSpec) []byte {
	bin := strings.TrimSpace(spec.BinaryPath)
	if bin == "" {
		bin = "aquarun"
	}
	interval := spec.IntervalSec
	if interval <= 0 {
		interval = DefaultWatchdogIntervalSec
	}
	logPath := strings.TrimSpace(spec.LogPath)
	if logPath == "" && strings.TrimSpace(spec.HomeDir) != "" {
		logPath = WatchdogLogPath(spec.HomeDir)
	}
	args := []string{bin, "runner", "watchdog", "run", "--interval", strconv.Itoa(interval)}
	if strings.TrimSpace(spec.ConfigPath) != "" {
		args = append(args, "--config", spec.ConfigPath)
	}
	if strings.TrimSpace(spec.User) != "" {
		args = append(args, "--user", spec.User)
	}
	if strings.TrimSpace(spec.SSHKey) != "" {
		args = append(args, "--ssh-key", spec.SSHKey)
	}
	if spec.KeepAwake {
		args = append(args, "--keep-awake")
	} else {
		args = append(args, "--no-keep-awake")
	}
	if spec.AquaWatchdog {
		args = append(args, "--aqua-watchdog")
	} else {
		args = append(args, "--no-aqua-watchdog")
	}
	if strings.TrimSpace(spec.NotifyCmd) != "" {
		args = append(args, "--notify-cmd", spec.NotifyCmd)
	}

	pathEnv := BuildExecPath(spec.HomeDir, nil)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n")
	b.WriteString("<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key>\n  <string>%s</string>\n", escapeXML(WatchdogLabel))
	b.WriteString("  <key>LimitLoadToSessionType</key>\n  <string>Aqua</string>\n")
	b.WriteString("  <key>ProcessType</key>\n  <string>Background</string>\n")
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, arg := range args {
		fmt.Fprintf(&b, "    <string>%s</string>\n", escapeXML(sanitizePlistValue(arg)))
	}
	b.WriteString("  </array>\n")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n  <dict>\n    <key>SuccessfulExit</key>\n    <false/>\n  </dict>\n")
	b.WriteString("  <key>ThrottleInterval</key>\n  <integer>10</integer>\n")
	b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
	if strings.TrimSpace(spec.HomeDir) != "" {
		fmt.Fprintf(&b, "    <key>HOME</key>\n    <string>%s</string>\n", escapeXML(sanitizePlistValue(spec.HomeDir)))
	}
	b.WriteString("    <key>LANG</key>\n    <string>en_US.UTF-8</string>\n")
	b.WriteString("    <key>LC_ALL</key>\n    <string>en_US.UTF-8</string>\n")
	fmt.Fprintf(&b, "    <key>PATH</key>\n    <string>%s</string>\n", escapeXML(sanitizePlistValue(pathEnv)))
	b.WriteString("  </dict>\n")
	fmt.Fprintf(&b, "  <key>StandardOutPath</key>\n  <string>%s</string>\n", escapeXML(sanitizePlistValue(logPath)))
	fmt.Fprintf(&b, "  <key>StandardErrorPath</key>\n  <string>%s</string>\n", escapeXML(sanitizePlistValue(logPath)))
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

func ReadWatchdogState(path string) (WatchdogState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return WatchdogState{}, nil
		}
		return WatchdogState{}, err
	}
	var st WatchdogState
	if err := json.Unmarshal(raw, &st); err != nil {
		return WatchdogState{}, err
	}
	return st, nil
}

func WriteWatchdogState(path string, st WatchdogState) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("watchdog state path must not be empty")
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

type KeepAwakeController interface {
	EnsureRunning() (int, error)
	Stop() error
	Active() bool
	PID() int
}

type OSKeepAwakeController struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	done    chan struct{}
	pid     int
	binPath string
}

func NewOSKeepAwakeController() *OSKeepAwakeController {
	return &OSKeepAwakeController{binPath: "/usr/bin/caffeinate"}
}

func (c *OSKeepAwakeController) EnsureRunning() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd != nil && c.done != nil {
		select {
		case <-c.done:
			c.cmd = nil
			c.done = nil
			c.pid = 0
		default:
			return c.pid, nil
		}
	}
	bin := c.binPath
	if bin == "" {
		bin = "/usr/bin/caffeinate"
	}
	cmd := exec.Command(bin, BuildCaffeinateArgs(os.Getpid())...)
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start caffeinate: %w", err)
	}
	done := make(chan struct{})
	pid := cmd.Process.Pid
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	c.cmd = cmd
	c.done = done
	c.pid = pid
	return pid, nil
}

func (c *OSKeepAwakeController) Stop() error {
	c.mu.Lock()
	cmd := c.cmd
	done := c.done
	c.cmd = nil
	c.done = nil
	c.pid = 0
	c.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if done != nil {
		select {
		case <-done:
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	_ = cmd.Process.Kill()
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

func (c *OSKeepAwakeController) Active() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd == nil || c.done == nil {
		return false
	}
	select {
	case <-c.done:
		c.cmd = nil
		c.done = nil
		c.pid = 0
		return false
	default:
		return c.pid > 0
	}
}

func (c *OSKeepAwakeController) PID() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd == nil || c.done == nil {
		return 0
	}
	select {
	case <-c.done:
		return 0
	default:
		return c.pid
	}
}

func (m *RunnerManager) watchdogHost() (RunnerHost, bool) {
	if m.WatchdogHost != nil {
		return m.WatchdogHost, true
	}
	if m.HostFactory != nil || m.HostFactoryForUser != nil {
		host, err := m.hostForTarget(RunnerModeHost, "")
		if err == nil {
			return host, true
		}
		return nil, false
	}
	return NewLocalRunnerHost(), true
}

func (m *RunnerManager) watchdogStatePath(home string) string {
	if strings.TrimSpace(m.WatchdogStatePath) != "" {
		return m.WatchdogStatePath
	}
	if strings.TrimSpace(home) != "" {
		return WatchdogStatePath(home)
	}
	if localHome, err := os.UserHomeDir(); err == nil && localHome != "" {
		return WatchdogStatePath(localHome)
	}
	return filepath.Join(os.TempDir(), "aquarun-watchdog-state.json")
}

func readWatchdogStateFromHost(host RunnerHost, statePath string) WatchdogState {
	if host != nil {
		raw, err := host.ReadFile(statePath)
		if err != nil {
			return WatchdogState{}
		}
		var st WatchdogState
		if json.Unmarshal(raw, &st) == nil {
			return st
		}
		return WatchdogState{}
	}
	st, _ := ReadWatchdogState(statePath)
	return st
}

func (m *RunnerManager) InspectWatchdogStatus() *WatchdogStatus {
	host, ok := m.watchdogHost()
	if !ok || host == nil {
		return nil
	}
	home, err := host.HomeDir()
	if err != nil {
		return nil
	}
	plistPath := WatchdogPlistPath(home)
	statePath := m.watchdogStatePath(home)
	plistExists, _, _ := host.PathExists(plistPath)
	st := readWatchdogStateFromHost(host, statePath)
	var ldStatus LaunchdStatus
	if plistExists || st.PID > 0 {
		ldStatus, _ = host.LaunchctlPrint(WatchdogLabel)
	}

	status := &WatchdogStatus{
		Installed:            plistExists,
		Running:              ldStatus.Running(),
		PID:                  ldStatus.PID,
		BinaryVersion:        st.BinaryVersion,
		Label:                WatchdogLabel,
		PlistPath:            plistPath,
		StatePath:            statePath,
		IntervalSec:          st.IntervalSec,
		KeepAwakeEnabled:     st.KeepAwakeEnabled,
		KeepAwakeActive:      st.KeepAwakeActive,
		CaffeinatePID:        st.CaffeinatePID,
		AquaWatchdogEnabled:  st.AquaWatchdogEnabled,
		NotifyCmd:            st.NotifyCmd,
		LastTransitionReason: st.LastTransitionReason,
		LastTransitionAt:     st.LastTransitionAt,
		UpdatedAt:            st.UpdatedAt,
		HeadlessUsers:        st.HeadlessUsers,
		HeadlessKeepalive:    st.HeadlessKeepalive,
		Runners:              st.Runners,
	}
	launchdVerified := ldStatus.Running() && ldStatus.PID > 0 && st.PID == ldStatus.PID
	if !status.Running && st.PID > 0 && m.WatchdogHost == nil && m.HostFactory == nil && m.HostFactoryForUser == nil {
		if defaultProcessAlive(st.PID) {
			status.Running = true
			status.PID = st.PID
		}
	}
	if !launchdVerified {
		status.BinaryVersion = ""
		status.HeadlessUsers = nil
	}
	if !status.Running || status.PID <= 0 || st.PID != status.PID {
		status.BinaryVersion = ""
		status.HeadlessUsers = nil
		status.HeadlessKeepalive = nil
	}
	if !status.Running {
		status.KeepAwakeActive = false
		status.CaffeinatePID = 0
	} else if status.KeepAwakeActive && status.CaffeinatePID > 0 && m.WatchdogHost == nil && m.HostFactory == nil && m.HostFactoryForUser == nil {
		if !defaultProcessAlive(status.CaffeinatePID) {
			status.KeepAwakeActive = false
			status.CaffeinatePID = 0
		}
	}
	return status
}

func lookupWatchdogRunnerState(ws *WatchdogStatus, mode, user, id string) (WatchdogRunnerState, bool) {
	if ws == nil || len(ws.Runners) == 0 {
		return WatchdogRunnerState{}, false
	}
	key := WatchdogRunnerKey(mode, user, id)
	if rs, ok := ws.Runners[key]; ok {
		return rs, true
	}
	trimmedMode := strings.TrimSpace(mode)
	trimmedUser := strings.TrimSpace(user)
	for _, rs := range ws.Runners {
		if rs.ID != id {
			continue
		}
		if trimmedMode != "" && rs.Mode != trimmedMode {
			continue
		}
		if trimmedUser != "" && strings.TrimSpace(rs.User) != "" && strings.TrimSpace(rs.User) != trimmedUser {
			continue
		}
		return rs, true
	}
	return WatchdogRunnerState{}, false
}
