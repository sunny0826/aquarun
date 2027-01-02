package aquarun

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	aquarunassets "github.com/sunny0826/aquarun"
)

func TestLoadConfigDefaultsAndCustomFields(t *testing.T) {
	dir := t.TempDir()
	def := LoadConfig(filepath.Join(dir, "missing.json"))
	if def.User != "e2e" || def.SharedRoot != DefaultSharedRoot || def.Timeout != DefaultTimeout {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	cfgPath := filepath.Join(dir, "config.json")
	payload := `{"user":"uitest","ssh_key":"/tmp/id_test","shared_root":"/Users/Shared/custom","timeout":900,"preserve_paths":["/build/","DerivedData","build"],"excludes":["dist/"]}`
	if err := os.WriteFile(cfgPath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(cfgPath)
	if cfg.User != "uitest" || cfg.SSHKey != "/tmp/id_test" || cfg.SharedRoot != "/Users/Shared/custom" || cfg.Timeout != 900 {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	if !slices.Equal(cfg.PreservePaths, []string{"build", "DerivedData"}) {
		t.Fatalf("unexpected preserve_paths: %v", cfg.PreservePaths)
	}
	if !slices.Equal(cfg.Excludes, []string{"dist"}) {
		t.Fatalf("unexpected excludes: %v", cfg.Excludes)
	}
}

func TestResolveTargetUIDRejectsSelfAndMissing(t *testing.T) {
	okLookup := func(string) (int, error) { return 502, nil }
	uid, err := ResolveTargetUID("e2e", okLookup, 501)
	if err != nil || uid != 502 {
		t.Fatalf("expected 502, got uid=%d err=%v", uid, err)
	}
	if _, err := ResolveTargetUID("e2e", okLookup, 502); err == nil || !strings.Contains(err.Error(), "cannot be the same") {
		t.Fatalf("expected self-user error, got %v", err)
	}
	missLookup := func(string) (int, error) { return 0, errors.New("macOS user not found: missing") }
	if _, err := ResolveTargetUID("missing", missLookup, 501); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected missing-user error, got %v", err)
	}
}

func TestParseConsoleSessionMatchesSecondaryVirtualDisplay(t *testing.T) {
	unlocked := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<array><dict>
  <key>IOConsoleUsers</key>
  <array>
    <dict>
      <key>kCGSSessionUserIDKey</key><integer>501</integer>
      <key>kCGSSessionOnConsoleKey</key><true/>
      <key>kCGSessionLoginDoneKey</key><true/>
      <key>kCGSSessionAuditIDKey</key><data>AAAA</data>
    </dict>
    <dict>
      <key>kCGSSessionUserIDKey</key><integer>502</integer>
      <key>kCGSSessionOnConsoleKey</key><false/>
      <key>kCGSessionLoginDoneKey</key><true/>
    </dict>
  </array>
</dict></array>
</plist>`)
	if err := ParseConsoleSession(unlocked, 502, "e2e", "alice"); err != nil {
		t.Fatalf("expected unlocked secondary session to pass, got %v", err)
	}

	locked := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
  <key>IOConsoleUsers</key>
  <array>
    <dict>
      <key>kCGSSessionUserIDKey</key><integer>502</integer>
      <key>kCGSSessionOnConsoleKey</key><false/>
      <key>kCGSessionLoginDoneKey</key><true/>
      <key>CGSSessionScreenIsLocked</key><true/>
    </dict>
  </array>
</dict>
</plist>`)
	if err := ParseConsoleSession(locked, 502, "e2e", "alice"); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected locked error, got %v", err)
	}

	if err := ParseConsoleSession(unlocked, 503, "other", "alice"); err == nil || !strings.Contains(err.Error(), "no active GUI session") {
		t.Fatalf("expected missing session error, got %v", err)
	}
}

func TestBuildRsyncArgsPreservesCachePaths(t *testing.T) {
	args := BuildRsyncArgs(
		"/tmp/my-app",
		"/Users/Shared/aquarun/workspaces/my-app-12345678",
		"e2e",
		"/tmp/id_e2e",
		[]string{"studio/build", "DerivedData"},
		[]string{"*.tmp"},
	)
	for _, want := range []string{
		"--filter=P /studio/build/",
		"--exclude=/studio/build/",
		"--filter=P /DerivedData/",
		"--exclude=*.tmp",
		"--exclude=.git",
		"e2e@127.0.0.1:/Users/Shared/aquarun/workspaces/my-app-12345678/",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("expected %q in rsync args %v", want, args)
		}
	}
}

func TestWorkspaceSlugIsStableAndSanitized(t *testing.T) {
	s1 := WorkspaceSlug("/tmp/My Repo!")
	s2 := WorkspaceSlug("/tmp/My Repo!")
	if s1 != s2 || !strings.HasPrefix(s1, "My-Repo-") {
		t.Fatalf("unexpected slug: %q vs %q", s1, s2)
	}
}

func TestBuildLaunchAgentPlistIsValidXML(t *testing.T) {
	plist := buildLaunchAgentPlist("local.aquarun.test", []string{"/Users/Shared/bin/aquarun", "_exec", "/tmp/job & 1.json"}, DefaultPath, "/tmp/out.log")
	parsed, err := parsePlistXML(plist)
	if err != nil {
		t.Fatalf("generated plist failed XML parse: %v\n%s", err, string(plist))
	}
	dict, ok := parsed.(map[string]any)
	if !ok || dict["Label"] != "local.aquarun.test" || dict["LimitLoadToSessionType"] != "Aqua" {
		t.Fatalf("unexpected parsed plist dict: %+v", dict)
	}
	prog, _ := dict["ProgramArguments"].([]any)
	if len(prog) != 3 || prog[2] != "/tmp/job & 1.json" {
		t.Fatalf("unexpected ProgramArguments: %v", prog)
	}
}

func TestExecJobFileRunsCommandAndWritesExitCode(t *testing.T) {
	dir := t.TempDir()
	exitFile := filepath.Join(dir, "exit_code")
	jobPath := filepath.Join(dir, "job.json")
	spec := JobSpec{
		Workdir:  dir,
		Command:  []string{"/bin/sh", "-c", "exit 0"},
		Env:      map[string]string{"TEST_KEY": "ok"},
		ExitFile: exitFile,
	}
	raw, _ := json.Marshal(spec)
	if err := os.WriteFile(jobPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if rc := ExecJobFile(jobPath, ""); rc != 0 {
		t.Fatalf("expected rc=0, got %d", rc)
	}
	got, err := os.ReadFile(exitFile)
	if err != nil || strings.TrimSpace(string(got)) != "0" {
		t.Fatalf("expected exit_code=0, got %q err=%v", string(got), err)
	}
}

func TestFormatDoctorReportsPassWarnAndFail(t *testing.T) {
	rcOK, txtOK := FormatDoctor([]DoctorCheck{
		{Name: "macOS host", Status: "PASS", Detail: "darwin/arm64"},
		{Name: "Automation Mode", Status: "WARN", Detail: "requires auth", Fix: "sudo automationmodetool ..."},
	})
	if rcOK != 0 || !strings.Contains(txtOK, "[PASS] macOS host") || !strings.Contains(txtOK, "fix: sudo automationmodetool") {
		t.Fatalf("unexpected ok doctor: rc=%d out=%s", rcOK, txtOK)
	}

	rcFail, txtFail := FormatDoctor([]DoctorCheck{
		{Name: "Passwordless SSH", Status: "FAIL", Detail: "denied", Fix: "ssh-copy-id ..."},
	})
	if rcFail != 1 || !strings.Contains(txtFail, "[FAIL] Passwordless SSH") {
		t.Fatalf("unexpected fail doctor: rc=%d out=%s", rcFail, txtFail)
	}
}

func TestSaveConfigWrites0600AndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "config.json")
	in := Config{
		User:          "e2e",
		SSHKey:        "/tmp/id_e2e",
		SharedRoot:    "/Users/Shared/aquarun",
		Timeout:       1200,
		PreservePaths: []string{"/build/", "DerivedData", "build"},
	}
	if err := SaveConfig(path, in); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", perm)
	}
	got := LoadConfig(path)
	if got.User != "e2e" || got.SSHKey != "/tmp/id_e2e" || got.Timeout != 1200 || !slices.Equal(got.PreservePaths, []string{"build", "DerivedData"}) {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
}

func TestPromptYesNo(t *testing.T) {
	var out strings.Builder
	if !promptYesNo(strings.NewReader("\n"), &out, "Enable?", true) {
		t.Fatal("empty input should honor defaultYes=true")
	}
	if promptYesNo(strings.NewReader("\n"), &out, "Enable?", false) {
		t.Fatal("empty input should honor defaultYes=false")
	}
	if promptYesNo(strings.NewReader("n\n"), &out, "Enable?", true) {
		t.Fatal("'n' should return false")
	}
	if !promptYesNo(strings.NewReader("yes\n"), &out, "Enable?", false) {
		t.Fatal("'yes' should return true")
	}
}

func TestBuildExecPathIncludesDetectedToolchainsAndExtraPaths(t *testing.T) {
	home := t.TempDir()
	for _, rel := range []string{".cargo/bin", "go/bin", ".volta/bin", ".pyenv/shims"} {
		if err := os.MkdirAll(filepath.Join(home, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got := BuildExecPath(home, []string{"~/flutter/bin", "/custom/sdk/bin", "~/flutter/bin"})
	parts := filepath.SplitList(got)
	for _, want := range []string{
		filepath.Join(home, "flutter/bin"),
		"/custom/sdk/bin",
		filepath.Join(home, ".cargo/bin"),
		filepath.Join(home, "go/bin"),
		filepath.Join(home, ".volta/bin"),
		filepath.Join(home, ".pyenv/shims"),
		"/opt/homebrew/bin",
	} {
		if !slices.Contains(parts, want) {
			t.Fatalf("expected %q in PATH %v", want, parts)
		}
	}
	if slices.Contains(parts, filepath.Join(home, ".rbenv/shims")) {
		t.Fatalf("did not expect missing dir .rbenv/shims in PATH %v", parts)
	}
}

func TestResolveAutoModeAllBranches(t *testing.T) {
	okCheck := func() (int, []string, error) { return 502, nil, nil }
	failCheck := func() (int, []string, error) { return 0, nil, errors.New("no active GUI session\ndetails") }

	dLinux, _ := ResolveAutoMode("linux", true, okCheck, false)
	if dLinux.Mode != "foreground" {
		t.Fatalf("expected foreground on linux, got %+v", dLinux)
	}

	dUnconfigured, _ := ResolveAutoMode("darwin", false, failCheck, false)
	if dUnconfigured.Mode != "foreground" {
		t.Fatalf("expected foreground when unconfigured, got %+v", dUnconfigured)
	}

	dOffscreen, _ := ResolveAutoMode("darwin", true, okCheck, false)
	if dOffscreen.Mode != "offscreen" || dOffscreen.UID != 502 {
		t.Fatalf("expected offscreen uid=502, got %+v", dOffscreen)
	}

	dUnavailable, _ := ResolveAutoMode("darwin", true, failCheck, false)
	if dUnavailable.Mode != "unavailable" || dUnavailable.Reason != "no active GUI session" {
		t.Fatalf("expected unavailable, got %+v", dUnavailable)
	}

	dFallback, _ := ResolveAutoMode("darwin", true, failCheck, true)
	if dFallback.Mode != "foreground" {
		t.Fatalf("expected foreground when fallback enabled, got %+v", dFallback)
	}
}

func TestInstallAgentIdempotentAndNoDuplicates(t *testing.T) {
	home := t.TempDir()
	for _, d := range []string{".gemini", ".codex", ".claude"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	codexAgents := filepath.Join(home, ".codex", "AGENTS.md")
	if err := os.WriteFile(codexAgents, []byte("@/tmp/other.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	preview, err := InstallAgentIntegrations(home, false, true)
	if err != nil || len(preview) != 5 {
		t.Fatalf("expected 5 dry-run actions, got %d err=%v", len(preview), err)
	}
	if fileExists(filepath.Join(home, ".agents", "skills", "aquarun", "SKILL.md")) {
		t.Fatal("dry-run should not write files")
	}

	first, err := InstallAgentIntegrations(home, false, false)
	if err != nil || len(first) != 5 {
		t.Fatalf("expected 5 installed actions, got %d err=%v", len(first), err)
	}
	for _, a := range first {
		if a.Status != "INSTALLED" && a.Status != "LINKED" {
			t.Fatalf("expected INSTALLED/LINKED on first run, got %+v", a)
		}
	}
	rawCodex, err := os.ReadFile(codexAgents)
	if err != nil || !strings.Contains(string(rawCodex), "@"+filepath.Join(home, ".agents", "rules", "aquarun.md")) {
		t.Fatalf("expected canonical rule include in codex AGENTS.md, got %q", string(rawCodex))
	}

	second, err := InstallAgentIntegrations(home, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range second {
		if a.Status != "OK" {
			t.Fatalf("expected OK on idempotent second run, got %+v", a)
		}
	}
	rawCodex2, _ := os.ReadFile(codexAgents)
	if strings.Count(string(rawCodex2), "aquarun.md") != 1 {
		t.Fatalf("duplicate include written to AGENTS.md: %q", string(rawCodex2))
	}
}

func TestInstallAgentAntigravityRuleFrontmatter(t *testing.T) {
	home := t.TempDir()
	for _, d := range []string{".gemini", ".codex", ".claude"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := InstallAgentIntegrations(home, false, false); err != nil {
		t.Fatal(err)
	}

	geminiRule := filepath.Join(home, ".gemini", "config", "rules", "aquarun.md")
	raw, err := os.ReadFile(geminiRule)
	if err != nil {
		t.Fatal(err)
	}
	frontmatter := "---\ntrigger: always_on\ndescription: Run macOS native GUI, XCUITest, and Metal GPU UI E2E tests offscreen via aquarun without stealing primary desktop focus.\n---\n\n"
	if !strings.HasPrefix(string(raw), frontmatter) {
		t.Fatalf("antigravity rule missing required frontmatter: %q", string(raw))
	}
	if string(raw) != antigravityRuleMD() {
		t.Fatal("antigravity rule content does not match expected rendered rule")
	}
	if strings.Count(string(raw), "trigger: always_on") != 1 {
		t.Fatalf("duplicate frontmatter in antigravity rule: %q", string(raw))
	}

	canonicalRule := filepath.Join(home, ".agents", "rules", "aquarun.md")
	rawCanonical, err := os.ReadFile(canonicalRule)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawCanonical) != aquarunassets.RuleMD {
		t.Fatal("canonical rule must not include antigravity-specific frontmatter")
	}

	claudeRule := filepath.Join(home, ".claude", "rules", "aquarun.md")
	rawClaude, err := os.ReadFile(claudeRule)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawClaude) != aquarunassets.RuleMD {
		t.Fatal("claude code rule must not include antigravity-specific frontmatter")
	}
	if strings.HasPrefix(string(rawClaude), "---\n") {
		t.Fatalf("claude code rule unexpectedly has frontmatter: %q", string(rawClaude))
	}
}

func TestInstallAgentUpgradesAntigravityRuleWithoutFrontmatter(t *testing.T) {
	home := t.TempDir()
	geminiRule := filepath.Join(home, ".gemini", "config", "rules", "aquarun.md")
	if err := os.MkdirAll(filepath.Dir(geminiRule), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(geminiRule, []byte(aquarunassets.RuleMD), 0o644); err != nil {
		t.Fatal(err)
	}

	first, err := InstallAgentIntegrations(home, false, false)
	if err != nil {
		t.Fatal(err)
	}
	status := ""
	for _, a := range first {
		if a.Target == "Antigravity Rule" {
			status = a.Status
		}
	}
	if status != "INSTALLED" {
		t.Fatalf("expected legacy antigravity rule upgraded with INSTALLED, got %q", status)
	}
	raw, err := os.ReadFile(geminiRule)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != antigravityRuleMD() || !strings.HasPrefix(string(raw), "---\ntrigger: always_on\n") {
		t.Fatalf("legacy antigravity rule not upgraded: %q", string(raw))
	}

	second, err := InstallAgentIntegrations(home, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range second {
		if a.Status != "OK" {
			t.Fatalf("expected OK on idempotent rerun, got %+v", a)
		}
	}
	rawAgain, err := os.ReadFile(geminiRule)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawAgain) != string(raw) {
		t.Fatal("antigravity rule changed on idempotent rerun")
	}
}

func TestConfigMutationAndChecksumParsing(t *testing.T) {
	cfg := Config{User: "e2e", SharedRoot: DefaultSharedRoot, Timeout: DefaultTimeout}
	cfg = ApplyConfigMutation(cfg, "add-preserve", []string{"/build/", "DerivedData"})
	if !slices.Equal(cfg.PreservePaths, []string{"build", "DerivedData"}) {
		t.Fatalf("unexpected preserve_paths: %v", cfg.PreservePaths)
	}
	cfg = ApplyConfigMutation(cfg, "remove-preserve", []string{"build"})
	if !slices.Equal(cfg.PreservePaths, []string{"DerivedData"}) {
		t.Fatalf("unexpected preserve_paths after remove: %v", cfg.PreservePaths)
	}
	cfg = ApplyConfigMutation(cfg, "add-extra-path", []string{"~/flutter/bin", "/opt/custom/bin"})
	cfg = ApplyConfigMutation(cfg, "remove-extra-path", []string{"/opt/custom/bin"})
	if !slices.Equal(cfg.ExtraPaths, []string{"~/flutter/bin"}) {
		t.Fatalf("unexpected extra_paths: %v", cfg.ExtraPaths)
	}

	checksums := "abcdef0123  aquarun_0.1.0_darwin_arm64.tar.gz\n99887766  aquarun_0.1.0_darwin_amd64.tar.gz\n"
	got, err := ParseChecksumForFile(checksums, "aquarun_0.1.0_darwin_arm64.tar.gz")
	if err != nil || got != "abcdef0123" {
		t.Fatalf("expected abcdef0123, got %q err=%v", got, err)
	}
	if _, err := ParseChecksumForFile(checksums, "missing.tar.gz"); err == nil {
		t.Fatal("expected error for missing file")
	}

	rcJSON, outJSON := FormatDoctorJSON([]DoctorCheck{{Name: "macOS host", Status: "PASS", Detail: "darwin/arm64"}})
	if rcJSON != 0 || !strings.Contains(outJSON, `"ok": true`) {
		t.Fatalf("unexpected doctor JSON: rc=%d out=%s", rcJSON, outJSON)
	}
}

func TestBuildSyncBackArgs(t *testing.T) {
	args := BuildSyncBackArgs("/Users/Shared/aquarun/workspaces/app-1", "/tmp/work", "/studio/build/out/", "e2e", "/tmp/id_e2e")
	if args[len(args)-2] != "e2e@127.0.0.1:/Users/Shared/aquarun/workspaces/app-1/studio/build/out/" {
		t.Fatalf("unexpected remote src: %v", args)
	}
	if args[len(args)-1] != "/tmp/work/studio/build/out/" {
		t.Fatalf("unexpected local dst: %v", args)
	}
}

func TestValidateReleaseTagAndUpgradeRejectsInvalidTags(t *testing.T) {
	for _, good := range []string{"v0.1.0", "v1.2.3", "v1.2.3-rc.1", "v2.0.0-alpha1.2"} {
		if err := ValidateReleaseTag(good); err != nil {
			t.Fatalf("ValidateReleaseTag(%q) unexpected error: %v", good, err)
		}
	}
	badTags := []string{
		"",
		"v1",
		"0.1.0",
		"v1.0.0/../../attacker/repo/releases/download/v1.0.0",
		"../evil",
		"v1.0.0?foo=bar",
		"v1.0.0#frag",
		"v1.0.0;id",
	}
	for _, bad := range badTags {
		if err := ValidateReleaseTag(bad); err == nil {
			t.Fatalf("ValidateReleaseTag(%q) expected error, got nil", bad)
		}
	}

	if runtime.GOOS != "darwin" {
		return
	}
	origGet := upgradeHTTPGetBytesFn
	t.Cleanup(func() { upgradeHTTPGetBytesFn = origGet })

	httpCalls := 0
	upgradeHTTPGetBytesFn = func(url string) ([]byte, error) {
		httpCalls++
		return []byte(`{"tag_name":"v1.0.0/../../evil"}`), nil
	}
	if rc := RunUpgrade([]string{"--version", "v1.0.0/../../attacker/repo/releases/download/v1.0.0"}); rc != 2 {
		t.Fatalf("RunUpgrade invalid --version rc=%d, want 2", rc)
	}
	if httpCalls != 0 {
		t.Fatalf("RunUpgrade invalid --version must not make HTTP calls, got %d", httpCalls)
	}
	if rc := RunUpgrade(nil); rc != 1 {
		t.Fatalf("RunUpgrade poisoned API tag rc=%d, want 1", rc)
	}
	if httpCalls != 1 {
		t.Fatalf("RunUpgrade poisoned API tag must abort before downloading archive, got %d HTTP calls", httpCalls)
	}
}

func TestRunCleanAndRunConfigValidationBoundaries(t *testing.T) {
	home, _ := os.UserHomeDir()
	for _, bad := range []string{"", "relative/path", "/", "/usr", "/tmp", "/Users", "/Users/Shared", "/private/tmp", "/usr/local", home} {
		if bad == "" && home == "" {
			continue
		}
		if err := validateSharedRootForClean(bad); err == nil {
			t.Fatalf("validateSharedRootForClean(%q) expected error, got nil", bad)
		}
	}
	for _, good := range []string{DefaultSharedRoot, "/tmp/aquarun-test", filepath.Join(t.TempDir(), "shared")} {
		if err := validateSharedRootForClean(good); err != nil {
			t.Fatalf("validateSharedRootForClean(%q) unexpected error: %v", good, err)
		}
	}

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if rc := RunConfig([]string{"--config", cfgPath, "add-user", "root"}); rc != 2 {
		t.Fatalf("RunConfig add-user root rc=%d, want 2", rc)
	}
	if rc := RunConfig([]string{"--config", cfgPath, "add-user", "../evil"}); rc != 2 {
		t.Fatalf("RunConfig add-user traversal rc=%d, want 2", rc)
	}
	if rc := RunConfig([]string{"--config", cfgPath, "add-preserve", "../outside"}); rc != 2 {
		t.Fatalf("RunConfig add-preserve traversal rc=%d, want 2", rc)
	}
	if fileExists(cfgPath) {
		t.Fatalf("invalid RunConfig mutations must not create %s", cfgPath)
	}

	if runtime.GOOS == "darwin" {
		missingCfg := filepath.Join(t.TempDir(), "missing.json")
		if rc := RunClean([]string{"--config", missingCfg, "--user", "e2e", "--shared-root", "/"}); rc != 2 {
			t.Fatalf("RunClean root shared-root rc=%d, want 2", rc)
		}
		if rc := RunClean([]string{"--config", missingCfg, "--user", "e2e", "--shared-root", "relative/dir"}); rc != 2 {
			t.Fatalf("RunClean relative shared-root rc=%d, want 2", rc)
		}
		if rc := RunClean([]string{"--config", missingCfg, "--user", "root", "--shared-root", "/tmp/aquarun-clean-test"}); rc != 2 {
			t.Fatalf("RunClean root user rc=%d, want 2", rc)
		}

		tmp := t.TempDir()
		remoteHome := filepath.Join(tmp, "secondary-home")
		safeShared := filepath.Join(tmp, "safe-shared")
		linkToHome := filepath.Join(tmp, "link-to-home")
		if err := os.MkdirAll(filepath.Join(remoteHome, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remoteHome, "bin", "keep"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(safeShared, "runs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(remoteHome, linkToHome); err != nil {
			t.Fatal(err)
		}
		rmLog := filepath.Join(tmp, "rm.log")
		binDir := t.TempDir()
		sshShim := "#!/bin/sh\n" +
			"while [ $# -gt 0 ]; do\n" +
			"  case \"$1\" in\n" +
			"    -O) exit 1 ;;\n" +
			"    *@127.0.0.1)\n" +
			"      shift\n" +
			"      case \"$*\" in\n" +
			"        *\"rm -rf\"*) printf '%s\\n' \"$*\" >> " + ShellQuote(rmLog) + " ;;\n" +
			"      esac\n" +
			"      HOME=" + ShellQuote(remoteHome) + " exec /bin/sh -c \"$*\"\n" +
			"      ;;\n" +
			"  esac\n" +
			"  shift\n" +
			"done\n" +
			"exit 1\n"
		if err := os.WriteFile(filepath.Join(binDir, "ssh"), []byte(sshShim), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		if rc := RunClean([]string{"--config", missingCfg, "--user", "e2e", "--shared-root", remoteHome}); rc != 2 {
			t.Fatalf("RunClean targeting secondary user HOME rc=%d, want 2", rc)
		}
		if rc := RunClean([]string{"--config", missingCfg, "--user", "e2e", "--shared-root", linkToHome}); rc != 2 {
			t.Fatalf("RunClean targeting symlink to secondary user HOME rc=%d, want 2", rc)
		}
		if fileExists(rmLog) {
			t.Fatalf("RunClean must never run rm -rf when shared root targets secondary HOME")
		}
		if !fileExists(filepath.Join(remoteHome, "bin", "keep")) {
			t.Fatal("secondary user ~/bin/keep must remain untouched")
		}

		if rc := RunClean([]string{"--config", missingCfg, "--user", "e2e", "--shared-root", safeShared}); rc != 0 {
			t.Fatalf("RunClean on legitimate shared root rc=%d, want 0", rc)
		}
		if fileExists(filepath.Join(safeShared, "runs")) {
			t.Fatal("expected legitimate shared root runs dir to be cleaned")
		}
	}
}
