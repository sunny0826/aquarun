package aquarun

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	aquarunassets "github.com/sunny0826/aquarun"
)

type AgentAction struct {
	Target string
	Path   string
	Status string
}

func writeIfChanged(path, content string, perm os.FileMode, dryRun bool) (string, error) {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == content {
		return "OK", nil
	}
	if dryRun {
		return "WOULD_WRITE", nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "ERROR", err
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		return "ERROR", err
	}
	return "INSTALLED", nil
}

func ensureIncludeLine(filePath, includeLine, matchToken string, dryRun bool) (string, error) {
	existingBytes, err := os.ReadFile(filePath)
	if err != nil && !os.IsNotExist(err) {
		return "ERROR", err
	}
	existing := string(existingBytes)
	if strings.Contains(existing, matchToken) {
		return "OK", nil
	}
	if dryRun {
		return "WOULD_APPEND", nil
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return "ERROR", err
	}
	var next string
	trimmed := strings.TrimRight(existing, "\r\n")
	if trimmed == "" {
		next = includeLine + "\n"
	} else {
		next = trimmed + "\n" + includeLine + "\n"
	}
	if err := os.WriteFile(filePath, []byte(next), 0o600); err != nil {
		return "ERROR", err
	}
	return "LINKED", nil
}

const antigravityRuleFrontmatter = "---\ntrigger: always_on\ndescription: Run macOS native GUI, XCUITest, and Metal GPU UI E2E tests offscreen via aquarun without stealing primary desktop focus.\n---\n\n"

func antigravityRuleMD() string {
	return antigravityRuleFrontmatter + aquarunassets.RuleMD
}

func InstallAgentIntegrations(home string, installAll, dryRun bool) ([]AgentAction, error) {
	var actions []AgentAction

	skillPath := filepath.Join(home, ".agents", "skills", "aquarun", "SKILL.md")
	st, err := writeIfChanged(skillPath, aquarunassets.SkillMD, 0o644, dryRun)
	if err != nil {
		return actions, err
	}
	actions = append(actions, AgentAction{Target: "Agent Skill", Path: skillPath, Status: st})

	canonicalRule := filepath.Join(home, ".agents", "rules", "aquarun.md")
	st, err = writeIfChanged(canonicalRule, aquarunassets.RuleMD, 0o644, dryRun)
	if err != nil {
		return actions, err
	}
	actions = append(actions, AgentAction{Target: "Canonical Rule", Path: canonicalRule, Status: st})

	geminiDir := filepath.Join(home, ".gemini")
	if installAll || dirExists(geminiDir) {
		geminiRule := filepath.Join(geminiDir, "config", "rules", "aquarun.md")
		st, err = writeIfChanged(geminiRule, antigravityRuleMD(), 0o644, dryRun)
		if err != nil {
			return actions, err
		}
		actions = append(actions, AgentAction{Target: "Antigravity Rule", Path: geminiRule, Status: st})
	}

	codexDir := filepath.Join(home, ".codex")
	if installAll || dirExists(codexDir) {
		codexAgents := filepath.Join(codexDir, "AGENTS.md")
		st, err = ensureIncludeLine(codexAgents, "@"+canonicalRule, "aquarun.md", dryRun)
		if err != nil {
			return actions, err
		}
		actions = append(actions, AgentAction{Target: "Codex AGENTS.md", Path: codexAgents, Status: st})
	}

	claudeDir := filepath.Join(home, ".claude")
	if installAll || dirExists(claudeDir) {
		claudeRule := filepath.Join(claudeDir, "rules", "aquarun.md")
		st, err = writeIfChanged(claudeRule, aquarunassets.RuleMD, 0o644, dryRun)
		if err != nil {
			return actions, err
		}
		actions = append(actions, AgentAction{Target: "Claude Code Rule", Path: claudeRule, Status: st})
	}

	return actions, nil
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func RunInstallAgent(argv []string) int {
	fs := flag.NewFlagSet("aquarun install-agent", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		flagAll    = fs.Bool("all", false, "Install rules for all supported agents (Antigravity, Codex, Claude Code) even if not detected")
		flagDryRun = fs.Bool("dry-run", false, "Preview files that would be written without modifying disk")
	)
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: resolve home directory: %v\n", err)
		return 1
	}
	actions, err := InstallAgentIntegrations(home, *flagAll, *flagDryRun)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 1
	}
	for _, a := range actions {
		fmt.Printf("[%-11s] %-17s %s\n", a.Status, a.Target, a.Path)
	}
	return 0
}

func StatusGuidance(goos string, configExists, userOK, sshOK, sessionOnline, hasAgents bool, user, configPath string) (string, string) {
	if goos != "darwin" {
		return "", ""
	}
	if !configExists || !userOK || !sshOK {
		return BuildInitRecheckCommand(user, configPath, false),
			"Safe for agents/scripts (no sudo, non-blocking): generates loopback SSH key, writes config, installs agent skill/rules, and returns ordered next_actions."
	}
	if !sessionOnline {
		return BuildConnectCommand(user, configPath),
			"Opens loopback VNC tunnel and Screen Sharing without blocking; log in as the secondary user and minimize the window."
	}
	if !hasAgents {
		return "aquarun install-agent",
			"Installs embedded AI coding agent skill and rules into local user directories (no sudo)."
	}
	return "", ""
}

func RunStatus(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	cfg := LoadConfig(cfgPath)

	fs := flag.NewFlagSet("aquarun status", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		_          = fs.String("config", cfgPath, "Config file path")
		flagUser   = fs.String("user", envOr("AQUARUN_USER", cfg.User), "Secondary macOS username")
		flagSSHKey = fs.String("ssh-key", envOr("AQUARUN_SSH_KEY", cfg.SSHKey), "SSH private key path")
		flagJSON   = fs.Bool("json", false, "Output status as JSON")
	)
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	user := strings.TrimSpace(*flagUser)
	sshKey := ExpandHome(*flagSSHKey)
	home, _ := os.UserHomeDir()
	initCmd := BuildInitRecheckCommand(user, cfgPath, false)
	connectCmd := BuildConnectCommand(user, cfgPath)

	cfgExists := fileExists(cfgPath)
	cfgState := fmt.Sprintf("not created (run '%s' or 'aquarun init')", initCmd)
	if cfgExists {
		cfgState = cfgPath
	}

	sessionState := "non-macOS"
	sshState := "skipped"
	userDetail := user
	userOK := false
	sshOK := false
	sessionOnline := false
	if runtime.GOOS == "darwin" {
		if uid, err := ResolveTargetUID(user, LookupUserID, os.Getuid()); err != nil {
			userDetail = fmt.Sprintf("%s (%v)", user, err)
			sessionState = "unavailable"
		} else {
			userOK = true
			userDetail = fmt.Sprintf("%s (uid=%d)", user, uid)
			if raw, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output(); err != nil {
				sessionState = "unknown"
			} else if pErr := ParseConsoleSession(raw, uid, user, CurrentUsername()); pErr != nil {
				sessionState = fmt.Sprintf("offline (run '%s')", connectCmd)
			} else {
				sessionOnline = true
				sessionState = fmt.Sprintf("online & unlocked (gui/%d)", uid)
			}
			if _, sErr := sshRun(user, sshKey, "true", nil); sErr == nil {
				sshOK = true
				sshState = "ok"
			} else {
				sshState = fmt.Sprintf("failed (run '%s')", initCmd)
			}
		}
	}

	var agents []string
	if fileExists(filepath.Join(home, ".agents", "skills", "aquarun", "SKILL.md")) {
		agents = append(agents, "skill")
	}
	if fileExists(filepath.Join(home, ".gemini", "config", "rules", "aquarun.md")) {
		agents = append(agents, "antigravity")
	}
	if raw, err := os.ReadFile(filepath.Join(home, ".codex", "AGENTS.md")); err == nil && strings.Contains(string(raw), "aquarun.md") {
		agents = append(agents, "codex")
	}
	if fileExists(filepath.Join(home, ".claude", "rules", "aquarun.md")) {
		agents = append(agents, "claude-code")
	}
	agentSummary := fmt.Sprintf("none (auto-installed by '%s' or run 'aquarun install-agent')", initCmd)
	if len(agents) > 0 {
		agentSummary = strings.Join(agents, ", ")
	}
	recommendedCmd, nextStep := StatusGuidance(runtime.GOOS, cfgExists, userOK, sshOK, sessionOnline, len(agents) > 0, user, cfgPath)

	var githubRunners *RunnerStatusSummary
	if runtime.GOOS == "darwin" {
		if summary, ok := quickLocalRunnerStatus(home); ok && summary.Total > 0 {
			githubRunners = &summary
		}
	}

	if *flagJSON {
		payload := struct {
			Version            string               `json:"version"`
			Platform           string               `json:"platform"`
			ConfigPath         string               `json:"config_path"`
			ConfigExists       bool                 `json:"config_exists"`
			TargetUser         string               `json:"target_user"`
			AquaSession        string               `json:"aqua_session"`
			LoopbackSSH        string               `json:"loopback_ssh"`
			SharedRoot         string               `json:"shared_root"`
			PreservePaths      []string             `json:"preserve_paths,omitempty"`
			ExtraPaths         []string             `json:"extra_paths,omitempty"`
			AgentHooks         []string             `json:"agent_hooks"`
			RecommendedCommand string               `json:"recommended_command,omitempty"`
			NextStep           string               `json:"next_step,omitempty"`
			GitHubRunners      *RunnerStatusSummary `json:"github_runners,omitempty"`
		}{
			Version:            Version,
			Platform:           runtime.GOOS + "/" + runtime.GOARCH,
			ConfigPath:         cfgPath,
			ConfigExists:       cfgExists,
			TargetUser:         userDetail,
			AquaSession:        sessionState,
			LoopbackSSH:        sshState,
			SharedRoot:         cfg.SharedRoot,
			PreservePaths:      cfg.PreservePaths,
			ExtraPaths:         cfg.ExtraPaths,
			AgentHooks:         agents,
			RecommendedCommand: recommendedCmd,
			NextStep:           nextStep,
			GitHubRunners:      githubRunners,
		}
		raw, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Println(string(raw))
		return 0
	}

	fmt.Printf("aquarun %s (%s/%s)\n", Version, runtime.GOOS, runtime.GOARCH)
	fmt.Printf("  config:         %s\n", cfgState)
	fmt.Printf("  target user:    %s\n", userDetail)
	fmt.Printf("  aqua session:   %s\n", sessionState)
	fmt.Printf("  loopback ssh:   %s\n", sshState)
	fmt.Printf("  shared root:    %s\n", cfg.SharedRoot)
	if len(cfg.PreservePaths) > 0 {
		fmt.Printf("  preserve paths: %s\n", strings.Join(cfg.PreservePaths, ", "))
	}
	if len(cfg.ExtraPaths) > 0 {
		fmt.Printf("  extra paths:    %s\n", strings.Join(cfg.ExtraPaths, ", "))
	}
	fmt.Printf("  agent hooks:    %s\n", agentSummary)
	if githubRunners != nil {
		fmt.Printf("  github runners: %d total (%s)\n", githubRunners.Total, githubRunners.Compact())
	}
	if recommendedCmd != "" {
		fmt.Printf("  next step:      %s\n", recommendedCmd)
		if nextStep != "" {
			fmt.Printf("                  %s\n", nextStep)
		}
	}
	return 0
}
