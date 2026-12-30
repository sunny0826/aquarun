package aquarun

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type countingRunnerHost struct {
	*fakeRunnerHost
	rpcCalls int
	callLog  []string
}

func newCountingRunnerHost(base *fakeRunnerHost) *countingRunnerHost {
	return &countingRunnerHost{fakeRunnerHost: base}
}

func (h *countingRunnerHost) record(op string) {
	h.rpcCalls++
	h.callLog = append(h.callLog, op)
}

func (h *countingRunnerHost) reset() {
	h.rpcCalls = 0
	h.callLog = nil
}

func (h *countingRunnerHost) AquaSessionReady() (bool, string) {
	h.record("AquaSessionReady")
	return h.fakeRunnerHost.AquaSessionReady()
}

func (h *countingRunnerHost) ReadFile(path string) ([]byte, error) {
	h.record("ReadFile:" + filepath.Base(path))
	return h.fakeRunnerHost.ReadFile(path)
}

func (h *countingRunnerHost) PathExists(path string) (bool, bool, error) {
	h.record("PathExists:" + filepath.Base(path))
	return h.fakeRunnerHost.PathExists(path)
}

func (h *countingRunnerHost) Glob(pattern string) ([]string, error) {
	h.record("Glob:" + filepath.Base(pattern))
	return h.fakeRunnerHost.Glob(pattern)
}

func (h *countingRunnerHost) Run(shellCmd string, stdin []byte) ([]byte, error) {
	h.record("Run")
	return h.fakeRunnerHost.Run(shellCmd, stdin)
}

func (h *countingRunnerHost) LaunchctlPrint(label string) (LaunchdStatus, error) {
	h.record("LaunchctlPrint:" + label)
	return h.fakeRunnerHost.LaunchctlPrint(label)
}

func (h *countingRunnerHost) DetectBusyWorker(runnerDir string) (int, bool) {
	h.record("DetectBusyWorker")
	return h.fakeRunnerHost.DetectBusyWorker(runnerDir)
}

func TestShiftLeftWatchdogStateMachineMatrix(t *testing.T) {
	t.Run("pending_aqua_auto_resumes_on_unlock", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "watchdog-state.json")
		eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
		ka := &fakeKeepAwake{}
		unlocked := false
		state := RunnerStatePendingAqua
		starts := 0
		engine := &WatchdogEngine{
			Interval:         30 * time.Second,
			KeepAwakeEnabled: true,
			AquaWatchdog:     true,
			StatePath:        statePath,
			EventsPath:       eventsPath,
			KeepAwake:        ka,
			ScanRunnersFn: func() ([]RunnerView, []string, error) {
				return []RunnerView{{
					ID:          "inferyard",
					Mode:        RunnerModeOffscreen,
					User:        "e2e",
					SessionType: RunnerSessionAqua,
					State:       state,
				}}, nil, nil
			},
			AquaProbeFn: func(mode, user string) (bool, string) {
				if unlocked {
					return true, "unlocked"
				}
				return false, `user "e2e" GUI session is locked`
			},
			StartRunnerFn: func(id, mode, user string) (RunnerReceipt, error) {
				starts++
				state = RunnerStateRunningIdle
				return RunnerReceipt{OK: true, Status: RunnerStateRunningIdle}, nil
			},
			NotifyFn: func(RunnerView, string, string) error { return nil },
		}

		_ = engine.Step()
		if starts != 0 {
			t.Fatalf("must not start while locked, starts=%d", starts)
		}

		unlocked = true
		_ = engine.Step()
		if starts != 1 || state != RunnerStateRunningIdle {
			t.Fatalf("pending_aqua runner must auto-start once Aqua unlocks: starts=%d state=%s", starts, state)
		}
		events, _ := ReadRunnerEvents(eventsPath, 0)
		foundResume := false
		for _, ev := range events {
			if ev.Action == "watchdog_resume" && ev.RunnerID == "inferyard" {
				foundResume = true
			}
		}
		if !foundResume {
			t.Fatalf("expected watchdog_resume audit event after pending_aqua unlock, got %+v", events)
		}
	})

	t.Run("pending_aqua_survives_watchdog_restart_then_resumes", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "watchdog-state.json")
		eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
		unlocked := false
		state := RunnerStatePendingAqua
		starts := 0
		newEngine := func() *WatchdogEngine {
			e := &WatchdogEngine{
				Interval:         30 * time.Second,
				KeepAwakeEnabled: true,
				AquaWatchdog:     true,
				StatePath:        statePath,
				EventsPath:       eventsPath,
				KeepAwake:        &fakeKeepAwake{},
				ScanRunnersFn: func() ([]RunnerView, []string, error) {
					return []RunnerView{{
						ID:          "inferyard",
						Mode:        RunnerModeOffscreen,
						User:        "e2e",
						SessionType: RunnerSessionAqua,
						State:       state,
					}}, nil, nil
				},
				AquaProbeFn: func(mode, user string) (bool, string) {
					if unlocked {
						return true, "unlocked"
					}
					return false, "locked"
				},
				StartRunnerFn: func(id, mode, user string) (RunnerReceipt, error) {
					starts++
					state = RunnerStateRunningIdle
					return RunnerReceipt{OK: true, Status: RunnerStateRunningIdle}, nil
				},
				NotifyFn: func(RunnerView, string, string) error { return nil },
			}
			e.LoadInitialState()
			return e
		}

		e1 := newEngine()
		_ = e1.Step()
		e1.Shutdown()

		unlocked = true
		e2 := newEngine()
		_ = e2.Step()
		if starts != 1 || state != RunnerStateRunningIdle {
			t.Fatalf("restarted watchdog must auto-start pending_aqua runner on unlock: starts=%d state=%s", starts, state)
		}
	})

	t.Run("manually_stopped_and_degraded_never_auto_resurrected", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "watchdog-state.json")
		eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
		unlocked := true
		stoppedState := RunnerStateStopped
		degradedState := RunnerStateDegraded
		starts := map[string]int{}
		engine := &WatchdogEngine{
			Interval:         30 * time.Second,
			KeepAwakeEnabled: true,
			AquaWatchdog:     true,
			StatePath:        statePath,
			EventsPath:       eventsPath,
			KeepAwake:        &fakeKeepAwake{},
			ScanRunnersFn: func() ([]RunnerView, []string, error) {
				s := stoppedState
				if !unlocked && s == RunnerStateStopped {
					s = RunnerStatePendingAqua
				}
				return []RunnerView{
					{ID: "manual-stop", Mode: RunnerModeOffscreen, User: "e2e", SessionType: RunnerSessionAqua, State: s},
					{ID: "broken", Mode: RunnerModeOffscreen, User: "e2e", SessionType: RunnerSessionAqua, State: degradedState},
				}, nil, nil
			},
			AquaProbeFn: func(mode, user string) (bool, string) {
				if unlocked {
					return true, "unlocked"
				}
				return false, "locked"
			},
			StartRunnerFn: func(id, mode, user string) (RunnerReceipt, error) {
				starts[id]++
				return RunnerReceipt{OK: true, Status: RunnerStateRunningIdle}, nil
			},
			NotifyFn: func(RunnerView, string, string) error { return nil },
		}

		_ = engine.Step()
		unlocked = false
		_ = engine.Step()
		unlocked = true
		_ = engine.Step()
		if starts["manual-stop"] != 0 || starts["broken"] != 0 {
			t.Fatalf("manually stopped and degraded runners must never auto-start: %+v", starts)
		}
	})
}

func TestShiftLeftWatchdogRPCBudget(t *testing.T) {
	offHome := "/Users/e2e"
	hostHome := "/Users/xd"
	baseOff := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
	baseLocal := newFakeHost(RunnerModeHost, "xd", 501, hostHome)
	offHost := newCountingRunnerHost(baseOff)
	localHost := newCountingRunnerHost(baseLocal)

	seedFakeRunner(t, baseOff, offHome, RunnerRecord{
		ID:          "aquarun",
		Dir:         RunnerInstallDir(offHome, "aquarun"),
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
		Label:       RunnerLabelForID("aquarun"),
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 4242, State: "running"},
		dotRunner:   opsDotRunner("1", "aquarun", "https://github.com/sunny0826/aquarun"),
	})
	seedFakeRunner(t, baseLocal, hostHome, RunnerRecord{
		ID:          "inferyard-64g",
		Dir:         RunnerInstallDir(hostHome, "inferyard-64g"),
		Mode:        RunnerModeHost,
		User:        "xd",
		SessionType: RunnerSessionAqua,
		Label:       RunnerLabelForID("inferyard-64g"),
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 4243, State: "running"},
		dotRunner:   opsDotRunner("2", "inferyard-64g", "https://github.com/evolocal/inferyard"),
	})

	offFactoryCalls := 0
	mgr := &RunnerManager{
		ConfigPath:   filepath.Join(t.TempDir(), "missing-config.json"),
		Config:       DefaultConfig(),
		FlagMode:     RunnerModeOffscreen,
		FlagUser:     "e2e",
		EventsPath:   filepath.Join(t.TempDir(), "runner-events.jsonl"),
		WatchdogHost: localHost,
		GOARCH:       "arm64",
		GOOS:         "darwin",
		HostFactory: func(mode string) (RunnerHost, error) {
			if mode == RunnerModeOffscreen {
				offFactoryCalls++
				return offHost, nil
			}
			return localHost, nil
		},
	}

	engine := &WatchdogEngine{
		Manager:          mgr,
		Interval:         30 * time.Second,
		KeepAwakeEnabled: true,
		AquaWatchdog:     true,
		StatePath:        filepath.Join(t.TempDir(), "watchdog-state.json"),
		EventsPath:       mgr.EventsPath,
		KeepAwake:        &fakeKeepAwake{},
		NotifyFn:         func(RunnerView, string, string) error { return nil },
	}

	_ = engine.Step()

	offFactoryCalls = 0
	offHost.reset()
	_ = engine.Step()
	if offFactoryCalls > 1 {
		t.Fatalf("watchdog tick instantiated offscreen host %d times (want <= 1)", offFactoryCalls)
	}
	if offHost.rpcCalls > 4 {
		t.Fatalf("watchdog unlocked tick made %d offscreen RPCs (budget <= 4): %v", offHost.rpcCalls, offHost.callLog)
	}

	baseOff.aquaReady = false
	baseOff.aquaDetail = `user "e2e" GUI session is locked`
	_ = engine.Step()

	offFactoryCalls = 0
	offHost.reset()
	_ = engine.Step()
	if offHost.rpcCalls > 2 {
		t.Fatalf("watchdog steady-state locked tick made %d offscreen RPCs (budget <= 2): %v", offHost.rpcCalls, offHost.callLog)
	}
}

func TestParseWatchdogBatchOutput(t *testing.T) {
	prefix := "===AQB_TEST_"
	raw := prefix + "AQUA_OK\n" +
		prefix + "PS_START\n" +
		"12345 /bin/sh -c P='===AQB_'; T='TEST'; if launchctl print gui/502; then printf AQUA_OK; fi\n" +
		"99100 /Users/e2e/.local/share/aquarun/runners/aquarun/bin/Runner.Worker spawnclient\n" +
		prefix + "PS_END\n" +
		prefix + "REC_START:/Users/e2e/.local/share/aquarun/runners.d/aquarun.json\n" +
		`{"id":"aquarun","dir":"/Users/e2e/.local/share/aquarun/runners/aquarun","mode":"offscreen","user":"e2e","session_type":"Aqua","label":"local.aquarun.runner.aquarun"}` + "\n" +
		prefix + "REC_END\n" +
		prefix + "LC_LIST\n" +
		prefix + "LC_START:local.aquarun.runner.aquarun\t1\t1\n" +
		"gui/502/local.aquarun.runner.aquarun = {\n\tstate = running\n\tpid = 49158\n}\n" +
		prefix + "LC_END:0\n" +
		prefix + "BATCH_END\n"
	guiOK, items, framedOK := parseWatchdogBatchOutputWithPrefix(raw, "e2e", prefix)
	if !framedOK || !guiOK {
		t.Fatalf("expected framedOK=true guiOK=true, got framed=%t gui=%t", framedOK, guiOK)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 batched runner, got %d", len(items))
	}
	if items[0].Record.ID != "aquarun" || !items[0].Launchd.Running() || items[0].Launchd.PID != 49158 {
		t.Fatalf("unexpected batched launchd result: %+v", items[0])
	}
	if !items[0].DirChecked || !items[0].DirExists || !items[0].PlistChecked || !items[0].PlistExists || items[0].LaunchdErr {
		t.Fatalf("unexpected batched health flags: %+v", items[0])
	}
	if !items[0].WorkerBusy || items[0].WorkerPID != 99100 {
		t.Fatalf("expected busy worker pid 99100, got %+v", items[0])
	}

	rawNoGUI := prefix + "PS_START\n" +
		"12345 /bin/sh -c printf '" + prefix + "AQUA_OK'\n" +
		prefix + "PS_END\n" +
		prefix + "LC_LIST\n" +
		prefix + "BATCH_END\n"
	guiOK2, _, framedOK2 := parseWatchdogBatchOutputWithPrefix(rawNoGUI, "e2e", prefix)
	if !framedOK2 || guiOK2 {
		t.Fatalf("expected framedOK=true guiOK=false when marker only appears inside ps line, got framed=%t gui=%t", framedOK2, guiOK2)
	}

	_, _, framedOK3 := parseWatchdogBatchOutputWithPrefix(prefix+"PS_START\n", "e2e", prefix)
	if framedOK3 {
		t.Fatal("expected framedOK=false for truncated batch output")
	}
}

func TestSSHControlArgsSecurityAndBounds(t *testing.T) {
	shortHome := filepath.Join("/tmp", fmt.Sprintf("aqcm-%d", os.Getpid()))
	t.Cleanup(func() { _ = os.RemoveAll(shortHome) })
	args := sshControlArgsForHome(shortHome, "e2e", "/keys/id_e2e_local")
	if len(args) != 6 || args[1] != "ControlMaster=auto" || args[3] != "ControlPersist=60" {
		t.Fatalf("unexpected control args: %v", args)
	}
	sock := strings.TrimPrefix(args[5], "ControlPath=")
	if len(sock) >= 96 || !strings.HasPrefix(sock, filepath.Join(shortHome, ".cache", "aquarun", "ssh")+string(os.PathSeparator)) {
		t.Fatalf("unexpected control socket path %q (len=%d)", sock, len(sock))
	}
	info, err := os.Stat(filepath.Dir(sock))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("control socket dir must be 0700: err=%v perm=%o", err, info.Mode().Perm())
	}
	other := sshControlArgsForHome(shortHome, "e2e", "/keys/other_key")
	if len(other) == 6 && other[5] == args[5] {
		t.Fatalf("distinct SSH keys must not share ControlPath: %v vs %v", args, other)
	}
	longHome := "/" + strings.Repeat("a", 90)
	if got := sshControlArgsForHome(longHome, "e2e", "/keys/id_e2e_local"); got != nil {
		t.Fatalf("expected nil control args when socket path exceeds limit, got %v", got)
	}
}

func TestShiftLeftInferredOffscreenStopNotPromotedByLockCache(t *testing.T) {
	home := t.TempDir()
	h := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	local := newFakeHost(RunnerModeHost, "owner", 501, t.TempDir())
	m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: h, RunnerModeHost: local}, nil)
	m.FlagMode = RunnerModeOffscreen
	m.FlagUser = "e2e"
	m.WatchdogHost = local
	m.WatchdogStatePath = WatchdogStatePath(local.home)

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
	if err := h.LaunchctlBootout(RunnerLabelForID("demo"), RunnerPlistPath(home, "demo")); err != nil {
		t.Fatal(err)
	}
	e := &WatchdogEngine{
		Manager:      m,
		StatePath:    m.WatchdogStatePath,
		EventsPath:   m.EventsPath,
		KeepAwake:    &fakeKeepAwake{},
		AquaWatchdog: true,
		NotifyFn:     func(RunnerView, string, string) error { return nil },
	}
	for _, ready := range []bool{true, false, true} {
		h.aquaReady = ready
		if err := e.Step(); err != nil {
			t.Fatal(err)
		}
		if len(h.bootstrapped)+len(h.kickstarts) != 0 {
			t.Fatalf("unmarked stopped offscreen runner resurrected at ready=%t: bootstraps=%d kickstarts=%d", ready, len(h.bootstrapped), len(h.kickstarts))
		}
	}
}
