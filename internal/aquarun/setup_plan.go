package aquarun

import (
	"encoding/json"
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
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	Summary string   `json:"summary"`
	Command string   `json:"command,omitempty"`
	PaneURL string   `json:"pane_url,omitempty"`
	Covers  []string `json:"covers,omitempty"`
	Missing []string `json:"missing,omitempty"`
}

type InitReport struct {
	Ready         bool           `json:"ready"`
	User          string         `json:"user"`
	ConfigPath    string         `json:"config_path"`
	SSHKey        string         `json:"ssh_key"`
	SSHPubKey     string         `json:"ssh_pubkey"`
	AutoCompleted []InitAutoStep `json:"auto_completed"`
	Checks        []InitCheck    `json:"checks"`
	NextActions   []InitAction   `json:"next_actions"`
	Error         string         `json:"error,omitempty"`
}

type InitPlanInput struct {
	User              string
	ConfigPath        string
	ExecutablePath    string
	SSHPubKeyPath     string
	SkipXCUITest      bool
	UserExists        bool
	UserSelfError     string
	TargetUID         int
	RemoteLoginOn     bool
	ScreenSharingOn   bool
	PasswordlessSSHOK bool
	DevToolsOK        bool
	AutomationModeOK  bool
	AquaSessionOK     bool
	AquaDetail        string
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

	if in.UserSelfError != "" {
		return checks, nil, false
	}

	var actions []InitAction
	needsXCUI := !in.SkipXCUITest && (!in.DevToolsOK || !in.AutomationModeOK)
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
		if needsXCUI {
			desc = append(desc, "enable XCUITest switches")
		}
		actions = append(actions, InitAction{
			ID:      "privileged_setup",
			Kind:    "user_sudo",
			Summary: "Run once with sudo to " + strings.Join(desc, ", "),
			Command: BuildPrivilegedInitCommand(in.ExecutablePath, in.User, in.SSHPubKeyPath, in.SkipXCUITest),
			Covers:  covers,
		})
	}

	var missingSharing []string
	if !in.RemoteLoginOn {
		missingSharing = append(missingSharing, "Remote Login (SSH)")
	}
	if !in.ScreenSharingOn {
		missingSharing = append(missingSharing, "Screen Sharing (VNC)")
	}
	if len(missingSharing) > 0 {
		actions = append(actions, InitAction{
			ID:      "enable_sharing",
			Kind:    "system_settings",
			Summary: fmt.Sprintf("Enable %s in System Settings -> General -> Sharing and allow %q", strings.Join(missingSharing, " + "), in.User),
			PaneURL: paneSharing,
			Missing: missingSharing,
		})
	}

	if !in.AquaSessionOK {
		actions = append(actions, InitAction{
			ID:      "connect_desktop",
			Kind:    "connect_gui",
			Summary: fmt.Sprintf("Open virtual desktop, log in as %q, choose 'Log in as yourself', and minimize the window (do not log out)", in.User),
			Command: BuildConnectCommand(in.User, in.ConfigPath),
		})
	}

	ready := in.UserExists && in.RemoteLoginOn && in.ScreenSharingOn && in.PasswordlessSSHOK && in.AquaSessionOK && !needsXCUI
	return checks, actions, ready
}

func RunNonInteractiveInit(opts nonInteractiveInitOptions) int {
	report := InitReport{
		User:       opts.User,
		ConfigPath: opts.ConfigPath,
		SSHKey:     opts.SSHKey,
		SSHPubKey:  opts.SSHKey + ".pub",
	}

	if err := ValidateUsername(opts.User); err != nil {
		report.Error = err.Error()
		return printInitReport(report, opts.AsJSON, 2)
	}

	// Validate target user is not the current user BEFORE touching keys or config.
	uid, uidErr := ResolveTargetUID(opts.User, LookupUserID, os.Getuid())
	if uidErr != nil && strings.Contains(uidErr.Error(), "cannot be the same") {
		report.Error = uidErr.Error()
		report.Checks, report.NextActions, report.Ready = EvaluateInitPlan(InitPlanInput{
			User:          opts.User,
			UserSelfError: uidErr.Error(),
		})
		return printInitReport(report, opts.AsJSON, 2)
	}

	// 1. Ensure dedicated loopback SSH keypair exists.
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

	// 2. Write config file (0600).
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

	// 3. Install embedded agent skill & rules unless skipped.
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
		}
	}

	// 4. Probe system prerequisites without blocking.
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
		}
	}
	if !opts.SkipXCUITest {
		planIn.DevToolsOK = isDevToolsSecurityEnabled()
		planIn.AutomationModeOK = isAutomationModeEnabled()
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
	rc := 0
	if !report.Ready {
		rc = 1
	}
	return printInitReport(report, opts.AsJSON, rc)
}

func printInitReport(report InitReport, asJSON bool, rc int) int {
	if asJSON {
		raw, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(raw))
		return rc
	}
	tty := isTTY(os.Stdout)
	fmt.Printf("== aquarun init (non-interactive, target user: %s) ==\n", report.User)
	if report.Error != "" {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %s\n", report.Error)
	}
	for _, s := range report.AutoCompleted {
		badge := "OK"
		if s.Status == "error" {
			badge = "ERROR"
		}
		fmt.Printf("  %s auto %-12s %s (%s)\n", colorBadge(badge, tty), s.Step, s.Detail, s.Status)
	}
	fmt.Println("\nSystem checks:")
	for _, chk := range report.Checks {
		badge := map[string]string{"ok": "PASS", "missing": "FAIL", "error": "ERROR"}[chk.Status]
		if badge == "" {
			badge = "WARN"
		}
		fmt.Printf("  %s %-18s %s\n", colorBadge(badge, tty), chk.Name, chk.Detail)
	}
	if report.Ready {
		fmt.Println("\nAll checks passed! Run 'aquarun check' to verify Metal GPU.")
		return rc
	}
	if len(report.NextActions) > 0 {
		fmt.Println("\nNext actions:")
		for i, act := range report.NextActions {
			fmt.Printf("  %d. %s\n", i+1, act.Summary)
			if act.Command != "" {
				fmt.Printf("     cmd:  %s\n", act.Command)
			}
			if act.PaneURL != "" {
				fmt.Printf("     pane: open %s\n", FormatShellArg(act.PaneURL))
			}
		}
	}
	return rc
}
