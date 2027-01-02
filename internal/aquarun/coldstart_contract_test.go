package aquarun

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func sanitizedInstallEnv(home, binDir string, extra ...string) []string {
	drop := map[string]bool{
		"HOME":                   true,
		"AQUARUN_BIN_DIR":        true,
		"AQUARUN_WITH_AGENT":     true,
		"AQUARUN_FORCE_DOWNLOAD": true,
		"AQUARUN_VERSION":        true,
		"CI":                     true,
		"GITHUB_ACTIONS":         true,
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "HOME="+home, "AQUARUN_BIN_DIR="+binDir)
	env = append(env, extra...)
	return env
}

func runInstallScriptForTest(t *testing.T, repoRoot, home, binDir string, extraEnv []string, args ...string) string {
	t.Helper()
	cmdArgs := append([]string{filepath.Join(repoRoot, "install.sh")}, args...)
	cmd := exec.Command("bash", cmdArgs...)
	cmd.Dir = repoRoot
	cmd.Env = sanitizedInstallEnv(home, binDir, extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func TestContractColdStartAgentOnboarding(t *testing.T) {
	t.Run("evaluate init plan actions are self-describing with dependency ordering", func(t *testing.T) {
		_, actions, ready := EvaluateInitPlan(InitPlanInput{
			User:           "e2e",
			ExecutablePath: "/Users/alice/.local/bin/aquarun",
			SSHPubKeyPath:  "/Users/alice/.ssh/id_e2e_local.pub",
		})
		if ready || len(actions) != 3 {
			t.Fatalf("expected 3 fresh actions, got ready=%v actions=%+v", ready, actions)
		}
		priv := actions[0]
		if priv.ID != "privileged_setup" || priv.Actor != "user" || priv.AgentCommand != "" {
			t.Fatalf("privileged_setup must require user actor without agent_command: %+v", priv)
		}
		if !strings.Contains(priv.AgentInstruction, "Do not run sudo") || !strings.Contains(priv.AgentInstruction, "recheck_command") {
			t.Fatalf("privileged_setup missing safe agent_instruction: %+v", priv)
		}
		if len(priv.BlockedBy) != 0 {
			t.Fatalf("privileged_setup should not be blocked: %+v", priv.BlockedBy)
		}

		share := actions[1]
		if share.ID != "enable_sharing" || share.Actor != "agent_then_user" || share.AgentCommand != "open "+FormatShellArg(paneSharing) {
			t.Fatalf("unexpected enable_sharing metadata: %+v", share)
		}
		if !slices.Equal(share.BlockedBy, []string{"privileged_setup"}) {
			t.Fatalf("enable_sharing should wait for user creation, got blocked_by=%v", share.BlockedBy)
		}

		conn := actions[2]
		if conn.ID != "connect_desktop" || conn.Actor != "agent_then_user" || conn.AgentCommand != "aquarun connect --wait 0" {
			t.Fatalf("unexpected connect_desktop metadata: %+v", conn)
		}
		if !slices.Equal(conn.BlockedBy, []string{"privileged_setup", "enable_sharing"}) {
			t.Fatalf("connect_desktop blocked_by=%v want [privileged_setup enable_sharing]", conn.BlockedBy)
		}

		_, existingUserActions, _ := EvaluateInitPlan(InitPlanInput{
			User:              "e2e",
			SkipXCUITest:      true,
			UserExists:        true,
			TargetUID:         502,
			RemoteLoginOn:     false,
			ScreenSharingOn:   false,
			PasswordlessSSHOK: false,
			AquaSessionOK:     false,
		})
		if len(existingUserActions) != 2 || len(existingUserActions[0].BlockedBy) != 0 {
			t.Fatalf("existing user sharing action must not be blocked: %+v", existingUserActions)
		}
		if !slices.Equal(existingUserActions[1].BlockedBy, []string{"enable_sharing"}) {
			t.Fatalf("expected connect blocked only by enable_sharing: %+v", existingUserActions[1].BlockedBy)
		}

		_, xcuiOnlyActions, _ := EvaluateInitPlan(InitPlanInput{
			User:              "e2e",
			SkipXCUITest:      false,
			UserExists:        true,
			TargetUID:         502,
			RemoteLoginOn:     true,
			ScreenSharingOn:   true,
			PasswordlessSSHOK: true,
			DevToolsOK:        false,
			AutomationModeOK:  true,
			AquaSessionOK:     false,
		})
		if len(xcuiOnlyActions) != 2 || xcuiOnlyActions[1].ID != "connect_desktop" || len(xcuiOnlyActions[1].BlockedBy) != 0 {
			t.Fatalf("connect_desktop must not be blocked by XCUITest-only sudo action: %+v", xcuiOnlyActions)
		}
	})

	t.Run("non-interactive init installs skill and emits self-describing json and text", func(t *testing.T) {
		dir := t.TempDir()
		fakeHome := filepath.Join(dir, "home")
		if err := os.MkdirAll(filepath.Join(fakeHome, ".gemini"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", fakeHome)

		cfgPath := filepath.Join(dir, "config.json")
		keyPath := filepath.Join(dir, "ssh", "id_coldstart_local")

		rcJSON, outJSON := contractCaptureOutput(t, func() int {
			return RunNonInteractiveInit(nonInteractiveInitOptions{
				ConfigPath:   cfgPath,
				Existing:     DefaultConfig(),
				User:         "aquarun_missing_coldstart",
				SSHKey:       keyPath,
				SharedRoot:   DefaultSharedRoot,
				SkipXCUITest: true,
				SkipAgent:    false,
				AsJSON:       true,
			})
		})
		if rcJSON != 1 {
			t.Fatalf("expected rc=1, got %d (%s)", rcJSON, outJSON)
		}
		var rep InitReport
		if err := json.Unmarshal([]byte(outJSON), &rep); err != nil {
			t.Fatalf("parse InitReport JSON: %v\n%s", err, outJSON)
		}
		wantSkill := filepath.Join(fakeHome, ".agents", "skills", "aquarun", "SKILL.md")
		if rep.SkillPath != wantSkill || !fileExists(wantSkill) {
			t.Fatalf("expected installed skill_path=%q, got %q", wantSkill, rep.SkillPath)
		}
		if !fileExists(filepath.Join(fakeHome, ".gemini", "config", "rules", "aquarun.md")) {
			t.Fatal("expected Antigravity rule installed in isolated HOME")
		}
		if !strings.Contains(rep.RecheckCommand, "aquarun init --non-interactive --json") || !strings.Contains(rep.RecheckCommand, "--user aquarun_missing_coldstart") || !strings.Contains(rep.RecheckCommand, "--skip-xcuitest") {
			t.Fatalf("unexpected recheck_command: %q", rep.RecheckCommand)
		}
		if !strings.Contains(rep.VerifyCommand, "aquarun check") || !strings.Contains(rep.VerifyCommand, "--user aquarun_missing_coldstart") {
			t.Fatalf("unexpected verify_command: %q", rep.VerifyCommand)
		}
		if !strings.Contains(rep.AgentGuidance, "Never run sudo") || !strings.Contains(rep.AgentGuidance, "recheck_command") {
			t.Fatalf("unexpected agent_guidance: %q", rep.AgentGuidance)
		}
		if len(rep.NextActions) == 0 || rep.NextActions[0].Actor != "user" || rep.NextActions[0].AgentCommand != "" {
			t.Fatalf("unexpected first next_action: %+v", rep.NextActions)
		}

		rcText, outText := contractCaptureOutput(t, func() int {
			return RunNonInteractiveInit(nonInteractiveInitOptions{
				ConfigPath:   cfgPath,
				Existing:     LoadConfig(cfgPath),
				User:         "aquarun_missing_coldstart",
				SSHKey:       keyPath,
				SharedRoot:   DefaultSharedRoot,
				SkipXCUITest: true,
				SkipAgent:    false,
				AsJSON:       false,
			})
		})
		if rcText != 1 {
			t.Fatalf("expected text rc=1, got %d", rcText)
		}
		for _, want := range []string{"[user terminal]", wantSkill, "After each user step, re-run:", "aquarun init --non-interactive --json"} {
			if !strings.Contains(outText, want) {
				t.Fatalf("plain-text init output missing %q:\n%s", want, outText)
			}
		}
	})

	t.Run("status guides cold-start agents to no-sudo non-interactive init", func(t *testing.T) {
		cmd, step := StatusGuidance("darwin", false, false, false, false, false, "e2e", DefaultConfigPath())
		if cmd != "aquarun init --non-interactive --json" || !strings.Contains(step, "no sudo") {
			t.Fatalf("unexpected unconfigured status guidance: cmd=%q step=%q", cmd, step)
		}
		cmd, _ = StatusGuidance("darwin", true, true, true, false, true, "uitest", "/tmp/custom.json")
		if cmd != "aquarun connect --config /tmp/custom.json --user uitest --wait 0" {
			t.Fatalf("unexpected offline status guidance: %q", cmd)
		}
		cmd, _ = StatusGuidance("darwin", true, true, true, true, false, "e2e", DefaultConfigPath())
		if cmd != "aquarun install-agent" {
			t.Fatalf("unexpected missing-agent status guidance: %q", cmd)
		}
		if cmd, step := StatusGuidance("darwin", true, true, true, true, true, "e2e", DefaultConfigPath()); cmd != "" || step != "" {
			t.Fatalf("healthy status should omit guidance, got cmd=%q step=%q", cmd, step)
		}
		if cmd, step := StatusGuidance("linux", false, false, false, false, false, "e2e", DefaultConfigPath()); cmd != "" || step != "" {
			t.Fatalf("non-darwin status should omit guidance, got cmd=%q step=%q", cmd, step)
		}

		dir := t.TempDir()
		fakeHome := filepath.Join(dir, "home")
		if err := os.MkdirAll(fakeHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", fakeHome)
		missingCfg := filepath.Join(dir, "missing.json")

		rcText, outText := contractCaptureOutput(t, func() int {
			return RunStatus([]string{"--config", missingCfg, "--user", "aquarun_missing_status"})
		})
		if rcText != 0 {
			t.Fatalf("RunStatus text rc=%d out=%s", rcText, outText)
		}
		if !strings.Contains(outText, "aquarun init --non-interactive --json") {
			t.Fatalf("RunStatus text must guide toward non-interactive init:\n%s", outText)
		}

		rcJSON, outJSON := contractCaptureOutput(t, func() int {
			return RunStatus([]string{"--config", missingCfg, "--user", "aquarun_missing_status", "--json"})
		})
		if rcJSON != 0 {
			t.Fatalf("RunStatus json rc=%d out=%s", rcJSON, outJSON)
		}
		var payload struct {
			ConfigExists       bool   `json:"config_exists"`
			RecommendedCommand string `json:"recommended_command"`
			NextStep           string `json:"next_step"`
		}
		if err := json.Unmarshal([]byte(outJSON), &payload); err != nil {
			t.Fatalf("parse status JSON: %v\n%s", err, outJSON)
		}
		if payload.ConfigExists {
			t.Fatal("expected config_exists=false")
		}
		if runtime.GOOS == "darwin" {
			if !strings.Contains(payload.RecommendedCommand, "aquarun init --non-interactive --json") || !strings.Contains(payload.NextStep, "no sudo") {
				t.Fatalf("expected cold-start status JSON guidance, got %+v", payload)
			}
		}
	})

	t.Run("help and doctor point to non-interactive init", func(t *testing.T) {
		rcHelp, outHelp := contractCaptureOutput(t, func() int {
			return Main([]string{"--help"})
		})
		if rcHelp != 0 {
			t.Fatalf("--help rc=%d out=%s", rcHelp, outHelp)
		}
		if !strings.Contains(outHelp, "--non-interactive --json") || !strings.Contains(outHelp, "next_actions") {
			t.Fatalf("--help missing cold-start guidance:\n%s", outHelp)
		}
		if runtime.GOOS == "darwin" {
			_, outDoc := contractCaptureOutput(t, func() int {
				return RunDoctorWithOptions("aquarun_missing_doc_user", filepath.Join(t.TempDir(), "id_doc"), DefaultSharedRoot, true)
			})
			var doc struct {
				OK     bool          `json:"ok"`
				Checks []DoctorCheck `json:"checks"`
			}
			if err := json.Unmarshal([]byte(outDoc), &doc); err != nil {
				t.Fatalf("decode doctor JSON: %v\n%s", err, outDoc)
			}
			userChk := findDoctorCheck(doc.Checks, "Offscreen user")
			if userChk == nil || !strings.Contains(userChk.Fix, "aquarun init --non-interactive --json --user aquarun_missing_doc_user") {
				t.Fatalf("doctor JSON Offscreen user check missing non-interactive init fix: %+v", doc.Checks)
			}
		}
	})

	t.Run("install script auto-installs agent hooks outside CI and prints non-interactive guidance", func(t *testing.T) {
		_, file, _, ok := runtime.Caller(0)
		if !ok {
			t.Fatal("cannot resolve test path")
		}
		repoRoot := filepath.Dir(filepath.Dir(filepath.Dir(file)))

		homeAuto := filepath.Join(t.TempDir(), "home")
		binAuto := filepath.Join(t.TempDir(), "bin")
		if err := os.MkdirAll(filepath.Join(homeAuto, ".gemini"), 0o755); err != nil {
			t.Fatal(err)
		}
		outAuto := runInstallScriptForTest(t, repoRoot, homeAuto, binAuto, nil)
		if !fileExists(filepath.Join(homeAuto, ".agents", "skills", "aquarun", "SKILL.md")) {
			t.Fatalf("expected install.sh auto mode to install SKILL.md:\n%s", outAuto)
		}
		if !fileExists(filepath.Join(homeAuto, ".gemini", "config", "rules", "aquarun.md")) {
			t.Fatalf("expected install.sh auto mode to install Antigravity rule:\n%s", outAuto)
		}
		if !strings.Contains(outAuto, "aquarun init --non-interactive --json") || !strings.Contains(outAuto, "no sudo") {
			t.Fatalf("install.sh output missing cold-start agent next step:\n%s", outAuto)
		}

		homeCI := filepath.Join(t.TempDir(), "home")
		binCI := filepath.Join(t.TempDir(), "bin")
		if err := os.MkdirAll(filepath.Join(homeCI, ".gemini"), 0o755); err != nil {
			t.Fatal(err)
		}
		runInstallScriptForTest(t, repoRoot, homeCI, binCI, []string{"CI=true"})
		if fileExists(filepath.Join(homeCI, ".agents", "skills", "aquarun", "SKILL.md")) {
			t.Fatal("install.sh must not auto-install agent hooks under CI=true")
		}

		homeOptOut := filepath.Join(t.TempDir(), "home")
		binOptOut := filepath.Join(t.TempDir(), "bin")
		if err := os.MkdirAll(filepath.Join(homeOptOut, ".gemini"), 0o755); err != nil {
			t.Fatal(err)
		}
		runInstallScriptForTest(t, repoRoot, homeOptOut, binOptOut, nil, "--no-agent")
		if fileExists(filepath.Join(homeOptOut, ".agents", "skills", "aquarun", "SKILL.md")) {
			t.Fatal("install.sh --no-agent must skip agent hook installation")
		}

		homeClean := filepath.Join(t.TempDir(), "home")
		binClean := filepath.Join(t.TempDir(), "bin")
		if err := os.MkdirAll(homeClean, 0o755); err != nil {
			t.Fatal(err)
		}
		runInstallScriptForTest(t, repoRoot, homeClean, binClean, nil)
		if fileExists(filepath.Join(homeClean, ".agents", "skills", "aquarun", "SKILL.md")) {
			t.Fatal("install.sh auto mode must not install agent hooks when no agent dirs exist")
		}
		runInstallScriptForTest(t, repoRoot, homeClean, binClean, nil, "--with-agent")
		if !fileExists(filepath.Join(homeClean, ".agents", "skills", "aquarun", "SKILL.md")) {
			t.Fatal("install.sh --with-agent must install agent hooks even when no agent dirs exist yet")
		}
	})
}
