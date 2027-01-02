package aquarun

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func configureLaunchdExit5Race(h *fakeRunnerHost, transientFailures int) *int {
	pending := map[string]int{}
	attempts := 0
	h.bootoutFn = func(label, plistPath string) error {
		if err := h.defaultLaunchctlBootout(label, plistPath); err != nil {
			return err
		}
		if transientFailures > 0 {
			pending[plistPath] = transientFailures
		}
		return nil
	}
	h.bootstrapFn = func(plistPath string) error {
		attempts++
		if rem := pending[plistPath]; rem > 0 {
			pending[plistPath] = rem - 1
			return fmt.Errorf("launchctl bootstrap gui/%d %s: exit status 5 (Bootstrap failed: 5: Input/output error)", h.uid, plistPath)
		}
		return h.defaultLaunchctlBootstrap(plistPath)
	}
	return &attempts
}

func TestShiftLeftLaunchdRebootstrapRaceAndAudit(t *testing.T) {
	home := "/Users/e2e"
	localHome := "/Users/xd"
	offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	localHost := newFakeHost(RunnerModeHost, "xd", 501, localHome)
	offAttempts := configureLaunchdExit5Race(offHost, 2)
	localAttempts := configureLaunchdExit5Race(localHost, 2)

	tarBytes := makeRunnerTarGz(t)
	gh, _ := newReleaseGitHubForOps(t, tarBytes)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{
		RunnerModeOffscreen: offHost,
		RunnerModeHost:      localHost,
	}, gh)
	mgr.Actor = "agent"
	mgr.FlagMode = RunnerModeOffscreen
	mgr.FlagUser = "e2e"
	mgr.WatchdogHost = localHost
	mgr.Sleep = func(time.Duration) {}

	dir := RunnerInstallDir(home, "aquarun")
	seedFakeRunner(t, offHost, home, RunnerRecord{
		ID:          "aquarun",
		Dir:         dir,
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
		QoS:         RunnerQoSDefault,
		Label:       RunnerLabelForID("aquarun"),
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 4242, State: "running"},
		dotRunner:   opsDotRunner("1", "aquarun", "https://github.com/sunny0826/aquarun"),
	})

	beforeOff := *offAttempts
	upRec, err := mgr.Up(UpOptions{
		URL:           "sunny0826/aquarun",
		ID:            "aquarun",
		QoS:           RunnerQoSUtility,
		MinFreeDiskGB: 30,
	})
	if err != nil || !upRec.OK {
		t.Fatalf("Up reconcile must survive transient launchd exit-5 race: err=%v rec=%+v", err, upRec)
	}
	if *offAttempts-beforeOff != 3 {
		t.Fatalf("Up reconcile must trigger 2 transient retries + 1 bootstrap, got %d attempts", *offAttempts-beforeOff)
	}

	beforeOff = *offAttempts
	restartRec, err := mgr.Restart("aquarun", false, 0, false, false)
	if err != nil || !restartRec.OK {
		t.Fatalf("Restart must survive transient launchd exit-5 race: err=%v rec=%+v", err, restartRec)
	}
	if *offAttempts-beforeOff != 3 {
		t.Fatalf("Restart must trigger 2 transient retries + 1 bootstrap, got %d attempts", *offAttempts-beforeOff)
	}

	beforeOff = *offAttempts
	updateRec, err := mgr.Update(UpdateOptions{ID: "aquarun", Version: "2.999.0"})
	if err != nil || !updateRec.OK {
		t.Fatalf("Update must survive transient launchd exit-5 race: err=%v rec=%+v", err, updateRec)
	}
	if *offAttempts-beforeOff != 3 {
		t.Fatalf("Update must trigger 2 transient retries + 1 bootstrap, got %d attempts", *offAttempts-beforeOff)
	}

	keepTrue := true
	wdTrue := true
	if wdRec, wdErr := mgr.WatchdogStart(WatchdogOptions{KeepAwake: &keepTrue, AquaWatchdog: &wdTrue, IntervalSec: 30}); wdErr != nil || !wdRec.OK {
		t.Fatalf("initial WatchdogStart failed: err=%v rec=%+v", wdErr, wdRec)
	}
	beforeLocal := *localAttempts
	if wdRec2, wdErr2 := mgr.WatchdogStart(WatchdogOptions{KeepAwake: &keepTrue, AquaWatchdog: &wdTrue, IntervalSec: 45}); wdErr2 != nil || !wdRec2.OK {
		t.Fatalf("WatchdogStart reconfigure must survive transient launchd exit-5 race: err=%v rec=%+v", wdErr2, wdRec2)
	}
	if *localAttempts-beforeLocal != 3 {
		t.Fatalf("WatchdogStart reconfigure must trigger 2 transient retries + 1 bootstrap, got %d attempts", *localAttempts-beforeLocal)
	}

	stopRec, err := mgr.Stop("aquarun", false, 0, false, false)
	if err != nil || !stopRec.OK {
		t.Fatalf("Stop failed: err=%v rec=%+v", err, stopRec)
	}
	eventsBefore, _ := ReadRunnerEvents(mgr.EventsPath, 0)
	upStoppedRec, err := mgr.Up(UpOptions{
		URL: "sunny0826/aquarun",
		ID:  "aquarun",
		QoS: RunnerQoSBackground,
	})
	if err != nil || !upStoppedRec.OK {
		t.Fatalf("Up on stopped runner failed: err=%v rec=%+v", err, upStoppedRec)
	}
	eventsAfter, _ := ReadRunnerEvents(mgr.EventsPath, 0)
	foundPlistChange := false
	foundDescriptorChange := false
	for _, ev := range eventsAfter[len(eventsBefore):] {
		if ev.Action != "up" {
			continue
		}
		for _, ch := range ev.Changes {
			if ch.Kind == "plist" {
				foundPlistChange = true
			}
			if ch.Kind == "descriptor" {
				foundDescriptorChange = true
			}
		}
	}
	if !foundPlistChange || !foundDescriptorChange {
		t.Fatalf("Up reconciling a stopped runner must record both descriptor and plist changes (plist=%t descriptor=%t): %+v", foundPlistChange, foundDescriptorChange, eventsAfter[len(eventsBefore):])
	}

	t.Run("non_transient_bootstrap_error_fails_immediately", func(t *testing.T) {
		h := newFakeHost(RunnerModeHost, "xd", 501, localHome)
		attempts := 0
		sleeps := 0
		permErr := errors.New("launchctl bootstrap gui/501 bad.plist: exit status 1 (Invalid property list)")
		h.bootstrapFn = func(string) error {
			attempts++
			return permErr
		}
		err := bootstrapLaunchAgentWithRetry(h, "local.aquarun.runner.bad", "/tmp/bad.plist", func(time.Duration) { sleeps++ })
		if !errors.Is(err, permErr) || attempts != 1 || sleeps != 0 {
			t.Fatalf("non-transient bootstrap error must fail fast without retrying: err=%v attempts=%d sleeps=%d", err, attempts, sleeps)
		}
	})

	t.Run("persistent_transient_error_exhausts_retries_and_returns_last_error", func(t *testing.T) {
		h := newFakeHost(RunnerModeHost, "xd", 501, localHome)
		attempts := 0
		sleeps := 0
		transientErr := errors.New("launchctl bootstrap gui/501 stuck.plist: exit status 5 (Input/output error)")
		h.bootstrapFn = func(string) error {
			attempts++
			return transientErr
		}
		err := bootstrapLaunchAgentWithRetry(h, "local.aquarun.runner.stuck", "/tmp/stuck.plist", func(time.Duration) { sleeps++ })
		if !errors.Is(err, transientErr) || attempts != 7 || sleeps != 6 {
			t.Fatalf("persistent transient error must exhaust all 6 retry delays (7 attempts): err=%v attempts=%d sleeps=%d", err, attempts, sleeps)
		}
	})
}

func TestShiftLeftLaunchdSlowDrainMustConfirmRealBootstrap(t *testing.T) {
	drainHome := t.TempDir()
	h := newFakeHost(RunnerModeOffscreen, "e2e", 502, drainHome)
	local := newFakeHost(RunnerModeHost, "owner", 501, t.TempDir())
	draining := false
	attempts := 0
	h.bootoutFn = func(label, path string) error {
		draining = true
		return nil
	}
	h.bootstrapFn = func(path string) error {
		attempts++
		if draining {
			return errors.New("exit status 37")
		}
		return h.defaultLaunchctlBootstrap(path)
	}
	m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: h, RunnerModeHost: local}, nil)
	m.FlagMode = RunnerModeOffscreen
	m.FlagUser = "e2e"
	m.WatchdogHost = local

	seedFakeRunner(t, h, drainHome, RunnerRecord{
		ID:          "demo",
		Dir:         RunnerInstallDir(drainHome, "demo"),
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
		NoJobHooks:  true,
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 33, State: "running"},
	})

	sleeps := 0
	m.Sleep = func(time.Duration) {
		sleeps++
		if sleeps >= 2 && draining {
			draining = false
			delete(h.launchd, RunnerLabelForID("demo"))
		}
	}

	rec, err := m.Restart("demo", false, 0, false, false)
	if err != nil || !rec.OK {
		t.Fatalf("Restart should wait for drain and bootstrap cleanly: err=%v rec=%+v", err, rec)
	}
	if len(h.bootstrapped) != 1 || attempts == 0 {
		t.Fatalf("Restart must confirm an actual bootstrap after drain: bootstraps=%d attempts=%d sleeps=%d", len(h.bootstrapped), attempts, sleeps)
	}
}

func TestShiftLeftUpPartialFailurePreservesAuditChanges(t *testing.T) {
	partHome := t.TempDir()
	h := newFakeHost(RunnerModeOffscreen, "e2e", 502, partHome)
	local := newFakeHost(RunnerModeHost, "owner", 501, t.TempDir())
	m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: h, RunnerModeHost: local}, nil)
	m.FlagMode = RunnerModeOffscreen
	m.FlagUser = "e2e"
	m.WatchdogHost = local
	m.Sleep = func(time.Duration) {}

	seedFakeRunner(t, h, partHome, RunnerRecord{
		ID:          "demo",
		Dir:         RunnerInstallDir(partHome, "demo"),
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
		NoJobHooks:  true,
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 33, State: "running"},
		dotRunner:   opsDotRunner("1", "demo", "https://github.com/sunny0826/aquarun"),
	})
	h.writeErrs[RunnerPlistPath(partHome, "demo")] = os.ErrPermission

	_, err := m.Up(UpOptions{ID: "demo", URL: "sunny0826/aquarun", QoS: RunnerQoSUtility, NoConnect: true})
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected plist write permission error, got %v", err)
	}
	events, _ := ReadRunnerEvents(m.EventsPath, 0)
	for _, ev := range events {
		if ev.Action == "up" && ev.Status == "failed" {
			for _, ch := range ev.Changes {
				if ch.Kind == "descriptor" {
					return
				}
			}
			t.Fatalf("failed up audit event dropped applied descriptor change: %+v", ev.Changes)
		}
	}
	t.Fatalf("missing failed up audit event: %+v", events)
}

func TestShiftLeftStopFailsClosedWhenDescriptorWriteDenied(t *testing.T) {
	stopHome := t.TempDir()
	h := newFakeHost(RunnerModeHost, "owner", 501, stopHome)
	m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
	m.FlagMode = RunnerModeHost
	m.WatchdogHost = h
	m.WatchdogStatePath = WatchdogStatePath(stopHome)
	m.Sleep = func(time.Duration) {}

	seedFakeRunner(t, h, stopHome, RunnerRecord{
		ID:          "demo",
		Dir:         RunnerInstallDir(stopHome, "demo"),
		Mode:        RunnerModeHost,
		User:        "owner",
		SessionType: RunnerSessionAqua,
		NoJobHooks:  true,
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 33, State: "running"},
	})
	h.writeErrs[RunnerDescriptorPath(stopHome, "demo")] = os.ErrPermission

	rec, err := m.Stop("demo", false, 0, false, false)
	if err == nil || rec.OK {
		t.Fatalf("Stop must fail closed when manual_stopped persistence fails: err=%v rec=%+v", err, rec)
	}
	if len(rec.Changes) == 0 || rec.Changes[0].Kind != "launchd" {
		t.Fatalf("failed Stop receipt must retain applied launchd stop change: %+v", rec.Changes)
	}
	events, _ := ReadRunnerEvents(m.EventsPath, 0)
	foundFailed := false
	for _, ev := range events {
		if ev.Action == "stop" && ev.Status == "failed" && len(ev.Changes) > 0 {
			foundFailed = true
		}
	}
	if !foundFailed {
		t.Fatalf("expected failed stop audit event with applied changes, got %+v", events)
	}

	alreadyRec, alreadyErr := m.Stop("demo", false, 0, false, false)
	if alreadyErr == nil || alreadyRec.OK {
		t.Fatalf("already-stopped Stop must also fail closed when descriptor write fails: err=%v rec=%+v", alreadyErr, alreadyRec)
	}
}

func TestShiftLeftOffscreenScreensaverHygiene(t *testing.T) {
	offHome := "/Users/e2e"
	hostHome := "/Users/xd"
	offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
	localHost := newFakeHost(RunnerModeHost, "xd", 501, hostHome)

	screensaverOutput := "The domain/default pair of (com.apple.screensaver, idleTime) does not exist"
	screensaverErr := errors.New("exit status 1")
	offHost.runFn = func(cmd string, stdin []byte) ([]byte, error) {
		if cmd == screensaverReadCmd {
			return []byte(screensaverOutput), screensaverErr
		}
		return []byte("ok"), nil
	}

	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{
		RunnerModeOffscreen: offHost,
		RunnerModeHost:      localHost,
	}, nil)
	mgr.FlagMode = RunnerModeOffscreen
	mgr.FlagUser = "e2e"
	mgr.WatchdogHost = localHost

	report, err := mgr.Doctor()
	if err != nil {
		t.Fatalf("Doctor failed: %v", err)
	}
	chk := findDoctorCheck(report.Checks, "Offscreen screensaver")
	if chk == nil || chk.Status != "WARN" || !strings.Contains(chk.Fix, screensaverWriteCmd) || !strings.Contains(chk.Fix, "127.0.0.1") {
		t.Fatalf("Doctor must WARN with loopback fix when offscreen screensaver idleTime is unset: %+v", report.Checks)
	}

	screensaverOutput = "0\n"
	screensaverErr = nil
	report2, err := mgr.Doctor()
	if err != nil {
		t.Fatalf("Doctor pass check failed: %v", err)
	}
	chk2 := findDoctorCheck(report2.Checks, "Offscreen screensaver")
	if chk2 == nil || chk2.Status != "PASS" {
		t.Fatalf("Doctor must PASS when offscreen screensaver idleTime=0: %+v", report2.Checks)
	}

	for _, tc := range []struct {
		raw    string
		want   int
		wantOK bool
	}{
		{raw: "0\n", want: 0, wantOK: true},
		{raw: "300", want: 300, wantOK: true},
		{raw: "{\n    idleTime = 600;\n}\n", want: 600, wantOK: true},
		{raw: "idleTime = bogus;", want: 0, wantOK: false},
		{raw: "The domain/default pair does not exist", want: 0, wantOK: false},
	} {
		got, ok := ParseScreensaverIdleTime(tc.raw)
		if ok != tc.wantOK || got != tc.want {
			t.Fatalf("ParseScreensaverIdleTime(%q) = (%d, %t), want (%d, %t)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestShiftLeftConnectAppliesScreensaverHygieneWhenAlreadyUnlocked(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only connect flow")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	uid, err := LookupUserID("daemon")
	if err != nil {
		t.Skipf("lookup daemon uid: %v", err)
	}
	scripts := map[string]string{
		"ssh":   "for last do :; done\nprintf '%s' \"$last\" > \"$HOME/ssh_cmd\"",
		"ioreg": `echo '<plist><dict><key>IOConsoleUsers</key><array><dict><key>kCGSSessionUserIDKey</key><integer>` + strconv.Itoa(uid) + `</integer><key>kCGSessionLoginDoneKey</key><true/></dict></array></dict></plist>'`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(home, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if code := runConnectWithOutput([]string{"--user", "daemon", "--wait", "0"}, io.Discard); code != 0 {
		t.Fatalf("runConnectWithOutput returned %d", code)
	}
	rawCmd, err := os.ReadFile(filepath.Join(home, "ssh_cmd"))
	if err != nil {
		t.Fatalf("already-connected path did not invoke ssh to disable offscreen screensaver: %v", err)
	}
	if string(rawCmd) != screensaverWriteCmd {
		t.Fatalf("unexpected screensaver command: got %q want %q", string(rawCmd), screensaverWriteCmd)
	}
}

func TestShiftLeftObservabilityAndHygiene(t *testing.T) {
	t.Run("status_summary_includes_offscreen_watchdog_runners", func(t *testing.T) {
		home := t.TempDir()
		host := newFakeHost(RunnerModeHost, CurrentUsername(), os.Getuid(), home)
		if err := WriteRunnerRecord(host, home, RunnerRecord{
			ID:          "local-one",
			Dir:         filepath.Join(home, "runner"),
			Mode:        RunnerModeHost,
			User:        CurrentUsername(),
			SessionType: RunnerSessionAqua,
			Label:       RunnerLabelForID("local-one"),
		}); err != nil {
			t.Fatal(err)
		}
		if err := WriteWatchdogState(WatchdogStatePath(home), WatchdogState{
			PID:                 os.Getpid(),
			UpdatedAt:           time.Now().UTC().Format(time.RFC3339),
			AquaWatchdogEnabled: true,
			Runners: map[string]WatchdogRunnerState{
				WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "aquarun"): {
					ID:                 "aquarun",
					Mode:               RunnerModeOffscreen,
					User:               "e2e",
					State:              RunnerStatePausedScreenLocked,
					PausedScreenLocked: true,
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		summary, ok := quickLocalRunnerStatusOn(host, home)
		if !ok || summary.Total != 2 || summary.Degraded != 1 || summary.PausedScreenLocked != 1 {
			t.Fatalf("quickLocalRunnerStatusOn must include degraded local + offscreen paused_screen_locked runner: ok=%t summary=%+v", ok, summary)
		}
	})

	t.Run("status_ignores_stopped_or_stale_watchdog_snapshot", func(t *testing.T) {
		home := t.TempDir()
		host := newFakeHost(RunnerModeHost, CurrentUsername(), os.Getuid(), home)
		if err := WriteWatchdogState(WatchdogStatePath(home), WatchdogState{
			PID:                 0,
			UpdatedAt:           time.Now().UTC().Format(time.RFC3339),
			IntervalSec:         30,
			AquaWatchdogEnabled: true,
			Runners: map[string]WatchdogRunnerState{
				WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "demo"): {
					ID:    "demo",
					Mode:  RunnerModeOffscreen,
					User:  "e2e",
					State: RunnerStateRunningIdle,
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if summary, ok := quickLocalRunnerStatusOn(host, home); ok || summary.RunningIdle != 0 {
			t.Fatalf("stopped watchdog snapshot must be ignored: ok=%t summary=%+v", ok, summary)
		}

		if err := WriteWatchdogState(WatchdogStatePath(home), WatchdogState{
			PID:                 os.Getpid(),
			UpdatedAt:           time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339),
			IntervalSec:         30,
			AquaWatchdogEnabled: true,
			Runners: map[string]WatchdogRunnerState{
				WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "demo"): {
					ID:    "demo",
					Mode:  RunnerModeOffscreen,
					User:  "e2e",
					State: RunnerStateRunningIdle,
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if summary2, ok2 := quickLocalRunnerStatusOn(host, home); ok2 || summary2.RunningIdle != 0 {
			t.Fatalf("stale watchdog snapshot must be ignored: ok=%t summary=%+v", ok2, summary2)
		}
	})

	t.Run("append_runner_event_does_not_leak_tmp_lock_files", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("TMPDIR", tmpDir)
		eventsDir := t.TempDir()
		eventsPath := filepath.Join(eventsDir, "runner-events.jsonl")
		if err := AppendRunnerEvent(eventsPath, RunnerEvent{Action: "test", Status: "ok"}); err != nil {
			t.Fatalf("AppendRunnerEvent failed: %v", err)
		}
		tmpEntries, err := os.ReadDir(tmpDir)
		if err != nil {
			t.Fatalf("read controlled TMPDIR: %v", err)
		}
		if len(tmpEntries) != 0 {
			t.Fatalf("AppendRunnerEvent leaked files in TMPDIR: %v", tmpEntries)
		}
		dirEntries, err := os.ReadDir(eventsDir)
		if err != nil {
			t.Fatalf("read events dir: %v", err)
		}
		if len(dirEntries) != 1 || dirEntries[0].Name() != "runner-events.jsonl" {
			t.Fatalf("AppendRunnerEvent left unexpected lock/temp files beside events log: %v", dirEntries)
		}
	})

	t.Run("watchdog_logs_transitions_and_errors_to_stderr", func(t *testing.T) {
		errEngine := &WatchdogEngine{
			Interval:         30 * time.Second,
			KeepAwakeEnabled: false,
			AquaWatchdog:     true,
			StatePath:        filepath.Join(t.TempDir(), "watchdog-state.json"),
			EventsPath:       filepath.Join(t.TempDir(), "events.jsonl"),
			KeepAwake:        &fakeKeepAwake{},
			ScanRunnersFn: func() ([]RunnerView, []string, error) {
				return nil, nil, errors.New("simulated scan failure")
			},
		}
		_, _, errOut := captureTestStdio(t, func() int {
			_ = errEngine.Step()
			return 0
		})
		if !strings.Contains(errOut, "simulated scan failure") {
			t.Fatalf("watchdog must write scan errors to stderr/watchdog.log, got %q", errOut)
		}

		var transitionLog bytes.Buffer
		locked := false
		runnerState := RunnerStateRunningIdle
		transEngine := &WatchdogEngine{
			Interval:         30 * time.Second,
			KeepAwakeEnabled: false,
			AquaWatchdog:     true,
			StatePath:        filepath.Join(t.TempDir(), "watchdog-trans.json"),
			EventsPath:       filepath.Join(t.TempDir(), "events-trans.jsonl"),
			KeepAwake:        &fakeKeepAwake{},
			LogWriter:        &transitionLog,
			AquaProbeFn: func(mode, user string) (bool, string) {
				if locked {
					return false, "screen locked"
				}
				return true, "Aqua active"
			},
			ScanRunnersFn: func() ([]RunnerView, []string, error) {
				return []RunnerView{{
					ID:          "aquarun",
					Mode:        RunnerModeOffscreen,
					User:        "e2e",
					SessionType: RunnerSessionAqua,
					State:       runnerState,
				}}, nil, nil
			},
			StopRunnerFn: func(id, mode, user string) (RunnerReceipt, error) {
				runnerState = RunnerStateStopped
				return RunnerReceipt{OK: true}, nil
			},
			StartRunnerFn: func(id, mode, user string) (RunnerReceipt, error) {
				runnerState = RunnerStateRunningIdle
				return RunnerReceipt{OK: true}, nil
			},
			NotifyFn: func(RunnerView, string, string) error { return nil },
		}
		_ = transEngine.Step()
		locked = true
		_ = transEngine.Step()
		locked = false
		_ = transEngine.Step()
		logged := transitionLog.String()
		if !strings.Contains(logged, "runner aquarun") || !strings.Contains(logged, "paused") || !strings.Contains(logged, "resumed") {
			t.Fatalf("watchdog must log pause/resume state transitions, got %q", logged)
		}
	})

	t.Run("plan_next_action_omits_empty_runner_id_quotes", func(t *testing.T) {
		offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, "/Users/e2e")
		offHost.aquaReady = false
		offHost.aquaDetail = `user "e2e" GUI session is locked`
		localHost := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{
			RunnerModeOffscreen: offHost,
			RunnerModeHost:      localHost,
		}, nil)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.WatchdogHost = localHost

		rec, err := mgr.Plan(PlanOptions{})
		if err != nil || !rec.OK {
			t.Fatalf("Plan failed: err=%v rec=%+v", err, rec)
		}
		connectAct := findAction(rec.NextActions, "connect_aqua")
		if connectAct == nil {
			t.Fatalf("Plan must emit connect_aqua next_action when offscreen Aqua is locked: %+v", rec.NextActions)
		}
		if strings.TrimSpace(connectAct.Summary) == "" || strings.TrimSpace(connectAct.Command) == "" {
			t.Fatalf("connect_aqua action missing summary or command: %+v", connectAct)
		}
		for _, act := range rec.NextActions {
			if strings.Contains(act.Summary, `runner ""`) {
				t.Fatalf("Plan next_action summary contains empty runner quotes: %q", act.Summary)
			}
		}
	})
}
