package aquarun

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestContractRunnerQoSPlist(t *testing.T) {
	home := t.TempDir()
	runnerDir := filepath.Join(home, ".local", "share", "aquarun", "runners", "qos-demo")

	cases := []struct {
		qos          string
		wantProcType string
		wantNice     *int64
		wantLowBGIO  bool
		wantLowIO    bool
	}{
		{qos: RunnerQoSDefault, wantProcType: "Interactive"},
		{qos: RunnerQoSUtility, wantProcType: "Background", wantNice: ptrInt64(5), wantLowBGIO: true},
		{qos: RunnerQoSBackground, wantProcType: "Background", wantNice: ptrInt64(10), wantLowIO: true},
	}

	for _, tc := range cases {
		t.Run(tc.qos, func(t *testing.T) {
			raw := BuildRunnerLaunchAgentPlist(RunnerPlistSpec{
				ID:        "qos-demo",
				RunnerDir: runnerDir,
				HomeDir:   home,
				QoS:       tc.qos,
			})
			parsed, err := parsePlistXML(raw)
			if err != nil {
				t.Fatalf("parse plist (%s): %v\n%s", tc.qos, err, raw)
			}
			dict, ok := parsed.(map[string]any)
			if !ok {
				t.Fatalf("plist root is %T", parsed)
			}
			if dict["ProcessType"] != tc.wantProcType {
				t.Fatalf("qos=%s ProcessType=%v want %q", tc.qos, dict["ProcessType"], tc.wantProcType)
			}
			if tc.wantNice == nil {
				if _, exists := dict["Nice"]; exists {
					t.Fatalf("qos=%s must not set Nice, got %v", tc.qos, dict["Nice"])
				}
			} else if dict["Nice"] != *tc.wantNice {
				t.Fatalf("qos=%s Nice=%v want %d", tc.qos, dict["Nice"], *tc.wantNice)
			}
			if gotBG, _ := dict["LowPriorityBackgroundIO"].(bool); gotBG != tc.wantLowBGIO {
				t.Fatalf("qos=%s LowPriorityBackgroundIO=%v want %v", tc.qos, gotBG, tc.wantLowBGIO)
			}
			if gotIO, _ := dict["LowPriorityIO"].(bool); gotIO != tc.wantLowIO {
				t.Fatalf("qos=%s LowPriorityIO=%v want %v", tc.qos, gotIO, tc.wantLowIO)
			}
			if runtime.GOOS == "darwin" {
				p := filepath.Join(t.TempDir(), tc.qos+".plist")
				if err := os.WriteFile(p, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command("/usr/bin/plutil", "-lint", p).CombinedOutput(); err != nil {
					t.Fatalf("plutil -lint failed for qos=%s: %v (%s)", tc.qos, err, string(out))
				}
			}
		})
	}

	if _, err := NormalizeRunnerQoS("invalid"); err == nil {
		t.Fatal("invalid qos must fail normalization")
	}

	t.Run("idempotent_update_and_observability", contractRunnerUpQoSIdempotentUpdateAndObservability)
	t.Run("plain_up_backfills_hooks_on_stopped_legacy_runner", contractRunnerUpPlainBackfillsHooksOnStoppedLegacyRunner)
}

func ptrInt64(v int64) *int64 {
	return &v
}

func contractRunnerUpQoSIdempotentUpdateAndObservability(t *testing.T) {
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
	mgr.AquarunBin = "/usr/local/bin/aquarun"

	dir := RunnerInstallDir(home, "demo")
	plistPath := RunnerPlistPath(home, "demo")
	seedFakeRunner(t, host, home, RunnerRecord{
		ID:          "demo",
		Dir:         dir,
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
		Label:       RunnerLabelForID("demo"),
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &LaunchdStatus{Loaded: true, PID: 4242, State: "running"},
		dotRunner:   opsDotRunner("10", "demo", "https://github.com/acme/demo"),
	})

	beforeStatus, err := mgr.Status("demo")
	if err != nil || !beforeStatus.OK || beforeStatus.Runner == nil {
		t.Fatalf("status before upgrade failed: err=%v rec=%+v", err, beforeStatus)
	}
	if beforeStatus.Runner.JobHooks {
		t.Fatalf("pre-v0.4 runner without hook scripts must report job_hooks=false, got %+v", beforeStatus.Runner)
	}

	dry, err := mgr.Up(UpOptions{URL: "acme/demo", ID: "demo", QoS: RunnerQoSUtility, DryRun: true, WaitOnlineSec: 0})
	if err != nil || !dry.OK || !dry.DryRun {
		t.Fatalf("dry-run up qos failed: err=%v rec=%+v", err, dry)
	}
	if len(dry.PlannedChanges) == 0 {
		t.Fatalf("expected planned changes for qos update, got %+v", dry)
	}

	first, err := mgr.Up(UpOptions{URL: "acme/demo", ID: "demo", QoS: RunnerQoSUtility, WaitOnlineSec: 0})
	if err != nil || !first.OK {
		t.Fatalf("first up qos failed: err=%v rec=%+v", err, first)
	}
	if len(host.bootouts) != 1 || len(host.bootstrapped) != 1 {
		t.Fatalf("expected 1 restart on qos change, got bootouts=%d bootstrapped=%d", len(host.bootouts), len(host.bootstrapped))
	}
	plistText := string(host.files[plistPath])
	for _, want := range []string{"<string>Background</string>", "<key>Nice</key>", "<integer>5</integer>", "<key>LowPriorityBackgroundIO</key>"} {
		if !strings.Contains(plistText, want) {
			t.Fatalf("updated plist missing %q:\n%s", want, plistText)
		}
	}
	recOnDisk, err := ReadRunnerRecord(host, home, "demo")
	if err != nil || recOnDisk.QoS != RunnerQoSUtility {
		t.Fatalf("record qos not persisted: %+v err=%v", recOnDisk, err)
	}
	if !host.hasFile(RunnerStartHookScriptPath(dir)) || !host.hasFile(RunnerCompleteHookScriptPath(dir)) {
		t.Fatal("upgrading pre-v0.4 runner via up must backfill missing hook scripts")
	}
	if envText := string(host.files[filepath.Join(dir, ".env")]); !strings.Contains(envText, EnvHookJobStarted) || !strings.Contains(envText, EnvHookJobCompleted) {
		t.Fatalf("upgrading pre-v0.4 runner must register hooks in .env: %q", envText)
	}

	second, err := mgr.Up(UpOptions{URL: "acme/demo", ID: "demo", QoS: RunnerQoSUtility, WaitOnlineSec: 0})
	if err != nil || !second.OK {
		t.Fatalf("second idempotent up failed: err=%v rec=%+v", err, second)
	}
	if len(host.bootouts) != 1 || len(host.bootstrapped) != 1 || len(second.Changes) != 0 {
		t.Fatalf("second up must be idempotent: bootouts=%d bootstrapped=%d changes=%+v", len(host.bootouts), len(host.bootstrapped), second.Changes)
	}

	host.busy[filepath.Clean(dir)] = 9999
	busyRec, busyErr := mgr.Up(UpOptions{URL: "acme/demo", ID: "demo", QoS: RunnerQoSBackground, WaitOnlineSec: 0})
	if !errors.Is(busyErr, ErrRunnerBusy) || busyRec.ExitCode != 3 {
		t.Fatalf("expected busy refusal on qos update while busy, got err=%v rec=%+v", busyErr, busyRec)
	}
	delete(host.busy, filepath.Clean(dir))

	st, err := mgr.Status("demo")
	if err != nil || !st.OK || st.Runner == nil {
		t.Fatalf("status failed: err=%v rec=%+v", err, st)
	}
	if st.Runner.QoS != RunnerQoSUtility || !st.Runner.JobHooks {
		t.Fatalf("status view missing qos/job_hooks: %+v", st.Runner)
	}

	doc, err := mgr.Doctor()
	if err != nil {
		t.Fatalf("doctor failed: %v", err)
	}
	foundQoSCheck := false
	for _, chk := range doc.Checks {
		if chk.Name == "Runner QoS & hooks" && strings.Contains(chk.Detail, "demo=utility") {
			foundQoSCheck = true
		}
	}
	if !foundQoSCheck {
		t.Fatalf("doctor checks missing Runner QoS & hooks: %+v", doc.Checks)
	}

	srv := startTestUIServer(t, mgr, RunnerUIOptions{})
	resp, rawBody := uiRequest(t, srv, http.MethodGet, "/api/overview", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, rawBody, http.StatusOK)
	var ov runnerUIOverview
	if err := json.Unmarshal(rawBody, &ov); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if len(ov.Runners) != 1 || ov.Runners[0].QoS != RunnerQoSUtility || !ov.Runners[0].JobHooks {
		t.Fatalf("ui overview missing qos/hooks: %+v", ov.Runners)
	}
}

func TestParseRunnerUpV04Flags(t *testing.T) {
	opts, _, err := parseRunnerUpArgs([]string{
		"acme/demo", "--qos", "utility", "--no-job-hooks", "--min-free-disk-gb", "40",
		"--keep-awake", "--aqua-watchdog", "--notify-cmd", "echo locked", "--wait-online", "0",
	}, "/tmp/nonexistent-config.json")
	if err != nil {
		t.Fatalf("parseRunnerUpArgs: %v", err)
	}
	if opts.QoS != "utility" || !opts.NoJobHooks || !opts.JobHooksExplicit || opts.MinFreeDiskGB != 40 || opts.NotifyCmd != "echo locked" {
		t.Fatalf("unexpected parsed v0.4 opts: %+v", opts)
	}
	if opts.KeepAwake == nil || !*opts.KeepAwake || opts.AquaWatchdog == nil || !*opts.AquaWatchdog {
		t.Fatalf("expected tri-bool flags true, got keep=%v wd=%v", opts.KeepAwake, opts.AquaWatchdog)
	}
	if _, _, err := parseRunnerUpArgs([]string{"acme/demo", "--qos", "bogus"}, "/tmp/nonexistent-config.json"); err == nil {
		t.Fatal("invalid --qos must fail parsing")
	}
	if _, _, err := parseRunnerUpArgs([]string{"acme/demo", "--keep-awake", "--no-keep-awake"}, "/tmp/nonexistent-config.json"); err == nil {
		t.Fatal("conflicting keep-awake flags must fail parsing")
	}
}

func contractRunnerUpPlainBackfillsHooksOnStoppedLegacyRunner(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeOffscreen: host}, nil)
	mgr.FlagMode = RunnerModeOffscreen
	mgr.FlagUser = "e2e"
	mgr.AquarunBin = "/usr/local/bin/aquarun"

	dir := RunnerInstallDir(home, "legacy-slot")
	seedFakeRunner(t, host, home, RunnerRecord{
		ID:          "legacy-slot",
		Dir:         dir,
		Mode:        RunnerModeOffscreen,
		User:        "e2e",
		SessionType: RunnerSessionAqua,
		Label:       RunnerLabelForID("legacy-slot"),
	}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		dotRunner:   opsDotRunner("11", "legacy-slot", "https://github.com/acme/demo"),
	})

	dry, err := mgr.Up(UpOptions{URL: "acme/demo", ID: "legacy-slot", DryRun: true, WaitOnlineSec: 0})
	if err != nil || !dry.OK {
		t.Fatalf("dry-run plain up failed: err=%v rec=%+v", err, dry)
	}
	if !hasChange(dry.PlannedChanges, "hook", "write", "") || !hasChange(dry.PlannedChanges, "launchd", "bootstrap", "") {
		t.Fatalf("stopped pre-v0.4 dry-run up must plan hook backfill and bootstrap: %+v", dry.PlannedChanges)
	}

	live, err := mgr.Up(UpOptions{URL: "acme/demo", ID: "legacy-slot", WaitOnlineSec: 0})
	if err != nil || !live.OK {
		t.Fatalf("live plain up failed: err=%v rec=%+v", err, live)
	}
	if !host.hasFile(RunnerStartHookScriptPath(dir)) || !host.hasFile(RunnerCompleteHookScriptPath(dir)) || len(host.bootstrapped) != 1 {
		t.Fatalf("stopped pre-v0.4 live up must backfill hooks and bootstrap once: bootstraps=%d", len(host.bootstrapped))
	}
}
