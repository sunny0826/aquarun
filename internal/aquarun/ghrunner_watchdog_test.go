package aquarun

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fakeKeepAwake struct {
	running    bool
	pid        int
	startCalls int
	stopCalls  int
}

func (f *fakeKeepAwake) EnsureRunning() (int, error) {
	f.startCalls++
	if !f.running {
		f.running = true
		f.pid = 7777
	}
	return f.pid, nil
}

func (f *fakeKeepAwake) Stop() error {
	f.stopCalls++
	f.running = false
	f.pid = 0
	return nil
}

func (f *fakeKeepAwake) Active() bool { return f.running }
func (f *fakeKeepAwake) PID() int     { return f.pid }

func TestContractWatchdogSleepAndScreenLock(t *testing.T) {
	args := BuildCaffeinateArgs(4321)
	if !slices.Equal(args, []string{"-i", "-w", "4321"}) {
		t.Fatalf("unexpected caffeinate args: %v", args)
	}
	if slices.Contains(args, "-d") || slices.Contains(BuildCaffeinateArgs(0), "-d") {
		t.Fatal("caffeinate must never pass -d during idle sleep prevention")
	}

	plistRaw := BuildWatchdogLaunchAgentPlist(WatchdogPlistSpec{
		BinaryPath:   "/usr/local/bin/aquarun",
		HomeDir:      "/Users/xd",
		ConfigPath:   "/Users/xd/.config/aquarun/config.json",
		IntervalSec:  30,
		KeepAwake:    true,
		AquaWatchdog: true,
	})
	parsed, err := parsePlistXML(plistRaw)
	if err != nil {
		t.Fatalf("parse watchdog plist: %v", err)
	}
	dict := parsed.(map[string]any)
	if dict["Label"] != WatchdogLabel || dict["LimitLoadToSessionType"] != RunnerSessionAqua {
		t.Fatalf("unexpected watchdog plist domain/label: %+v", dict)
	}
	if runtime.GOOS == "darwin" {
		p := filepath.Join(t.TempDir(), "watchdog.plist")
		if err := os.WriteFile(p, plistRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("/usr/bin/plutil", "-lint", p).CombinedOutput(); err != nil {
			t.Fatalf("plutil -lint watchdog plist failed: %v (%s)", err, string(out))
		}
	}

	statePath := filepath.Join(t.TempDir(), "watchdog-state.json")
	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	ka := &fakeKeepAwake{}

	aquaUnlocked := true
	aquaState := RunnerStateRunningIdle
	bgState := RunnerStateRunningIdle
	stopCalls := map[string]int{}
	startCalls := map[string]int{}
	var notifications []string
	nowTime := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	engine := &WatchdogEngine{
		Interval:         30 * time.Second,
		KeepAwakeEnabled: true,
		AquaWatchdog:     true,
		StatePath:        statePath,
		EventsPath:       eventsPath,
		Now:              func() time.Time { return nowTime },
		KeepAwake:        ka,
		ScanRunnersFn: func() ([]RunnerView, []string, error) {
			return []RunnerView{
				{ID: "gui-slot", Mode: RunnerModeOffscreen, User: "e2e", SessionType: RunnerSessionAqua, State: aquaState},
				{ID: "bg-slot", Mode: RunnerModeOffscreen, User: "e2e", SessionType: RunnerSessionBackground, State: bgState},
			}, nil, nil
		},
		AquaProbeFn: func(mode, user string) (bool, string) {
			if aquaUnlocked {
				return true, "unlocked"
			}
			return false, "user e2e GUI session is locked"
		},
		StopRunnerFn: func(id, mode, user string) (RunnerReceipt, error) {
			stopCalls[id]++
			if id == "gui-slot" {
				aquaState = RunnerStateStopped
			}
			return RunnerReceipt{OK: true, Status: RunnerStateStopped}, nil
		},
		StartRunnerFn: func(id, mode, user string) (RunnerReceipt, error) {
			startCalls[id]++
			if id == "gui-slot" {
				aquaState = RunnerStateRunningIdle
			}
			return RunnerReceipt{OK: true, Status: RunnerStateRunningIdle}, nil
		},
		NotifyFn: func(v RunnerView, title, msg string) error {
			notifications = append(notifications, v.ID+": "+msg)
			return nil
		},
	}

	if err := engine.Step(); err != nil {
		t.Fatalf("step 1 (unlocked): %v", err)
	}
	if !ka.Active() || !engine.State().KeepAwakeActive || stopCalls["gui-slot"] != 0 {
		t.Fatalf("unlocked step unexpected state: ka=%+v state=%+v stops=%v", ka, engine.State(), stopCalls)
	}

	aquaUnlocked = false
	nowTime = nowTime.Add(30 * time.Second)
	if err := engine.Step(); err != nil {
		t.Fatalf("step 2 (locked idle): %v", err)
	}
	if stopCalls["gui-slot"] != 1 || stopCalls["bg-slot"] != 0 {
		t.Fatalf("expected gui-slot stopped once and bg-slot immune, got %v", stopCalls)
	}
	if len(notifications) != 1 || !strings.Contains(notifications[0], "aquarun connect") {
		t.Fatalf("expected 1 unlock notification with connect hint, got %v", notifications)
	}
	guiKey := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "gui-slot")
	if rs := engine.State().Runners[guiKey]; !rs.PausedScreenLocked || rs.State != RunnerStatePausedScreenLocked {
		t.Fatalf("expected paused_screen_locked state, got %+v", rs)
	}

	for i := 0; i < 3; i++ {
		nowTime = nowTime.Add(30 * time.Second)
		_ = engine.Step()
	}
	if stopCalls["gui-slot"] != 1 || len(notifications) != 1 {
		t.Fatalf("repeated locked ticks must dedupe stop & notification: stops=%v notifs=%v", stopCalls, notifications)
	}

	aquaUnlocked = true
	nowTime = nowTime.Add(30 * time.Second)
	if err := engine.Step(); err != nil {
		t.Fatalf("step 3 (unlocked resume): %v", err)
	}
	if startCalls["gui-slot"] != 1 || aquaState != RunnerStateRunningIdle {
		t.Fatalf("expected auto-resume on unlock: starts=%v state=%s", startCalls, aquaState)
	}
	if rs := engine.State().Runners[guiKey]; rs.PausedScreenLocked || rs.NotifiedLocked {
		t.Fatalf("expected paused & notify flags cleared on unlock, got %+v", rs)
	}

	aquaUnlocked = false
	aquaState = RunnerStateRunningBusy
	nowTime = nowTime.Add(30 * time.Second)
	if err := engine.Step(); err != nil {
		t.Fatalf("step 4 (locked while busy): %v", err)
	}
	if stopCalls["gui-slot"] != 1 || len(notifications) != 1 {
		t.Fatalf("busy job must NOT be interrupted on lock: stops=%v notifs=%v", stopCalls, notifications)
	}
	if !engine.State().Runners[guiKey].PendingDrain {
		t.Fatalf("expected PendingDrain=true while busy, got %+v", engine.State().Runners[guiKey])
	}

	aquaState = RunnerStateRunningIdle
	nowTime = nowTime.Add(30 * time.Second)
	if err := engine.Step(); err != nil {
		t.Fatalf("step 5 (job finished while locked): %v", err)
	}
	if stopCalls["gui-slot"] != 2 || len(notifications) != 2 {
		t.Fatalf("expected stop + 2nd notification after busy job finished: stops=%v notifs=%v", stopCalls, notifications)
	}
	if stopCalls["bg-slot"] != 0 {
		t.Fatalf("background runner must stay completely immune: %v", stopCalls)
	}

	engine.Shutdown()
	if ka.Active() || engine.State().KeepAwakeActive || engine.State().CaffeinatePID != 0 {
		t.Fatalf("shutdown must release caffeinate cleanly: ka=%+v state=%+v", ka, engine.State())
	}
	stDisk, err := ReadWatchdogState(statePath)
	if err != nil || stDisk.KeepAwakeActive || stDisk.PID != 0 {
		t.Fatalf("persisted state after shutdown must show inactive keep_awake: %+v err=%v", stDisk, err)
	}
	stateInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat persisted watchdog state: %v", err)
	}
	if perm := stateInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("watchdog state perm=%#o want 0600", perm)
	}
}

func TestOSKeepAwakeControllerCleansUpChild(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS caffeinate test")
	}
	ctrl := NewOSKeepAwakeController()
	pid, err := ctrl.EnsureRunning()
	if err != nil || pid <= 0 || !ctrl.Active() {
		t.Fatalf("EnsureRunning failed: pid=%d active=%t err=%v", pid, ctrl.Active(), err)
	}
	pid2, err := ctrl.EnsureRunning()
	if err != nil || pid2 != pid {
		t.Fatalf("second EnsureRunning should reuse pid %d, got %d err=%v", pid, pid2, err)
	}
	if err := ctrl.Stop(); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if ctrl.Active() || ctrl.PID() != 0 {
		t.Fatalf("expected inactive after Stop, active=%t pid=%d", ctrl.Active(), ctrl.PID())
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Fatalf("caffeinate pid %d still alive after Stop (err=%v)", pid, err)
	}
}

func TestWatchdogObservabilityInStatusPlanDoctorAndUI(t *testing.T) {
	offHome := "/Users/e2e"
	hostHome := "/Users/xd"
	offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
	offHost.aquaReady = false
	offHost.aquaDetail = "user e2e GUI session is locked"
	localHost := newFakeHost(RunnerModeHost, "xd", 501, hostHome)

	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{
		RunnerModeOffscreen: offHost,
		RunnerModeHost:      localHost,
	}, nil)
	mgr.FlagMode = RunnerModeOffscreen
	mgr.FlagUser = "e2e"
	mgr.WatchdogHost = localHost
	mgr.AquarunBin = "/usr/local/bin/aquarun"

	dir := RunnerInstallDir(offHome, "gui-slot")
	seedFakeRunner(t, offHost, offHome, RunnerRecord{
		ID:          "gui-slot",
		Dir:         dir,
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
		QoS:         RunnerQoSUtility,
		Label:       RunnerLabelForID("gui-slot"),
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		dotRunner:   opsDotRunner("1", "gui-slot", "https://github.com/acme/demo"),
	})

	keepTrue := true
	wdTrue := true
	startRec, err := mgr.WatchdogStart(WatchdogOptions{KeepAwake: &keepTrue, AquaWatchdog: &wdTrue})
	if err != nil || !startRec.OK {
		t.Fatalf("WatchdogStart failed: err=%v rec=%+v", err, startRec)
	}
	if !localHost.hasFile(WatchdogPlistPath(hostHome)) {
		t.Fatal("watchdog plist not written to primary user LaunchAgents")
	}

	statePath := WatchdogStatePath(hostHome)
	wdPID := localHost.launchd[WatchdogLabel].PID
	if wdPID <= 0 {
		t.Fatalf("expected WatchdogStart to bootstrap live watchdog pid, got %+v", localHost.launchd[WatchdogLabel])
	}
	stateBytes, _ := json.Marshal(WatchdogState{
		PID:                  wdPID,
		IntervalSec:          30,
		KeepAwakeEnabled:     true,
		KeepAwakeActive:      true,
		CaffeinatePID:        8888,
		AquaWatchdogEnabled:  true,
		LastTransitionReason: "runner gui-slot: paused due to locked Aqua session",
		LastTransitionAt:     "2026-12-30T10:00:30Z",
		Runners: map[string]WatchdogRunnerState{
			WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "gui-slot"): {
				ID:                   "gui-slot",
				Mode:                 RunnerModeOffscreen,
				User:                 "e2e",
				State:                RunnerStatePausedScreenLocked,
				PausedScreenLocked:   true,
				NotifiedLocked:       true,
				LastTransitionReason: "paused due to locked Aqua session",
				LastTransitionAt:     "2026-12-30T10:00:30Z",
			},
		},
	})
	localHost.files[statePath] = stateBytes

	stRec, err := mgr.Status("gui-slot")
	if err != nil || !stRec.OK || stRec.Runner == nil {
		t.Fatalf("status failed: err=%v rec=%+v", err, stRec)
	}
	if stRec.Runner.State != RunnerStatePausedScreenLocked || stRec.KeepAwakeActive == nil || !*stRec.KeepAwakeActive {
		t.Fatalf("status must report paused_screen_locked and keep_awake_active: %+v / %+v", stRec, stRec.Runner)
	}
	if !strings.Contains(stRec.LastTransitionReason, "paused") {
		t.Fatalf("status missing last_transition_reason: %+v", stRec)
	}

	planRec, err := mgr.Plan(PlanOptions{})
	if err != nil || !planRec.OK {
		t.Fatalf("plan failed: err=%v rec=%+v", err, planRec)
	}
	if planRec.KeepAwakeActive == nil || !*planRec.KeepAwakeActive || planRec.Watchdog == nil || !planRec.Watchdog.Running {
		t.Fatalf("plan missing watchdog & keep_awake_active: %+v", planRec)
	}

	docReport, err := mgr.Doctor()
	if err != nil {
		t.Fatalf("doctor failed: %v", err)
	}
	wdCheck := findDoctorCheck(docReport.Checks, "Aqua watchdog")
	if wdCheck == nil || wdCheck.Status != "WARN" || !strings.Contains(wdCheck.Detail, "running=true") || !strings.Contains(wdCheck.Detail, "keep_awake_active=true") || !strings.Contains(wdCheck.Detail, "paused_screen_locked=1") {
		t.Fatalf("doctor must report Aqua watchdog WARN with paused_screen_locked=1, got %+v", wdCheck)
	}

	srv := startTestUIServer(t, mgr, RunnerUIOptions{})
	resp, rawBody := uiRequest(t, srv, http.MethodGet, "/api/overview", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, rawBody, http.StatusOK)
	var ov runnerUIOverview
	if err := json.Unmarshal(rawBody, &ov); err != nil {
		t.Fatalf("decode ui overview: %v", err)
	}
	if ov.Summary.PausedScreenLocked != 1 || ov.Watchdog == nil || !ov.Watchdog.KeepAwakeActive {
		t.Fatalf("ui overview missing paused_screen_locked or watchdog keep_awake_active: %+v", ov)
	}

	stopRec, err := mgr.WatchdogStop(false)
	if err != nil || !stopRec.OK || stopRec.KeepAwakeActive == nil || *stopRec.KeepAwakeActive {
		t.Fatalf("WatchdogStop failed: err=%v rec=%+v", err, stopRec)
	}
	if localHost.hasFile(WatchdogPlistPath(hostHome)) {
		t.Fatal("WatchdogStop must remove watchdog plist")
	}
}

func TestWatchdogPreservesPausedStateAcrossTransientScanFailure(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "watchdog-state.json")
	eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
	ka := &fakeKeepAwake{}

	aquaUnlocked := false
	sshDrop := false
	aquaState := RunnerStateRunningIdle
	stops := 0
	starts := 0

	engine := &WatchdogEngine{
		Interval:         30 * time.Second,
		KeepAwakeEnabled: true,
		AquaWatchdog:     true,
		StatePath:        statePath,
		EventsPath:       eventsPath,
		KeepAwake:        ka,
		ScanRunnersFn: func() ([]RunnerView, []string, error) {
			if sshDrop {
				return nil, []string{"offscreen mode unavailable: ssh timeout"}, nil
			}
			return []RunnerView{
				{ID: "gui-slot", Mode: RunnerModeOffscreen, User: "e2e", SessionType: RunnerSessionAqua, State: aquaState},
			}, nil, nil
		},
		AquaProbeFn: func(mode, user string) (bool, string) {
			if aquaUnlocked {
				return true, "unlocked"
			}
			return false, "locked"
		},
		StopRunnerFn: func(id, mode, user string) (RunnerReceipt, error) {
			stops++
			aquaState = RunnerStateStopped
			return RunnerReceipt{OK: true, Status: RunnerStateStopped}, nil
		},
		StartRunnerFn: func(id, mode, user string) (RunnerReceipt, error) {
			starts++
			aquaState = RunnerStateRunningIdle
			return RunnerReceipt{OK: true, Status: RunnerStateRunningIdle}, nil
		},
		NotifyFn: func(RunnerView, string, string) error { return nil },
	}

	_ = engine.Step()
	if stops != 1 {
		t.Fatalf("expected 1 pause stop, got %d", stops)
	}

	sshDrop = true
	_ = engine.Step()
	key := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "gui-slot")
	if !engine.State().Runners[key].PausedScreenLocked || !ka.Active() {
		t.Fatalf("transient ssh warning must preserve paused state and keep_awake: state=%+v ka=%+v", engine.State(), ka)
	}

	sshDrop = false
	aquaUnlocked = true
	_ = engine.Step()
	if starts != 1 || aquaState != RunnerStateRunningIdle {
		t.Fatalf("runner must still auto-resume after transient ssh recovery: starts=%d state=%s", starts, aquaState)
	}
}

func TestPlanRunnerAddCommandPreservesV04Flags(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	localHost := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{
		RunnerModeOffscreen: host,
		RunnerModeHost:      localHost,
	}, nil)
	mgr.FlagMode = RunnerModeOffscreen
	mgr.FlagUser = "e2e"
	mgr.WatchdogHost = localHost

	keepTrue := true
	wdTrue := true
	rec, err := mgr.Plan(PlanOptions{
		URL:           "https://github.com/acme/demo",
		QoS:           RunnerQoSUtility,
		MinFreeDiskGB: 45,
		KeepAwake:     &keepTrue,
		AquaWatchdog:  &wdTrue,
		NotifyCmd:     "echo locked",
	})
	if err != nil || !rec.OK {
		t.Fatalf("plan failed: err=%v rec=%+v", err, rec)
	}
	var addCmd string
	for _, a := range rec.NextActions {
		if a.ID == "runner_add" {
			addCmd = a.Command
		}
	}
	for _, want := range []string{"--qos utility", "--min-free-disk-gb 45", "--keep-awake", "--aqua-watchdog", "--notify-cmd"} {
		if !strings.Contains(addCmd, want) {
			t.Fatalf("plan runner_add command missing %q: %s", want, addCmd)
		}
	}
}

func TestWatchdogPartialHostRefreshPreservesOffscreenState(t *testing.T) {
	offHome := t.TempDir()
	hostHome := t.TempDir()
	offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
	offHost.aquaReady = false
	offHost.aquaDetail = "locked"
	localHost := newFakeHost(RunnerModeHost, "owner", 501, hostHome)

	seedFakeRunner(t, offHost, offHome, RunnerRecord{
		ID:          "gui-slot",
		Dir:         RunnerInstallDir(offHome, "gui-slot"),
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
		NoJobHooks:  true,
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 33, State: "running"},
	})

	offFail := false
	offFactoryCalls := 0
	hostFactoryCalls := 0
	mgr := &RunnerManager{
		ConfigPath:        filepath.Join(t.TempDir(), "missing-config.json"),
		Config:            DefaultConfig(),
		FlagUser:          "e2e",
		EventsPath:        filepath.Join(t.TempDir(), "events.jsonl"),
		WatchdogHost:      localHost,
		WatchdogStatePath: WatchdogStatePath(hostHome),
		Sleep:             func(time.Duration) {},
		HostFactory: func(mode string) (RunnerHost, error) {
			if mode == RunnerModeOffscreen {
				offFactoryCalls++
				if offFail {
					return nil, errors.New("ssh connect refused")
				}
				return offHost, nil
			}
			hostFactoryCalls++
			return localHost, nil
		},
	}

	entries, _, err := mgr.collectHosts()
	if err != nil || len(entries) != 2 {
		t.Fatalf("partial refresh test requires both host and offscreen targets, got entries=%d err=%v", len(entries), err)
	}

	ka := &fakeKeepAwake{}
	engine := &WatchdogEngine{
		Manager:          mgr,
		Interval:         30 * time.Second,
		KeepAwakeEnabled: true,
		AquaWatchdog:     true,
		StatePath:        mgr.WatchdogStatePath,
		EventsPath:       mgr.EventsPath,
		KeepAwake:        ka,
		NotifyFn:         func(RunnerView, string, string) error { return nil },
	}

	if err := engine.Step(); err != nil {
		t.Fatalf("tick 1 failed: %v", err)
	}
	key := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "gui-slot")
	if !engine.State().Runners[key].PausedScreenLocked || !ka.Active() {
		t.Fatalf("expected paused runner and active keep-awake after tick 1: state=%+v ka=%+v", engine.State(), ka)
	}

	for tick := 2; tick <= watchdogDescriptorRefreshInterval; tick++ {
		if err := engine.Step(); err != nil {
			t.Fatalf("tick %d failed: %v", tick, err)
		}
	}

	offFail = true
	offFactoryCalls = 0
	hostFactoryCalls = 0
	if err := engine.Step(); err != nil {
		t.Fatalf("refresh tick 11 failed: %v", err)
	}
	if offFactoryCalls == 0 || hostFactoryCalls == 0 {
		t.Fatalf("expected tick 11 partial refresh across both hosts, got off=%d host=%d", offFactoryCalls, hostFactoryCalls)
	}

	offFactoryCalls = 0
	hostFactoryCalls = 0
	if err := engine.Step(); err != nil {
		t.Fatalf("tick 12 failed: %v", err)
	}
	if offFactoryCalls == 0 || hostFactoryCalls == 0 {
		t.Fatalf("tick 12 must retry collectHosts after partial refresh failure, got off=%d host=%d", offFactoryCalls, hostFactoryCalls)
	}
	if !engine.State().Runners[key].PausedScreenLocked {
		t.Fatalf("partial refresh failure wiped offscreen paused state on tick 12: %+v", engine.State().Runners)
	}
	if !ka.Active() {
		t.Fatalf("partial refresh failure stopped keep-awake on tick 12")
	}

	offFail = false
	offHost.aquaReady = true
	offHost.aquaDetail = "unlocked"
	if err := engine.Step(); err != nil {
		t.Fatalf("recovery tick 13 failed: %v", err)
	}
	if len(offHost.bootstrapped)+len(offHost.kickstarts) == 0 {
		t.Fatalf("offscreen runner failed to auto-resume after transient partial host refresh failure")
	}
}

func TestWatchdogStateHostIsolationAndUserScopedLookup(t *testing.T) {
	diskDir := t.TempDir()
	statePath := WatchdogStatePath(diskDir)
	if err := WriteWatchdogState(statePath, WatchdogState{PID: 99999, NotifyCmd: "real-disk"}); err != nil {
		t.Fatalf("WriteWatchdogState: %v", err)
	}
	fakeHost := newFakeHost(RunnerModeHost, "owner", 501, diskDir)
	got := readWatchdogStateFromHost(fakeHost, statePath)
	if got.PID != 0 || got.NotifyCmd != "" {
		t.Fatalf("readWatchdogStateFromHost with non-nil host leaked local disk state: %+v", got)
	}

	ws := &WatchdogStatus{
		Runners: map[string]WatchdogRunnerState{
			WatchdogRunnerKey(RunnerModeOffscreen, "e2e1", "demo"): {
				ID:                 "demo",
				Mode:               RunnerModeOffscreen,
				User:               "e2e1",
				State:              RunnerStatePausedScreenLocked,
				PausedScreenLocked: true,
			},
		},
	}
	if rs, ok := lookupWatchdogRunnerState(ws, RunnerModeOffscreen, "e2e2", "demo"); ok {
		t.Fatalf("lookupWatchdogRunnerState leaked runner state across distinct offscreen users: %+v", rs)
	}
	if rs, ok := lookupWatchdogRunnerState(ws, RunnerModeOffscreen, "e2e1", "demo"); !ok || !rs.PausedScreenLocked {
		t.Fatalf("lookupWatchdogRunnerState missed exact user match: ok=%t rs=%+v", ok, rs)
	}
}

func TestWatchdogLoadInitialStateClearsCrashedRuntimeFields(t *testing.T) {
	home := t.TempDir()
	statePath := WatchdogStatePath(home)
	key := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "slot-a")
	if err := WriteWatchdogState(statePath, WatchdogState{
		PID:                  98765,
		BinaryVersion:        "0.3.0",
		KeepAwakeActive:      true,
		CaffeinatePID:        54321,
		HeadlessUsers:        []string{"e2e"},
		HeadlessKeepalive:    map[string]HeadlessKeepaliveStatus{"e2e": {State: HeadlessStateAuthErr, LastError: "old crash"}},
		LastTransitionReason: "runner slot-a: paused due to locked Aqua session",
		Runners: map[string]WatchdogRunnerState{
			key: {
				ID:                 "slot-a",
				Mode:               RunnerModeOffscreen,
				User:               "e2e",
				State:              RunnerStatePausedScreenLocked,
				PausedScreenLocked: true,
			},
		},
	}); err != nil {
		t.Fatalf("WriteWatchdogState: %v", err)
	}

	engine := &WatchdogEngine{
		Interval:         30 * time.Second,
		KeepAwakeEnabled: true,
		AquaWatchdog:     true,
		StatePath:        statePath,
		EventsPath:       filepath.Join(home, "events.jsonl"),
		KeepAwake:        &fakeKeepAwake{},
	}
	engine.LoadInitialState()
	engine.publishStartupState()

	st, err := ReadWatchdogState(statePath)
	if err != nil {
		t.Fatalf("ReadWatchdogState: %v", err)
	}
	if st.KeepAwakeActive || st.CaffeinatePID != 0 || len(st.HeadlessKeepalive) != 0 {
		t.Fatalf("startup state republished stale crashed runtime fields: %+v", st)
	}
	if st.PID != os.Getpid() || st.BinaryVersion != Version {
		t.Fatalf("startup state missing live pid/version: %+v", st)
	}
	if !st.Runners[key].PausedScreenLocked {
		t.Fatalf("LoadInitialState dropped tracked runner state: %+v", st.Runners)
	}
}

func TestWatchdogStateTransitionEdgeCases(t *testing.T) {
	t.Run("keep_awake_only_refreshes_and_prunes_stale_runners", func(t *testing.T) {
		home := t.TempDir()
		statePath := WatchdogStatePath(home)
		staleKey := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "removed-slot")
		if err := WriteWatchdogState(statePath, WatchdogState{
			Runners: map[string]WatchdogRunnerState{
				staleKey: {
					ID:                 "removed-slot",
					Mode:               RunnerModeOffscreen,
					User:               "e2e",
					State:              RunnerStatePausedScreenLocked,
					PausedScreenLocked: true,
				},
			},
		}); err != nil {
			t.Fatalf("WriteWatchdogState: %v", err)
		}
		ka := &fakeKeepAwake{}
		engine := &WatchdogEngine{
			Interval:         30 * time.Second,
			KeepAwakeEnabled: true,
			AquaWatchdog:     false,
			StatePath:        statePath,
			EventsPath:       filepath.Join(home, "events.jsonl"),
			KeepAwake:        ka,
			ScanRunnersFn:    func() ([]RunnerView, []string, error) { return nil, nil, nil },
		}
		engine.LoadInitialState()
		if err := engine.Step(); err != nil {
			t.Fatalf("Step failed: %v", err)
		}
		if len(engine.State().Runners) != 0 {
			t.Fatalf("keep-awake-only watchdog retained stale runners: %+v", engine.State().Runners)
		}
		if ka.Active() {
			t.Fatal("keep-awake must stop when 0 runners remain")
		}
	})

	t.Run("stop_error_and_busy_race_keep_exclusive_control_mode", func(t *testing.T) {
		dir := t.TempDir()
		statePath := filepath.Join(dir, "watchdog-state.json")
		key := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "slot-b")
		if err := WriteWatchdogState(statePath, WatchdogState{
			Runners: map[string]WatchdogRunnerState{
				key: {
					ID:                 "slot-b",
					Mode:               RunnerModeOffscreen,
					User:               "e2e",
					State:              RunnerStatePausedScreenLocked,
					PausedScreenLocked: true,
				},
			},
		}); err != nil {
			t.Fatalf("WriteWatchdogState: %v", err)
		}

		stopErr := errors.New("ssh timeout")
		engine := &WatchdogEngine{
			Interval:     30 * time.Second,
			AquaWatchdog: true,
			StatePath:    statePath,
			EventsPath:   filepath.Join(dir, "events.jsonl"),
			KeepAwake:    &fakeKeepAwake{},
			ScanRunnersFn: func() ([]RunnerView, []string, error) {
				return []RunnerView{{
					ID:          "slot-b",
					Mode:        RunnerModeOffscreen,
					User:        "e2e",
					SessionType: RunnerSessionAqua,
					State:       RunnerStateRunningIdle,
				}}, nil, nil
			},
			AquaProbeFn: func(string, string) (bool, string) { return false, "locked" },
			StopRunnerFn: func(string, string, string) (RunnerReceipt, error) {
				return RunnerReceipt{OK: false}, stopErr
			},
			NotifyFn: func(RunnerView, string, string) error { return nil },
		}
		engine.LoadInitialState()
		_ = engine.Step()
		rs := engine.State().Runners[key]
		if rs.State != RunnerStateRunningIdle || rs.PausedScreenLocked {
			t.Fatalf("non-busy stop failure left stale paused state: %+v", rs)
		}

		stopErr = ErrRunnerBusy
		_ = engine.Step()
		rs = engine.State().Runners[key]
		if !rs.PendingDrain || rs.PausedScreenLocked || rs.PendingAquaResume || rs.State != RunnerStateRunningBusy {
			t.Fatalf("ErrRunnerBusy transition produced inconsistent flags: %+v", rs)
		}
		if !strings.Contains(engine.State().LastTransitionReason, "draining") {
			t.Fatalf("ErrRunnerBusy must update global LastTransitionReason, got %q", engine.State().LastTransitionReason)
		}
	})

	t.Run("transient_start_error_from_pending_aqua_retries_next_tick", func(t *testing.T) {
		dir := t.TempDir()
		attempts := 0
		observedState := RunnerStatePendingAqua
		engine := &WatchdogEngine{
			Interval:     30 * time.Second,
			AquaWatchdog: true,
			StatePath:    filepath.Join(dir, "watchdog-state.json"),
			EventsPath:   filepath.Join(dir, "events.jsonl"),
			KeepAwake:    &fakeKeepAwake{},
			ScanRunnersFn: func() ([]RunnerView, []string, error) {
				return []RunnerView{{
					ID:          "slot-c",
					Mode:        RunnerModeOffscreen,
					User:        "e2e",
					SessionType: RunnerSessionAqua,
					State:       observedState,
				}}, nil, nil
			},
			AquaProbeFn: func(string, string) (bool, string) { return true, "unlocked" },
			StartRunnerFn: func(string, string, string) (RunnerReceipt, error) {
				attempts++
				if attempts == 1 {
					return RunnerReceipt{OK: false}, errors.New("transient bootstrap error")
				}
				observedState = RunnerStateRunningIdle
				return RunnerReceipt{OK: true, Status: RunnerStateRunningIdle}, nil
			},
			NotifyFn: func(RunnerView, string, string) error { return nil },
		}

		_ = engine.Step()
		key := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "slot-c")
		if !engine.State().Runners[key].PendingAquaResume || engine.State().Runners[key].ManualStopped {
			t.Fatalf("failed start from pending_aqua must keep PendingAquaResume: %+v", engine.State().Runners[key])
		}

		observedState = RunnerStateStopped
		_ = engine.Step()
		if attempts != 2 || engine.State().Runners[key].State != RunnerStateRunningIdle {
			t.Fatalf("next unlocked tick must retry pending_aqua start instead of marking manual stop: attempts=%d rs=%+v", attempts, engine.State().Runners[key])
		}
	})

	t.Run("inferred_manual_stop_stays_stopped_across_refresh_and_cache_ticks", func(t *testing.T) {
		offHome := t.TempDir()
		hostHome := t.TempDir()
		offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
		localHost := newFakeHost(RunnerModeHost, "owner", 501, hostHome)
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: offHost, RunnerModeHost: localHost}, nil)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.WatchdogHost = localHost
		mgr.WatchdogStatePath = WatchdogStatePath(hostHome)

		seedFakeRunner(t, offHost, offHome, RunnerRecord{
			ID:          "inferred-slot",
			Dir:         RunnerInstallDir(offHome, "inferred-slot"),
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
			NoJobHooks:  true,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
		})

		engine := &WatchdogEngine{
			Manager:      mgr,
			Interval:     30 * time.Second,
			AquaWatchdog: true,
			StatePath:    mgr.WatchdogStatePath,
			EventsPath:   mgr.EventsPath,
			KeepAwake:    &fakeKeepAwake{},
			NotifyFn:     func(RunnerView, string, string) error { return nil },
		}

		offHost.aquaReady = true
		_ = engine.Step()
		key := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "inferred-slot")
		if !engine.State().Runners[key].ManualStopped {
			t.Fatalf("expected inferred manual stop on unlocked stopped runner: %+v", engine.State().Runners[key])
		}

		offHost.aquaReady = false
		offHost.aquaDetail = "locked"
		for tick := 2; tick <= watchdogDescriptorRefreshInterval+2; tick++ {
			_ = engine.Step()
			if got := engine.State().Runners[key].State; got != RunnerStateStopped {
				t.Fatalf("tick %d: inferred manual stop oscillated to %q instead of remaining stopped", tick, got)
			}
		}
	})

	t.Run("disabling_aqua_preserves_inferred_manual_stop_across_toggle", func(t *testing.T) {
		offHome := t.TempDir()
		hostHome := t.TempDir()
		offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
		localHost := newFakeHost(RunnerModeHost, "owner", 501, hostHome)
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: offHost, RunnerModeHost: localHost}, nil)
		mgr.FlagUser = "e2e"
		mgr.WatchdogHost = localHost
		mgr.WatchdogStatePath = WatchdogStatePath(hostHome)
		mgr.Sleep = func(time.Duration) {}

		seedFakeRunner(t, offHost, offHome, RunnerRecord{
			ID:          "toggle-slot",
			Dir:         RunnerInstallDir(offHome, "toggle-slot"),
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
			NoJobHooks:  true,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
		})

		runOnce := func(aquaEnabled, ready bool) WatchdogRunnerState {
			offHost.aquaReady = ready
			if ready {
				offHost.aquaDetail = "unlocked"
			} else {
				offHost.aquaDetail = "locked"
			}
			e := &WatchdogEngine{
				Manager:      mgr,
				StatePath:    mgr.WatchdogStatePath,
				EventsPath:   mgr.EventsPath,
				KeepAwake:    &fakeKeepAwake{},
				AquaWatchdog: aquaEnabled,
				NotifyFn:     func(RunnerView, string, string) error { return nil },
			}
			e.LoadInitialState()
			if err := e.Step(); err != nil {
				t.Fatalf("Step(aqua=%t, ready=%t) failed: %v", aquaEnabled, ready, err)
			}
			return e.State().Runners[WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "toggle-slot")]
		}

		rs := runOnce(true, true)
		if !rs.ManualStopped || rs.ExplicitManualStop {
			t.Fatalf("expected inferred manual stop, got %+v", rs)
		}
		rsOff := runOnce(false, false)
		if !rsOff.ManualStopped || rsOff.ExplicitManualStop {
			t.Fatalf("disabling Aqua watchdog must retain inferred manual stop while runner stays stopped, got %+v", rsOff)
		}
		rsLocked := runOnce(true, false)
		if rsLocked.State != RunnerStateStopped || rsLocked.PendingAquaResume {
			t.Fatalf("re-enabling Aqua while locked must keep inferred stopped runner stopped, got %+v", rsLocked)
		}
		runOnce(true, true)
		if len(offHost.bootstrapped)+len(offHost.kickstarts) != 0 {
			t.Fatalf("inferred stopped runner resurrected after Aqua toggle: bootstraps=%d kickstarts=%d", len(offHost.bootstrapped), len(offHost.kickstarts))
		}
	})
}

type bootstrapStateSpyHost struct {
	*fakeRunnerHost
	statePath        string
	stateAtBootstrap []WatchdogState
	simulateLivePID  int
}

func (h *bootstrapStateSpyHost) LaunchctlBootstrap(plistPath string) error {
	h.stateAtBootstrap = append(h.stateAtBootstrap, readWatchdogStateFromHost(h.fakeRunnerHost, h.statePath))
	if err := h.fakeRunnerHost.LaunchctlBootstrap(plistPath); err != nil {
		return err
	}
	if h.simulateLivePID > 0 {
		st := readWatchdogStateFromHost(h.fakeRunnerHost, h.statePath)
		st.PID = h.simulateLivePID
		st.BinaryVersion = "live-daemon-ver"
		st.HeadlessUsers = []string{"e2e"}
		st.HeadlessKeepalive = map[string]HeadlessKeepaliveStatus{
			"e2e": {Active: true, State: HeadlessStateActive},
		}
		if raw, err := jsonMarshalIndentNewline(st); err == nil {
			_ = h.fakeRunnerHost.WriteFile(h.statePath, raw, 0o600)
		}
	}
	return nil
}

func TestWatchdogStartWritesStateBeforeBootstrapAndPreservesExistingConfig(t *testing.T) {
	home := t.TempDir()
	baseHost := newFakeHost(RunnerModeHost, "owner", 501, home)
	statePath := WatchdogStatePath(home)
	spy := &bootstrapStateSpyHost{
		fakeRunnerHost:  baseHost,
		statePath:       statePath,
		simulateLivePID: 4242,
	}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: baseHost}, nil)
	mgr.WatchdogHost = spy
	mgr.WatchdogStatePath = statePath
	mgr.AquarunBin = "/usr/local/bin/aquarun"
	mgr.Sleep = func(time.Duration) {}

	keepTrue := true
	wdTrue := true
	rec, err := mgr.WatchdogStart(WatchdogOptions{
		IntervalSec:  77,
		KeepAwake:    &keepTrue,
		AquaWatchdog: &wdTrue,
		NotifyCmd:    "notify-local",
	})
	if err != nil || !rec.OK {
		t.Fatalf("initial WatchdogStart failed: err=%v rec=%+v", err, rec)
	}
	if len(spy.stateAtBootstrap) != 1 {
		t.Fatalf("expected 1 bootstrap call, got %d", len(spy.stateAtBootstrap))
	}
	pre := spy.stateAtBootstrap[0]
	if pre.IntervalSec != 77 || pre.NotifyCmd != "notify-local" || !pre.KeepAwakeEnabled || !pre.AquaWatchdogEnabled {
		t.Fatalf("watchdog-state.json must be updated before LaunchctlBootstrap: %+v", pre)
	}
	afterFirst := readWatchdogStateFromHost(baseHost, statePath)
	if afterFirst.PID != 4242 || afterFirst.BinaryVersion != "live-daemon-ver" {
		t.Fatalf("WatchdogStart clobbered live daemon startup state after bootstrap: %+v", afterFirst)
	}

	keepFalse := false
	rec2, err := mgr.WatchdogStart(WatchdogOptions{KeepAwake: &keepFalse})
	if err != nil || !rec2.OK {
		t.Fatalf("reconfigure WatchdogStart failed: err=%v rec=%+v", err, rec2)
	}
	parsed, ok := parseWatchdogPlist(baseHost.files[WatchdogPlistPath(home)], home)
	if !ok {
		t.Fatal("failed to parse rewritten watchdog plist")
	}
	if parsed.spec.IntervalSec != 77 || parsed.spec.NotifyCmd != "notify-local" || parsed.spec.KeepAwake {
		t.Fatalf("WatchdogStart failed to preserve existing interval/notify-cmd: %+v", parsed.spec)
	}

	stopRec, err := mgr.WatchdogStop(false)
	if err != nil || !stopRec.OK {
		t.Fatalf("WatchdogStop failed: err=%v rec=%+v", err, stopRec)
	}
	afterStop := readWatchdogStateFromHost(baseHost, statePath)
	if afterStop.PID != 0 || len(afterStop.HeadlessUsers) != 0 || len(afterStop.HeadlessKeepalive) != 0 {
		t.Fatalf("WatchdogStop must clear headless state fields: %+v", afterStop)
	}
}

func TestRunnerWatchdogRunRejectsConflictingPolicyFlags(t *testing.T) {
	cases := [][]string{
		{"run", "--keep-awake", "--no-keep-awake"},
		{"run", "--aqua-watchdog", "--no-aqua-watchdog"},
		{"start", "--keep-awake", "--no-keep-awake"},
		{"start", "--aqua-watchdog", "--no-aqua-watchdog"},
	}
	for _, argv := range cases {
		if rc := runRunnerWatchdog(argv); rc != 2 {
			t.Fatalf("runRunnerWatchdog(%v) = %d, want 2", argv, rc)
		}
	}
}

func TestWatchdogStartAndStopFailClosedOnStateWriteError(t *testing.T) {
	home := t.TempDir()
	h := newFakeHost(RunnerModeHost, "owner", 501, home)
	statePath := WatchdogStatePath(home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
	mgr.WatchdogHost = h
	mgr.WatchdogStatePath = statePath
	mgr.AquarunBin = "/usr/local/bin/aquarun"
	mgr.Sleep = func(time.Duration) {}

	h.writeErrs[statePath] = errors.New("disk full")
	rec, err := mgr.WatchdogStart(WatchdogOptions{IntervalSec: 77})
	if err == nil || rec.OK || len(h.bootstrapped) != 0 {
		t.Fatalf("WatchdogStart must fail closed before bootstrap when state write fails: err=%v rec=%+v bootstraps=%d", err, rec, len(h.bootstrapped))
	}

	delete(h.writeErrs, statePath)
	mgr.WatchdogHost = &bootstrapStateSpyHost{fakeRunnerHost: h, statePath: statePath, simulateLivePID: 4242}
	startRec, startErr := mgr.WatchdogStart(WatchdogOptions{IntervalSec: 77})
	if startErr != nil || !startRec.OK {
		t.Fatalf("WatchdogStart failed after clearing write error: err=%v rec=%+v", startErr, startRec)
	}

	h.writeErrs[statePath] = errors.New("disk full")
	stopRec, stopErr := mgr.WatchdogStop(false)
	if stopErr == nil || stopRec.OK {
		t.Fatalf("WatchdogStop must fail closed when clearing state fails: err=%v rec=%+v", stopErr, stopRec)
	}
	if len(stopRec.Changes) < 2 {
		t.Fatalf("failed WatchdogStop receipt must preserve applied bootout/delete changes: %+v", stopRec.Changes)
	}
}
