package aquarun

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestShiftLeftWatchdogStateMachineMatrix(t *testing.T) {
	t.Run("pending_aqua_auto_resumes_on_unlock", func(t *testing.T) {
		offHome := t.TempDir()
		hostHome := t.TempDir()
		offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
		offHost.aquaReady = false
		offHost.aquaDetail = `user "e2e" GUI session is locked`
		localHost := newFakeHost(RunnerModeHost, "owner", 501, hostHome)

		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: offHost, RunnerModeHost: localHost}, nil)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.WatchdogHost = localHost
		mgr.WatchdogStatePath = WatchdogStatePath(hostHome)
		mgr.Sleep = func(time.Duration) {}

		seedFakeRunner(t, offHost, offHome, RunnerRecord{
			ID:          "inferyard",
			Dir:         RunnerInstallDir(offHome, "inferyard"),
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
			NoJobHooks:  true,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
		})

		engine := &WatchdogEngine{
			Manager:          mgr,
			Interval:         30 * time.Second,
			KeepAwakeEnabled: true,
			AquaWatchdog:     true,
			StatePath:        mgr.WatchdogStatePath,
			EventsPath:       mgr.EventsPath,
			KeepAwake:        &fakeKeepAwake{},
			NotifyFn:         func(RunnerView, string, string) error { return nil },
		}

		if err := engine.Step(); err != nil {
			t.Fatalf("locked Step failed: %v", err)
		}
		if len(offHost.bootstrapped)+len(offHost.kickstarts) != 0 {
			t.Fatalf("must not start while locked: bootstraps=%d kickstarts=%d", len(offHost.bootstrapped), len(offHost.kickstarts))
		}
		key := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "inferyard")
		if !engine.State().Runners[key].PendingAquaResume {
			t.Fatalf("expected PendingAquaResume=true while locked: %+v", engine.State().Runners[key])
		}

		offHost.aquaReady = true
		offHost.aquaDetail = "unlocked"
		if err := engine.Step(); err != nil {
			t.Fatalf("unlocked Step failed: %v", err)
		}
		if len(offHost.bootstrapped)+len(offHost.kickstarts) != 1 || engine.State().Runners[key].State != RunnerStateRunningIdle {
			t.Fatalf("pending_aqua runner must auto-start once Aqua unlocks: starts=%d rs=%+v", len(offHost.bootstrapped)+len(offHost.kickstarts), engine.State().Runners[key])
		}
		events, _ := ReadRunnerEvents(mgr.EventsPath, 0)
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
		offHome := t.TempDir()
		hostHome := t.TempDir()
		offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
		offHost.aquaReady = false
		offHost.aquaDetail = "locked"
		localHost := newFakeHost(RunnerModeHost, "owner", 501, hostHome)

		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: offHost, RunnerModeHost: localHost}, nil)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.WatchdogHost = localHost
		mgr.WatchdogStatePath = WatchdogStatePath(hostHome)
		mgr.Sleep = func(time.Duration) {}

		seedFakeRunner(t, offHost, offHome, RunnerRecord{
			ID:          "inferyard",
			Dir:         RunnerInstallDir(offHome, "inferyard"),
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
			NoJobHooks:  true,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
		})

		newEngine := func() *WatchdogEngine {
			e := &WatchdogEngine{
				Manager:          mgr,
				Interval:         30 * time.Second,
				KeepAwakeEnabled: true,
				AquaWatchdog:     true,
				StatePath:        mgr.WatchdogStatePath,
				EventsPath:       mgr.EventsPath,
				KeepAwake:        &fakeKeepAwake{},
				NotifyFn:         func(RunnerView, string, string) error { return nil },
			}
			e.LoadInitialState()
			return e
		}

		e1 := newEngine()
		if err := e1.Step(); err != nil {
			t.Fatalf("e1 Step failed: %v", err)
		}
		e1.Shutdown()

		offHost.aquaReady = true
		offHost.aquaDetail = "unlocked"
		e2 := newEngine()
		if err := e2.Step(); err != nil {
			t.Fatalf("e2 Step failed: %v", err)
		}
		key := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "inferyard")
		if len(offHost.bootstrapped)+len(offHost.kickstarts) != 1 || e2.State().Runners[key].State != RunnerStateRunningIdle {
			t.Fatalf("restarted watchdog must auto-start pending_aqua runner on unlock when real scan reports stopped: starts=%d rs=%+v", len(offHost.bootstrapped)+len(offHost.kickstarts), e2.State().Runners[key])
		}
	})

	t.Run("manual_stop_persists_across_lock_and_restart", func(t *testing.T) {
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
	})

	t.Run("degraded_runner_never_bootstrapped_on_unlock", func(t *testing.T) {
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
		if err := h.RemoveAll(RunnerInstallDir(home, "broken")); err != nil {
			t.Fatal(err)
		}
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
	})

	t.Run("explicit_start_while_locked_resumes_on_unlock", func(t *testing.T) {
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
	})

	t.Run("inferred_offscreen_stop_not_promoted_by_lock_cache", func(t *testing.T) {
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
	})

	t.Run("pending_drain_natural_exit_and_unlock_while_draining", func(t *testing.T) {
		home := t.TempDir()
		h := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
		local := newFakeHost(RunnerModeHost, "owner", 501, t.TempDir())
		m, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: h, RunnerModeHost: local}, nil)
		m.FlagMode = RunnerModeOffscreen
		m.FlagUser = "e2e"
		m.WatchdogHost = local
		m.WatchdogStatePath = WatchdogStatePath(local.home)
		m.Sleep = func(time.Duration) {}

		ephemeralDir := RunnerInstallDir(home, "ephemeral-slot")
		seedFakeRunner(t, h, home, RunnerRecord{
			ID:          "ephemeral-slot",
			Dir:         ephemeralDir,
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
			NoJobHooks:  true,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			launchd:     &LaunchdStatus{Loaded: true, PID: 41, State: "running"},
		})
		h.busy[filepath.Clean(ephemeralDir)] = 4100

		stayBusyDir := RunnerInstallDir(home, "stay-busy")
		seedFakeRunner(t, h, home, RunnerRecord{
			ID:          "stay-busy",
			Dir:         stayBusyDir,
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
			NoJobHooks:  true,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			launchd:     &LaunchdStatus{Loaded: true, PID: 42, State: "running"},
		})
		h.busy[filepath.Clean(stayBusyDir)] = 4200

		notified := 0
		e := &WatchdogEngine{
			Manager:      m,
			StatePath:    m.WatchdogStatePath,
			EventsPath:   m.EventsPath,
			KeepAwake:    &fakeKeepAwake{},
			AquaWatchdog: true,
			NotifyFn:     func(RunnerView, string, string) error { notified++; return nil },
		}

		h.aquaReady = false
		h.aquaDetail = "locked"
		if err := e.Step(); err != nil {
			t.Fatalf("lock busy tick failed: %v", err)
		}
		ephKey := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "ephemeral-slot")
		busyKey := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "stay-busy")
		if !e.State().Runners[ephKey].PendingDrain || !e.State().Runners[busyKey].PendingDrain {
			t.Fatalf("expected both busy runners in PendingDrain: %+v", e.State().Runners)
		}

		delete(h.busy, filepath.Clean(ephemeralDir))
		delete(h.launchd, RunnerLabelForID("ephemeral-slot"))
		if err := e.Step(); err != nil {
			t.Fatalf("natural exit tick failed: %v", err)
		}
		if !e.State().Runners[ephKey].PausedScreenLocked || e.State().Runners[ephKey].PendingDrain || notified != 1 {
			t.Fatalf("natural exit during PendingDrain must transition to PausedScreenLocked and notify once: rs=%+v notified=%d", e.State().Runners[ephKey], notified)
		}

		h.aquaReady = true
		h.aquaDetail = "unlocked"
		if err := e.Step(); err != nil {
			t.Fatalf("unlock while draining tick failed: %v", err)
		}
		if e.State().Runners[busyKey].PendingDrain || e.State().Runners[busyKey].State != RunnerStateRunningBusy {
			t.Fatalf("unlock during PendingDrain must clear PendingDrain without stopping busy runner: %+v", e.State().Runners[busyKey])
		}
		if len(h.bootouts) != 0 {
			t.Fatalf("busy runner must never be booted out during unlock-while-draining: %v", h.bootouts)
		}
		if e.State().Runners[ephKey].State != RunnerStateRunningIdle || len(h.bootstrapped) != 1 {
			t.Fatalf("naturally exited paused runner must auto-resume on unlock: rs=%+v bootstraps=%v", e.State().Runners[ephKey], h.bootstrapped)
		}
	})
}

func TestShiftLeftWatchdogRPCBudget(t *testing.T) {
	offHome := "/Users/e2e"
	hostHome := "/Users/xd"
	offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
	localHost := newFakeHost(RunnerModeHost, "xd", 501, hostHome)

	seedFakeRunner(t, offHost, offHome, RunnerRecord{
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
	seedFakeRunner(t, localHost, hostHome, RunnerRecord{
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
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{
		RunnerModeOffscreen: offHost,
		RunnerModeHost:      localHost,
	}, nil)
	mgr.FlagMode = RunnerModeOffscreen
	mgr.FlagUser = "e2e"
	mgr.WatchdogHost = localHost
	baseFactory := mgr.HostFactory
	mgr.HostFactory = func(mode string) (RunnerHost, error) {
		if mode == RunnerModeOffscreen {
			offFactoryCalls++
		}
		return baseFactory(mode)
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
	offHost.resetRPC()
	_ = engine.Step()
	if offFactoryCalls > 1 {
		t.Fatalf("watchdog tick instantiated offscreen host %d times (want <= 1)", offFactoryCalls)
	}
	if offHost.rpcCalls > 4 {
		t.Fatalf("watchdog unlocked tick made %d offscreen RPCs (budget <= 4): %v", offHost.rpcCalls, offHost.rpcLog)
	}

	offHost.aquaReady = false
	offHost.aquaDetail = `user "e2e" GUI session is locked`
	_ = engine.Step()

	offFactoryCalls = 0
	offHost.resetRPC()
	_ = engine.Step()
	if offFactoryCalls > 1 {
		t.Fatalf("watchdog steady-state locked tick instantiated offscreen host %d times (want <= 1)", offFactoryCalls)
	}
	if offHost.rpcCalls > 2 {
		t.Fatalf("watchdog steady-state locked tick made %d offscreen RPCs (budget <= 2): %v", offHost.rpcCalls, offHost.rpcLog)
	}

	t.Run("batch_scanner_short_circuits_when_locked", func(t *testing.T) {
		batchBase := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
		rec := RunnerRecord{
			ID:          "aquarun",
			Dir:         RunnerInstallDir(offHome, "aquarun"),
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
			Label:       RunnerLabelForID("aquarun"),
		}
		seedFakeRunner(t, batchBase, offHome, rec, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			launchd:     &LaunchdStatus{Loaded: true, PID: 4242, State: "running"},
			dotRunner:   opsDotRunner("1", "aquarun", "https://github.com/sunny0826/aquarun"),
		})
		batchHost := &batchProbeFakeHost{
			fakeRunnerHost: batchBase,
			rec:            rec,
		}
		batchLocal := newFakeHost(RunnerModeHost, "xd", 501, hostHome)
		batchMgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: batchLocal}, nil)
		batchMgr.FlagMode = RunnerModeOffscreen
		batchMgr.FlagUser = "e2e"
		batchMgr.WatchdogHost = batchLocal
		batchMgr.HostFactory = func(mode string) (RunnerHost, error) {
			if mode == RunnerModeOffscreen {
				return batchHost, nil
			}
			return batchLocal, nil
		}
		batchEngine := &WatchdogEngine{
			Manager:          batchMgr,
			Interval:         30 * time.Second,
			KeepAwakeEnabled: true,
			AquaWatchdog:     true,
			StatePath:        filepath.Join(t.TempDir(), "watchdog-batch-state.json"),
			EventsPath:       batchMgr.EventsPath,
			KeepAwake:        &fakeKeepAwake{},
			NotifyFn:         func(RunnerView, string, string) error { return nil },
		}

		_ = batchEngine.Step()
		batchBase.aquaReady = false
		batchBase.aquaDetail = `user "e2e" GUI session is locked`
		_ = batchEngine.Step()

		batchHost.scanCalls = 0
		batchHost.lastSkipRemote = false
		batchBase.resetRPC()
		if err := batchEngine.Step(); err != nil {
			t.Fatalf("steady-state locked batch step failed: %v", err)
		}
		if batchHost.scanCalls != 1 || !batchHost.lastSkipRemote {
			t.Fatalf("steady-state locked batch tick must call BatchWatchdogScan once with skipRemoteWhenLocked=true, got calls=%d skip=%t", batchHost.scanCalls, batchHost.lastSkipRemote)
		}
		if batchBase.rpcCalls != 0 {
			t.Fatalf("steady-state locked batch tick must short-circuit without fallback RPCs, got %d (%v)", batchBase.rpcCalls, batchBase.rpcLog)
		}
		st, err := ReadWatchdogState(batchEngine.StatePath)
		if err != nil {
			t.Fatalf("ReadWatchdogState: %v", err)
		}
		rk := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "aquarun")
		if got := st.Runners[rk]; !got.PausedScreenLocked || got.State != RunnerStatePausedScreenLocked {
			t.Fatalf("expected cached paused_screen_locked state on skipped batch tick, got %+v", got)
		}
	})
}

func TestShiftLeftWatchdogBatchShellFramingIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home+":/bin:/usr/bin")

	scripts := map[string]string{
		"ssh":       "for last do :; done\nexec /bin/sh -c \"$last\"",
		"ioreg":     `echo '<plist><dict><key>IOConsoleUsers</key><array><dict><key>kCGSSessionUserIDKey</key><integer>502</integer><key>kCGSessionLoginDoneKey</key><true/></dict></array></dict></plist>'`,
		"launchctl": `case "$2" in gui/502) exit "$GUI_STATUS";; *) echo 'state = running'; echo 'pid = 77';; esac`,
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
		if !items[0].DirChecked || !items[0].DirExists || !items[0].PlistChecked || !items[0].PlistExists || items[0].Launchd.PID != 77 {
			t.Fatalf("expected healthy dir/plist flags and PID=77, got %+v", items[0])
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

type batchProbeFakeHost struct {
	*fakeRunnerHost
	rec            RunnerRecord
	scanCalls      int
	lastSkipRemote bool
}

func (h *batchProbeFakeHost) BatchWatchdogScan(home string, skipRemoteWhenLocked bool) (bool, string, []watchdogBatchRunner, bool, error) {
	h.scanCalls++
	h.lastSkipRemote = skipRemoteWhenLocked
	if !h.aquaReady && skipRemoteWhenLocked {
		return false, h.aquaDetail, nil, true, nil
	}
	ld := h.launchd[h.rec.Label]
	return h.aquaReady, h.aquaDetail, []watchdogBatchRunner{{
		Record:       h.rec,
		Launchd:      ld,
		DirExists:    true,
		DirChecked:   true,
		PlistExists:  true,
		PlistChecked: true,
	}}, false, nil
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

type batchFakeRunnerHost struct {
	*fakeRunnerHost
	batchCalls   int
	skippedCalls int
	failBatch    bool
}

func (h *batchFakeRunnerHost) BatchWatchdogScan(home string, skipRemoteWhenLocked bool) (bool, string, []watchdogBatchRunner, bool, error) {
	h.batchCalls++
	if h.failBatch {
		return false, "", nil, false, errors.New("simulated batch framing error")
	}
	ready, detail := h.fakeRunnerHost.AquaSessionReady()
	if !ready && skipRemoteWhenLocked {
		h.skippedCalls++
		return false, detail, nil, true, nil
	}
	paths, _ := h.fakeRunnerHost.Glob(filepath.Join(RunnerDescriptorsDir(home), "*.json"))
	items := make([]watchdogBatchRunner, 0, len(paths))
	for _, p := range paths {
		id := strings.TrimSuffix(filepath.Base(p), ".json")
		rec, err := ReadRunnerRecord(h.fakeRunnerHost, home, id)
		if err != nil {
			continue
		}
		label := strings.TrimSpace(rec.Label)
		if label == "" {
			label = RunnerLabelForID(rec.ID)
		}
		ld, _ := h.fakeRunnerHost.LaunchctlPrint(label)
		dirExists, isDir, _ := h.fakeRunnerHost.PathExists(rec.Dir)
		plistExists, _, _ := h.fakeRunnerHost.PathExists(RunnerPlistPath(home, rec.ID))
		workerPID, busy := h.fakeRunnerHost.DetectBusyWorker(rec.Dir)
		items = append(items, watchdogBatchRunner{
			Record:       rec,
			Launchd:      ld,
			DirExists:    dirExists && isDir,
			DirChecked:   true,
			PlistExists:  plistExists,
			PlistChecked: true,
			WorkerPID:    workerPID,
			WorkerBusy:   busy,
		})
	}
	return ready, detail, items, false, nil
}

func TestShiftLeftWatchdogBatchEngineIntegration(t *testing.T) {
	offHome := t.TempDir()
	hostHome := t.TempDir()
	baseOff := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)
	batchOff := &batchFakeRunnerHost{fakeRunnerHost: baseOff}
	localHost := newFakeHost(RunnerModeHost, "owner", 501, hostHome)

	seedFakeRunner(t, baseOff, offHome, RunnerRecord{
		ID:          "batch-slot",
		Dir:         RunnerInstallDir(offHome, "batch-slot"),
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
		NoJobHooks:  true,
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 55, State: "running"},
	})

	mgr := &RunnerManager{
		ConfigPath:        filepath.Join(t.TempDir(), "missing-config.json"),
		Config:            DefaultConfig(),
		FlagMode:          RunnerModeOffscreen,
		FlagUser:          "e2e",
		EventsPath:        filepath.Join(t.TempDir(), "events.jsonl"),
		WatchdogHost:      localHost,
		WatchdogStatePath: WatchdogStatePath(hostHome),
		Sleep:             func(time.Duration) {},
		HostFactory: func(mode string) (RunnerHost, error) {
			if mode == RunnerModeOffscreen {
				return batchOff, nil
			}
			return localHost, nil
		},
	}

	engine := &WatchdogEngine{
		Manager:      mgr,
		Interval:     30 * time.Second,
		AquaWatchdog: true,
		StatePath:    mgr.WatchdogStatePath,
		EventsPath:   mgr.EventsPath,
		KeepAwake:    &fakeKeepAwake{},
		NotifyFn:     func(RunnerView, string, string) error { return nil },
	}

	if err := engine.Step(); err != nil {
		t.Fatalf("unlocked batch Step failed: %v", err)
	}
	if batchOff.batchCalls != 1 || batchOff.skippedCalls != 0 {
		t.Fatalf("expected 1 non-skipped batch scan on tick 1, got calls=%d skipped=%d", batchOff.batchCalls, batchOff.skippedCalls)
	}

	baseOff.aquaReady = false
	baseOff.aquaDetail = "locked"
	if err := engine.Step(); err != nil {
		t.Fatalf("first locked batch Step failed: %v", err)
	}
	key := WatchdogRunnerKey(RunnerModeOffscreen, "e2e", "batch-slot")
	if !engine.State().Runners[key].PausedScreenLocked {
		t.Fatalf("expected paused runner on first locked tick: %+v", engine.State().Runners[key])
	}

	if err := engine.Step(); err != nil {
		t.Fatalf("steady locked batch Step failed: %v", err)
	}
	if batchOff.skippedCalls != 1 || !engine.State().Runners[key].PausedScreenLocked {
		t.Fatalf("steady locked tick must reuse locked cache via skipRemoteWhenLocked=true: skipped=%d rs=%+v", batchOff.skippedCalls, engine.State().Runners[key])
	}

	batchOff.failBatch = true
	baseOff.aquaReady = true
	baseOff.aquaDetail = "unlocked"
	if err := engine.Step(); err != nil {
		t.Fatalf("fallback Step after batch error failed: %v", err)
	}
	if engine.State().Runners[key].State != RunnerStateRunningIdle || len(baseOff.bootstrapped) != 1 {
		t.Fatalf("batch error must fall back to per-runner polling and resume on unlock: rs=%+v bootstraps=%v", engine.State().Runners[key], baseOff.bootstrapped)
	}
}
