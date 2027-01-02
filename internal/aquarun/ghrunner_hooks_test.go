package aquarun

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestContractRunnerJobHooksSafety(t *testing.T) {
	t.Run("hook_start_readonly_and_screen_lock", func(t *testing.T) {
		dir := t.TempDir()
		workMarker := filepath.Join(dir, "_work", "_temp", "keep.txt")
		if err := os.MkdirAll(filepath.Dir(workMarker), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(workMarker, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
		ghEnv := filepath.Join(t.TempDir(), "github_env")

		rec, rc := RunHookStart(HookStartOptions{
			ID:            "demo",
			RunnerDir:     dir,
			SessionType:   RunnerSessionAqua,
			MinFreeDiskGB: 30,
			EventsPath:    eventsPath,
			GitHubEnvPath: ghEnv,
			Now:           func() time.Time { return time.Unix(1700000000, 0) },
			AquaCheckFn:   func() (bool, string) { return true, "unlocked" },
			DiskFreeFn:    func(string) (uint64, error) { return 12 << 30, nil },
		})
		if rc != 0 || !rec.OK || rec.Status != "warn" {
			t.Fatalf("low disk hook start must warn and exit 0, got rc=%d rec=%+v", rc, rec)
		}
		if len(rec.Warnings) == 0 || !strings.Contains(rec.Warnings[0], "aquarun runner clean --work --id demo") {
			t.Fatalf("expected clean hint warning, got %+v", rec.Warnings)
		}
		if _, err := os.Stat(workMarker); err != nil {
			t.Fatalf("hook start must never delete _work: %v", err)
		}
		envRaw, err := os.ReadFile(ghEnv)
		if err != nil || !strings.Contains(string(envRaw), "AQUARUN_JOB_TAG=demo-") {
			t.Fatalf("expected AQUARUN_JOB_TAG in GITHUB_ENV, got %q err=%v", string(envRaw), err)
		}
		if _, err := os.Stat(RunnerActiveJobTagPath(dir)); err != nil {
			t.Fatalf("expected active-job-tag file: %v", err)
		}

		lockedRec, lockedRC := RunHookStart(HookStartOptions{
			ID:          "demo",
			RunnerDir:   dir,
			SessionType: RunnerSessionAqua,
			EventsPath:  eventsPath,
			AquaCheckFn: func() (bool, string) { return false, "user e2e GUI session is locked" },
			DiskFreeFn:  func(string) (uint64, error) { return 100 << 30, nil },
		})
		if lockedRC == 0 || lockedRec.OK || lockedRec.Code != "screen_locked" {
			t.Fatalf("locked Aqua hook start must fail fast, got rc=%d rec=%+v", lockedRC, lockedRec)
		}

		bgRec, bgRC := RunHookStart(HookStartOptions{
			ID:          "bg",
			RunnerDir:   dir,
			SessionType: RunnerSessionBackground,
			EventsPath:  eventsPath,
			AquaCheckFn: func() (bool, string) { return false, "locked" },
			DiskFreeFn:  func(string) (uint64, error) { return 100 << 30, nil },
		})
		if bgRC != 0 || !bgRec.OK {
			t.Fatalf("background runner hook start must ignore Aqua lock, got rc=%d rec=%+v", bgRC, bgRec)
		}
	})

	t.Run("ancestor_chain_and_target_isolation", func(t *testing.T) {
		runnerDir := "/Users/e2e/.local/share/aquarun/runners/inferyard"
		procs := []HookProcessInfo{
			{PID: 1, PPID: 0, UID: 0, Command: "/sbin/launchd"},
			{PID: 50, PPID: 1, UID: 502, Command: "/bin/sh " + runnerDir + "/runsvc.sh"},
			{PID: 100, PPID: 50, UID: 502, Command: runnerDir + "/bin/Runner.Listener run", EnvText: "AQUARUN_RUNNER_ID=inferyard"},
			{PID: 200, PPID: 100, UID: 502, Command: runnerDir + "/bin/Runner.Worker spawnclient", EnvText: "AQUARUN_RUNNER_ID=inferyard GITHUB_RUN_ID=9988"},
			{PID: 300, PPID: 200, UID: 502, Command: "/bin/sh " + runnerDir + "/_aquarun/hooks/job-completed.sh", EnvText: "AQUARUN_RUNNER_ID=inferyard GITHUB_RUN_ID=9988"},
			{PID: 400, PPID: 300, UID: 502, Command: "/usr/local/bin/aquarun runner hook complete --id inferyard", EnvText: "AQUARUN_RUNNER_ID=inferyard GITHUB_RUN_ID=9988"},
			{PID: 60, PPID: 1, UID: 0, Command: "/usr/sbin/sshd -i"},
			{PID: 70, PPID: 1, UID: 502, Command: "/usr/local/bin/aquarun runner watchdog run"},
			{PID: 250, PPID: 1, UID: 502, Command: "/Users/e2e/.local/share/aquarun/runners/other/bin/Runner.Worker", EnvText: "AQUARUN_RUNNER_ID=other GITHUB_RUN_ID=7777"},
			{PID: 251, PPID: 250, UID: 502, Command: "/tmp/other-job-tool", EnvText: "AQUARUN_RUNNER_ID=other GITHUB_RUN_ID=7777"},
			{PID: 900, PPID: 1, UID: 501, Command: runnerDir + "/_work/tool", EnvText: "AQUARUN_JOB_TAG=inferyard-123"},
			{PID: 501, PPID: 1, UID: 502, Command: runnerDir + "/_work/repo/inferyardd --serve"},
			{PID: 502, PPID: 1, UID: 502, Command: "/Users/e2e/.cache/llama-server --port 8080", EnvText: "PATH=/usr/bin AQUARUN_JOB_TAG=inferyard-123"},
			{PID: 503, PPID: 1, UID: 502, Command: "/tmp/matrix-sibling-job", EnvText: "GITHUB_RUN_ID=9988 AQUARUN_RUNNER_ID=other AQUARUN_JOB_TAG=other-456"},
			{PID: 504, PPID: 1, UID: 502, Command: "/tmp/cwd-orphan", CWD: runnerDir + "/_aquarun/tmp/sub"},
			{PID: 505, PPID: 1, UID: 502, Command: "/tmp/runner-env-orphan", EnvText: "AQUARUN_RUNNER_ID=inferyard GITHUB_RUN_ID=9988"},
			{PID: 506, PPID: 1, UID: 502, Command: "/usr/bin/sleep 60", EnvText: "HOME=/Users/e2e"},
			{PID: 507, PPID: 1, UID: 502, Command: "/tmp/matrix-untagged-sibling", EnvText: "GITHUB_RUN_ID=9988"},
		}
		victims := SelectOrphanProcesses(procs, 400, 502, "inferyard", runnerDir, "inferyard-123")
		gotPIDs := make([]int, 0, len(victims))
		for _, v := range victims {
			gotPIDs = append(gotPIDs, v.PID)
		}
		wantPIDs := []int{505, 504, 502, 501}
		if !slices.Equal(gotPIDs, wantPIDs) {
			t.Fatalf("victims=%v want %v", gotPIDs, wantPIDs)
		}
	})

	t.Run("hdiutil_dmg_path_isolation", func(t *testing.T) {
		runnerDir := "/Users/e2e/.local/share/aquarun/runners/inferyard"
		plist := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>images</key>
  <array>
    <dict>
      <key>image-path</key><string>/tmp/test1.dmg</string>
      <key>system-entities</key>
      <array>
        <dict><key>dev-entry</key><string>/dev/disk4</string></dict>
        <dict><key>dev-entry</key><string>/dev/disk4s1</string><key>mount-point</key><string>` + runnerDir + `/_aquarun/tmp/test-mount</string></dict>
      </array>
    </dict>
    <dict>
      <key>image-path</key><string>/tmp/test2.dmg</string>
      <key>system-entities</key>
      <array>
        <dict><key>dev-entry</key><string>/dev/disk5s1</string><key>mount-point</key><string>` + runnerDir + `/_work/app/mnt</string></dict>
      </array>
    </dict>
    <dict>
      <key>image-path</key><string>/tmp/host.dmg</string>
      <key>system-entities</key>
      <array>
        <dict><key>dev-entry</key><string>/dev/disk6s1</string><key>mount-point</key><string>/Volumes/UserVolume</string></dict>
      </array>
    </dict>
    <dict>
      <key>image-path</key><string>/tmp/mixed.dmg</string>
      <key>system-entities</key>
      <array>
        <dict><key>dev-entry</key><string>/dev/disk7s1</string><key>mount-point</key><string>` + runnerDir + `/_aquarun/tmp/m1</string></dict>
        <dict><key>dev-entry</key><string>/dev/disk7s2</string><key>mount-point</key><string>/Volumes/MixedHost</string></dict>
      </array>
    </dict>
  </array>
</dict>
</plist>`)
		targets, err := SelectRunnerDMGDetachTargets(plist, runnerDir)
		if err != nil {
			t.Fatalf("SelectRunnerDMGDetachTargets: %v", err)
		}
		want := []string{
			runnerDir + "/_aquarun/tmp/test-mount",
			runnerDir + "/_work/app/mnt",
		}
		if !slices.Equal(targets, want) {
			t.Fatalf("dmg targets=%v want %v", targets, want)
		}
	})

	t.Run("hook_complete_kills_detaches_cleans_and_always_exits_0", func(t *testing.T) {
		dir := t.TempDir()
		tmpDir := RunnerIsolatedTmpDir(dir)
		cacheFile := filepath.Join(RunnerIsolatedCacheDir(dir), "keep-cache")
		workFile := filepath.Join(dir, "_work", "keep-work")
		for _, p := range []string{
			filepath.Join(tmpDir, "temp-artifact.txt"),
			cacheFile,
			workFile,
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		eventsPath := filepath.Join(t.TempDir(), "events.jsonl")
		var signals []string
		alive := map[int]bool{601: true, 602: true}
		var detachCalls []string
		rec, rc := RunHookComplete(HookCompleteOptions{
			ID:         "demo",
			RunnerDir:  dir,
			EventsPath: eventsPath,
			SelfPID:    400,
			TargetUID:  502,
			JobTag:     "demo-1",
			Sleep:      func(time.Duration) {},
			ListProcsFn: func(int) ([]HookProcessInfo, error) {
				return []HookProcessInfo{
					{PID: 400, PPID: 200, UID: 502, Command: "aquarun runner hook complete"},
					{PID: 200, PPID: 1, UID: 502, Command: "Runner.Worker"},
					{PID: 601, PPID: 1, UID: 502, Command: "/tmp/graceful", EnvText: "AQUARUN_JOB_TAG=demo-1"},
					{PID: 602, PPID: 1, UID: 502, Command: "/tmp/stubborn", EnvText: "AQUARUN_JOB_TAG=demo-1"},
				}, nil
			},
			SignalFn: func(pid int, sig syscall.Signal) error {
				signals = append(signals, sig.String())
				if pid == 601 && sig == syscall.SIGTERM {
					alive[601] = false
				}
				if pid == 602 && sig == syscall.SIGKILL {
					alive[602] = false
				}
				return nil
			},
			AliveFn: func(pid int) bool { return alive[pid] },
			HdiutilInfoFn: func() ([]byte, error) {
				return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>images</key><array><dict><key>system-entities</key><array>
<dict><key>mount-point</key><string>` + filepath.Join(tmpDir, "dmg-mnt") + `</string></dict>
</array></dict></array></dict></plist>`), nil
			},
			DetachDMGFn: func(target string, force bool) error {
				if !force {
					detachCalls = append(detachCalls, "normal:"+target)
					return errors.New("resource busy")
				}
				detachCalls = append(detachCalls, "force:"+target)
				return nil
			},
		})
		if rc != 0 || !rec.OK {
			t.Fatalf("hook complete must exit 0, got rc=%d rec=%+v", rc, rec)
		}
		if alive[601] || alive[602] {
			t.Fatalf("expected all orphans terminated, alive=%v signals=%v", alive, signals)
		}
		if len(detachCalls) != 2 || !strings.HasPrefix(detachCalls[0], "normal:") || !strings.HasPrefix(detachCalls[1], "force:") {
			t.Fatalf("expected detach then detach -force, got %v", detachCalls)
		}
		if entries, err := os.ReadDir(tmpDir); err != nil || len(entries) != 0 {
			t.Fatalf("expected empty _aquarun/tmp, got entries=%v err=%v", entries, err)
		}
		if _, err := os.Stat(cacheFile); err != nil {
			t.Fatalf("_aquarun/cache must remain untouched: %v", err)
		}
		if _, err := os.Stat(workFile); err != nil {
			t.Fatalf("_work must remain untouched: %v", err)
		}
		events, err := ReadRunnerEvents(eventsPath, 10)
		if err != nil || len(events) != 1 || events[0].Action != "hook_complete" {
			t.Fatalf("expected hook_complete audit event, got %+v err=%v", events, err)
		}

		failRec, failRC := RunHookComplete(HookCompleteOptions{
			ID:            "demo",
			RunnerDir:     dir,
			EventsPath:    eventsPath,
			ListProcsFn:   func(int) ([]HookProcessInfo, error) { return nil, errors.New("ps boom") },
			HdiutilInfoFn: func() ([]byte, error) { return nil, errors.New("hdiutil boom") },
			CleanTmpFn:    func(string) (int, error) { return 0, errors.New("rm boom") },
		})
		if failRC != 0 || failRec.ExitCode != 0 || len(failRec.Warnings) < 3 {
			t.Fatalf("hook complete must always exit 0 even when all cleanup steps fail, got rc=%d rec=%+v", failRC, failRec)
		}
	})
}

func TestAddRegistersHooksAndHistoryMergesOffscreenEvents(t *testing.T) {
	home := t.TempDir()
	host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	tarBytes := makeRunnerTarGz(t)
	gh, _ := newReleaseGitHubForOps(t, tarBytes)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: host}, gh)
	mgr.FlagMode = RunnerModeOffscreen
	mgr.FlagUser = "e2e"

	stubBin := filepath.Join(t.TempDir(), "aquarun-stub")
	stubScript := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$AQUARUN_HOOK_ARGS_FILE\"\nexit \"${AQUARUN_HOOK_EXIT:-0}\"\n"
	if err := os.WriteFile(stubBin, []byte(stubScript), 0o755); err != nil {
		t.Fatal(err)
	}
	mgr.AquarunBin = stubBin

	rec, err := mgr.Add(AddOptions{
		ID:           "hooked",
		URL:          "https://github.com/acme/demo",
		TokenOptions: TokenOptions{Token: "TOK123"},
	})
	if err != nil || !rec.OK {
		t.Fatalf("add hooked runner failed: err=%v rec=%+v", err, rec)
	}
	dir := RunnerInstallDir(home, "hooked")
	startPath := RunnerStartHookScriptPath(dir)
	completePath := RunnerCompleteHookScriptPath(dir)
	stagedBin := RunnerStagedBinaryPath(dir)
	startBin, startOK := ParseRunnerHookBinary(host.files[startPath])
	completeBin, completeOK := ParseRunnerHookBinary(host.files[completePath])
	if !startOK || startBin != stagedBin || !completeOK || completeBin != stagedBin {
		t.Fatalf("unexpected hook binaries: start=(%q,%t) complete=(%q,%t) want %q", startBin, startOK, completeBin, completeOK, stagedBin)
	}
	for _, p := range []string{stagedBin, startPath, completePath} {
		data, exists := host.files[p]
		if !exists {
			t.Fatalf("expected installed hook artifact %s", p)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runHookScript := func(scriptPath, exitCode string) ([]string, error) {
		argsFile := filepath.Join(t.TempDir(), "args.txt")
		cmd := exec.Command("/bin/sh", scriptPath)
		cmd.Env = append(os.Environ(), "AQUARUN_HOOK_ARGS_FILE="+argsFile, "AQUARUN_HOOK_EXIT="+exitCode)
		_, runErr := cmd.CombinedOutput()
		rawArgs, readErr := os.ReadFile(argsFile)
		if readErr != nil {
			t.Fatalf("hook script %s did not invoke stub binary: runErr=%v readErr=%v", scriptPath, runErr, readErr)
		}
		trimmed := strings.TrimSuffix(string(rawArgs), "\n")
		if trimmed == "" {
			return nil, runErr
		}
		return strings.Split(trimmed, "\n"), runErr
	}

	gotStartArgs, startErr := runHookScript(startPath, "0")
	wantStartArgs := []string{"runner", "hook", "start", "--id", "hooked", "--runner-dir", dir, "--session-type", RunnerSessionAqua, "--min-free-disk-gb", "30"}
	if startErr != nil || !slices.Equal(gotStartArgs, wantStartArgs) {
		t.Fatalf("start hook execution mismatch: err=%v got=%v want=%v", startErr, gotStartArgs, wantStartArgs)
	}
	if _, failErr := runHookScript(startPath, "17"); failErr == nil {
		t.Fatal("start hook must propagate non-zero exit code")
	}

	gotCompleteArgs, completeErr := runHookScript(completePath, "17")
	wantCompleteArgs := []string{"runner", "hook", "complete", "--id", "hooked", "--runner-dir", dir}
	if completeErr != nil || !slices.Equal(gotCompleteArgs, wantCompleteArgs) {
		t.Fatalf("complete hook must swallow failing binary exit status and pass complete args: err=%v got=%v want=%v", completeErr, gotCompleteArgs, wantCompleteArgs)
	}
	dotEnv := ParseDotEnv(string(host.files[filepath.Join(dir, ".env")]))
	if dotEnv[EnvHookJobStarted] != RunnerStartHookScriptPath(dir) ||
		dotEnv[EnvHookJobCompleted] != RunnerCompleteHookScriptPath(dir) ||
		dotEnv[EnvAquarunRunnerID] != "hooked" {
		t.Fatalf(".env missing hook registrations: %+v", dotEnv)
	}

	optOut, err := mgr.Add(AddOptions{
		ID:           "nohooks",
		URL:          "https://github.com/acme/demo",
		NoJobHooks:   true,
		TokenOptions: TokenOptions{Token: "TOK123"},
	})
	if err != nil || !optOut.OK {
		t.Fatalf("add no-hooks failed: err=%v rec=%+v", err, optOut)
	}
	dir2 := RunnerInstallDir(home, "nohooks")
	dotEnv2 := ParseDotEnv(string(host.files[filepath.Join(dir2, ".env")]))
	if host.hasFile(RunnerStartHookScriptPath(dir2)) || dotEnv2[EnvHookJobStarted] != "" || dotEnv2[EnvHookJobCompleted] != "" {
		t.Fatalf("--no-job-hooks must not register hook scripts or env: %+v", dotEnv2)
	}

	remoteEventsPath := filepath.Join(home, ".local", "share", "aquarun", "runner-events.jsonl")
	host.files[remoteEventsPath] = []byte(`{"time":"2026-12-30T02:00:00Z","actor":"hook","action":"hook_complete","runner_id":"hooked","status":"ok","message":"Post-job hook completed"}` + "\n")
	hist, err := mgr.History(20)
	if err != nil || !hist.OK {
		t.Fatalf("history failed: err=%v rec=%+v", err, hist)
	}
	foundRemote := false
	for _, ev := range hist.Events {
		if ev.Action == "hook_complete" && ev.RunnerID == "hooked" {
			foundRemote = true
		}
	}
	if !foundRemote {
		t.Fatalf("history must merge offscreen hook events: %+v", hist.Events)
	}
}

func TestHookEnvProbeHelper(t *testing.T) {
	if os.Getenv("AQUARUN_TEST_SLEEP_HELPER") == "1" {
		time.Sleep(30 * time.Second)
		return
	}
	if target := os.Getenv("AQUARUN_TEST_EVENT_FILE"); target != "" {
		if err := AppendRunnerEvent(target, RunnerEvent{
			Actor:    "hook",
			Action:   "hook_start",
			RunnerID: os.Getenv("AQUARUN_TEST_EVENT_ID"),
			Status:   "ok",
			Message:  "concurrent write " + os.Getenv("AQUARUN_TEST_EVENT_ID"),
		}); err != nil {
			t.Fatalf("helper append event: %v", err)
		}
	}
}

func TestDefaultListHookProcessesReadsEnvOnMacOS(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS ps -Eww test")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tag := "aquarun-ps-env-probe-tag"
	cmd := exec.Command(exe, "-test.run=^TestHookEnvProbeHelper$")
	cmd.Env = append(os.Environ(), "AQUARUN_TEST_SLEEP_HELPER=1", EnvAquarunJobTag+"="+tag, EnvAquarunRunnerID+"=probe-slot")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		procs, err := defaultListHookProcesses(os.Getuid())
		if err != nil {
			t.Fatalf("defaultListHookProcesses: %v", err)
		}
		victims := SelectOrphanProcesses(procs, os.Getpid(), os.Getuid(), "probe-slot", "", tag)
		for _, v := range victims {
			if v.PID == cmd.Process.Pid {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected child pid %d with %s=%s to be detected via ps -Eww", cmd.Process.Pid, EnvAquarunJobTag, tag)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAppendRunnerEventConcurrentCrossProcessSafe(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	eventsPath := filepath.Join(t.TempDir(), "runner-events.jsonl")
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cmd := exec.Command(exe, "-test.run=^TestHookEnvProbeHelper$")
			cmd.Env = append(os.Environ(),
				"AQUARUN_TEST_EVENT_FILE="+eventsPath,
				fmt.Sprintf("AQUARUN_TEST_EVENT_ID=slot-%d", idx),
			)
			if out, runErr := cmd.CombinedOutput(); runErr != nil {
				errs <- fmt.Errorf("worker %d: %v (%s)", idx, runErr, string(out))
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for runErr := range errs {
		t.Fatal(runErr)
	}
	events, err := ReadRunnerEvents(eventsPath, 0)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if len(events) != workers {
		t.Fatalf("lost concurrent audit events: got %d want %d (%+v)", len(events), workers, events)
	}
}
