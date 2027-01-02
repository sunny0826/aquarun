package aquarun

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func opsDotRunner(agentID, agentName, githubURL string) []byte {
	id := strings.TrimSpace(agentID)
	if id == "" {
		id = "1"
	}
	return append([]byte{0xef, 0xbb, 0xbf}, []byte(fmt.Sprintf(
		`{"agentId":%s,"agentName":%q,"poolId":1,"poolName":"Default","gitHubUrl":%q,"workFolder":"_work"}`,
		id, agentName, githubURL,
	))...)
}

func seedRunnerFile(host *fakeRunnerHost, path, content string, perm os.FileMode) {
	host.files[path] = []byte(content)
	host.perms[path] = perm
}

func seedExecutableRunsvc(host *fakeRunnerHost, dir string) {
	seedRunnerFile(host, filepath.Join(dir, "runsvc.sh"), "#!/bin/sh\n", 0o755)
}

func findDoctorCheck(checks []DoctorCheck, name string) *DoctorCheck {
	for i := range checks {
		if checks[i].Name == name {
			return &checks[i]
		}
	}
	return nil
}

func newReleaseGitHubForOps(t *testing.T, tarBytes []byte) (*GitHubClient, *atomic.Int32) {
	t.Helper()
	srv, downloads := newRunnerReleaseServer(t, tarBytes)
	return &GitHubClient{
		HTTPClient:            srv.Client(),
		RunnerReleasesAPIBase: srv.URL,
		GHTokenFn: func(host string) (string, error) {
			if host != githubComHost {
				return "", fmt.Errorf("unexpected token host %s", host)
			}
			return "fixture-gh-token", nil
		},
	}, downloads
}

func TestRunnerUpdateCheckDryRunAndApply(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	tarBytes := makeRunnerTarGz(t)
	gh, downloads := newReleaseGitHubForOps(t, tarBytes)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)

	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	dir := RunnerInstallDir(home, "alpha")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "alpha", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		launchd:     &running,
		dotRunner:   opsDotRunner("101", "mac-alpha", "https://github.com/acme/demo"),
		configSH:    true,
	})
	seedRunnerFile(host, RunnerVersionFilePath(dir), "2.323.0\n", 0o644)
	seedRunnerFile(host, filepath.Join(dir, ".credentials"), `{"scheme":"OAuth"}`, 0o600)
	seedRunnerFile(host, filepath.Join(dir, ".env"), "FOO=bar\n", 0o600)
	seedRunnerFile(host, filepath.Join(dir, ".path"), dir+"\n", 0o644)
	seedRunnerFile(host, filepath.Join(dir, "_work", "job.txt"), "artifact", 0o644)
	seedRunnerFile(host, filepath.Join(dir, "runsvc.sh"), "old runsvc\n", 0o755)
	if err := host.MkdirAll(filepath.Join(dir, "_work"), 0o755); err != nil {
		t.Fatal(err)
	}
	originalDotRunner := append([]byte(nil), host.files[filepath.Join(dir, ".runner")]...)

	check, err := mgr.Update(UpdateOptions{ID: "alpha", Check: true})
	if err != nil || !check.OK || check.ExitCode != 0 {
		t.Fatalf("update --check failed: err=%v rec=%+v", err, check)
	}
	if check.UpdateAvailable == nil || !*check.UpdateAvailable {
		t.Fatalf("expected update available: %+v", check)
	}
	if check.InstalledVersion != "2.323.0" || check.TargetVersion != "2.999.0" {
		t.Fatalf("unexpected versions: installed=%q target=%q", check.InstalledVersion, check.TargetVersion)
	}
	if !strings.Contains(check.Summary, "2.323.0 -> 2.999.0") {
		t.Fatalf("unexpected check summary: %q", check.Summary)
	}
	if len(host.bootouts) != 0 || len(host.extracts) != 0 || downloads.Load() != 0 {
		t.Fatalf("--check must be read-only: bootouts=%d extracts=%d downloads=%d", len(host.bootouts), len(host.extracts), downloads.Load())
	}
	if _, statErr := os.Stat(mgr.EventsPath); !os.IsNotExist(statErr) {
		t.Fatalf("--check must not write audit events: %v", statErr)
	}
	if got := strings.TrimSpace(string(host.files[RunnerVersionFilePath(dir)])); got != "2.323.0" {
		t.Fatalf("--check changed .aquarun-version to %q", got)
	}

	seedRunnerFile(host, RunnerVersionFilePath(dir), "2.999.0\n", 0o644)
	upToDate, err := mgr.Update(UpdateOptions{ID: "alpha", Check: true})
	if err != nil || !upToDate.OK || upToDate.UpdateAvailable == nil || *upToDate.UpdateAvailable {
		t.Fatalf("expected up-to-date result: err=%v rec=%+v", err, upToDate)
	}
	if !strings.Contains(upToDate.Summary, "up to date") {
		t.Fatalf("unexpected up-to-date summary: %q", upToDate.Summary)
	}
	seedRunnerFile(host, RunnerVersionFilePath(dir), "2.323.0\n", 0o644)

	dry, err := mgr.Update(UpdateOptions{ID: "alpha", DryRun: true})
	if err != nil || !dry.OK || !dry.DryRun || dry.ExitCode != 0 {
		t.Fatalf("update --dry-run failed: err=%v rec=%+v", err, dry)
	}
	if len(dry.PlannedChanges) == 0 || !strings.Contains(dry.Summary, "dry-run") {
		t.Fatalf("unexpected dry-run receipt: %+v", dry)
	}
	if len(host.bootouts) != 0 || len(host.extracts) != 0 || downloads.Load() != 0 {
		t.Fatalf("dry-run mutated host: bootouts=%d extracts=%d downloads=%d", len(host.bootouts), len(host.extracts), downloads.Load())
	}
	if _, statErr := os.Stat(mgr.EventsPath); !os.IsNotExist(statErr) {
		t.Fatalf("dry-run must not write audit events: %v", statErr)
	}

	host.busy[filepath.Clean(dir)] = 4321
	busyRec, busyErr := mgr.Update(UpdateOptions{ID: "alpha"})
	if busyErr == nil || !errors.Is(busyErr, ErrRunnerBusy) || busyRec.OK || busyRec.Code != "runner_busy" || busyRec.ExitCode != 3 {
		t.Fatalf("expected busy rc=3: err=%v rec=%+v", busyErr, busyRec)
	}
	if len(host.bootouts) != 0 || len(host.extracts) != 0 {
		t.Fatalf("busy update must not mutate host: %+v %+v", host.bootouts, host.extracts)
	}
	delete(host.busy, filepath.Clean(dir))

	rec, err := mgr.Update(UpdateOptions{ID: "alpha"})
	if err != nil || !rec.OK || rec.ExitCode != 0 {
		t.Fatalf("update failed: err=%v rec=%+v", err, rec)
	}
	if rec.Status != RunnerStateRunningIdle || rec.Runner == nil || rec.Runner.InstalledVersion != "2.999.0" {
		t.Fatalf("unexpected update result: rec=%+v runner=%+v", rec, rec.Runner)
	}
	if len(host.bootouts) != 1 || host.bootouts[0] != RunnerLabelForID("alpha") {
		t.Fatalf("unexpected bootouts: %+v", host.bootouts)
	}
	if len(host.bootstrapped) != 1 || host.bootstrapped[0] != RunnerPlistPath(home, "alpha") {
		t.Fatalf("unexpected bootstraps: %+v", host.bootstrapped)
	}
	if len(host.extracts) != 1 || host.extracts[0].Dest != dir {
		t.Fatalf("unexpected extracts: %+v", host.extracts)
	}
	if downloads.Load() != 1 {
		t.Fatalf("expected 1 download, got %d", downloads.Load())
	}
	if got := strings.TrimSpace(string(host.files[RunnerVersionFilePath(dir)])); got != "2.999.0" {
		t.Fatalf(".aquarun-version=%q want 2.999.0", got)
	}
	if string(host.files[filepath.Join(dir, ".runner")]) != string(originalDotRunner) {
		t.Fatal("update must preserve .runner")
	}
	for _, rel := range []string{".credentials", ".env", ".path", filepath.Join("_work", "job.txt")} {
		if _, ok := host.files[filepath.Join(dir, rel)]; !ok {
			t.Fatalf("update deleted %s", rel)
		}
	}
	var copyCall *fakeRunCall
	for i := range host.runs {
		if strings.Contains(host.runs[i].Cmd, "bin/runsvc.sh") && strings.Contains(host.runs[i].Cmd, "chmod 755") {
			copyCall = &host.runs[i]
		}
	}
	if copyCall == nil {
		t.Fatalf("missing runsvc.sh sync call: %+v", host.runs)
	}
	if plistDict := parsePlistDictForTest(t, host.files[RunnerPlistPath(home, "alpha")]); plistDict["Label"] != RunnerLabelForID("alpha") {
		t.Fatalf("plist was not re-rendered with expected label: %+v", plistDict)
	}
	if !host.launchd[RunnerLabelForID("alpha")].Loaded {
		t.Fatal("runner was not restarted")
	}
	events, err := ReadRunnerEvents(mgr.EventsPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[len(events)-1].Action != "update" || events[len(events)-1].Status != RunnerStateRunningIdle {
		t.Fatalf("unexpected audit events: %+v", events)
	}
}

func TestRunnerUpdatePendingAquaOffscreen(t *testing.T) {
	home := "/Users/e2e"
	hostOff := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	hostOff.aquaReady = false
	hostOff.aquaDetail = "user e2e has no active GUI session"
	hostLocal := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
	tarBytes := makeRunnerTarGz(t)
	gh, _ := newReleaseGitHubForOps(t, tarBytes)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: hostLocal, RunnerModeOffscreen: hostOff}, gh)
	mgr.FlagMode = RunnerModeOffscreen

	dir := RunnerInstallDir(home, "off-up")
	seedFakeRunner(t, hostOff, home, RunnerRecord{ID: "off-up", Dir: dir, Mode: RunnerModeOffscreen, SessionType: RunnerSessionAqua}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		dotRunner:   opsDotRunner("7", "off-up", "https://github.com/acme/demo"),
		configSH:    true,
	})
	seedRunnerFile(hostOff, RunnerVersionFilePath(dir), "2.323.0\n", 0o644)
	seedRunnerFile(hostOff, filepath.Join(dir, "runsvc.sh"), "old\n", 0o755)

	rec, err := mgr.Update(UpdateOptions{ID: "off-up"})
	if err == nil || rec.OK || rec.Code != "pending_aqua" || rec.ExitCode != 1 || rec.Status != RunnerStatePendingAqua {
		t.Fatalf("expected pending_aqua: err=%v rec=%+v", err, rec)
	}
	if len(hostOff.bootstrapped) != 0 {
		t.Fatalf("must not bootstrap while Aqua offline: %+v", hostOff.bootstrapped)
	}
	if got := strings.TrimSpace(string(hostOff.files[RunnerVersionFilePath(dir)])); got != "2.999.0" {
		t.Fatalf(".aquarun-version=%q want 2.999.0", got)
	}
	if findAction(rec.NextActions, "connect_aqua") == nil || findAction(rec.NextActions, "start_runner") == nil {
		t.Fatalf("expected pending_aqua actions, got %+v", rec.NextActions)
	}
}

func TestRunnerCleanDiagWorkAndCache(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)

	dir := RunnerInstallDir(home, "alpha")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "alpha", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		dotRunner:   opsDotRunner("101", "mac-alpha", "https://github.com/acme/demo"),
	})
	diagDir := filepath.Join(dir, "_diag")
	if err := host.MkdirAll(diagDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runnerLog := filepath.Join(diagDir, "Runner_20260101.log")
	workerLog := filepath.Join(diagDir, "Worker_20260101.log")
	launchdLog := filepath.Join(diagDir, "aquarun-launchd.log")
	seedRunnerFile(host, runnerLog, "runner log contents", 0o644)
	seedRunnerFile(host, workerLog, "worker-log", 0o644)
	seedRunnerFile(host, launchdLog, "keep launchd handle", 0o644)
	workDir := filepath.Join(dir, "_work")
	if err := host.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedRunnerFile(host, filepath.Join(workDir, "artifact.bin"), "0123456789", 0o644)
	host.dirSizes[filepath.Clean(workDir)] = 2048
	wantLogBytes := int64(len("runner log contents") + len("worker-log"))

	dry, err := mgr.Clean(CleanOptions{ID: "alpha", DryRun: true})
	if err != nil || !dry.OK || !dry.DryRun || dry.ExitCode != 0 {
		t.Fatalf("clean --dry-run failed: err=%v rec=%+v", err, dry)
	}
	if dry.ReleasedBytes != wantLogBytes {
		t.Fatalf("dry-run bytes=%d want %d", dry.ReleasedBytes, wantLogBytes)
	}
	if len(dry.PlannedChanges) != 2 {
		t.Fatalf("expected 2 planned log deletes, got %+v", dry.PlannedChanges)
	}
	if !host.hasFile(runnerLog) || !host.hasFile(workerLog) || !host.hasFile(launchdLog) || !host.hasDir(workDir) {
		t.Fatal("dry-run deleted files")
	}
	if _, statErr := os.Stat(mgr.EventsPath); !os.IsNotExist(statErr) {
		t.Fatalf("dry-run must not write audit events: %v", statErr)
	}

	rec, err := mgr.Clean(CleanOptions{ID: "alpha"})
	if err != nil || !rec.OK || rec.ExitCode != 0 {
		t.Fatalf("clean failed: err=%v rec=%+v", err, rec)
	}
	if rec.ReleasedBytes != wantLogBytes {
		t.Fatalf("clean bytes=%d want %d", rec.ReleasedBytes, wantLogBytes)
	}
	if host.hasFile(runnerLog) || host.hasFile(workerLog) {
		t.Fatal("historical logs were not removed")
	}
	if !host.hasFile(launchdLog) {
		t.Fatal("aquarun-launchd.log must be preserved")
	}
	if !host.hasDir(workDir) {
		t.Fatal("clean without --work must keep _work")
	}
	events, err := ReadRunnerEvents(mgr.EventsPath, 0)
	if err != nil || len(events) == 0 || events[len(events)-1].Action != "clean" {
		t.Fatalf("expected clean audit event: events=%+v err=%v", events, err)
	}

	seedRunnerFile(host, runnerLog, "runner log again", 0o644)
	host.busy[filepath.Clean(dir)] = 555
	busyRec, busyErr := mgr.Clean(CleanOptions{ID: "alpha", Work: true})
	if busyErr == nil || !errors.Is(busyErr, ErrRunnerBusy) || busyRec.OK || busyRec.Code != "runner_busy" || busyRec.ExitCode != 3 {
		t.Fatalf("expected busy rc=3: err=%v rec=%+v", busyErr, busyRec)
	}
	if !host.hasFile(runnerLog) || !host.hasDir(workDir) {
		t.Fatal("busy clean must not mutate files")
	}

	forceRec, err := mgr.Clean(CleanOptions{ID: "alpha", Work: true, Force: true})
	if err != nil || !forceRec.OK || forceRec.ExitCode != 0 {
		t.Fatalf("forced clean --work failed: err=%v rec=%+v", err, forceRec)
	}
	if forceRec.ReleasedBytes < 2048 {
		t.Fatalf("expected _work bytes in released total, got %d", forceRec.ReleasedBytes)
	}
	if host.hasDir(workDir) {
		t.Fatal("--work did not remove _work")
	}
	if !host.hasFile(filepath.Join(dir, ".runner")) {
		t.Fatal(".runner must be preserved by clean")
	}
	foundForce := false
	for _, w := range forceRec.Warnings {
		if strings.Contains(w, "forcing clean --work") {
			foundForce = true
		}
	}
	if !foundForce {
		t.Fatalf("expected force warning, got %+v", forceRec.Warnings)
	}

	workDir2 := filepath.Join(dir, "_work")
	if err := host.MkdirAll(workDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	delete(host.busy, filepath.Clean(dir))
	idleRec, err := mgr.Clean(CleanOptions{ID: "alpha", Work: true})
	if err != nil || !idleRec.OK || host.hasDir(workDir2) {
		t.Fatalf("idle clean --work failed: err=%v rec=%+v hasDir=%t", err, idleRec, host.hasDir(workDir2))
	}

	cacheDir := mgr.CacheDir
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(cacheDir, "actions-runner-osx-arm64-2.999.0.tar.gz")
	keep := filepath.Join(cacheDir, "keep.txt")
	if err := os.WriteFile(archive, []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheDry, err := mgr.Clean(CleanOptions{Cache: true, DryRun: true})
	if err != nil || !cacheDry.OK || cacheDry.ReleasedBytes != 16 || len(cacheDry.PlannedChanges) != 1 {
		t.Fatalf("cache dry-run failed: err=%v rec=%+v", err, cacheDry)
	}
	if _, statErr := os.Stat(archive); statErr != nil {
		t.Fatal("cache dry-run removed archive")
	}
	cacheRec, err := mgr.Clean(CleanOptions{Cache: true})
	if err != nil || !cacheRec.OK || cacheRec.ReleasedBytes != 16 {
		t.Fatalf("cache clean failed: err=%v rec=%+v", err, cacheRec)
	}
	if _, statErr := os.Stat(archive); !os.IsNotExist(statErr) {
		t.Fatal("cache clean kept .tar.gz")
	}
	if _, statErr := os.Stat(keep); statErr != nil {
		t.Fatal("cache clean removed non-archive file")
	}
}

func TestRunnerCleanRejectsUnsafeRunnerDir(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	if err := WriteRunnerRecord(host, home, RunnerRecord{ID: "bad", Dir: "/Users", Mode: RunnerModeHost, User: "e2e"}); err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Clean(CleanOptions{ID: "bad", Work: true})
	if err == nil || rec.OK || rec.ExitCode != 2 || !strings.Contains(rec.Error, "refusing") {
		t.Fatalf("expected unsafe dir rejection: err=%v rec=%+v", err, rec)
	}
	if len(host.removedAll) != 0 {
		t.Fatalf("unsafe clean must not remove directories: %+v", host.removedAll)
	}
}

func healthyDoctorFixture(t *testing.T) (*RunnerManager, *fakeRunnerHost) {
	t.Helper()
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	dir := RunnerInstallDir(home, "alpha")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "alpha", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		dotRunner:   opsDotRunner("101", "mac-alpha", "https://github.com/acme/demo"),
	})
	seedExecutableRunsvc(host, dir)
	gh := &GitHubClient{GHTokenFn: func(string) (string, error) { return "gh-token", nil }}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	return mgr, host
}

func TestRunnerDoctorHealthyAndWarnings(t *testing.T) {
	mgr, _ := healthyDoctorFixture(t)
	report, err := mgr.Doctor()
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if !report.OK || report.ExitCode() != 0 {
		t.Fatalf("expected healthy report: %+v", report)
	}
	for _, check := range report.Checks {
		if check.Status != "PASS" {
			t.Fatalf("expected all PASS, got %+v", report.Checks)
		}
	}
	for _, name := range []string{"macOS platform", "Managed runners", "Legacy LaunchAgents", "Power sleep", "Disk space", "GitHub auth"} {
		if findDoctorCheck(report.Checks, name) == nil {
			t.Fatalf("missing doctor check %q in %+v", name, report.Checks)
		}
	}

	home := "/Users/e2e"
	badHost := newFakeHost(RunnerModeHost, "e2e", 501, home)
	seedFakeRunner(t, badHost, home, RunnerRecord{ID: "broken", Dir: RunnerInstallDir(home, "broken"), Mode: RunnerModeHost}, seedRunnerOptions{})
	badMgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: badHost}, &GitHubClient{GHTokenFn: func(string) (string, error) { return "gh-token", nil }})
	badReport, err := badMgr.Doctor()
	if err != nil || badReport.OK || badReport.ExitCode() != 1 {
		t.Fatalf("expected FAIL report: err=%v report=%+v", err, badReport)
	}
	if check := findDoctorCheck(badReport.Checks, "Managed runners"); check == nil || check.Status != "FAIL" || !strings.Contains(check.Detail, "broken") {
		t.Fatalf("expected Managed runners FAIL, got %+v", badReport.Checks)
	}

	legacyMgr, legacyHost := healthyDoctorFixture(t)
	seedLegacyRunner(t, legacyHost, home, legacySeedOptions{
		Dir:         "/Users/e2e/actions-runner-legacy",
		Label:       "actions.runner.acme-demo.legacy-app",
		AgentName:   "legacy-app",
		RunsvcInBin: true,
	})
	legacyReport, err := legacyMgr.Doctor()
	if err != nil || !legacyReport.OK || legacyReport.ExitCode() != 0 {
		t.Fatalf("legacy WARN must stay exit 0: err=%v report=%+v", err, legacyReport)
	}
	if check := findDoctorCheck(legacyReport.Checks, "Legacy LaunchAgents"); check == nil || check.Status != "WARN" || !strings.Contains(check.Fix, "aquarun runner adopt") {
		t.Fatalf("expected legacy WARN with adopt fix, got %+v", legacyReport.Checks)
	}

	sleepMgr, _ := healthyDoctorFixture(t)
	sleepMgr.PMSetFn = func() (string, error) {
		return "AC Power:\n sleep 15\n displaysleep 5\nBattery Power:\n sleep 5\n", nil
	}
	sleepReport, err := sleepMgr.Doctor()
	if err != nil || !sleepReport.OK {
		t.Fatalf("sleep WARN must stay exit 0: err=%v report=%+v", err, sleepReport)
	}
	if check := findDoctorCheck(sleepReport.Checks, "Power sleep"); check == nil || check.Status != "WARN" || check.Fix != "sudo pmset -c sleep 0" {
		t.Fatalf("expected Power sleep WARN, got %+v", sleepReport.Checks)
	}

	diskMgr, _ := healthyDoctorFixture(t)
	diskMgr.DiskFreeFn = func(string) (uint64, error) { return 5 << 30, nil }
	diskReport, err := diskMgr.Doctor()
	if err != nil || !diskReport.OK {
		t.Fatalf("disk WARN must stay exit 0: err=%v report=%+v", err, diskReport)
	}
	if check := findDoctorCheck(diskReport.Checks, "Disk space"); check == nil || check.Status != "WARN" || !strings.Contains(check.Fix, "clean") {
		t.Fatalf("expected Disk space WARN, got %+v", diskReport.Checks)
	}

	offHost := newFakeHost(RunnerModeOffscreen, "e2e", 502, home)
	offHost.aquaReady = false
	offHost.aquaDetail = "offline"
	offDir := RunnerInstallDir(home, "off")
	seedFakeRunner(t, offHost, home, RunnerRecord{ID: "off", Dir: offDir, Mode: RunnerModeOffscreen}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		dotRunner:   opsDotRunner("202", "off", "https://github.com/acme/demo"),
	})
	seedExecutableRunsvc(offHost, offDir)
	hostLocal := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
	offMgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: hostLocal, RunnerModeOffscreen: offHost}, &GitHubClient{GHTokenFn: func(string) (string, error) { return "gh-token", nil }})
	offMgr.FlagMode = RunnerModeOffscreen
	offReport, err := offMgr.Doctor()
	if err != nil || !offReport.OK {
		t.Fatalf("offscreen WARN must stay exit 0: err=%v report=%+v", err, offReport)
	}
	if check := findDoctorCheck(offReport.Checks, "Offscreen session"); check == nil || check.Status != "WARN" || !strings.Contains(check.Fix, "aquarun connect") {
		t.Fatalf("expected Offscreen session WARN, got %+v", offReport.Checks)
	}

	linuxMgr, _ := healthyDoctorFixture(t)
	linuxMgr.GOOS = "linux"
	linuxReport, err := linuxMgr.Doctor()
	if err != nil || linuxReport.OK || linuxReport.ExitCode() != 1 {
		t.Fatalf("expected platform FAIL: err=%v report=%+v", err, linuxReport)
	}
	if check := findDoctorCheck(linuxReport.Checks, "macOS platform"); check == nil || check.Status != "FAIL" {
		t.Fatalf("expected platform FAIL check, got %+v", linuxReport.Checks)
	}
}

func TestParsePMSetACSleep(t *testing.T) {
	cases := []struct {
		name   string
		output string
		want   int
		ok     bool
	}{
		{"ac zero ignores battery", "AC Power:\n sleep 0\nBattery Power:\n sleep 10\n", 0, true},
		{"ac positive", "AC Power:\n sleep 15\n displaysleep 5\n", 15, true},
		{"global pmset -g", "Currently in use:\n sleep 10\n displaysleep 2\n", 10, true},
		{"empty", "", 0, false},
	}
	for _, tc := range cases {
		got, ok := ParsePMSetACSleep(tc.output)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("%s: got (%d,%t), want (%d,%t)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestRunnerRemoteReconcile(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	var repoCalls, orgCalls, entCalls atomic.Int32
	var failRepo atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer remote-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		writeJSON := func(payload any) {
			w.Header().Set("Content-Type", "application/json")
			raw, _ := json.Marshal(payload)
			_, _ = w.Write(raw)
		}
		switch r.URL.Path {
		case "/api/v3/repos/acme/demo/actions/runners":
			repoCalls.Add(1)
			if failRepo.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			writeJSON(map[string]any{
				"total_count": 2,
				"runners": []map[string]any{
					{
						"id": 101, "name": "remote-renamed", "os": "macOS", "status": "online", "busy": true,
						"labels": []map[string]any{{"name": "self-hosted"}, {"name": "macOS"}},
					},
					{
						"id": 102, "name": "mac-beta", "os": "macOS", "status": "offline", "busy": false,
						"labels": []map[string]any{{"name": "self-hosted"}},
					},
				},
			})
		case "/api/v3/orgs/acme/actions/runners":
			orgCalls.Add(1)
			writeJSON(map[string]any{
				"total_count": 1,
				"runners": []map[string]any{{
					"id": 201, "name": "org-gamma", "os": "macOS", "status": "online", "busy": false,
					"labels": []map[string]any{{"name": "org"}},
				}},
			})
		case "/api/v3/enterprises/acme/actions/runners":
			entCalls.Add(1)
			writeJSON(map[string]any{
				"total_count": 1,
				"runners": []map[string]any{{
					"id": 301, "name": "ent-delta", "os": "macOS", "status": "offline", "busy": true,
					"labels": []map[string]any{{"name": "ent"}},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	repoURL := srv.URL + "/acme/demo"
	orgURL := srv.URL + "/acme"
	entURL := srv.URL + "/enterprises/acme"
	for _, tc := range []struct {
		id, agentID, agentName, url string
	}{
		{"alpha", "101", "mac-alpha", repoURL},
		{"beta", "999", "mac-beta", repoURL},
		{"gamma", "201", "local-gamma", orgURL},
		{"delta", "301", "local-delta", entURL},
	} {
		dir := RunnerInstallDir(home, tc.id)
		seedFakeRunner(t, host, home, RunnerRecord{ID: tc.id, Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
			createDir:   true,
			createPlist: true,
			dotRunner:   opsDotRunner(tc.agentID, tc.agentName, tc.url),
		})
	}

	gh := &GitHubClient{
		HTTPClient: srv.Client(),
		GHTokenFn:  func(host string) (string, error) { return "remote-token", nil },
	}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	rec, err := mgr.List(ListOptions{Remote: true})
	if err != nil || !rec.OK || len(rec.Runners) != 4 {
		t.Fatalf("remote list failed: err=%v rec=%+v", err, rec)
	}
	byID := map[string]RunnerView{}
	for _, v := range rec.Runners {
		byID[v.ID] = v
	}
	alpha := byID["alpha"]
	if alpha.RemoteStatus != "online" || alpha.RemoteBusy == nil || !*alpha.RemoteBusy || strings.Join(alpha.RemoteLabels, ",") != "self-hosted,macOS" {
		t.Fatalf("alpha remote mismatch: %+v", alpha)
	}
	beta := byID["beta"]
	if beta.RemoteStatus != "offline" || beta.RemoteBusy == nil || *beta.RemoteBusy || strings.Join(beta.RemoteLabels, ",") != "self-hosted" {
		t.Fatalf("beta remote name match mismatch: %+v", beta)
	}
	gamma := byID["gamma"]
	if gamma.RemoteStatus != "online" || gamma.RemoteBusy == nil || *gamma.RemoteBusy || strings.Join(gamma.RemoteLabels, ",") != "org" {
		t.Fatalf("gamma org remote mismatch: %+v", gamma)
	}
	delta := byID["delta"]
	if delta.RemoteStatus != "offline" || delta.RemoteBusy == nil || !*delta.RemoteBusy || strings.Join(delta.RemoteLabels, ",") != "ent" {
		t.Fatalf("delta enterprise remote mismatch: %+v", delta)
	}
	if repoCalls.Load() != 1 {
		t.Fatalf("expected repo target dedupe to 1 call, got %d", repoCalls.Load())
	}
	if orgCalls.Load() != 1 || entCalls.Load() != 1 {
		t.Fatalf("expected one org/enterprise call, got org=%d ent=%d", orgCalls.Load(), entCalls.Load())
	}

	statusRec, err := mgr.Status("alpha", StatusOptions{Remote: true})
	if err != nil || !statusRec.OK || statusRec.Runner == nil || statusRec.Runner.RemoteStatus != "online" || statusRec.Runner.RemoteBusy == nil || !*statusRec.Runner.RemoteBusy {
		t.Fatalf("remote status mismatch: err=%v rec=%+v", err, statusRec)
	}
	if repoCalls.Load() != 2 {
		t.Fatalf("expected status --remote call, got %d repo calls", repoCalls.Load())
	}

	noAuthMgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, &GitHubClient{
		HTTPClient: srv.Client(),
		GHTokenFn:  func(string) (string, error) { return "", errors.New("no github token") },
	})
	noAuth, err := noAuthMgr.List(ListOptions{Remote: true})
	if err != nil || !noAuth.OK || len(noAuth.Runners) != 4 {
		t.Fatalf("no-token remote list must still succeed: err=%v rec=%+v", err, noAuth)
	}
	foundWarning := false
	for _, w := range noAuth.Warnings {
		if strings.Contains(w, "remote status unavailable") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("expected remote warning without token, got %+v", noAuth.Warnings)
	}
	for _, v := range noAuth.Runners {
		if v.RemoteStatus != "" || v.RemoteBusy != nil {
			t.Fatalf("no-token list must not populate remote fields: %+v", v)
		}
	}

	failRepo.Store(true)
	failRec, err := mgr.List(ListOptions{Remote: true})
	if err != nil || !failRec.OK || len(failRec.Runners) != 4 {
		t.Fatalf("API-failure remote list must still succeed: err=%v rec=%+v", err, failRec)
	}
	foundFailureWarning := false
	for _, w := range failRec.Warnings {
		if strings.Contains(w, "remote status unavailable") && strings.Contains(w, "HTTP 500") {
			foundFailureWarning = true
		}
	}
	if !foundFailureWarning {
		t.Fatalf("expected HTTP 500 remote warning, got %+v", failRec.Warnings)
	}
}

func TestRunnerUIOverviewIncludesDoctorChecks(t *testing.T) {
	mgr, _ := healthyDoctorFixture(t)
	mgr.PMSetFn = func() (string, error) {
		return "AC Power:\n sleep 20\n displaysleep 5\n", nil
	}
	srv := startTestUIServer(t, mgr, RunnerUIOptions{})
	resp, raw := uiRequest(t, srv, http.MethodGet, "/api/overview", nil, uiAuthHeaders(srv))
	uiExpectStatus(t, resp, raw, http.StatusOK)
	var ov runnerUIOverview
	uiDecode(t, raw, &ov)
	if len(ov.DoctorChecks) == 0 {
		t.Fatalf("expected doctor_checks in overview: %s", string(raw))
	}
	foundPowerWarn := false
	for _, check := range ov.DoctorChecks {
		if check.Name == "Power sleep" && check.Status == "WARN" && strings.Contains(check.Fix, "pmset") {
			foundPowerWarn = true
		}
	}
	if !foundPowerWarn {
		t.Fatalf("expected power sleep WARN in overview doctor_checks, got %+v", ov.DoctorChecks)
	}
}

func TestDoctorChecksAllOffscreenUsersAndRespectsHostMode(t *testing.T) {
	local := newFakeHost(RunnerModeHost, "xd", 501, "/Users/xd")
	off1 := newFakeHost(RunnerModeOffscreen, "e2e", 502, "/Users/e2e")
	off2 := newFakeHost(RunnerModeOffscreen, "e2e2", 503, "/Users/e2e2")
	off2.aquaReady = false
	off2.aquaDetail = "screen locked"

	off1.runFn = func(cmd string, stdin []byte) ([]byte, error) {
		if strings.Contains(cmd, "com.apple.screensaver") {
			return []byte("0\n"), nil
		}
		return []byte("ok"), nil
	}
	off2ScreensaverFixed := false
	off2.runFn = func(cmd string, stdin []byte) ([]byte, error) {
		if strings.Contains(cmd, "write com.apple.screensaver") {
			off2ScreensaverFixed = true
			return []byte("ok"), nil
		}
		if strings.Contains(cmd, "read com.apple.screensaver") {
			if off2ScreensaverFixed {
				return []byte("0\n"), nil
			}
			return []byte("does not exist"), errors.New("exit status 1")
		}
		return []byte("ok"), nil
	}

	cfg := DefaultConfig()
	cfg.User = "e2e"
	cfg.OffscreenUsers = []OffscreenUserConfig{{User: "e2e2"}}
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := SaveConfig(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: local}, nil)
	mgr.ConfigPath = cfgPath
	mgr.Config = cfg
	mgr.WatchdogHost = local
	mgr.PMSetFn = func() (string, error) { return "AC Power:\n sleep 0\n", nil }
	mgr.DiskFreeFn = func(string) (uint64, error) { return 50 << 30, nil }
	mgr.HostFactory = nil
	mgr.HostFactoryForUser = func(mode, user string) (RunnerHost, error) {
		if mode == RunnerModeHost {
			return local, nil
		}
		switch user {
		case "e2e":
			return off1, nil
		case "e2e2":
			return off2, nil
		default:
			return nil, errors.New("unknown user " + user)
		}
	}

	report, err := mgr.Doctor()
	if err != nil {
		t.Fatalf("Doctor failed: %v", err)
	}
	sessChk := findDoctorCheck(report.Checks, "Offscreen session")
	if sessChk == nil || sessChk.Status != "WARN" || !strings.Contains(sessChk.Detail, "e2e2") {
		t.Fatalf("Doctor must inspect second offscreen user e2e2 session: %+v", report.Checks)
	}
	ssChk := findDoctorCheck(report.Checks, "Offscreen screensaver")
	if ssChk == nil || ssChk.Status != "WARN" || !strings.Contains(ssChk.Detail, "e2e2") {
		t.Fatalf("Doctor must inspect second offscreen user e2e2 screensaver: %+v", report.Checks)
	}

	fixReport, err := mgr.DoctorFix()
	if err != nil {
		t.Fatalf("DoctorFix failed: %v", err)
	}
	if !off2ScreensaverFixed {
		t.Fatalf("DoctorFix must disable screensaver for second offscreen user e2e2: fixed=%v", fixReport.Fixed)
	}
	ssAfter := findDoctorCheck(fixReport.Checks, "Offscreen screensaver")
	if ssAfter == nil || ssAfter.Status != "PASS" {
		t.Fatalf("expected Offscreen screensaver PASS after DoctorFix: %+v", ssAfter)
	}

	hostOnlyMgr := *mgr
	hostOnlyMgr.FlagMode = RunnerModeHost
	hostOnlyMgr.HostFactoryForUser = func(mode, user string) (RunnerHost, error) {
		if mode == RunnerModeHost {
			return local, nil
		}
		t.Fatalf("Doctor --mode host must not probe offscreen user %q", user)
		return nil, errors.New("unexpected offscreen probe")
	}
	hostReport, err := hostOnlyMgr.Doctor()
	if err != nil {
		t.Fatalf("Doctor --mode host failed: %v", err)
	}
	if findDoctorCheck(hostReport.Checks, "Offscreen session") != nil || findDoctorCheck(hostReport.Checks, "Offscreen screensaver") != nil {
		t.Fatalf("Doctor --mode host must not emit offscreen checks: %+v", hostReport.Checks)
	}
}

type mkdirFailHost struct {
	*fakeRunnerHost
	failDir string
}

func (h *mkdirFailHost) MkdirAll(path string, perm os.FileMode) error {
	if filepath.Clean(path) == filepath.Clean(h.failDir) {
		return errors.New("permission denied")
	}
	return h.fakeRunnerHost.MkdirAll(path, perm)
}

func TestUpdateFailsFastBeforeBootoutWhenIsolatedDirCreationFails(t *testing.T) {
	home := "/Users/e2e"
	base := newFakeHost(RunnerModeHost, "e2e", 501, home)
	dir := RunnerInstallDir(home, "iso-fail")
	seedFakeRunner(t, base, home, RunnerRecord{ID: "iso-fail", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		dotRunner:   opsDotRunner("1", "iso-fail", "https://github.com/acme/demo"),
		launchd:     &LaunchdStatus{Loaded: true, PID: 700, State: "running"},
	})
	seedRunnerFile(base, RunnerVersionFilePath(dir), "2.323.0\n", 0o644)

	tarBytes := makeRunnerTarGz(t)
	gh, _ := newReleaseGitHubForOps(t, tarBytes)
	fault := &mkdirFailHost{fakeRunnerHost: base, failDir: RunnerIsolatedCacheDir(dir)}
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: base}, gh)
	mgr.HostFactory = func(mode string) (RunnerHost, error) {
		if mode != RunnerModeHost {
			return nil, errors.New("unavailable")
		}
		return fault, nil
	}
	mgr.Sleep = func(time.Duration) {}

	rec, err := mgr.Update(UpdateOptions{ID: "iso-fail"})
	if err == nil || rec.OK {
		t.Fatalf("expected Update to fail on isolated dir permission error: err=%v rec=%+v", err, rec)
	}
	if len(base.bootouts) != 0 || len(base.extracts) != 0 {
		t.Fatalf("Update must fail before bootout or archive extract: bootouts=%v extracts=%d", base.bootouts, len(base.extracts))
	}
	if got := strings.TrimSpace(string(base.files[RunnerVersionFilePath(dir)])); got != "2.323.0" {
		t.Fatalf("Update mutated .aquarun-version despite isolated dir failure: %q", got)
	}
	if !base.launchd[RunnerLabelForID("iso-fail")].Running() {
		t.Fatalf("Update stopped runner despite pre-bootout isolated dir failure: %+v", base.launchd[RunnerLabelForID("iso-fail")])
	}
}

func TestExplicitModeNeverFallsBackToOtherHost(t *testing.T) {
	hostHome := "/Users/alice"
	host := newFakeHost(RunnerModeHost, "alice", 501, hostHome)
	dir := RunnerInstallDir(hostHome, "shared-id")
	seedFakeRunner(t, host, hostHome, RunnerRecord{ID: "shared-id", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true,
	})
	workFile := filepath.Join(dir, "_work", "keep.txt")
	host.files[workFile] = []byte("important")
	host.dirs[filepath.Join(dir, "_work")] = true

	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	mgr.FlagMode = RunnerModeOffscreen
	mgr.HostFactory = func(mode string) (RunnerHost, error) {
		if mode == RunnerModeOffscreen {
			return nil, errors.New("offscreen user unreachable")
		}
		return host, nil
	}

	if rec, err := mgr.Clean(CleanOptions{ID: "shared-id", Work: true}); err == nil || rec.OK {
		t.Fatalf("explicit offscreen clean must fail when offscreen host is unreachable: rec=%+v err=%v", rec, err)
	}
	if !host.hasFile(workFile) {
		t.Fatal("host _work directory was deleted despite explicit --mode offscreen")
	}
	if rec, err := mgr.Remove("shared-id", RemoveOptions{Force: true}); err == nil || rec.OK {
		t.Fatalf("explicit offscreen remove must fail when offscreen host is unreachable: rec=%+v err=%v", rec, err)
	}
	if !host.hasFile(RunnerDescriptorPath(hostHome, "shared-id")) {
		t.Fatal("host runner descriptor was deleted despite explicit --mode offscreen")
	}
}

func TestUpdateAndRemoveRecheckBusyAfterNetworkCall(t *testing.T) {
	home := "/Users/alice"
	host := newFakeHost(RunnerModeHost, "alice", 501, home)
	dir := RunnerInstallDir(home, "race-app")
	seedFakeRunner(t, host, home, RunnerRecord{ID: "race-app", Dir: dir, Mode: RunnerModeHost}, seedRunnerOptions{
		createDir:   true,
		createPlist: true,
		dotRunner:   opsDotRunner("11", "race-agent", "https://github.com/acme/demo"),
		launchd:     &LaunchdStatus{Loaded: true, PID: 300, State: "running"},
	})
	host.files[filepath.Join(dir, "config.sh")] = []byte("#!/bin/sh\n")
	gh, _ := newReleaseGitHubForOps(t, makeRunnerTarGz(t))
	baseRT := gh.HTTPClient.Transport
	gh.HTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			host.busy[dir] = 999
		}
		return baseRT.RoundTrip(r)
	})
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	rec, err := mgr.Update(UpdateOptions{ID: "race-app"})
	if !errors.Is(err, ErrRunnerBusy) || rec.ExitCode != 3 || len(host.bootouts) != 0 {
		t.Fatalf("update must abort with busy rc=3 before bootout: err=%v rc=%d bootouts=%v", err, rec.ExitCode, host.bootouts)
	}

	delete(host.busy, dir)
	ghRemove := &GitHubClient{
		GHTokenFn: func(string) (string, error) { return "gh_test", nil },
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				host.busy[dir] = 1001
				return &http.Response{
					StatusCode: http.StatusCreated,
					Body:       io.NopCloser(strings.NewReader(`{"token":"rm-tok-race"}`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	mgr.GitHub = ghRemove
	rmRec, rmErr := mgr.Remove("race-app", RemoveOptions{})
	if !errors.Is(rmErr, ErrRunnerBusy) || rmRec.ExitCode != 3 || len(host.bootouts) != 0 {
		t.Fatalf("remove must abort with busy rc=3 before bootout: err=%v rc=%d bootouts=%v", rmErr, rmRec.ExitCode, host.bootouts)
	}
}
