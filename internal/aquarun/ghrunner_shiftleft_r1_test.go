package aquarun

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

type drainingBootoutHost struct {
	*fakeRunnerHost
	draining bool
	attempts int
}

func (h *drainingBootoutHost) LaunchctlBootout(label, path string) error {
	h.draining = true
	return nil
}

func (h *drainingBootoutHost) LaunchctlBootstrap(path string) error {
	h.attempts++
	if h.draining {
		return errors.New("exit status 37")
	}
	return h.fakeRunnerHost.LaunchctlBootstrap(path)
}

func TestShiftLeftWatchdogBatchShellFramingIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home+":/bin:/usr/bin")

	scripts := map[string]string{
		"ssh":       "for last do :; done\nexec /bin/sh -c \"$last\"",
		"ioreg":     `echo '<plist><dict><key>IOConsoleUsers</key><array><dict><key>kCGSSessionUserIDKey</key><integer>502</integer><key>kCGSessionLoginDoneKey</key><true/></dict></array></dict></plist>'`,
		"launchctl": `case "$2" in gui/502) exit "$GUI_STATUS";; *) echo 'pid = 77';; esac`,
		"ps":        `if [ "$(uname -s)" = "Darwin" ]; then /bin/ps "$@" | /usr/bin/awk -v p="$PPID" '$1==p'; else /bin/ps -eo pid=,args= | /usr/bin/awk -v p="$PPID" '$1==p'; fi`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(home, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	h := &sshRunnerHost{user: "e2e", home: home, uid: 502}
	local := &localRunnerHost{home: home, user: "e2e", uid: 502}
	installDir := RunnerInstallDir(home, "demo")
	if err := os.MkdirAll(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	plistPath := RunnerPlistPath(home, "demo")
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plistPath, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteRunnerRecord(local, home, RunnerRecord{
		ID:          "demo",
		Dir:         installDir,
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
	}); err != nil {
		t.Fatal(err)
	}

	for _, exitCode := range []string{"0", "1"} {
		t.Setenv("GUI_STATUS", exitCode)
		ready, _, items, _, err := h.BatchWatchdogScan(home, false)
		if err != nil {
			t.Fatalf("BatchWatchdogScan gui=%s failed: %v", exitCode, err)
		}
		if ready != (exitCode == "0") || len(items) != 1 {
			t.Fatalf("gui=%s got ready=%t items=%d", exitCode, ready, len(items))
		}
		if !items[0].DirChecked || !items[0].DirExists || !items[0].PlistChecked || !items[0].PlistExists {
			t.Fatalf("expected healthy dir/plist flags, got %+v", items[0])
		}
	}

	if err := os.RemoveAll(installDir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GUI_STATUS", "0")
	_, _, degradedItems, _, err := h.BatchWatchdogScan(home, false)
	if err != nil || len(degradedItems) != 1 {
		t.Fatalf("BatchWatchdogScan after dir removal failed: err=%v items=%d", err, len(degradedItems))
	}
	if !degradedItems[0].DirChecked || degradedItems[0].DirExists {
		t.Fatalf("expected DirExists=false after dir removal, got %+v", degradedItems[0])
	}
}

func TestShiftLeftManualStopPersistsAcrossLockAndRestart(t *testing.T) {
	home := t.TempDir()
	h := newFakeHost(RunnerModeHost, "owner", 501, home)
	m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
	m.FlagMode = RunnerModeHost
	m.WatchdogHost = h
	m.WatchdogStatePath = WatchdogStatePath(home)
	m.Sleep = func(time.Duration) {}

	seedFakeRunner(t, h, home, RunnerRecord{
		ID:          "demo",
		Dir:         RunnerInstallDir(home, "demo"),
		Mode:        RunnerModeHost,
		User:        "owner",
		SessionType: RunnerSessionAqua,
		NoJobHooks:  true,
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 33, State: "running"},
	})

	e1 := &WatchdogEngine{
		Manager:      m,
		StatePath:    m.WatchdogStatePath,
		EventsPath:   m.EventsPath,
		KeepAwake:    &fakeKeepAwake{},
		AquaWatchdog: true,
		NotifyFn:     func(RunnerView, string, string) error { return nil },
	}
	_ = e1.Step()

	rec, err := m.Stop("demo", false, 0, false, false)
	if err != nil || !rec.OK || rec.Status != RunnerStateStopped {
		t.Fatalf("Stop failed: err=%v rec=%+v", err, rec)
	}
	stored, err := ReadRunnerRecord(h, home, "demo")
	if err != nil || !stored.ManualStopped {
		t.Fatalf("Stop must persist manual_stopped=true on descriptor: err=%v rec=%+v", err, stored)
	}

	h.aquaReady = false
	h.aquaDetail = "locked"
	_ = e1.Step()
	e1.Shutdown()

	e2 := &WatchdogEngine{
		Manager:      m,
		StatePath:    e1.StatePath,
		EventsPath:   e1.EventsPath,
		KeepAwake:    &fakeKeepAwake{},
		AquaWatchdog: true,
		NotifyFn:     func(RunnerView, string, string) error { return nil },
	}
	e2.LoadInitialState()
	h.aquaReady = true
	_ = e2.Step()
	if len(h.bootstrapped) != 0 || len(h.kickstarts) != 0 {
		t.Fatalf("manually stopped runner resurrected after lock+restart+unlock: bootstraps=%d kickstarts=%d", len(h.bootstrapped), len(h.kickstarts))
	}

	startRec, err := m.Start("demo", false, false)
	if err != nil || !startRec.OK {
		t.Fatalf("explicit Start failed: err=%v rec=%+v", err, startRec)
	}
	cleared, err := ReadRunnerRecord(h, home, "demo")
	if err != nil || cleared.ManualStopped {
		t.Fatalf("explicit Start must clear manual_stopped: err=%v rec=%+v", err, cleared)
	}
}

func TestShiftLeftDegradedRunnerNeverBootstrappedOnUnlock(t *testing.T) {
	home := t.TempDir()
	h := newFakeHost(RunnerModeHost, "owner", 501, home)
	m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
	m.FlagMode = RunnerModeHost
	m.WatchdogHost = h
	m.WatchdogStatePath = WatchdogStatePath(home)

	seedFakeRunner(t, h, home, RunnerRecord{
		ID:          "broken",
		Dir:         RunnerInstallDir(home, "broken"),
		Mode:        RunnerModeHost,
		User:        "owner",
		SessionType: RunnerSessionAqua,
		NoJobHooks:  true,
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
	})
	delete(h.dirs, RunnerInstallDir(home, "broken"))
	h.aquaReady = false
	h.aquaDetail = "locked"

	e := &WatchdogEngine{
		Manager:      m,
		StatePath:    m.WatchdogStatePath,
		EventsPath:   m.EventsPath,
		KeepAwake:    &fakeKeepAwake{},
		AquaWatchdog: true,
		NotifyFn:     func(RunnerView, string, string) error { return nil },
	}
	_ = e.Step()
	h.aquaReady = true
	_ = e.Step()
	if len(h.bootstrapped) != 0 {
		t.Fatalf("degraded runner with missing dir must never be bootstrapped on unlock: %v", h.bootstrapped)
	}
	if startRec, err := m.Start("broken", false, false); err == nil || startRec.Status != RunnerStateDegraded || len(h.bootstrapped) != 0 {
		t.Fatalf("Start must reject missing dir as degraded without bootstrapping: err=%v rec=%+v", err, startRec)
	}
}

func TestShiftLeftLaunchdSlowDrainMustConfirmRealBootstrap(t *testing.T) {
	home := t.TempDir()
	h := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	local := newFakeHost(RunnerModeHost, "owner", 501, t.TempDir())
	host := &drainingBootoutHost{fakeRunnerHost: h}
	m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: h, RunnerModeHost: local}, nil)
	m.FlagMode = RunnerModeOffscreen
	m.FlagUser = "e2e"
	m.WatchdogHost = local
	m.HostFactory = func(string) (RunnerHost, error) { return host, nil }

	seedFakeRunner(t, h, home, RunnerRecord{
		ID:          "demo",
		Dir:         RunnerInstallDir(home, "demo"),
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
		NoJobHooks:  true,
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 33, State: "running"},
	})

	elapsed := time.Duration(0)
	m.Sleep = func(d time.Duration) {
		elapsed += d
		if elapsed >= time.Second && host.draining {
			host.draining = false
			delete(h.launchd, RunnerLabelForID("demo"))
		}
	}

	rec, err := m.Restart("demo", false, 0, false, false)
	if err != nil || !rec.OK {
		t.Fatalf("Restart should wait for drain and bootstrap cleanly: err=%v rec=%+v", err, rec)
	}
	if len(h.bootstrapped) != 1 || host.attempts == 0 {
		t.Fatalf("Restart must confirm an actual bootstrap after drain: bootstraps=%d attempts=%d elapsed=%v", len(h.bootstrapped), host.attempts, elapsed)
	}
}

func TestShiftLeftUpPartialFailurePreservesAuditChanges(t *testing.T) {
	home := t.TempDir()
	h := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	local := newFakeHost(RunnerModeHost, "owner", 501, t.TempDir())
	m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: h, RunnerModeHost: local}, nil)
	m.FlagMode = RunnerModeOffscreen
	m.FlagUser = "e2e"
	m.WatchdogHost = local
	m.Sleep = func(time.Duration) {}

	seedFakeRunner(t, h, home, RunnerRecord{
		ID:          "demo",
		Dir:         RunnerInstallDir(home, "demo"),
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
	h.writeErrs[RunnerPlistPath(home, "demo")] = errors.New("permission denied")

	_, err := m.Up(UpOptions{ID: "demo", URL: "sunny0826/aquarun", QoS: RunnerQoSUtility, NoConnect: true})
	if err == nil || !strings.Contains(err.Error(), "write LaunchAgent plist") {
		t.Fatalf("expected plist write error, got %v", err)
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

func TestShiftLeftStatusIgnoresStoppedOrStaleWatchdogSnapshot(t *testing.T) {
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
		"ssh":   "for last do :; done\ncase \"$last\" in *'com.apple.screensaver idleTime -int 0'*) echo ok > \"$HOME/written\";; esac",
		"ioreg": `echo '<plist><dict><key>IOConsoleUsers</key><array><dict><key>kCGSSessionUserIDKey</key><integer>` + strconv.Itoa(uid) + `</integer><key>kCGSessionLoginDoneKey</key><true/></dict></array></dict></plist>'`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(home, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r, w, _ := os.Pipe()
	origStdout := os.Stdout
	os.Stdout = w
	code := RunConnect([]string{"--user", "daemon", "--wait", "0"})
	os.Stdout = origStdout
	_ = w.Close()
	_, _ = io.ReadAll(r)
	_ = r.Close()
	if code != 0 {
		t.Fatalf("RunConnect returned %d", code)
	}
	if _, err := os.Stat(filepath.Join(home, "written")); err != nil {
		t.Fatalf("already-connected path did not disable offscreen screensaver: %v", err)
	}
}

func TestShiftLeftExplicitStartWhileLockedResumesOnUnlock(t *testing.T) {
	for _, mode := range []string{RunnerModeHost, RunnerModeOffscreen} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			user := "owner"
			uid := 501
			if mode == RunnerModeOffscreen {
				user = "e2e"
				uid = 502
			}
			h := newFakeHost(mode, user, uid, home)
			local := h
			hosts := map[string]*fakeRunnerHost{mode: h}
			if mode == RunnerModeOffscreen {
				local = newFakeHost(RunnerModeHost, "owner", 501, t.TempDir())
				hosts[RunnerModeHost] = local
			}
			m, _ := newFakeManager(t, hosts, nil)
			m.FlagMode = mode
			if mode == RunnerModeOffscreen {
				m.FlagUser = user
			}
			m.WatchdogHost = local
			m.WatchdogStatePath = WatchdogStatePath(local.home)
			m.Sleep = func(time.Duration) {}

			seedFakeRunner(t, h, home, RunnerRecord{
				ID:          "demo",
				Dir:         RunnerInstallDir(home, "demo"),
				Mode:        mode,
				User:        user,
				SessionType: RunnerSessionAqua,
				NoJobHooks:  true,
			}, seedRunnerOptions{
				createDir:   true,
				createPlist: true,
				launchd:     &LaunchdStatus{Loaded: true, PID: 33, State: "running"},
			})

			e := &WatchdogEngine{
				Manager:      m,
				StatePath:    m.WatchdogStatePath,
				EventsPath:   m.EventsPath,
				KeepAwake:    &fakeKeepAwake{},
				AquaWatchdog: true,
				NotifyFn:     func(RunnerView, string, string) error { return nil },
			}
			_ = e.Step()
			if r, err := m.Stop("demo", false, 0, false, false); err != nil || !r.OK {
				t.Fatalf("Stop failed: err=%v rec=%+v", err, r)
			}
			h.aquaReady = false
			h.aquaDetail = "locked"
			_ = e.Step()

			r, err := m.Start("demo", false, false)
			if err == nil || r.Status != RunnerStatePendingAqua {
				t.Fatalf("expected pending_aqua Start while locked, got err=%v rec=%+v", err, r)
			}
			_ = e.Step()
			if len(h.bootstrapped)+len(h.kickstarts) != 0 {
				t.Fatal("must not start while locked")
			}

			h.aquaReady = true
			_ = e.Step()
			if len(h.bootstrapped)+len(h.kickstarts) != 1 {
				t.Fatalf("explicit Start while locked must resume on unlock: starts=%d", len(h.bootstrapped)+len(h.kickstarts))
			}
		})
	}
}

func TestShiftLeftStopFailsClosedWhenDescriptorWriteDenied(t *testing.T) {
	home := t.TempDir()
	h := newFakeHost(RunnerModeHost, "owner", 501, home)
	m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: h}, nil)
	m.FlagMode = RunnerModeHost
	m.WatchdogHost = h
	m.WatchdogStatePath = WatchdogStatePath(home)
	m.Sleep = func(time.Duration) {}

	seedFakeRunner(t, h, home, RunnerRecord{
		ID:          "demo",
		Dir:         RunnerInstallDir(home, "demo"),
		Mode:        RunnerModeHost,
		User:        "owner",
		SessionType: RunnerSessionAqua,
		NoJobHooks:  true,
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 33, State: "running"},
	})
	h.writeErrs[RunnerDescriptorPath(home, "demo")] = os.ErrPermission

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
