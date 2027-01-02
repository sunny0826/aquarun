package aquarun

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeExecScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunAutoForegroundAppliesExtraPaths(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	dir1 := filepath.Join(tmp, "bin1")
	dir2 := filepath.Join(tmp, "bin2")
	tildeDir := filepath.Join(fakeHome, "custom-bin")
	outFile := filepath.Join(tmp, "out.txt")
	ghOutput := filepath.Join(tmp, "github_output")
	missingCfg := filepath.Join(tmp, "missing-config.json")

	writeExecScript(t, dir1, "order-tool", "echo from-dir1 > "+ShellQuote(outFile))
	writeExecScript(t, dir2, "order-tool", "echo from-dir2 > "+ShellQuote(outFile))
	writeExecScript(t, tildeDir, "tilde-tool", "echo from-tilde >> "+ShellQuote(outFile))

	t.Setenv("HOME", fakeHome)
	t.Setenv("AQUARUN_USER", "")
	t.Setenv("AQUARUN_MEMORY_ADMISSION", "")
	t.Setenv("GITHUB_OUTPUT", ghOutput)
	origReadMemoryPressure := readMemoryPressureFn
	readMemoryPressureFn = func() (MemoryPressureSnapshot, error) {
		return MemoryPressureSnapshot{Level: MemoryPressureNormal, Label: "normal"}, nil
	}
	t.Cleanup(func() { readMemoryPressureFn = origReadMemoryPressure })
	if err := os.WriteFile(ghOutput, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	rc := RunAuto([]string{
		"--config", missingCfg,
		"--extra-path", dir1,
		"--extra-path", dir2,
		"--", "order-tool",
	})
	if rc != 0 {
		t.Fatalf("expected direct extra-path command rc=0, got %d", rc)
	}
	got, err := os.ReadFile(outFile)
	if err != nil || strings.TrimSpace(string(got)) != "from-dir1" {
		t.Fatalf("expected from-dir1, got %q err=%v", string(got), err)
	}

	rc = RunAuto([]string{
		"--config", missingCfg,
		"--extra-path", dir1,
		"--extra-path", dir2,
		"--extra-path", "~/custom-bin",
		"--", "/bin/sh", "-c", "order-tool && tilde-tool",
	})
	if rc != 0 {
		t.Fatalf("expected shell extra-path command rc=0, got %d", rc)
	}
	got, err = os.ReadFile(outFile)
	if err != nil || strings.TrimSpace(string(got)) != "from-dir1\nfrom-tilde" {
		t.Fatalf("expected from-dir1 + from-tilde, got %q err=%v", string(got), err)
	}

	ghBytes, _ := os.ReadFile(ghOutput)
	if !strings.Contains(string(ghBytes), "mode=foreground") {
		t.Fatalf("expected mode=foreground in GITHUB_OUTPUT, got %q", string(ghBytes))
	}

	cfgDir := filepath.Join(tmp, "cfg-bin")
	cfgOut := filepath.Join(tmp, "cfg-out.txt")
	writeExecScript(t, cfgDir, "cfg-tool", "echo from-cfg > "+ShellQuote(cfgOut))
	cfgPath := filepath.Join(tmp, "config.json")
	if err := SaveConfig(cfgPath, Config{
		User:       "nonexistent-aquarun-test-user",
		SharedRoot: DefaultSharedRoot,
		Timeout:    60,
		ExtraPaths: []string{cfgDir},
	}); err != nil {
		t.Fatal(err)
	}
	rc = RunAuto([]string{
		"--config", cfgPath,
		"--fallback-foreground",
		"--extra-path", dir1,
		"--", "/bin/sh", "-c", "cfg-tool && order-tool",
	})
	if rc != 0 {
		t.Fatalf("expected fallback-foreground merged extra-paths rc=0, got %d", rc)
	}
	gotCfg, err := os.ReadFile(cfgOut)
	if err != nil || strings.TrimSpace(string(gotCfg)) != "from-cfg" {
		t.Fatalf("expected cfg-tool output from-cfg, got %q err=%v", string(gotCfg), err)
	}
	got, err = os.ReadFile(outFile)
	if err != nil || strings.TrimSpace(string(got)) != "from-dir1" {
		t.Fatalf("expected order-tool output from-dir1, got %q err=%v", string(got), err)
	}

	explicitDir := filepath.Join(tmp, "explicit-bin")
	writeExecScript(t, explicitDir, "order-tool", "echo from-explicit > "+ShellQuote(outFile))
	rc = RunAuto([]string{
		"--config", missingCfg,
		"--extra-path", dir1,
		"--env", "PATH=" + explicitDir + ":/usr/bin:/bin",
		"--", "/bin/sh", "-c", "order-tool",
	})
	if rc != 0 {
		t.Fatalf("expected explicit PATH override rc=0, got %d", rc)
	}
	got, err = os.ReadFile(outFile)
	if err != nil || strings.TrimSpace(string(got)) != "from-explicit" {
		t.Fatalf("expected explicit PATH precedence from-explicit, got %q err=%v", string(got), err)
	}
}

func extractActionRunScript(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "action.yml"))
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	lines := strings.Split(string(raw), "\n")
	inExecStep := false
	runIndent := -1
	blockIndent := -1
	var out []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if runIndent >= 0 {
			if trimmed == "" {
				out = append(out, "")
				continue
			}
			if indent <= runIndent {
				break
			}
			if blockIndent < 0 {
				blockIndent = indent
			}
			if len(line) >= blockIndent {
				out = append(out, line[blockIndent:])
			} else {
				out = append(out, trimmed)
			}
			continue
		}
		if trimmed == "- id: exec" {
			inExecStep = true
			continue
		}
		if inExecStep && trimmed == "run: |" {
			runIndent = indent
		}
	}
	if len(out) == 0 {
		t.Fatal("could not find id: exec run: | block in action.yml")
	}
	return strings.Join(out, "\n")
}

func parseActionInputKeys(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "action.yml"))
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	keys := map[string]bool{}
	inInputs := false
	keyIndent := -1
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 0 {
			inInputs = trimmed == "inputs:"
			keyIndent = -1
			continue
		}
		if !inInputs {
			continue
		}
		if keyIndent < 0 {
			keyIndent = indent
		}
		if indent == keyIndent && strings.HasSuffix(trimmed, ":") {
			keys[strings.TrimSuffix(trimmed, ":")] = true
		}
	}
	return keys
}

func TestActionYmlForegroundExtraPathsOrderAndTilde(t *testing.T) {
	script := extractActionRunScript(t)
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	dir1 := filepath.Join(tmp, "bin1")
	dir2 := filepath.Join(tmp, "bin2")
	tildeDir := filepath.Join(fakeHome, "sdk-bin")
	shimDir := filepath.Join(tmp, "shims")
	ghOutput := filepath.Join(tmp, "github_output")

	writeExecScript(t, dir1, "order-tool", "echo from-dir1")
	writeExecScript(t, dir2, "order-tool", "echo from-dir2")
	writeExecScript(t, tildeDir, "tilde-tool", "echo from-tilde")
	writeExecScript(t, shimDir, "uname", "echo Linux")
	if err := os.WriteFile(ghOutput, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bash", "-c", script)
	cmd.Env = []string{
		"HOME=" + fakeHome,
		"PATH=" + shimDir + ":/usr/bin:/bin",
		"GITHUB_OUTPUT=" + ghOutput,
		"AQUARUN_ACTION_CMD=printf '%s|%s|%s\\n' \"$(order-tool)\" \"$(tilde-tool)\" \"${ASSET_FILE}\"",
		"AQUARUN_ACTION_SHELL=bash",
		"AQUARUN_ACTION_UNAVAILABLE_EXIT=75",
		"AQUARUN_ACTION_PRESERVE_PATHS=",
		"AQUARUN_ACTION_SYNC_BACK_PATHS=",
		"AQUARUN_ACTION_EXTRA_PATHS=" + dir1 + ", " + dir2 + ", ~/sdk-bin",
		"AQUARUN_ACTION_ENV_VARS=",
		"AQUARUN_ACTION_STAGE_ASSETS=ASSET_FILE=~/fixtures/model.bin",
		"AQUARUN_ACTION_TIMEOUT=",
		"AQUARUN_ACTION_FALLBACK_FG=false",
		"AQUARUN_ACTION_AUTO_INSTALL=false",
		"AQUARUN_ACTION_VERSION=",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("action script failed: %v\n%s", err, string(out))
	}
	wantLine := "from-dir1|from-tilde|" + filepath.Join(fakeHome, "fixtures", "model.bin")
	if !strings.Contains(string(out), wantLine) {
		t.Fatalf("expected %q in output, got:\n%s", wantLine, string(out))
	}
}

func TestActionYmlAutoInstallOptions(t *testing.T) {
	script := extractActionRunScript(t)
	inputs := parseActionInputKeys(t)
	for _, inputKey := range []string{"auto-install", "aquarun-version"} {
		if !inputs[inputKey] {
			t.Fatalf("expected action.yml inputs section to declare %q, got %v", inputKey, inputs)
		}
	}

	runCase := func(t *testing.T, unameVal, autoInstall, versionInput, actionRef string, preinstall bool) (installLog string, aquarunLog string, ghPath string, out string) {
		t.Helper()
		if !preinstall && unameVal == "Darwin" && (fileExists("/opt/homebrew/bin/aquarun") || fileExists("/usr/local/bin/aquarun")) {
			t.Skip("system aquarun installed in /opt/homebrew/bin or /usr/local/bin")
		}
		tmp := t.TempDir()
		fakeHome := filepath.Join(tmp, "home")
		binDir := filepath.Join(tmp, "bin")
		shimDir := filepath.Join(tmp, "shims")
		actionDir := filepath.Join(tmp, "action")
		ghOutput := filepath.Join(tmp, "github_output")
		ghPathFile := filepath.Join(tmp, "github_path")
		installLogFile := filepath.Join(tmp, "install.log")
		aquarunLogFile := filepath.Join(tmp, "aquarun.log")

		writeExecScript(t, shimDir, "uname", "echo "+unameVal)
		if err := os.WriteFile(ghOutput, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ghPathFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if preinstall {
			writeExecScript(t, binDir, "aquarun", "printf 'preinstalled:TOK=%s:%s\\n' \"${AQUARUN_GITHUB_TOKEN:-}\" \"$*\" > "+ShellQuote(aquarunLogFile))
		}
		mockInstall := strings.Join([]string{
			"printf 'FORCE=%s VER=%s TOK=%s BIN=%s\\n' \"${AQUARUN_FORCE_DOWNLOAD:-}\" \"${AQUARUN_VERSION:-}\" \"${AQUARUN_GITHUB_TOKEN:-}\" \"${AQUARUN_BIN_DIR:-}\" > " + ShellQuote(installLogFile),
			"mkdir -p \"${AQUARUN_BIN_DIR}\"",
			"cat <<'EOF' > \"${AQUARUN_BIN_DIR}/aquarun\"",
			"#!/bin/sh",
			"printf 'installed:TOK=%s:%s\\n' \"${AQUARUN_GITHUB_TOKEN:-}\" \"$*\" > " + ShellQuote(aquarunLogFile),
			"EOF",
			"chmod 755 \"${AQUARUN_BIN_DIR}/aquarun\"",
		}, "\n")
		writeExecScript(t, actionDir, "install.sh", mockInstall)

		cmd := exec.Command("bash", "-c", script)
		cmd.Env = []string{
			"HOME=" + fakeHome,
			"PATH=" + shimDir + ":/usr/bin:/bin",
			"AQUARUN_BIN_DIR=" + binDir,
			"GITHUB_OUTPUT=" + ghOutput,
			"GITHUB_PATH=" + ghPathFile,
			"GITHUB_ACTION_PATH=" + actionDir,
			"GITHUB_ACTION_REF=" + actionRef,
			"AQUARUN_GITHUB_TOKEN=secret-token",
			"AQUARUN_ACTION_CMD=printf 'USER_TOK=%s\\n' \"${AQUARUN_GITHUB_TOKEN:-}\"",
			"AQUARUN_ACTION_SHELL=bash",
			"AQUARUN_ACTION_UNAVAILABLE_EXIT=75",
			"AQUARUN_ACTION_PRESERVE_PATHS=",
			"AQUARUN_ACTION_SYNC_BACK_PATHS=",
			"AQUARUN_ACTION_EXTRA_PATHS=",
			"AQUARUN_ACTION_ENV_VARS=",
			"AQUARUN_ACTION_STAGE_ASSETS=",
			"AQUARUN_ACTION_TIMEOUT=",
			"AQUARUN_ACTION_FALLBACK_FG=false",
			"AQUARUN_ACTION_AUTO_INSTALL=" + autoInstall,
			"AQUARUN_ACTION_VERSION=" + versionInput,
		}
		rawOut, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("action script failed: %v\n%s", err, string(rawOut))
		}
		b1, _ := os.ReadFile(installLogFile)
		b2, _ := os.ReadFile(aquarunLogFile)
		b3, _ := os.ReadFile(ghPathFile)
		return strings.TrimSpace(string(b1)), strings.TrimSpace(string(b2)), strings.TrimSpace(string(b3)), string(rawOut)
	}

	t.Run("disabled_by_default_and_token_unset", func(t *testing.T) {
		inst, aq, _, out := runCase(t, "Darwin", "false", "", "v0.2.2", false)
		if inst != "" || aq != "" || !strings.Contains(out, "mode=foreground") {
			t.Fatalf("expected foreground without install, got inst=%q aq=%q out=%s", inst, aq, out)
		}
		if !strings.Contains(out, "USER_TOK=\n") || strings.Contains(out, "secret-token") {
			t.Fatalf("expected AQUARUN_GITHUB_TOKEN unset for user command, got out=%q", out)
		}
	})

	t.Run("auto_install_pins_semver_ref_and_scrubs_token", func(t *testing.T) {
		inst, aq, ghPath, _ := runCase(t, "Darwin", "true", "", "v0.2.2", false)
		if !strings.Contains(inst, "FORCE=1 VER=v0.2.2 TOK=secret-token ") {
			t.Fatalf("expected semver ref pin with token for installer, got %q", inst)
		}
		if !strings.HasPrefix(aq, "installed:TOK=:auto ") {
			t.Fatalf("expected installed aquarun auto without leaked token, got %q", aq)
		}
		if ghPath == "" {
			t.Fatal("expected GITHUB_PATH to include install bin dir")
		}
	})

	t.Run("auto_install_version_passthrough_and_unsafe_ref_ignored", func(t *testing.T) {
		inst, _, _, _ := runCase(t, "Darwin", "true", "0.2.1", "v0.2.2", false)
		if !strings.Contains(inst, "FORCE=1 VER=0.2.1 ") {
			t.Fatalf("expected raw version passthrough to install.sh, got %q", inst)
		}
		instLatest, _, _, _ := runCase(t, "Darwin", "true", "latest", "v0.2.2", false)
		if !strings.Contains(instLatest, "FORCE=1 VER=latest ") {
			t.Fatalf("expected latest passthrough to install.sh, got %q", instLatest)
		}
		instTraversal, _, _, _ := runCase(t, "Darwin", "true", "", "v0.2.2/../../../evil", false)
		if !strings.Contains(instTraversal, "FORCE=1 VER= ") {
			t.Fatalf("expected unsafe ref to be ignored (empty VER), got %q", instTraversal)
		}
	})

	t.Run("auto_install_skips_when_already_installed_or_linux", func(t *testing.T) {
		instPre, aqPre, _, _ := runCase(t, "Darwin", "true", "v0.2.2", "v0.2.2", true)
		if instPre != "" || !strings.HasPrefix(aqPre, "preinstalled:TOK=:auto ") {
			t.Fatalf("expected skip install and scrub token when preinstalled, got inst=%q aq=%q", instPre, aqPre)
		}
		instLinux, aqLinux, _, outLinux := runCase(t, "Linux", "true", "v0.2.2", "v0.2.2", false)
		if instLinux != "" || aqLinux != "" || !strings.Contains(outLinux, "mode=foreground") {
			t.Fatalf("expected skip install on Linux, got inst=%q aq=%q out=%s", instLinux, aqLinux, outLinux)
		}
	})
}

func TestInstallShRejectsInvalidTags(t *testing.T) {
	installPath, err := filepath.Abs(filepath.Join("..", "..", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	shimDir := filepath.Join(tmp, "shims")
	writeExecScript(t, shimDir, "uname", `if [ "${1:-}" = "-m" ]; then echo arm64; else echo Darwin; fi`)

	badTags := []string{
		"v1.0.0/../../attacker/repo/releases/download/v1.0.0",
		"../evil",
		"v1.0.0?foo=bar",
		"v1.0.0;id",
		"v1",
	}
	for _, tag := range badTags {
		cmd := exec.Command("bash", installPath)
		cmd.Env = []string{
			"HOME=" + filepath.Join(tmp, "home"),
			"PATH=" + shimDir + ":/usr/bin:/bin",
			"AQUARUN_BIN_DIR=" + filepath.Join(tmp, "bin"),
			"AQUARUN_FORCE_DOWNLOAD=1",
			"AQUARUN_VERSION=" + tag,
		}
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected install.sh to reject tag %q, but it succeeded:\n%s", tag, string(out))
		}
		if !strings.Contains(string(out), "invalid release tag") {
			t.Fatalf("expected invalid release tag error for %q, got:\n%s", tag, string(out))
		}
	}

	argvLog := filepath.Join(tmp, "curl-argv.log")
	stdinLog := filepath.Join(tmp, "curl-stdin.log")
	writeExecScript(t, shimDir, "curl", strings.Join([]string{
		"printf '%s\\n' \"$*\" > " + ShellQuote(argvLog),
		"cat > " + ShellQuote(stdinLog),
		"printf '{\"tag_name\":\"v1.0.0/../../evil\"}\\n'",
	}, "\n"))

	cmd := exec.Command("bash", installPath)
	cmd.Env = []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"PATH=" + shimDir + ":/usr/bin:/bin",
		"AQUARUN_BIN_DIR=" + filepath.Join(tmp, "bin"),
		"AQUARUN_FORCE_DOWNLOAD=1",
		"AQUARUN_VERSION=latest",
		"AQUARUN_GITHUB_TOKEN=ghs_test_secret_123",
	}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "invalid release tag") {
		t.Fatalf("expected poisoned API tag rejection, got err=%v out=%s", err, string(out))
	}
	argvBytes, _ := os.ReadFile(argvLog)
	if strings.Contains(string(argvBytes), "ghs_test_secret_123") {
		t.Fatalf("token leaked into curl argv: %q", string(argvBytes))
	}
	stdinBytes, _ := os.ReadFile(stdinLog)
	if !strings.Contains(string(stdinBytes), `header = "Authorization: Bearer ghs_test_secret_123"`) {
		t.Fatalf("expected Authorization header via curl -K -, got %q", string(stdinBytes))
	}

	badTokCmd := exec.Command("bash", installPath)
	badTokCmd.Env = []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"PATH=" + shimDir + ":/usr/bin:/bin",
		"AQUARUN_BIN_DIR=" + filepath.Join(tmp, "bin"),
		"AQUARUN_FORCE_DOWNLOAD=1",
		"AQUARUN_VERSION=latest",
		"AQUARUN_GITHUB_TOKEN=bad\"token",
	}
	badOut, badErr := badTokCmd.CombinedOutput()
	if badErr == nil || !strings.Contains(string(badOut), "invalid characters in GitHub token") {
		t.Fatalf("expected invalid token rejection, got err=%v out=%s", badErr, string(badOut))
	}

	_ = os.Remove(stdinLog)
	ghesCmd := exec.Command("bash", installPath)
	ghesCmd.Env = []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"PATH=" + shimDir + ":/usr/bin:/bin",
		"AQUARUN_BIN_DIR=" + filepath.Join(tmp, "bin"),
		"AQUARUN_FORCE_DOWNLOAD=1",
		"AQUARUN_VERSION=latest",
		"AQUARUN_GITHUB_TOKEN=",
		"GH_TOKEN=enterprise_secret",
		"GITHUB_TOKEN=enterprise_secret",
	}
	_, _ = ghesCmd.CombinedOutput()
	ghesStdin, _ := os.ReadFile(stdinLog)
	if strings.Contains(string(ghesStdin), "enterprise_secret") || strings.Contains(string(ghesStdin), "Authorization:") {
		t.Fatalf("enterprise token leaked to public api.github.com: %q", string(ghesStdin))
	}
}

func TestAutoPrepFailureOutcome(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		prepRC     int
		fallbackFG bool
		wantMode   string
		wantRC     int
	}{
		{name: "locked without fallback", err: errOffscreenScreenLocked, prepRC: 1, wantMode: "unavailable", wantRC: DefaultUnavailableExitCode},
		{name: "unknown lock without fallback", err: errOffscreenLockStateUnknown, prepRC: 1, wantMode: "unavailable", wantRC: DefaultUnavailableExitCode},
		{name: "locked with fallback", err: errOffscreenScreenLocked, prepRC: 1, fallbackFG: true, wantMode: "foreground", wantRC: 0},
		{name: "unknown lock with fallback", err: errOffscreenLockStateUnknown, prepRC: 1, fallbackFG: true, wantMode: "foreground", wantRC: 0},
		{name: "lock timeout keeps 124", err: nil, prepRC: 124, fallbackFG: true, wantMode: "", wantRC: 124},
		{name: "interrupt keeps 130", err: nil, prepRC: 130, wantMode: "", wantRC: 130},
		{name: "non-preflight error keeps rc", err: errors.New("lock dir unwritable"), prepRC: 1, fallbackFG: true, wantMode: "", wantRC: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode, rc, reason := autoPrepFailureOutcome(tc.err, tc.prepRC, tc.fallbackFG, DefaultUnavailableExitCode)
			if mode != tc.wantMode || rc != tc.wantRC {
				t.Fatalf("got mode=%q rc=%d, want mode=%q rc=%d", mode, rc, tc.wantMode, tc.wantRC)
			}
			if tc.wantMode != "" && tc.err != nil && !strings.Contains(reason, tc.err.Error()) {
				t.Fatalf("expected reason to include %q, got %q", tc.err.Error(), reason)
			}
		})
	}
}

func TestRunAutoWritesSingleGitHubOutputModeOnPreflightFailure(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only offscreen path")
	}
	origCheck := checkOffscreenSessionFn
	origPrep := prepareOffscreenRunFn
	t.Cleanup(func() {
		checkOffscreenSessionFn = origCheck
		prepareOffscreenRunFn = origPrep
	})

	checkOffscreenSessionFn = func(user, sshKey string) (int, []string, error) {
		return 599, nil, nil
	}

	cases := []struct {
		name      string
		extraArgs []string
		prepRC    int
		prepErr   error
		wantRC    int
		wantLines []string
	}{
		{
			name:      "preflight_fallback_foreground_single_line",
			extraArgs: []string{"--fallback-foreground"},
			prepRC:    1,
			prepErr:   errOffscreenScreenLocked,
			wantRC:    0,
			wantLines: []string{"mode=foreground"},
		},
		{
			name:      "preflight_unavailable_single_line",
			prepRC:    1,
			prepErr:   errOffscreenScreenLocked,
			wantRC:    DefaultUnavailableExitCode,
			wantLines: []string{"mode=unavailable"},
		},
		{
			name:      "lock_timeout_emits_no_stale_mode",
			extraArgs: []string{"--fallback-foreground"},
			prepRC:    124,
			prepErr:   nil,
			wantRC:    124,
			wantLines: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			ghOut := filepath.Join(tmp, "github_output")
			if err := os.WriteFile(ghOut, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AQUARUN_USER", "")
			t.Setenv("AQUARUN_SSH_KEY", "")
			t.Setenv("AQUARUN_SHARED_ROOT", "")
			t.Setenv("AQUARUN_MEMORY_ADMISSION", "")
			t.Setenv("GITHUB_OUTPUT", ghOut)

			prepareOffscreenRunFn = func(offscreenPrepOptions) (*offscreenPrep, int, error) {
				return nil, tc.prepRC, tc.prepErr
			}

			args := append([]string{"--config", filepath.Join(tmp, "missing.json"), "--user", "offscreen"}, tc.extraArgs...)
			args = append(args, "--", "/bin/sh", "-c", "exit 0")
			rc := RunAuto(args)
			if rc != tc.wantRC {
				t.Fatalf("RunAuto rc=%d, want %d", rc, tc.wantRC)
			}
			raw, err := os.ReadFile(ghOut)
			if err != nil {
				t.Fatal(err)
			}
			trimmed := strings.TrimSpace(string(raw))
			var gotLines []string
			if trimmed != "" {
				gotLines = strings.Split(trimmed, "\n")
			}
			if len(gotLines) != len(tc.wantLines) {
				t.Fatalf("GITHUB_OUTPUT lines=%q, want %q", gotLines, tc.wantLines)
			}
			for i := range tc.wantLines {
				if gotLines[i] != tc.wantLines[i] {
					t.Fatalf("GITHUB_OUTPUT[%d]=%q, want %q", i, gotLines[i], tc.wantLines[i])
				}
			}
		})
	}
}

func TestRunAutoOffscreenRunsSingleSessionCheckAndForwardsTypedSpec(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only offscreen path")
	}
	origCheck := checkOffscreenSessionFn
	origPrep := prepareOffscreenRunFn
	origExec := executeOffscreenCommandFn
	t.Cleanup(func() {
		checkOffscreenSessionFn = origCheck
		prepareOffscreenRunFn = origPrep
		executeOffscreenCommandFn = origExec
	})

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	if err := SaveConfig(cfgPath, Config{
		User:          "e2e",
		SSHKey:        filepath.Join(tmp, "id_e2e"),
		SharedRoot:    filepath.Join(tmp, "shared"),
		Timeout:       90,
		PreservePaths: []string{".build"},
		Excludes:      []string{"*.tmp"},
		ExtraPaths:    []string{"/opt/cfg/bin"},
	}); err != nil {
		t.Fatal(err)
	}
	ghOut := filepath.Join(tmp, "github_output")
	if err := os.WriteFile(ghOut, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AQUARUN_USER", "")
	t.Setenv("AQUARUN_SSH_KEY", "")
	t.Setenv("AQUARUN_SHARED_ROOT", "")
	t.Setenv("AQUARUN_TIMEOUT", "")
	t.Setenv("AQUARUN_MEMORY_ADMISSION", "")
	t.Setenv("GITHUB_OUTPUT", ghOut)

	checkCalls := 0
	checkOffscreenSessionFn = func(user, sshKey string) (int, []string, error) {
		checkCalls++
		return 512, nil, nil
	}
	releaseCalls := 0
	prepareOffscreenRunFn = func(opts offscreenPrepOptions) (*offscreenPrep, int, error) {
		return &offscreenPrep{release: func() { releaseCalls++ }}, 0, nil
	}
	var gotSpec offscreenCommandSpec
	executeOffscreenCommandFn = func(spec offscreenCommandSpec) int {
		gotSpec = spec
		return 0
	}

	rc := RunAuto([]string{
		"--config", cfgPath,
		"--preserve-path", "DerivedData",
		"--sync-back", "artifacts",
		"--exclude", "*.log",
		"--extra-path", "/opt/cli/bin",
		"--env", "FOO=bar",
		"--no-mise",
		"--", "swift", "test",
	})
	if rc != 0 {
		t.Fatalf("RunAuto rc=%d, want 0", rc)
	}
	if checkCalls != 1 {
		t.Fatalf("expected exactly 1 CheckOffscreenSession call, got %d", checkCalls)
	}
	if releaseCalls != 1 {
		t.Fatalf("expected prep.Release exactly once, got %d", releaseCalls)
	}
	if gotSpec.UID != 512 || !gotSpec.NoMise || len(gotSpec.PreservePaths) != 2 || len(gotSpec.SyncBackPaths) != 1 || len(gotSpec.Excludes) != 2 || len(gotSpec.ExtraPaths) != 2 || len(gotSpec.Command) != 2 {
		t.Fatalf("unexpected forwarded spec: %+v", gotSpec)
	}
	rawOut, _ := os.ReadFile(ghOut)
	if strings.TrimSpace(string(rawOut)) != "mode=offscreen" {
		t.Fatalf("expected single mode=offscreen in GITHUB_OUTPUT, got %q", string(rawOut))
	}
}

func TestRunCommandValidatesUsageBeforeSessionCheck(t *testing.T) {
	origCheck := checkOffscreenSessionFn
	t.Cleanup(func() { checkOffscreenSessionFn = origCheck })

	checkCalls := 0
	checkOffscreenSessionFn = func(user, sshKey string) (int, []string, error) {
		checkCalls++
		return 512, nil, nil
	}

	tmp := t.TempDir()
	missingCfg := filepath.Join(tmp, "missing.json")
	cases := [][]string{
		{"--config", missingCfg},
		{"--config", missingCfg, "--memory-admission", "bogus", "--", "echo", "hi"},
		{"--config", missingCfg, "--preserve-path", "../evil", "--", "echo", "hi"},
		{"--config", missingCfg, "--stage-asset", "INVALID", "--", "echo", "hi"},
		{"--config", missingCfg, "--stage-asset", "FOO=", "--", "echo", "hi"},
	}
	for _, argv := range cases {
		if rc := runCommand(argv); rc != 2 {
			t.Fatalf("runCommand(%v) rc=%d, want 2", argv, rc)
		}
	}
	marker := filepath.Join(tmp, "should-not-run")
	autoCases := [][]string{
		{"--config", missingCfg, "--fallback-foreground", "--stage-asset", "INVALID", "--", "/bin/sh", "-c", "touch " + ShellQuote(marker)},
		{"--config", missingCfg, "--fallback-foreground", "--stage-asset", "FOO=", "--", "/bin/sh", "-c", "touch " + ShellQuote(marker)},
		{"--config", missingCfg, "--user", "offscreen", "--fallback-foreground", "--stage-asset", "=path", "--", "/bin/sh", "-c", "touch " + ShellQuote(marker)},
	}
	for _, argv := range autoCases {
		if rc := RunAuto(argv); rc != 2 {
			t.Fatalf("RunAuto(%v) rc=%d, want 2", argv, rc)
		}
	}
	if fileExists(marker) {
		t.Fatal("RunAuto must reject malformed --stage-asset before running foreground command")
	}
	if checkCalls != 0 {
		t.Fatalf("expected usage validation to fail before CheckOffscreenSession, got %d calls", checkCalls)
	}
}
