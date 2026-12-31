package aquarun

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	paneUsersGroups = "x-apple.systempreferences:com.apple.Users-Groups-Settings.extension"
	paneSharing     = "x-apple.systempreferences:com.apple.Sharing-Settings.extension"
)

type InitAutoStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type InitCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type InitAction struct {
	ID               string   `json:"id"`
	Kind             string   `json:"kind"`
	Actor            string   `json:"actor,omitempty"`
	Summary          string   `json:"summary"`
	Command          string   `json:"command,omitempty"`
	AgentCommand     string   `json:"agent_command,omitempty"`
	AgentInstruction string   `json:"agent_instruction,omitempty"`
	PaneURL          string   `json:"pane_url,omitempty"`
	Covers           []string `json:"covers,omitempty"`
	Missing          []string `json:"missing,omitempty"`
	BlockedBy        []string `json:"blocked_by,omitempty"`
}

type InitReport struct {
	Ready          bool           `json:"ready"`
	User           string         `json:"user"`
	ConfigPath     string         `json:"config_path"`
	SSHKey         string         `json:"ssh_key"`
	SSHPubKey      string         `json:"ssh_pubkey"`
	SkillPath      string         `json:"skill_path,omitempty"`
	RecheckCommand string         `json:"recheck_command,omitempty"`
	VerifyCommand  string         `json:"verify_command,omitempty"`
	AgentGuidance  string         `json:"agent_guidance,omitempty"`
	AutoCompleted  []InitAutoStep `json:"auto_completed"`
	Checks         []InitCheck    `json:"checks"`
	NextActions    []InitAction   `json:"next_actions"`
	Error          string         `json:"error,omitempty"`
}

type InitPlanInput struct {
	User                    string
	ConfigPath              string
	ExecutablePath          string
	SSHPubKeyPath           string
	SkipXCUITest            bool
	UserExists              bool
	UserSelfError           string
	TargetUID               int
	RemoteLoginOn           bool
	ScreenSharingOn         bool
	PasswordlessSSHOK       bool
	DevToolsOK              bool
	AutomationModeOK        bool
	XcodeFirstLaunchPending bool
	XcodeLicensePending     bool
	AquaSessionOK           bool
	AquaDetail              string
}

type nonInteractiveInitOptions struct {
	ConfigPath    string
	Existing      Config
	User          string
	SSHKey        string
	SharedRoot    string
	PreservePaths []string
	SkipXCUITest  bool
	SkipAgent     bool
	AsJSON        bool
}

func FormatShellArg(arg string) string {
	if arg == "" {
		return "''"
	}
	for i := 0; i < len(arg); i++ {
		c := arg[i]
		safe := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '=' || c == '@'
		if !safe {
			return ShellQuote(arg)
		}
	}
	return arg
}

func ResolveSelfExecutable() string {
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return "aquarun"
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	tmpDir := os.TempDir()
	if resolvedTmp, err := filepath.EvalSymlinks(tmpDir); err == nil && resolvedTmp != "" {
		tmpDir = resolvedTmp
	}
	if strings.Contains(exe, "go-build") || strings.HasPrefix(exe, os.TempDir()) || strings.HasPrefix(exe, tmpDir) {
		return "aquarun"
	}
	return exe
}

func BuildPrivilegedInitCommand(exePath, user, pubKeyPath string, skipXCUITest bool) string {
	exe := strings.TrimSpace(exePath)
	if exe == "" {
		exe = "aquarun"
	}
	parts := []string{"sudo", FormatShellArg(exe), "init", "--privileged", "--user", FormatShellArg(user)}
	if strings.TrimSpace(pubKeyPath) != "" {
		parts = append(parts, "--ssh-pubkey", FormatShellArg(pubKeyPath))
	}
	if skipXCUITest {
		parts = append(parts, "--skip-xcuitest")
	}
	return strings.Join(parts, " ")
}

func BuildConnectCommand(user, configPath string) string {
	parts := []string{"aquarun", "connect"}
	if cfg := strings.TrimSpace(configPath); cfg != "" && cfg != DefaultConfigPath() {
		parts = append(parts, "--config", FormatShellArg(cfg))
	}
	if u := strings.TrimSpace(user); u != "" && u != "e2e" {
		parts = append(parts, "--user", FormatShellArg(u))
	}
	return strings.Join(append(parts, "--wait", "0"), " ")
}

func BuildInitRecheckCommand(user, configPath string, skipXCUITest bool) string {
	parts := []string{"aquarun", "init", "--non-interactive", "--json"}
	if cfg := strings.TrimSpace(configPath); cfg != "" && cfg != DefaultConfigPath() {
		parts = append(parts, "--config", FormatShellArg(cfg))
	}
	if u := strings.TrimSpace(user); u != "" && u != "e2e" {
		parts = append(parts, "--user", FormatShellArg(u))
	}
	if skipXCUITest {
		parts = append(parts, "--skip-xcuitest")
	}
	return strings.Join(parts, " ")
}

func BuildCheckCommand(user, configPath string) string {
	parts := []string{"aquarun", "check"}
	if cfg := strings.TrimSpace(configPath); cfg != "" && cfg != DefaultConfigPath() {
		parts = append(parts, "--config", FormatShellArg(cfg))
	}
	if u := strings.TrimSpace(user); u != "" && u != "e2e" {
		parts = append(parts, "--user", FormatShellArg(u))
	}
	return strings.Join(parts, " ")
}

func boolCheck(name string, ok bool, okDetail, missDetail string) InitCheck {
	if ok {
		return InitCheck{Name: name, Status: "ok", Detail: okDetail}
	}
	return InitCheck{Name: name, Status: "missing", Detail: missDetail}
}

func EvaluateInitPlan(in InitPlanInput) ([]InitCheck, []InitAction, bool) {
	userCheck := boolCheck("target_user", in.UserExists, fmt.Sprintf("user=%s uid=%d", in.User, in.TargetUID), fmt.Sprintf("macOS user %q not found", in.User))
	if in.UserSelfError != "" {
		userCheck = InitCheck{Name: "target_user", Status: "error", Detail: in.UserSelfError}
	}

	sshCheck := InitCheck{Name: "passwordless_ssh", Status: "pending", Detail: "waiting for target user and Remote Login"}
	if in.UserSelfError == "" && in.UserExists && in.RemoteLoginOn {
		sshCheck = boolCheck("passwordless_ssh", in.PasswordlessSSHOK, in.User+"@127.0.0.1 authenticated", fmt.Sprintf("loopback SSH key not yet authorized for %s", in.User))
	}

	devCheck := InitCheck{Name: "devtools_security", Status: "skipped", Detail: "skipped (--skip-xcuitest)"}
	autoCheck := InitCheck{Name: "automation_mode", Status: "skipped", Detail: "skipped (--skip-xcuitest)"}
	if !in.SkipXCUITest {
		devCheck = boolCheck("devtools_security", in.DevToolsOK, "enabled", "disabled (needed for XCUITest)")
		autoCheck = boolCheck("automation_mode", in.AutomationModeOK, "non-interactive enabled", "requires interactive auth (needed for XCUITest)")
	}

	aquaCheck := InitCheck{Name: "aqua_session", Status: "pending", Detail: "waiting for target user"}
	if in.UserSelfError == "" && in.UserExists {
		okDetail := in.AquaDetail
		if okDetail == "" {
			okDetail = fmt.Sprintf("gui/%d active and unlocked", in.TargetUID)
		}
		missDetail := in.AquaDetail
		if missDetail == "" {
			missDetail = fmt.Sprintf("user %q has no active unlocked GUI session", in.User)
		}
		aquaCheck = boolCheck("aqua_session", in.AquaSessionOK, okDetail, missDetail)
	}

	checks := []InitCheck{
		userCheck,
		boolCheck("remote_login", in.RemoteLoginOn, "127.0.0.1:22 listening", "port 22 not listening"),
		boolCheck("screen_sharing", in.ScreenSharingOn, "127.0.0.1:5900 listening", "port 5900 not listening"),
		sshCheck,
		devCheck,
		autoCheck,
		aquaCheck,
	}
	if !in.SkipXCUITest && in.XcodeLicensePending {
		checks = append(checks, InitCheck{
			Name:   "xcode_license",
			Status: "missing",
			Detail: "Xcode license agreement not accepted (needed for XCUITest)",
		})
	} else if !in.SkipXCUITest && in.XcodeFirstLaunchPending {
		checks = append(checks, InitCheck{
			Name:   "xcode_first_launch",
			Status: "missing",
			Detail: "system components pending (needed for XCUITest)",
		})
	}

	if in.UserSelfError != "" {
		return checks, nil, false
	}

	var actions []InitAction
	needsXcodeComponents := !in.SkipXCUITest && !in.XcodeLicensePending && in.XcodeFirstLaunchPending
	needsXCUI := !in.SkipXCUITest && (!in.DevToolsOK || !in.AutomationModeOK || needsXcodeComponents)
	hasPrivilegedAction := false
	if !in.UserExists || (in.RemoteLoginOn && !in.PasswordlessSSHOK) || needsXCUI {
		var covers, desc []string
		if !in.UserExists {
			covers = append(covers, "target_user")
			desc = append(desc, fmt.Sprintf("create admin user %q", in.User))
		}
		if !in.PasswordlessSSHOK {
			covers = append(covers, "passwordless_ssh")
			desc = append(desc, "authorize loopback SSH key")
		}
		if !in.SkipXCUITest && !in.DevToolsOK {
			covers = append(covers, "devtools_security")
		}
		if !in.SkipXCUITest && !in.AutomationModeOK {
			covers = append(covers, "automation_mode")
		}
		if needsXcodeComponents {
			covers = append(covers, "xcode_first_launch")
		}
		if needsXCUI {
			desc = append(desc, "enable XCUITest switches")
		}
		hasPrivilegedAction = true
		actions = append(actions, InitAction{
			ID:               "privileged_setup",
			Kind:             "user_sudo",
			Actor:            "user",
			Summary:          "Run once with sudo to " + strings.Join(desc, ", "),
			Command:          BuildPrivilegedInitCommand(in.ExecutablePath, in.User, in.SSHPubKeyPath, in.SkipXCUITest),
			AgentInstruction: "Do not run sudo yourself or ask for passwords in chat. Give the user this exact command to run in their interactive terminal, wait for confirmation, then re-run recheck_command.",
			Covers:           covers,
		})
	}
	if !in.SkipXCUITest && in.XcodeLicensePending {
		actions = append(actions, InitAction{
			ID:               "xcode_license",
			Kind:             "user_sudo",
			Actor:            "user",
			Summary:          "Accept the Xcode license agreement manually, then complete first-launch setup",
			Command:          "sudo xcodebuild -license && sudo xcodebuild -runFirstLaunch",
			AgentInstruction: "Do not run sudo or accept license agreements yourself. Give the user this exact command to review and accept the Xcode license in their interactive terminal, then re-run recheck_command.",
			Covers:           []string{"xcode_license"},
		})
	}

	var missingSharing []string
	if !in.RemoteLoginOn {
		missingSharing = append(missingSharing, "Remote Login (SSH)")
	}
	if !in.ScreenSharingOn {
		missingSharing = append(missingSharing, "Screen Sharing (VNC)")
	}
	hasSharingAction := false
	if len(missingSharing) > 0 {
		hasSharingAction = true
		var blockedBy []string
		if hasPrivilegedAction && !in.UserExists {
			blockedBy = append(blockedBy, "privileged_setup")
		}
		actions = append(actions, InitAction{
			ID:               "enable_sharing",
			Kind:             "system_settings",
			Actor:            "agent_then_user",
			Summary:          fmt.Sprintf("Enable %s in System Settings -> General -> Sharing and allow %q", strings.Join(missingSharing, " + "), in.User),
			AgentCommand:     "open " + FormatShellArg(paneSharing),
			AgentInstruction: fmt.Sprintf("Run agent_command to open System Settings -> Sharing for the user, ask them to enable %s and allow %q, then re-run recheck_command.", strings.Join(missingSharing, " + "), in.User),
			PaneURL:          paneSharing,
			Missing:          missingSharing,
			BlockedBy:        blockedBy,
		})
	}

	if !in.AquaSessionOK {
		connectCmd := BuildConnectCommand(in.User, in.ConfigPath)
		var blockedBy []string
		if hasPrivilegedAction && (!in.UserExists || !in.PasswordlessSSHOK) {
			blockedBy = append(blockedBy, "privileged_setup")
		}
		if hasSharingAction {
			blockedBy = append(blockedBy, "enable_sharing")
		}
		actions = append(actions, InitAction{
			ID:               "connect_desktop",
			Kind:             "connect_gui",
			Actor:            "agent_then_user",
			Summary:          fmt.Sprintf("Open virtual desktop, log in as %q, choose 'Log in as yourself', and minimize the window (do not log out)", in.User),
			Command:          connectCmd,
			AgentCommand:     connectCmd,
			AgentInstruction: fmt.Sprintf("Once prerequisites are met, run agent_command (non-blocking) to open Screen Sharing, ask the user to log in as %q, choose 'Log in as yourself', and minimize the window (do not log out), then re-run recheck_command.", in.User),
			BlockedBy:        blockedBy,
		})
	}

	ready := in.UserExists && in.RemoteLoginOn && in.ScreenSharingOn && in.PasswordlessSSHOK && in.AquaSessionOK && !needsXCUI && (in.SkipXCUITest || !in.XcodeLicensePending)
	return checks, actions, ready
}

func RunNonInteractiveInit(opts nonInteractiveInitOptions) int {
	report := InitReport{
		User:           opts.User,
		ConfigPath:     opts.ConfigPath,
		SSHKey:         opts.SSHKey,
		SSHPubKey:      opts.SSHKey + ".pub",
		RecheckCommand: BuildInitRecheckCommand(opts.User, opts.ConfigPath, opts.SkipXCUITest),
		VerifyCommand:  BuildCheckCommand(opts.User, opts.ConfigPath),
	}

	if err := ValidateUsername(opts.User); err != nil {
		report.Error = err.Error()
		return printInitReport(report, opts.AsJSON, 2)
	}

	uid, uidErr := ResolveTargetUID(opts.User, LookupUserID, os.Getuid())
	if uidErr != nil && strings.Contains(uidErr.Error(), "cannot be the same") {
		report.Error = uidErr.Error()
		report.Checks, report.NextActions, report.Ready = EvaluateInitPlan(InitPlanInput{
			User:          opts.User,
			UserSelfError: uidErr.Error(),
		})
		return printInitReport(report, opts.AsJSON, 2)
	}

	if !fileExists(opts.SSHKey) {
		if err := os.MkdirAll(filepath.Dir(opts.SSHKey), 0o700); err != nil {
			report.Error = "create ssh dir: " + err.Error()
			return printInitReport(report, opts.AsJSON, 1)
		}
		out, err := exec.Command("ssh-keygen", "-t", "ed25519", "-N", "", "-f", opts.SSHKey).CombinedOutput()
		if err != nil {
			detail := strings.TrimSpace(string(out))
			if detail == "" {
				detail = err.Error()
			}
			report.Error = "ssh-keygen failed: " + detail
			return printInitReport(report, opts.AsJSON, 1)
		}
		report.AutoCompleted = append(report.AutoCompleted, InitAutoStep{Step: "ssh_key", Status: "created", Detail: opts.SSHKey})
	} else if !fileExists(opts.SSHKey + ".pub") {
		report.Error = fmt.Sprintf("public key missing for existing private key %s (expected %s.pub)", opts.SSHKey, opts.SSHKey)
		return printInitReport(report, opts.AsJSON, 1)
	} else {
		report.AutoCompleted = append(report.AutoCompleted, InitAutoStep{Step: "ssh_key", Status: "ok", Detail: opts.SSHKey})
	}

	cfg := opts.Existing
	cfg.User = opts.User
	cfg.SSHKey = opts.SSHKey
	cfg.SharedRoot = opts.SharedRoot
	cfg.PreservePaths = cleanRelPaths(append(append([]string{}, opts.Existing.PreservePaths...), opts.PreservePaths...))
	if err := SaveConfig(opts.ConfigPath, cfg); err != nil {
		report.Error = "write config: " + err.Error()
		return printInitReport(report, opts.AsJSON, 1)
	}
	report.AutoCompleted = append(report.AutoCompleted, InitAutoStep{Step: "config", Status: "saved", Detail: opts.ConfigPath})

	if opts.SkipAgent {
		report.AutoCompleted = append(report.AutoCompleted, InitAutoStep{Step: "agent_hooks", Status: "skipped", Detail: "--skip-agent"})
	} else if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
		if actions, aErr := InstallAgentIntegrations(home, false, false); aErr != nil {
			report.AutoCompleted = append(report.AutoCompleted, InitAutoStep{Step: "agent_hooks", Status: "error", Detail: aErr.Error()})
		} else {
			updated := 0
			for _, a := range actions {
				if a.Status != "OK" {
					updated++
				}
			}
			if updated > 0 {
				report.AutoCompleted = append(report.AutoCompleted, InitAutoStep{Step: "agent_hooks", Status: "installed", Detail: fmt.Sprintf("%d target(s) updated", updated)})
			} else {
				report.AutoCompleted = append(report.AutoCompleted, InitAutoStep{Step: "agent_hooks", Status: "ok", Detail: "already up to date"})
			}
			skillPath := filepath.Join(home, ".agents", "skills", "aquarun", "SKILL.md")
			if fileExists(skillPath) {
				report.SkillPath = skillPath
			}
		}
	}

	planIn := InitPlanInput{
		User:            opts.User,
		ConfigPath:      opts.ConfigPath,
		ExecutablePath:  ResolveSelfExecutable(),
		SSHPubKeyPath:   opts.SSHKey + ".pub",
		SkipXCUITest:    opts.SkipXCUITest,
		UserExists:      uidErr == nil,
		TargetUID:       uid,
		RemoteLoginOn:   tcpListening(22),
		ScreenSharingOn: tcpListening(5900),
	}

	if planIn.UserExists && planIn.RemoteLoginOn {
		if _, err := sshRun(opts.User, opts.SSHKey, "true", nil); err == nil {
			planIn.PasswordlessSSHOK = true
			if EnsureOffscreenScreensaverDisabled(opts.User, opts.SSHKey) {
				report.AutoCompleted = append(report.AutoCompleted, InitAutoStep{Step: "offscreen_screensaver", Status: "disabled", Detail: opts.User + " idleTime=0"})
			}
		}
	}
	if !opts.SkipXCUITest {
		planIn.DevToolsOK = isDevToolsSecurityEnabled()
		planIn.AutomationModeOK = isAutomationModeEnabled()
		switch inspectXcodeFirstLaunch() {
		case xcodeFirstLaunchComponentsPending:
			planIn.XcodeFirstLaunchPending = true
		case xcodeFirstLaunchLicensePending:
			planIn.XcodeLicensePending = true
		}
	}
	if planIn.UserExists {
		raw, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
		if err == nil {
			err = ParseConsoleSession(raw, uid, opts.User, CurrentUsername())
		}
		if err == nil {
			if planIn.PasswordlessSSHOK {
				if _, gErr := sshRun(opts.User, opts.SSHKey, fmt.Sprintf("launchctl print gui/%d >/dev/null 2>&1", uid), nil); gErr == nil {
					planIn.AquaSessionOK = true
					planIn.AquaDetail = fmt.Sprintf("gui/%d active and unlocked", uid)
				} else {
					planIn.AquaDetail = fmt.Sprintf("gui/%d launchd domain unavailable", uid)
				}
			} else {
				planIn.AquaSessionOK = true
				planIn.AquaDetail = fmt.Sprintf("uid=%d console session active and unlocked", uid)
			}
		} else {
			planIn.AquaDetail = firstLine(err.Error())
		}
	}

	report.Checks, report.NextActions, report.Ready = EvaluateInitPlan(planIn)
	if report.Ready {
		report.AgentGuidance = "Environment is ready. Run verify_command to confirm Aqua session, SSH, and Metal GPU end-to-end."
	} else if len(report.NextActions) > 0 {
		report.AgentGuidance = "Handle next_actions in order one user touch at a time. Never run sudo yourself or ask for passwords in chat. Re-run recheck_command after each user confirmation, and run verify_command once ready is true."
	}
	rc := 0
	if !report.Ready {
		rc = 1
	}
	return printInitReport(report, opts.AsJSON, rc)
}
