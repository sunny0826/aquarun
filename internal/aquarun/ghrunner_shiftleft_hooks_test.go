package aquarun

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func createEphemeralVerifyBinary(t *testing.T, prefix string) string {
	t.Helper()
	f, err := os.CreateTemp("/tmp", prefix+"-*")
	if err != nil {
		t.Fatalf("create ephemeral binary in /tmp: %v", err)
	}
	path := f.Name()
	if _, err := f.WriteString("#!/bin/sh\nexit 0\n"); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		t.Fatalf("write ephemeral binary: %v", err)
	}
	if err := f.Chmod(0o755); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		t.Fatalf("chmod ephemeral binary: %v", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		t.Fatalf("close ephemeral binary: %v", err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(path); evalErr == nil && resolved != "" {
		path = resolved
	}
	t.Cleanup(func() {
		_ = os.Remove(path)
	})
	return path
}

func TestShiftLeftRunnerHookBinaryIntegrity(t *testing.T) {
	t.Run("ephemeral_binary_restart_never_persists_temp_path", func(t *testing.T) {
		tmpBin := createEphemeralVerifyBinary(t, "aquarun-verify-f82eb6c")

		home := "/Users/e2e"
		host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
		host.runFn = func(cmd string, stdin []byte) ([]byte, error) {
			if strings.Contains(cmd, tmpBin) {
				return []byte("ok"), nil
			}
			return []byte("ok"), nil
		}
		dir := RunnerInstallDir(home, "inferyard-64g-arm64")
		seedFakeRunner(t, host, home, RunnerRecord{
			ID:          "inferyard-64g-arm64",
			Dir:         dir,
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
			QoS:         RunnerQoSDefault,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   opsDotRunner("101", "inferyard-64g-arm64", "https://github.com/evolocal/inferyard"),
		})
		seedExecutableRunsvc(host, dir)

		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: host}, nil)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.AquarunBin = tmpBin
		mgr.Sleep = func(time.Duration) {}

		rec, err := mgr.Restart("inferyard-64g-arm64", false, 0, false, false)
		if err != nil || !rec.OK {
			t.Fatalf("Restart failed: err=%v rec=%+v", err, rec)
		}

		if err := os.Remove(tmpBin); err != nil {
			t.Fatalf("remove ephemeral binary: %v", err)
		}

		startScript := string(host.files[RunnerStartHookScriptPath(dir)])
		completeScript := string(host.files[RunnerCompleteHookScriptPath(dir)])
		if strings.Contains(startScript, "/tmp/") || strings.Contains(startScript, "/private/tmp/") || strings.Contains(startScript, "aquarun-verify-") {
			t.Fatalf("job-started.sh persisted ephemeral binary path:\n%s", startScript)
		}
		if strings.Contains(completeScript, "/tmp/") || strings.Contains(completeScript, "/private/tmp/") || strings.Contains(completeScript, "aquarun-verify-") {
			t.Fatalf("job-completed.sh persisted ephemeral binary path:\n%s", completeScript)
		}

		staged := RunnerStagedBinaryPath(dir)
		if !host.hasFile(staged) {
			t.Fatalf("expected ephemeral binary to be staged at %s", staged)
		}
		if perm, ok := host.FilePerm(staged); !ok || perm&0o111 == 0 {
			t.Fatalf("expected staged binary %s to be executable, perm=%o ok=%t", staged, perm, ok)
		}
		if !strings.Contains(startScript, staged) || !strings.Contains(completeScript, staged) {
			t.Fatalf("expected hooks to invoke staged binary %s:\nstart=%s\ncomplete=%s", staged, startScript, completeScript)
		}

		recordedHookChange := false
		for _, ch := range rec.Changes {
			if ch.Kind == "hook" {
				recordedHookChange = true
				break
			}
		}
		if !recordedHookChange {
			t.Fatalf("Restart rewrote hook scripts without recording a hook audit change: %+v", rec.Changes)
		}
	})

	t.Run("watchdog_start_never_persists_ephemeral_binary", func(t *testing.T) {
		tmpBin := createEphemeralVerifyBinary(t, "aquarun-verify-wd")
		home := "/Users/xd"
		host := newFakeHost(RunnerModeHost, "xd", 501, home)
		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
		mgr.WatchdogHost = host
		mgr.AquarunBin = tmpBin
		mgr.Sleep = func(time.Duration) {}

		keepTrue := true
		wdTrue := true
		rec, err := mgr.WatchdogStart(WatchdogOptions{
			KeepAwake:    &keepTrue,
			AquaWatchdog: &wdTrue,
		})
		if err != nil || !rec.OK {
			t.Fatalf("WatchdogStart failed: err=%v rec=%+v", err, rec)
		}
		plistRaw := string(host.files[WatchdogPlistPath(home)])
		if strings.Contains(plistRaw, "/tmp/") || strings.Contains(plistRaw, "/private/tmp/") || strings.Contains(plistRaw, "aquarun-verify-") {
			t.Fatalf("watchdog plist persisted ephemeral binary path:\n%s", plistRaw)
		}
	})

	t.Run("doctor_drift_and_status_catch_missing_and_ephemeral_hook_binary", func(t *testing.T) {
		home := "/Users/e2e"
		host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
		missingBin := "/private/tmp/aquarun-verify-f82eb6c"
		liveTmpBin := createEphemeralVerifyBinary(t, "aquarun-verify-live")
		host.runFn = func(cmd string, stdin []byte) ([]byte, error) {
			if strings.Contains(cmd, missingBin) {
				return nil, fmt.Errorf("missing %s", missingBin)
			}
			return []byte("ok"), nil
		}

		brokenDir := RunnerInstallDir(home, "inferyard-64g-arm64")
		seedFakeRunner(t, host, home, RunnerRecord{
			ID:          "inferyard-64g-arm64",
			Dir:         brokenDir,
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
			QoS:         RunnerQoSDefault,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   opsDotRunner("101", "inferyard-64g-arm64", "https://github.com/evolocal/inferyard"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 17025, State: "running"},
		})
		seedExecutableRunsvc(host, brokenDir)
		_ = host.WriteFile(RunnerStartHookScriptPath(brokenDir), RenderRunnerStartHookScript(missingBin, "inferyard-64g-arm64", brokenDir, RunnerSessionAqua, 30), 0o755)
		_ = host.WriteFile(RunnerCompleteHookScriptPath(brokenDir), RenderRunnerCompleteHookScript(missingBin, "inferyard-64g-arm64", brokenDir), 0o755)

		liveTmpDir := RunnerInstallDir(home, "aquarun")
		seedFakeRunner(t, host, home, RunnerRecord{
			ID:          "aquarun",
			Dir:         liveTmpDir,
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
			QoS:         RunnerQoSUtility,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   opsDotRunner("102", "aquarun", "https://github.com/sunny0826/aquarun"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 19440, State: "running"},
		})
		seedExecutableRunsvc(host, liveTmpDir)
		_ = host.WriteFile(RunnerStartHookScriptPath(liveTmpDir), RenderRunnerStartHookScript(liveTmpBin, "aquarun", liveTmpDir, RunnerSessionAqua, 30), 0o755)
		_ = host.WriteFile(RunnerCompleteHookScriptPath(liveTmpDir), RenderRunnerCompleteHookScript(liveTmpBin, "aquarun", liveTmpDir), 0o755)

		localHost := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
		gh := &GitHubClient{GHTokenFn: func(string) (string, error) { return "gh-token", nil }}
		mgr, _ := newOpsManager(t, map[string]*fakeRunnerHost{
			RunnerModeOffscreen: host,
			RunnerModeHost:      localHost,
		}, gh)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.WatchdogHost = localHost

		brokenRec, err := ReadRunnerRecord(host, home, "inferyard-64g-arm64")
		if err != nil {
			t.Fatalf("ReadRunnerRecord broken: %v", err)
		}
		brokenDrift := InspectRunnerConfigDrift(host, home, brokenRec)
		if !strings.Contains(strings.Join(brokenDrift, "\n"), missingBin) {
			t.Fatalf("InspectRunnerConfigDrift failed to catch missing hook binary %s: got %v", missingBin, brokenDrift)
		}

		liveRec, err := ReadRunnerRecord(host, home, "aquarun")
		if err != nil {
			t.Fatalf("ReadRunnerRecord liveTmp: %v", err)
		}
		liveDrift := InspectRunnerConfigDrift(host, home, liveRec)
		if !strings.Contains(strings.Join(liveDrift, "\n"), liveTmpBin) {
			t.Fatalf("InspectRunnerConfigDrift failed to catch live ephemeral hook binary %s before deletion: got %v", liveTmpBin, liveDrift)
		}

		statusRec, err := mgr.Status("inferyard-64g-arm64")
		if err != nil || statusRec.Runner == nil {
			t.Fatalf("Status failed: err=%v rec=%+v", err, statusRec)
		}
		if statusRec.Runner.State != RunnerStateDegraded {
			t.Fatalf("runner with missing hook binary must report degraded, got state=%s warnings=%v", statusRec.Runner.State, statusRec.Runner.Warnings)
		}

		report, err := mgr.Doctor()
		if err != nil {
			t.Fatalf("Doctor failed: %v", err)
		}
		if report.OK || report.ExitCode() != 1 {
			t.Fatalf("Doctor must FAIL (exit 1) when hooks reference missing or ephemeral binaries, got OK=%t checks=%+v", report.OK, report.Checks)
		}
		managedChk := findDoctorCheck(report.Checks, "Managed runners")
		if managedChk == nil || managedChk.Status != "FAIL" || !strings.Contains(managedChk.Detail, "inferyard-64g-arm64") || !strings.Contains(managedChk.Detail, "aquarun") {
			t.Fatalf("Managed runners check must FAIL naming both broken and ephemeral-hook runners, got %+v", managedChk)
		}
		hooksChk := findDoctorCheck(report.Checks, "Runner QoS & hooks")
		if hooksChk == nil || hooksChk.Status != "FAIL" {
			t.Fatalf("Runner QoS & hooks check must FAIL when hook scripts are broken or ephemeral, got %+v", hooksChk)
		}
	})

	t.Run("doctor_fix_repairs_broken_hooks_and_skips_busy_runner", func(t *testing.T) {
		home := "/Users/e2e"
		host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
		missingBin := "/private/tmp/aquarun-verify-f82eb6c"
		persistentBin := "/usr/local/bin/aquarun"
		host.runFn = func(cmd string, stdin []byte) ([]byte, error) {
			if strings.Contains(cmd, missingBin) {
				return nil, fmt.Errorf("missing %s", missingBin)
			}
			return []byte("ok"), nil
		}

		idleDir := RunnerInstallDir(home, "idle-broken")
		seedFakeRunner(t, host, home, RunnerRecord{
			ID:          "idle-broken",
			Dir:         idleDir,
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   opsDotRunner("101", "idle-broken", "https://github.com/evolocal/inferyard"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 17025, State: "running"},
		})
		seedExecutableRunsvc(host, idleDir)
		_ = host.WriteFile(RunnerStartHookScriptPath(idleDir), RenderRunnerStartHookScript(missingBin, "idle-broken", idleDir, RunnerSessionAqua, 30), 0o755)
		_ = host.WriteFile(RunnerCompleteHookScriptPath(idleDir), RenderRunnerCompleteHookScript(missingBin, "idle-broken", idleDir), 0o755)

		busyDir := RunnerInstallDir(home, "busy-broken")
		seedFakeRunner(t, host, home, RunnerRecord{
			ID:          "busy-broken",
			Dir:         busyDir,
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   opsDotRunner("102", "busy-broken", "https://github.com/sunny0826/aquarun"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 19440, State: "running"},
		})
		seedExecutableRunsvc(host, busyDir)
		host.busy[filepath.Clean(busyDir)] = 9999
		_ = host.WriteFile(RunnerStartHookScriptPath(busyDir), RenderRunnerStartHookScript(missingBin, "busy-broken", busyDir, RunnerSessionAqua, 30), 0o755)
		_ = host.WriteFile(RunnerCompleteHookScriptPath(busyDir), RenderRunnerCompleteHookScript(missingBin, "busy-broken", busyDir), 0o755)

		localHost := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
		gh := &GitHubClient{GHTokenFn: func(string) (string, error) { return "gh-token", nil }}
		mgr, _ := newOpsManager(t, map[string]*fakeRunnerHost{
			RunnerModeOffscreen: host,
			RunnerModeHost:      localHost,
		}, gh)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.WatchdogHost = localHost
		mgr.AquarunBin = persistentBin

		after, err := mgr.DoctorFix()
		if err != nil {
			t.Fatalf("DoctorFix failed: %v", err)
		}
		idleStart := string(host.files[RunnerStartHookScriptPath(idleDir)])
		if !strings.Contains(idleStart, persistentBin) || strings.Contains(idleStart, missingBin) {
			t.Fatalf("DoctorFix must repair idle runner hooks to %s, got:\n%s", persistentBin, idleStart)
		}
		busyStart := string(host.files[RunnerStartHookScriptPath(busyDir)])
		if !strings.Contains(busyStart, missingBin) {
			t.Fatalf("DoctorFix must not mutate hooks of a busy runner, got:\n%s", busyStart)
		}
		if len(after.Fixed) == 0 || !strings.Contains(strings.Join(after.Fixed, "\n"), "idle-broken") {
			t.Fatalf("expected DoctorFix report.Fixed to include idle-broken, got %v", after.Fixed)
		}
	})

	t.Run("self_executable_ephemeral_without_configured_bin_stages_cleanly", func(t *testing.T) {
		tmpBin := createEphemeralVerifyBinary(t, "aquarun-verify-selfexe")
		prevSelf := selfExecutableFn
		selfExecutableFn = func() (string, error) { return tmpBin, nil }
		defer func() { selfExecutableFn = prevSelf }()

		home := "/Users/e2e"
		host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
		dir := RunnerInstallDir(home, "self-test")
		seedFakeRunner(t, host, home, RunnerRecord{
			ID:          "self-test",
			Dir:         dir,
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   opsDotRunner("103", "self-test", "https://github.com/acme/demo"),
		})
		seedExecutableRunsvc(host, dir)

		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: host}, nil)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.AquarunBin = ""
		mgr.Sleep = func(time.Duration) {}

		rec, err := mgr.Restart("self-test", false, 0, false, false)
		if err != nil || !rec.OK {
			t.Fatalf("Restart with empty AquarunBin and ephemeral selfExecutableFn failed: err=%v rec=%+v", err, rec)
		}
		staged := RunnerStagedBinaryPath(dir)
		if !host.hasFile(staged) {
			t.Fatalf("expected binary staged at %s", staged)
		}
		if got := string(host.files[RunnerStartHookScriptPath(dir)]); !strings.Contains(got, staged) || strings.Contains(got, "/tmp/") {
			t.Fatalf("unexpected start hook:\n%s", got)
		}
	})

	t.Run("parse_hook_binary_and_ephemeral_classification", func(t *testing.T) {
		parseCases := []struct {
			name   string
			script string
			want   string
			wantOK bool
		}{
			{
				name:   "exec_single_quoted",
				script: "#!/bin/sh\nexec '/private/tmp/aquarun-verify-f82eb6c' runner hook start --id 'x'\n",
				want:   "/private/tmp/aquarun-verify-f82eb6c",
				wantOK: true,
			},
			{
				name:   "complete_with_spaces_and_single_quote",
				script: "#!/bin/sh\n'/Users/o'\\''malley/My Bin/aquarun' runner hook complete --id 'x' || true\nexit 0\n",
				want:   "/Users/o'malley/My Bin/aquarun",
				wantOK: true,
			},
			{
				name:   "bare_command",
				script: "#!/bin/sh\nexec aquarun runner hook start --id demo\n",
				want:   "aquarun",
				wantOK: true,
			},
			{
				name:   "empty_script",
				script: "#!/bin/sh\n\n",
				want:   "",
				wantOK: false,
			},
		}
		for _, tc := range parseCases {
			got, ok := ParseRunnerHookBinary([]byte(tc.script))
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("%s: got (%q, %t), want (%q, %t)", tc.name, got, ok, tc.want, tc.wantOK)
			}
		}

		for _, ephemeralPath := range []string{
			"/tmp/aquarun-verify-abc",
			"/private/tmp/aquarun-verify-f82eb6c",
			"/var/tmp/aquarun-test",
			"/private/var/tmp/aquarun-test",
			"/var/folders/b6/xyz/T/go-build12345/b001/exe/aquarun",
			"/Users/xd/Library/Caches/go-build/01/aquarun",
		} {
			if !IsEphemeralBinaryPath(ephemeralPath) {
				t.Fatalf("expected %q to be classified as ephemeral", ephemeralPath)
			}
		}
		for _, persistentPath := range []string{
			"/Users/xd/.local/bin/aquarun",
			"/opt/homebrew/bin/aquarun",
			"/usr/local/bin/aquarun",
			"/Users/e2e/.local/share/aquarun/runners/demo/_aquarun/bin/aquarun",
		} {
			if IsEphemeralBinaryPath(persistentPath) {
				t.Fatalf("expected %q to be classified as persistent", persistentPath)
			}
		}
	})

	t.Run("non_executable_hook_missing_script_and_ephemeral_watchdog_detected_and_repaired", func(t *testing.T) {
		home := "/Users/xd"
		host := newFakeHost(RunnerModeHost, "xd", 501, home)
		dir := RunnerInstallDir(home, "local-bad")
		seedFakeRunner(t, host, home, RunnerRecord{
			ID:          "local-bad",
			Dir:         dir,
			Mode:        RunnerModeHost,
			User:        "xd",
			SessionType: RunnerSessionAqua,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   opsDotRunner("201", "local-bad", "https://github.com/acme/demo"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 8001, State: "running"},
		})
		seedExecutableRunsvc(host, dir)
		_ = host.WriteFile(filepath.Join(dir, ".env"), []byte(EnvHookJobStarted+"="+RunnerStartHookScriptPath(dir)+"\n"+EnvHookJobCompleted+"="+RunnerCompleteHookScriptPath(dir)+"\n"), 0o600)
		_ = host.WriteFile(RunnerStartHookScriptPath(dir), RenderRunnerStartHookScript("/usr/local/bin/aquarun", "local-bad", dir, RunnerSessionAqua, 30), 0o644)

		badWD := BuildWatchdogLaunchAgentPlist(WatchdogPlistSpec{
			BinaryPath:   "/private/tmp/aquarun-verify-wd",
			HomeDir:      home,
			IntervalSec:  30,
			KeepAwake:    true,
			AquaWatchdog: true,
			LogPath:      WatchdogLogPath(home),
		})
		_ = host.WriteFile(WatchdogPlistPath(home), badWD, 0o644)
		host.launchd[WatchdogLabel] = LaunchdStatus{Loaded: true, PID: 9002, State: "running"}

		gh := &GitHubClient{GHTokenFn: func(string) (string, error) { return "gh-token", nil }}
		mgr, _ := newOpsManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
		mgr.WatchdogHost = host
		mgr.AquarunBin = "/usr/local/bin/aquarun"
		mgr.Sleep = func(time.Duration) {}

		report, err := mgr.Doctor()
		if err != nil {
			t.Fatalf("Doctor failed: %v", err)
		}
		if report.OK || report.ExitCode() != 1 {
			t.Fatalf("expected FAIL for non-executable start hook, missing complete hook, and ephemeral watchdog plist: %+v", report.Checks)
		}
		managedChk := findDoctorCheck(report.Checks, "Managed runners")
		if managedChk == nil || managedChk.Status != "FAIL" || !strings.Contains(managedChk.Detail, "not executable") || !strings.Contains(managedChk.Detail, "job-completed.sh missing") {
			t.Fatalf("unexpected Managed runners check: %+v", managedChk)
		}
		wdChk := findDoctorCheck(report.Checks, "Aqua watchdog")
		if wdChk == nil || wdChk.Status != "FAIL" || !strings.Contains(wdChk.Detail, "/private/tmp/aquarun-verify-wd") {
			t.Fatalf("expected Aqua watchdog FAIL for ephemeral binary, got %+v", wdChk)
		}

		fixedReport, err := mgr.DoctorFix()
		if err != nil {
			t.Fatalf("DoctorFix failed: %v", err)
		}
		if !fixedReport.OK || fixedReport.ExitCode() != 0 {
			t.Fatalf("expected DoctorFix to make report healthy, got %+v", fixedReport)
		}
		if strings.Contains(string(host.files[WatchdogPlistPath(home)]), "/private/tmp/") {
			t.Fatalf("DoctorFix did not repair watchdog plist binary:\n%s", string(host.files[WatchdogPlistPath(home)]))
		}
	})

	t.Run("upgrade_refresh_managed_runner_hooks_heals_ephemeral_and_skips_busy", func(t *testing.T) {
		home := "/Users/e2e"
		host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
		missingBin := "/private/tmp/aquarun-verify-f82eb6c"
		persistentBin := "/Users/xd/.local/bin/aquarun"
		host.runFn = func(cmd string, stdin []byte) ([]byte, error) {
			if strings.Contains(cmd, missingBin) {
				return nil, fmt.Errorf("missing %s", missingBin)
			}
			return []byte("ok"), nil
		}

		idleDir := RunnerInstallDir(home, "inferyard-64g-arm64")
		seedFakeRunner(t, host, home, RunnerRecord{
			ID:          "inferyard-64g-arm64",
			Dir:         idleDir,
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   opsDotRunner("101", "inferyard-64g-arm64", "https://github.com/evolocal/inferyard"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 17025, State: "running"},
		})
		_ = host.WriteFile(RunnerStartHookScriptPath(idleDir), RenderRunnerStartHookScript(missingBin, "inferyard-64g-arm64", idleDir, RunnerSessionAqua, 30), 0o755)
		_ = host.WriteFile(RunnerCompleteHookScriptPath(idleDir), RenderRunnerCompleteHookScript(missingBin, "inferyard-64g-arm64", idleDir), 0o755)

		busyDir := RunnerInstallDir(home, "aquarun")
		seedFakeRunner(t, host, home, RunnerRecord{
			ID:          "aquarun",
			Dir:         busyDir,
			Mode:        RunnerModeOffscreen,
			User:        "e2e",
			SessionType: RunnerSessionAqua,
		}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   opsDotRunner("102", "aquarun", "https://github.com/sunny0826/aquarun"),
			launchd:     &LaunchdStatus{Loaded: true, PID: 19440, State: "running"},
		})
		host.busy[filepath.Clean(busyDir)] = 8888
		_ = host.WriteFile(RunnerStartHookScriptPath(busyDir), RenderRunnerStartHookScript(missingBin, "aquarun", busyDir, RunnerSessionAqua, 30), 0o755)
		_ = host.WriteFile(RunnerCompleteHookScriptPath(busyDir), RenderRunnerCompleteHookScript(missingBin, "aquarun", busyDir), 0o755)

		mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: host}, nil)
		mgr.FlagMode = RunnerModeOffscreen
		mgr.FlagUser = "e2e"
		mgr.Actor = "upgrade"
		mgr.AquarunBin = persistentBin

		var out bytes.Buffer
		refreshed := mgr.RefreshManagedRunnerHooks(&out)
		if len(refreshed) != 1 || refreshed[0] != "inferyard-64g-arm64" {
			t.Fatalf("expected only idle runner refreshed, got %v (out=%q)", refreshed, out.String())
		}
		if !strings.Contains(string(host.files[RunnerStartHookScriptPath(idleDir)]), persistentBin) {
			t.Fatalf("expected idle runner hook refreshed to %s, got:\n%s", persistentBin, string(host.files[RunnerStartHookScriptPath(idleDir)]))
		}
		if !strings.Contains(string(host.files[RunnerStartHookScriptPath(busyDir)]), missingBin) {
			t.Fatalf("busy runner hook must not be mutated during upgrade")
		}
		if !strings.Contains(out.String(), "busy runner aquarun") {
			t.Fatalf("expected warning for skipped busy runner, got %q", out.String())
		}
	})

	t.Run("real_local_host_staged_hook_survives_ephemeral_binary_deletion", func(t *testing.T) {
		tmpBin := createEphemeralVerifyBinary(t, "aquarun-verify-real")
		home := t.TempDir()
		dir := RunnerInstallDir(home, "real-local")
		host := &localRunnerHost{user: CurrentUsername(), uid: os.Getuid(), home: home}
		if err := host.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir runner dir: %v", err)
		}

		changes, err := syncRunnerHookScripts(host, dir, tmpBin, "real-local", RunnerSessionAqua, 30)
		if err != nil || len(changes) == 0 {
			t.Fatalf("syncRunnerHookScripts failed: err=%v changes=%+v", err, changes)
		}
		if err := os.Remove(tmpBin); err != nil {
			t.Fatalf("remove ephemeral binary: %v", err)
		}

		rec := RunnerRecord{
			ID:          "real-local",
			Dir:         dir,
			Mode:        RunnerModeHost,
			User:        host.User(),
			SessionType: RunnerSessionAqua,
		}
		if issues := InspectRunnerHookIssues(host, home, rec); len(issues) != 0 {
			t.Fatalf("expected zero hook issues after deleting original ephemeral binary, got %+v", issues)
		}
		staged := RunnerStagedBinaryPath(dir)
		if !runnerBinaryExecutable(host, staged) {
			t.Fatalf("expected staged binary %s to remain executable on disk", staged)
		}
	})
}
