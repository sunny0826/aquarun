package aquarun

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type launchdRaceHost struct {
	*fakeRunnerHost
	transientBootFailures int
	pendingFailures       map[string]int
	bootstrapAttempts     int
}

func newLaunchdRaceHost(base *fakeRunnerHost, transientFailures int) *launchdRaceHost {
	return &launchdRaceHost{
		fakeRunnerHost:        base,
		transientBootFailures: transientFailures,
		pendingFailures:       map[string]int{},
	}
}

func (h *launchdRaceHost) LaunchctlBootout(label, plistPath string) error {
	if err := h.fakeRunnerHost.LaunchctlBootout(label, plistPath); err != nil {
		return err
	}
	if h.transientBootFailures > 0 {
		h.pendingFailures[plistPath] = h.transientBootFailures
	}
	return nil
}

func (h *launchdRaceHost) LaunchctlBootstrap(plistPath string) error {
	h.bootstrapAttempts++
	if rem := h.pendingFailures[plistPath]; rem > 0 {
		h.pendingFailures[plistPath] = rem - 1
		return fmt.Errorf("launchctl bootstrap gui/%d %s: exit status 5 (Bootstrap failed: 5: Input/output error)", h.uid, plistPath)
	}
	return h.fakeRunnerHost.LaunchctlBootstrap(plistPath)
}

func TestShiftLeftLaunchdRebootstrapRaceAndAudit(t *testing.T) {
	home := "/Users/e2e"
	localHome := "/Users/xd"
	baseOff := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	baseLocal := newFakeHost(RunnerModeHost, "xd", 501, localHome)
	offHost := newLaunchdRaceHost(baseOff, 2)
	localHost := newLaunchdRaceHost(baseLocal, 2)

	tarBytes := makeRunnerTarGz(t)
	releaseServer, _ := newRunnerReleaseServer(t, tarBytes)
	defer releaseServer.Close()

	mgr := &RunnerManager{
		ConfigPath:   filepath.Join(t.TempDir(), "missing-config.json"),
		Config:       DefaultConfig(),
		Actor:        "agent",
		FlagMode:     RunnerModeOffscreen,
		FlagUser:     "e2e",
		EventsPath:   filepath.Join(t.TempDir(), "runner-events.jsonl"),
		CacheDir:     t.TempDir(),
		WatchdogHost: localHost,
		AquarunBin:   "/usr/local/bin/aquarun",
		GOARCH:       "arm64",
		GOOS:         "darwin",
		GitHub: &GitHubClient{
			HTTPClient:            releaseServer.Client(),
			RunnerReleasesAPIBase: releaseServer.URL,
			GHTokenFn: func(string) (string, error) {
				return "", errors.New("no token")
			},
		},
		Sleep: func(time.Duration) {},
		HostFactory: func(mode string) (RunnerHost, error) {
			if mode == RunnerModeOffscreen {
				return offHost, nil
			}
			return localHost, nil
		},
	}

	dir := RunnerInstallDir(home, "aquarun")
	seedFakeRunner(t, baseOff, home, RunnerRecord{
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

	upRec, err := mgr.Up(UpOptions{
		URL:           "sunny0826/aquarun",
		ID:            "aquarun",
		QoS:           RunnerQoSUtility,
		MinFreeDiskGB: 30,
	})
	if err != nil || !upRec.OK {
		t.Fatalf("Up reconcile must survive transient launchd exit-5 race: err=%v rec=%+v", err, upRec)
	}

	restartRec, err := mgr.Restart("aquarun", false, 0, false, false)
	if err != nil || !restartRec.OK {
		t.Fatalf("Restart must survive transient launchd exit-5 race: err=%v rec=%+v", err, restartRec)
	}

	updateRec, err := mgr.Update(UpdateOptions{ID: "aquarun", Version: "2.999.0"})
	if err != nil || !updateRec.OK {
		t.Fatalf("Update must survive transient launchd exit-5 race: err=%v rec=%+v", err, updateRec)
	}

	keepTrue := true
	wdTrue := true
	if wdRec, wdErr := mgr.WatchdogStart(WatchdogOptions{KeepAwake: &keepTrue, AquaWatchdog: &wdTrue, IntervalSec: 30}); wdErr != nil || !wdRec.OK {
		t.Fatalf("initial WatchdogStart failed: err=%v rec=%+v", wdErr, wdRec)
	}
	if wdRec2, wdErr2 := mgr.WatchdogStart(WatchdogOptions{KeepAwake: &keepTrue, AquaWatchdog: &wdTrue, IntervalSec: 45}); wdErr2 != nil || !wdRec2.OK {
		t.Fatalf("WatchdogStart reconfigure must survive transient launchd exit-5 race: err=%v rec=%+v", wdErr2, wdRec2)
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
	for _, ev := range eventsAfter[len(eventsBefore):] {
		for _, ch := range ev.Changes {
			if ch.Kind == "plist" || ch.Kind == "descriptor" {
				foundPlistChange = true
			}
		}
	}
	if !foundPlistChange {
		t.Fatalf("Up reconciling a stopped runner dropped descriptor/plist changes from audit log: %+v", eventsAfter[len(eventsBefore):])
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
		if strings.Contains(cmd, "com.apple.screensaver") {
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
	if chk == nil || chk.Status != "WARN" || !strings.Contains(chk.Fix, "com.apple.screensaver") {
		t.Fatalf("Doctor must WARN when offscreen screensaver idleTime is unset: %+v", report.Checks)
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
}

func TestShiftLeftObservabilityAndHygiene(t *testing.T) {
	t.Run("status_summary_includes_offscreen_watchdog_runners", func(t *testing.T) {
		home := t.TempDir()
		host := &localRunnerHost{user: CurrentUsername(), uid: os.Getuid(), home: home}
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

		summary, ok := quickLocalRunnerStatus(home)
		if !ok || summary.Total != 2 || summary.PausedScreenLocked != 1 {
			t.Fatalf("quickLocalRunnerStatus must include offscreen paused_screen_locked runner from watchdog-state: ok=%t summary=%+v", ok, summary)
		}
	})

	t.Run("status_summary_ignores_stopped_or_stale_watchdog_snapshot", func(t *testing.T) {
		home := t.TempDir()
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
		summary, ok := quickLocalRunnerStatus(home)
		if ok || summary.RunningIdle != 0 {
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
		summary2, ok2 := quickLocalRunnerStatus(home)
		if ok2 || summary2.RunningIdle != 0 {
			t.Fatalf("stale watchdog snapshot must be ignored: ok=%t summary=%+v", ok2, summary2)
		}
	})

	t.Run("append_runner_event_does_not_leak_tmp_lock_files", func(t *testing.T) {
		before, _ := filepath.Glob("/tmp/aquarun-events-*.lock")
		beforeSet := map[string]bool{}
		for _, p := range before {
			beforeSet[p] = true
		}

		eventsPath := filepath.Join(t.TempDir(), "runner-events.jsonl")
		if err := AppendRunnerEvent(eventsPath, RunnerEvent{Action: "test", Status: "ok"}); err != nil {
			t.Fatalf("AppendRunnerEvent failed: %v", err)
		}

		after, _ := filepath.Glob("/tmp/aquarun-events-*.lock")
		for _, p := range after {
			if !beforeSet[p] {
				t.Fatalf("AppendRunnerEvent leaked lock file in /tmp: %s", p)
			}
		}
	})

	t.Run("watchdog_logs_transitions_and_errors_to_stderr", func(t *testing.T) {
		origStderr := os.Stderr
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = w
		defer func() {
			os.Stderr = origStderr
		}()

		engine := &WatchdogEngine{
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
		_ = engine.Step()

		_ = w.Close()
		os.Stderr = origStderr
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		_ = r.Close()
		if !strings.Contains(buf.String(), "simulated scan failure") {
			t.Fatalf("watchdog must write scan errors to stderr/watchdog.log, got %q", buf.String())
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
		for _, act := range rec.NextActions {
			if strings.Contains(act.Summary, `runner ""`) {
				t.Fatalf("Plan next_action summary contains empty runner quotes: %q", act.Summary)
			}
		}
	})
}
