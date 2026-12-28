package aquarun

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const upTestURL = "https://github.com/acme/demo"

func TestNormalizeRunnerTargetInput(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{"https", "https://github.com/acme/demo", "https://github.com/acme/demo", false},
		{"https dot git", "https://github.com/acme/demo.git", "https://github.com/acme/demo", false},
		{"loopback http", "http://127.0.0.1:8080/acme/demo", "http://127.0.0.1:8080/acme/demo", false},
		{"scp", "git@github.com:acme/demo.git", "https://github.com/acme/demo", false},
		{"ghes scp", "git@ghes.example.com:acme/demo.git", "https://ghes.example.com/acme/demo", false},
		{"ssh", "ssh://git@github.com/acme/demo.git", "https://github.com/acme/demo", false},
		{"ssh with port", "ssh://git@github.com:22/acme/demo.git", "https://github.com/acme/demo", false},
		{"shorthand", "acme/demo", "https://github.com/acme/demo", false},
		{"enterprise shorthand", "enterprises/acme", "https://github.com/enterprises/acme", false},
		{"empty", "   ", "", true},
		{"missing repo", "acme", "", true},
		{"extra segment", "acme/demo/extra", "", true},
		{"ftp scheme", "ftp://github.com/acme/demo", "", true},
		{"scp missing path", "git@github.com:", "", true},
		{"ssh missing repo", "ssh://git@github.com/acme", "", true},
		{"non-loopback http", "http://github.com/acme/demo", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeRunnerTargetInput(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %q", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeRunnerTargetInput(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func gitTestCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v (%s)", args, err, strings.TrimSpace(string(out)))
	}
}

func newGitTestRepo(t *testing.T, remotes map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	for name, u := range remotes {
		gitTestCmd(t, dir, "remote", "add", name, u)
	}
	return dir
}

func TestResolveGitRemoteURL(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv("GIT_CONFIG_PARAMETERS", "")
	origin := newGitTestRepo(t, map[string]string{"origin": "git@github.com:acme/demo.git"})
	if got, err := ResolveGitRemoteURL(origin, ""); err != nil || got != "git@github.com:acme/demo.git" {
		t.Fatalf("origin lookup failed: got=%q err=%v", got, err)
	}
	if got, err := ResolveGitRemoteURL(origin, "origin"); err != nil || got != "git@github.com:acme/demo.git" {
		t.Fatalf("explicit origin lookup failed: got=%q err=%v", got, err)
	}

	single := newGitTestRepo(t, map[string]string{"upstream": "https://github.com/acme/only.git"})
	if got, err := ResolveGitRemoteURL(single, "origin"); err != nil || got != "https://github.com/acme/only.git" {
		t.Fatalf("single non-origin fallback failed: got=%q err=%v", got, err)
	}
	if got, err := ResolveGitRemoteURL(single, "upstream"); err != nil || got != "https://github.com/acme/only.git" {
		t.Fatalf("explicit upstream lookup failed: got=%q err=%v", got, err)
	}

	none := newGitTestRepo(t, nil)
	if _, err := ResolveGitRemoteURL(none, "origin"); err == nil || !strings.Contains(err.Error(), "no git remotes") {
		t.Fatalf("expected no-remote error, got %v", err)
	}

	multiple := newGitTestRepo(t, map[string]string{
		"upstream": "https://github.com/acme/one.git",
		"fork":     "https://github.com/me/two.git",
	})
	if _, err := ResolveGitRemoteURL(multiple, "origin"); err == nil || !strings.Contains(err.Error(), "multiple remotes") || !strings.Contains(err.Error(), "owner/repo") {
		t.Fatalf("expected multiple-remote error, got %v", err)
	}

	withOrigin := newGitTestRepo(t, map[string]string{
		"origin":   "https://github.com/acme/demo.git",
		"upstream": "https://github.com/acme/up.git",
	})
	if _, err := ResolveGitRemoteURL(withOrigin, "missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected missing remote error, got %v", err)
	}
	if _, err := ResolveGitRemoteURL(filepath.Join(t.TempDir(), "not-a-repo"), "origin"); err == nil {
		t.Fatal("expected error for non-git directory")
	}
}

func TestRunnerUpDerivesTargetFromGitRemote(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	seedFakeRunner(t, host, home, RunnerRecord{ID: "demo", Dir: RunnerInstallDir(home, "demo"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true, launchd: &running,
		dotRunner: dotRunnerFixture("mac-demo", upTestURL),
	})
	mgr.CwdFn = func() (string, error) { return "/tmp/project", nil }
	mgr.GitRemoteURLFn = func(dir, remote string) (string, error) {
		if dir != "/tmp/project" || remote != "upstream" {
			return "", fmt.Errorf("unexpected remote lookup dir=%q remote=%q", dir, remote)
		}
		return "git@github.com:acme/demo.git", nil
	}
	rec, err := mgr.Up(UpOptions{RemoteName: "upstream"})
	if err != nil || !rec.OK || rec.Action != "up" {
		t.Fatalf("up from git remote failed: err=%v rec=%+v", err, rec)
	}
	if rec.RunnerID != "demo" || rec.Target == nil || rec.Target.URL != upTestURL || rec.Status != RunnerStateRunningIdle {
		t.Fatalf("unexpected up receipt: %+v", rec)
	}
}

func TestRunnerUpExistingManagedRunner(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	seedFakeRunner(t, host, home, RunnerRecord{ID: "alpha", Dir: RunnerInstallDir(home, "alpha"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true, launchd: &running,
		dotRunner: dotRunnerFixture("mac-alpha", upTestURL),
	})
	rec, err := mgr.Up(UpOptions{URL: upTestURL})
	if err != nil || !rec.OK || rec.ExitCode != 0 || rec.Action != "up" {
		t.Fatalf("idempotent up failed: err=%v rec=%+v", err, rec)
	}
	if rec.RunnerID != "alpha" || rec.Status != RunnerStateRunningIdle || !strings.Contains(rec.Summary, "already running") {
		t.Fatalf("unexpected idempotent receipt: %+v", rec)
	}
	if len(host.bootstrapped) != 0 || len(host.kickstarts) != 0 {
		t.Fatalf("already-running runner must not be restarted: bootstraps=%v kickstarts=%v", host.bootstrapped, host.kickstarts)
	}
	if rec.Target == nil || rec.Target.URL != upTestURL || rec.Mode != RunnerModeHost || rec.User != "e2e" || rec.UID != 501 || rec.HomeDir != home || !rec.AquaReady {
		t.Fatalf("receipt missing target/host fields: %+v", rec)
	}

	otherURL := "https://github.com/acme/other"
	seedFakeRunner(t, host, home, RunnerRecord{ID: "beta", Dir: RunnerInstallDir(home, "beta"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true,
		dotRunner: dotRunnerFixture("mac-beta", otherURL),
	})
	started, err := mgr.Up(UpOptions{URL: otherURL})
	if err != nil || !started.OK || started.Action != "up" {
		t.Fatalf("stopped runner up failed: err=%v rec=%+v", err, started)
	}
	if started.RunnerID != "beta" || started.Status != RunnerStateRunningIdle || len(host.bootstrapped) != 1 {
		t.Fatalf("unexpected start receipt: %+v bootstraps=%v", started, host.bootstrapped)
	}
}

func TestRunnerUpExplicitIDConflict(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	running := LaunchdStatus{Loaded: true, PID: 100, State: "running"}
	seedFakeRunner(t, host, home, RunnerRecord{ID: "alpha", Dir: RunnerInstallDir(home, "alpha"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true, launchd: &running,
		dotRunner: dotRunnerFixture("mac-alpha", upTestURL),
	})
	if rec, err := mgr.Up(UpOptions{URL: upTestURL, ID: "alpha"}); err != nil || !rec.OK || rec.RunnerID != "alpha" {
		t.Fatalf("matching explicit id should succeed: err=%v rec=%+v", err, rec)
	}
	rec, err := mgr.Up(UpOptions{URL: "https://github.com/acme/other", ID: "alpha"})
	if err == nil || rec.OK || rec.ExitCode != 1 || rec.Action != "up" {
		t.Fatalf("expected id/target conflict failure: err=%v rec=%+v", err, rec)
	}
	if !strings.Contains(rec.Error, "alpha") || !strings.Contains(rec.Error, "not https://github.com/acme/other") {
		t.Fatalf("unexpected conflict message: %q", rec.Error)
	}
}

func TestRunnerUpAdoptsSingleLegacyRunner(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	legacyDir := filepath.Join(home, "legacy", "demo")
	legacyPlist, _ := seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: legacyDir, Label: "actions.runner.acme-demo.mac-demo", AgentName: "mac-demo",
		GitHubURL: upTestURL, RunsvcInBin: true,
	})
	rec, err := mgr.Up(UpOptions{URL: upTestURL})
	if err != nil || !rec.OK || rec.Action != "up" {
		t.Fatalf("legacy adopt up failed: err=%v rec=%+v", err, rec)
	}
	if rec.RunnerID != "mac-demo" || rec.Status != RunnerStateRunningIdle || rec.Runner == nil || !rec.Runner.Adopted {
		t.Fatalf("unexpected adopt receipt: %+v", rec)
	}
	if !strings.Contains(rec.Summary, "Adopted legacy runner") {
		t.Fatalf("unexpected adopt summary: %q", rec.Summary)
	}
	if _, ok := host.files[legacyPlist]; ok {
		t.Fatal("legacy plist should be removed after adoption")
	}
	if !host.hasFile(RunnerDescriptorPath(home, "mac-demo")) || len(host.bootstrapped) != 1 {
		t.Fatalf("expected adopted descriptor and bootstrap: files=%v bootstraps=%v", host.files, host.bootstrapped)
	}
}

func TestRunnerUpMultipleLegacyRunnersRequireChoice(t *testing.T) {
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, nil)
	for _, item := range []struct{ dir, label, agent string }{
		{filepath.Join(home, "legacy", "one"), "actions.runner.acme-demo.one", "mac-one"},
		{filepath.Join(home, "legacy", "two"), "actions.runner.acme-demo.two", "mac-two"},
	} {
		seedLegacyRunner(t, host, home, legacySeedOptions{
			Dir: item.dir, Label: item.label, AgentName: item.agent,
			GitHubURL: upTestURL, RunsvcInBin: true,
		})
	}
	rec, err := mgr.Up(UpOptions{URL: upTestURL})
	if err == nil || rec.OK || rec.ExitCode != 1 || rec.Action != "up" {
		t.Fatalf("expected multiple-legacy failure: err=%v rec=%+v", err, rec)
	}
	if len(rec.NextActions) != 2 {
		t.Fatalf("expected 2 adopt next actions, got %+v", rec.NextActions)
	}
	for _, action := range rec.NextActions {
		if !strings.Contains(action.Command, "aquarun runner adopt") || !strings.Contains(action.Summary, "Adopt legacy runner") {
			t.Fatalf("unexpected adopt action: %+v", action)
		}
	}
	if !strings.Contains(rec.Error, "--no-adopt") || !strings.Contains(rec.Error, "choose one") {
		t.Fatalf("unexpected multiple-legacy error: %q", rec.Error)
	}
	if len(host.bootstrapped) != 0 {
		t.Fatalf("multiple legacy candidates must not be adopted automatically: %v", host.bootstrapped)
	}
}

func TestRunnerUpNoAdoptSkipsLegacyAndInstallsNew(t *testing.T) {
	tarBytes := makeRunnerTarGz(t)
	gh, downloads := newReleaseGitHubForOps(t, tarBytes)
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	legacyDir := filepath.Join(home, "legacy", "demo")
	legacyPlist, _ := seedLegacyRunner(t, host, home, legacySeedOptions{
		Dir: legacyDir, Label: "actions.runner.acme-demo.legacy", AgentName: "legacy-agent",
		GitHubURL: upTestURL, RunsvcInBin: true,
	})
	rec, err := mgr.Up(UpOptions{
		URL: upTestURL, NoAdopt: true, WaitOnlineSec: 0,
		TokenOptions: TokenOptions{Token: "reg-token", Getenv: envLookupNone},
	})
	if err != nil || !rec.OK || rec.Action != "up" {
		t.Fatalf("no-adopt up failed: err=%v rec=%+v", err, rec)
	}
	if rec.RunnerID != "demo" || rec.Status != RunnerStateRunningIdle {
		t.Fatalf("unexpected no-adopt receipt: %+v", rec)
	}
	if _, ok := host.files[legacyPlist]; !ok {
		t.Fatal("--no-adopt must leave legacy plist untouched")
	}
	if host.hasFile(RunnerDescriptorPath(home, "legacy-agent")) {
		t.Fatal("--no-adopt must not adopt the legacy runner")
	}
	if !host.hasFile(RunnerDescriptorPath(home, "demo")) || downloads.Load() != 1 {
		t.Fatalf("expected new runner install: descriptor=%t downloads=%d", host.hasFile(RunnerDescriptorPath(home, "demo")), downloads.Load())
	}
}

func TestRunnerUpNewInstall(t *testing.T) {
	tarBytes := makeRunnerTarGz(t)
	gh, downloads := newReleaseGitHubForOps(t, tarBytes)
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	rec, err := mgr.Up(UpOptions{
		URL: "acme/demo", WaitOnlineSec: 0,
		TokenOptions: TokenOptions{Token: "reg-token", Getenv: envLookupNone},
	})
	if err != nil || !rec.OK || rec.Action != "up" || rec.ExitCode != 0 {
		t.Fatalf("new install up failed: err=%v rec=%+v", err, rec)
	}
	if rec.RunnerID != "demo" || rec.Status != RunnerStateRunningIdle || rec.Target == nil || rec.Target.URL != upTestURL {
		t.Fatalf("unexpected new install receipt: %+v", rec)
	}
	if rec.Mode != RunnerModeHost || rec.User != "e2e" || rec.UID != 501 || rec.HomeDir != home || !rec.AquaReady {
		t.Fatalf("unexpected host context: %+v", rec)
	}
	if downloads.Load() != 1 || len(host.bootstrapped) != 1 {
		t.Fatalf("expected one download and bootstrap: downloads=%d bootstraps=%v", downloads.Load(), host.bootstrapped)
	}
	if !host.hasFile(RunnerDescriptorPath(home, "demo")) || !host.hasFile(RunnerPlistPath(home, "demo")) {
		t.Fatalf("expected descriptor and plist to be written: %v", host.files)
	}
}

func TestRunnerUpDefaultIDCollisionShiftsUniqueID(t *testing.T) {
	tarBytes := makeRunnerTarGz(t)
	gh, _ := newReleaseGitHubForOps(t, tarBytes)
	home := "/Users/e2e"
	host := newFakeHost(RunnerModeHost, "e2e", 501, home)
	mgr, _ := newFakeManager(t, map[string]*fakeRunnerHost{RunnerModeHost: host}, gh)
	seedFakeRunner(t, host, home, RunnerRecord{ID: "demo", Dir: RunnerInstallDir(home, "demo"), Mode: RunnerModeHost}, seedRunnerOptions{
		createDir: true, createPlist: true,
		dotRunner: dotRunnerFixture("other-demo", "https://github.com/acme/other"),
	})
	rec, err := mgr.Up(UpOptions{
		URL: upTestURL, WaitOnlineSec: 0,
		TokenOptions: TokenOptions{Token: "reg-token", Getenv: envLookupNone},
	})
	if err != nil || !rec.OK || rec.Action != "up" {
		t.Fatalf("collision up failed: err=%v rec=%+v", err, rec)
	}
	if rec.RunnerID != "demo-2" {
		t.Fatalf("expected shifted id demo-2, got %q", rec.RunnerID)
	}
	foundWarning := false
	for _, w := range rec.Warnings {
		if strings.Contains(w, "demo") && strings.Contains(w, "already in use") && strings.Contains(w, "demo-2") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("expected id-shift warning, got %v", rec.Warnings)
	}
	if !host.hasFile(RunnerDescriptorPath(home, "demo-2")) || !host.hasFile(RunnerDescriptorPath(home, "demo")) {
		t.Fatalf("expected original descriptor preserved and demo-2 created: %v", host.files)
	}
}

func TestURLCredentialsRedactedInErrors(t *testing.T) {
	if got := redactURLCredentials("https://user:pass@github.com/acme/demo.git"); got != "https://[REDACTED]@github.com/acme/demo.git" {
		t.Fatalf("https redaction=%q", got)
	}
	if got := redactURLCredentials("git@github.com:acme/demo.git"); got != "git@github.com:acme/demo.git" {
		t.Fatalf("git@ remote must stay unchanged: %q", got)
	}
	if got := redactURLCredentials("user:pass@github.com:acme/demo.git"); strings.Contains(got, "pass") {
		t.Fatalf("scp credentials leaked: %q", got)
	}
	const secret = "https://secret-token@github.com/acme/demo.git"
	for name, err := range map[string]error{
		"parse":     func() error { _, err := ParseGitHubRunnerURL(secret); return err }(),
		"normalize": func() error { _, err := NormalizeRunnerTargetInput(secret); return err }(),
		"cli twice": func() error {
			_, _, err := parseRunnerUpArgs([]string{"--url", secret, "acme/other"}, "/tmp/missing-config.json")
			return err
		}(),
	} {
		if err == nil {
			t.Fatalf("%s: expected credentials to be rejected", name)
		}
		if strings.Contains(err.Error(), "secret-token") || !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("%s: error not redacted: %v", name, err)
		}
	}
}

func TestEnsureAquaWritesProgressToStderr(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("aquarun connect requires macOS")
	}
	uid, err := LookupUserID("daemon")
	if err != nil || uid == os.Getuid() {
		t.Skip("daemon user fixture unavailable")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("HOME", t.TempDir())
	stub := fmt.Sprintf(`#!/bin/sh
echo '<plist version="1.0"><dict><key>IOConsoleUsers</key><array><dict><key>kCGSSessionUserIDKey</key><integer>%d</integer><key>kCGSessionLoginDoneKey</key><true/></dict></array></dict></plist>'
`, uid)
	if err := os.WriteFile(filepath.Join(bin, "ioreg"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdoutW, stderrW
	mgr := &RunnerManager{}
	ensureErr := mgr.ensureAqua(RunnerModeOffscreen, "daemon")
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = stdoutW.Close()
	_ = stderrW.Close()
	stdout, _ := io.ReadAll(stdoutR)
	stderr, _ := io.ReadAll(stderrR)
	if ensureErr != nil {
		t.Fatalf("ensureAqua failed: %v (stderr=%s)", ensureErr, stderr)
	}
	if len(stdout) != 0 {
		t.Fatalf("ensureAqua must not write to stdout: %q", stdout)
	}
	if !strings.Contains(string(stderr), "[aquarun] Already connected") {
		t.Fatalf("ensureAqua progress missing from stderr: %q", stderr)
	}
}

func TestNormalizeRunnerTargetInputRedactsParseErrorCredentials(t *testing.T) {
	for _, raw := range []string{
		"https://secret-token@github.com:acme/demo.git",
		"ssh://secret-token@github.com:acme/demo.git",
	} {
		_, err := NormalizeRunnerTargetInput(raw)
		if err == nil {
			t.Fatalf("expected parse error for %q", raw)
		}
		if strings.Contains(err.Error(), "secret-token") {
			t.Fatalf("parse error leaked credentials: %v", err)
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("parse error missing redaction marker: %v", err)
		}
	}
}
