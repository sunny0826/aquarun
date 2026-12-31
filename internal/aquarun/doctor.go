package aquarun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

func tcpListening(port int) bool {
	for _, addr := range []string{fmt.Sprintf("127.0.0.1:%d", port), fmt.Sprintf("[::1]:%d", port)} {
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return true
		}
	}
	return false
}

func FormatDoctor(checks []DoctorCheck) (int, string) {
	return formatDoctorWithTTY(checks, false)
}

func formatDoctorWithTTY(checks []DoctorCheck, tty bool) (int, string) {
	var lines []string
	failed := false
	for _, chk := range checks {
		lines = append(lines, fmt.Sprintf("%s %s: %s", colorBadge(chk.Status, tty), chk.Name, chk.Detail))
		if chk.Fix != "" {
			lines = append(lines, fmt.Sprintf("       fix: %s", chk.Fix))
		}
		if chk.Status == "FAIL" {
			failed = true
		}
	}
	if failed {
		return 1, strings.Join(lines, "\n")
	}
	return 0, strings.Join(lines, "\n")
}

func FormatDoctorJSON(checks []DoctorCheck) (int, string) {
	return FormatDoctorJSONWithFixed(checks, nil)
}

func FormatDoctorJSONWithFixed(checks []DoctorCheck, fixed []string) (int, string) {
	failed := false
	for _, chk := range checks {
		if chk.Status == "FAIL" {
			failed = true
		}
	}
	payload := struct {
		OK           bool          `json:"ok"`
		Checks       []DoctorCheck `json:"checks"`
		FixedActions []string      `json:"fixed_actions,omitempty"`
	}{OK: !failed, Checks: checks, FixedActions: fixed}
	raw, _ := json.MarshalIndent(payload, "", "  ")
	if failed {
		return 1, string(raw)
	}
	return 0, string(raw)
}

func RunDoctorFix(user, sshKey, sharedRoot string, asJSON bool) int {
	return RunDoctorFixWithConfig(DefaultConfigPath(), user, sshKey, sharedRoot, asJSON)
}

func RunDoctorFixWithConfig(cfgPath, user, sshKey, sharedRoot string, asJSON bool) int {
	if strings.TrimSpace(cfgPath) == "" {
		cfgPath = DefaultConfigPath()
	}
	var fixed []string
	if runtime.GOOS == "darwin" {
		home, _ := os.UserHomeDir()
		uid, uidErr := ResolveTargetUID(user, LookupUserID, os.Getuid())
		if uidErr == nil {
			if _, sErr := sshRun(user, sshKey, "id -u", nil); sErr == nil {
				ssChk := CheckOffscreenScreensaverSSH(user, sshKey)
				if ssChk.Status != "PASS" {
					if EnsureOffscreenScreensaverDisabled(user, sshKey) {
						fixed = append(fixed, fmt.Sprintf("Disabled offscreen screensaver auto-lock for %s (idleTime=0)", user))
					}
				}
				if pruned := pruneStaleRemoteBinaries(user, sshKey, sharedRoot, nil); pruned > 0 {
					fixed = append(fixed, fmt.Sprintf("Pruned %d stale staged aquarun binary(ies) under %s", pruned, filepath.Join(sharedRoot, "bin")))
				}
			}
			raw, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
			if (err != nil || ParseConsoleSession(raw, uid, user, CurrentUsername()) != nil) && HasOffscreenKeychainPassword(user) && tcpListening(5900) {
				if _, wErr := wakeWatchdogRFBFn(cfgPath, user, sshKey, ioDiscardWriter{}); wErr == nil {
					deadline := time.Now().Add(10 * time.Second)
					for time.Now().Before(deadline) {
						if r2, e2 := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output(); e2 == nil && ParseConsoleSession(r2, uid, user, CurrentUsername()) == nil {
							fixed = append(fixed, fmt.Sprintf("Unlocked offscreen Aqua session headlessly for %s", user))
							break
						}
						time.Sleep(500 * time.Millisecond)
					}
				}
			}
		}
		if home != "" {
			hasAgentHost := fileExists(filepath.Join(home, ".agents", "skills", "aquarun", "SKILL.md")) ||
				dirExists(filepath.Join(home, ".gemini")) ||
				dirExists(filepath.Join(home, ".codex")) ||
				dirExists(filepath.Join(home, ".claude"))
			if hasAgentHost {
				if actions, err := InstallAgentIntegrations(home, false, false); err == nil {
					refreshed := 0
					for _, a := range actions {
						if a.Status == "INSTALLED" || a.Status == "LINKED" {
							refreshed++
						}
					}
					if refreshed > 0 {
						fixed = append(fixed, fmt.Sprintf("Updated %d AI agent skill/rule file(s)", refreshed))
					}
				}
			}
			mgr := &RunnerManager{
				ConfigPath: cfgPath,
				Config:     LoadConfig(cfgPath),
				FlagUser:   user,
				SSHKey:     sshKey,
				Actor:      "doctor-fix",
			}
			wdStatus := mgr.InspectWatchdogStatus()
			if summary, ok := quickLocalRunnerStatus(home); (ok && summary.Total > 0) || (wdStatus != nil && (wdStatus.Installed || wdStatus.Running)) {
				if rpt, rErr := mgr.DoctorFix(); rErr == nil && len(rpt.Fixed) > 0 {
					fixed = append(fixed, rpt.Fixed...)
				}
			}
		}
	}
	return runDoctorInternal(user, sshKey, sharedRoot, asJSON, fixed)
}

type ioDiscardWriter struct{}

func (ioDiscardWriter) Write(p []byte) (int, error) { return len(p), nil }

func RunDoctor(user, sshKey, sharedRoot string) int {
	return RunDoctorWithOptions(user, sshKey, sharedRoot, false)
}

func RunDoctorWithOptions(user, sshKey, sharedRoot string, asJSON bool) int {
	return runDoctorInternal(user, sshKey, sharedRoot, asJSON, nil)
}

func runDoctorInternal(user, sshKey, sharedRoot string, asJSON bool, fixed []string) int {
	var checks []DoctorCheck
	caller := CurrentUsername()
	keyHint := ExpandHome(sshKey)
	if keyHint == "" {
		home, _ := os.UserHomeDir()
		keyHint = filepath.Join(home, ".ssh", fmt.Sprintf("id_%s_local", user))
	}

	if runtime.GOOS != "darwin" {
		checks = append(checks, DoctorCheck{Name: "macOS host", Status: "FAIL", Detail: "unsupported platform: " + runtime.GOOS})
		return printDoctorResultWithFixed(checks, fixed, asJSON)
	}
	checks = append(checks, DoctorCheck{Name: "macOS host", Status: "PASS", Detail: "darwin/" + runtime.GOARCH})
	checks = append(checks, CheckMemoryPressureDoctor(readMemoryPressureFn))

	initCmd := BuildInitRecheckCommand(user, "", false)
	uid, uidErr := ResolveTargetUID(user, LookupUserID, os.Getuid())
	if uidErr != nil {
		checks = append(checks, DoctorCheck{
			Name:   "Offscreen user",
			Status: "FAIL",
			Detail: uidErr.Error(),
			Fix:    fmt.Sprintf("%s  (no sudo; prints single sudo command to create %q, authorize SSH, and enable XCUITest)", initCmd, user),
		})
	} else {
		checks = append(checks, DoctorCheck{Name: "Offscreen user", Status: "PASS", Detail: fmt.Sprintf("user=%s uid=%d", user, uid)})
	}

	if tcpListening(22) {
		checks = append(checks, DoctorCheck{Name: "Remote Login (SSH :22)", Status: "PASS", Detail: "127.0.0.1:22 listening"})
	} else {
		checks = append(checks, DoctorCheck{Name: "Remote Login (SSH :22)", Status: "FAIL", Detail: "port 22 not listening", Fix: "Enable System Settings -> General -> Sharing -> Remote Login"})
	}

	if tcpListening(5900) {
		checks = append(checks, DoctorCheck{Name: "Screen Sharing (VNC :5900)", Status: "PASS", Detail: "127.0.0.1:5900 listening"})
		checks = append(checks, rfbCanaryCheckFn(DefaultHeadlessRFBAddr))
	} else {
		checks = append(checks, DoctorCheck{Name: "Screen Sharing (VNC :5900)", Status: "FAIL", Detail: "port 5900 not listening", Fix: "Enable System Settings -> General -> Sharing -> Screen Sharing"})
	}

	sshOK := false
	if uidErr == nil {
		out, err := sshRun(user, sshKey, "id -u", nil)
		if err == nil {
			sshOK = true
			checks = append(checks, DoctorCheck{Name: "Passwordless SSH", Status: "PASS", Detail: user + "@127.0.0.1 authenticated"})
			checks = append(checks, CheckOffscreenScreensaverSSH(user, sshKey))
		} else {
			detail := strings.TrimSpace(string(out))
			if detail == "" {
				detail = err.Error()
			}
			checks = append(checks, DoctorCheck{
				Name:   "Passwordless SSH",
				Status: "FAIL",
				Detail: detail,
				Fix:    fmt.Sprintf("%s  (no sudo; generates key & prints single sudo command to authorize %s.pub)", initCmd, keyHint),
			})
		}
	}

	aquaOK := false
	if uidErr == nil {
		raw, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
		if err == nil {
			err = ParseConsoleSession(raw, uid, user, caller)
		}
		if err == nil {
			checks = append(checks, DoctorCheck{Name: "Unlocked GUI session", Status: "PASS", Detail: fmt.Sprintf("uid=%d logged in and unlocked", uid)})
			if sshOK {
				if _, gErr := sshRun(user, sshKey, fmt.Sprintf("launchctl print gui/%d >/dev/null 2>&1", uid), nil); gErr == nil {
					aquaOK = true
					checks = append(checks, DoctorCheck{Name: "launchd gui/<uid> domain", Status: "PASS", Detail: fmt.Sprintf("gui/%d reachable", uid)})
				} else {
					checks = append(checks, DoctorCheck{Name: "launchd gui/<uid> domain", Status: "FAIL", Detail: fmt.Sprintf("gui/%d unavailable", uid)})
				}
			}
		} else {
			firstLine := strings.Split(err.Error(), "\n")[0]
			checks = append(checks, DoctorCheck{
				Name:   "Unlocked GUI session",
				Status: "FAIL",
				Detail: firstLine,
				Fix:    fmt.Sprintf("%s  (non-blocking for agents, or 'aquarun connect --user %s' to wait interactively)", BuildConnectCommand(user, ""), user),
			})
		}
	}

	if isDevToolsSecurityEnabled() {
		checks = append(checks, DoctorCheck{Name: "DevToolsSecurity", Status: "PASS", Detail: "enabled"})
	} else {
		checks = append(checks, DoctorCheck{Name: "DevToolsSecurity", Status: "WARN", Detail: "disabled (needed for XCUITest)", Fix: "sudo DevToolsSecurity -enable"})
	}

	if isAutomationModeEnabled() {
		checks = append(checks, DoctorCheck{Name: "Automation Mode", Status: "PASS", Detail: "non-interactive enabled"})
	} else {
		checks = append(checks, DoctorCheck{
			Name:   "Automation Mode",
			Status: "WARN",
			Detail: "requires interactive auth (needed for XCUITest)",
			Fix:    "sudo automationmodetool enable-automationmode-without-authentication",
		})
	}

	if chk, ok := checkXcodeFirstLaunchFn(); ok {
		checks = append(checks, chk)
	}

	if aquaOK && uidErr == nil {
		rcM, out, err := ProbeMetal(user, uid, sshKey, sharedRoot)
		if err == nil && rcM == 0 && strings.Contains(out, "Metal:") && !strings.Contains(out, "NONE") {
			checks = append(checks, DoctorCheck{Name: "Metal GPU in Aqua session", Status: "PASS", Detail: out})
		} else {
			detail := out
			if err != nil {
				detail = err.Error()
			}
			checks = append(checks, DoctorCheck{Name: "Metal GPU in Aqua session", Status: "WARN", Detail: detail})
		}
	}

	if homeDir, homeErr := os.UserHomeDir(); homeErr == nil {
		if summary, ok := quickLocalRunnerStatus(homeDir); ok && summary.Total > 0 {
			conflicts := quickLocalLegacyPlistCount(homeDir)
			detail := fmt.Sprintf("%d managed runner(s) (%s)", summary.Total, summary.Compact())
			if conflicts > 0 {
				detail += fmt.Sprintf(", %d legacy actions.runner plist conflict(s)", conflicts)
			}
			if summary.Degraded > 0 || summary.PendingAqua > 0 || summary.PausedScreenLocked > 0 || conflicts > 0 {
				checks = append(checks, DoctorCheck{Name: "GitHub runners", Status: "WARN", Detail: detail, Fix: "aquarun runner doctor"})
			} else {
				checks = append(checks, DoctorCheck{Name: "GitHub runners", Status: "PASS", Detail: detail})
			}
		}
	}

	return printDoctorResultWithFixed(checks, fixed, asJSON)
}

func printDoctorResult(checks []DoctorCheck, asJSON bool) int {
	return printDoctorResultWithFixed(checks, nil, asJSON)
}

func printDoctorResultWithFixed(checks []DoctorCheck, fixed []string, asJSON bool) int {
	if asJSON {
		rc, out := FormatDoctorJSONWithFixed(checks, fixed)
		fmt.Println(out)
		return rc
	}
	if len(fixed) > 0 {
		fmt.Println("Applied fixes:")
		for _, item := range fixed {
			fmt.Printf("  + %s\n", item)
		}
		fmt.Println()
	}
	rc, out := formatDoctorWithTTY(checks, isTTY(os.Stdout))
	fmt.Println(out)
	return rc
}

var checkXcodeFirstLaunchFn = defaultCheckXcodeFirstLaunch

func isXcodeAppDeveloperDir(devDir string) bool {
	trimmed := strings.TrimRight(strings.TrimSpace(devDir), "/")
	return strings.HasSuffix(trimmed, ".app/Contents/Developer")
}

func evaluateXcodeFirstLaunchCheck(devDir string, firstLaunchErr error, firstLaunchOut string) (DoctorCheck, bool) {
	if !isXcodeAppDeveloperDir(devDir) {
		return DoctorCheck{}, false
	}
	if firstLaunchErr == nil {
		return DoctorCheck{
			Name:   "Xcode first launch",
			Status: "PASS",
			Detail: "system components installed",
		}, true
	}
	detail := "system components or license pending (needed for XCUITest)"
	var exitErr *exec.ExitError
	if errors.As(firstLaunchErr, &exitErr) {
		detail = fmt.Sprintf("pending (exit %d; system components or license required for XCUITest)", exitErr.ExitCode())
	} else if line := strings.TrimSpace(firstLine(firstLaunchOut)); line != "" {
		detail = line
	}
	return DoctorCheck{
		Name:   "Xcode first launch",
		Status: "WARN",
		Detail: detail,
		Fix:    "sudo xcodebuild -runFirstLaunch",
	}, true
}

func defaultCheckXcodeFirstLaunch() (DoctorCheck, bool) {
	if runtime.GOOS != "darwin" {
		return DoctorCheck{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	devOut, devErr := exec.CommandContext(ctx, "xcode-select", "-p").Output()
	cancel()
	if devErr != nil {
		return DoctorCheck{}, false
	}
	devDir := strings.TrimSpace(string(devOut))
	if !isXcodeAppDeveloperDir(devDir) {
		return DoctorCheck{}, false
	}
	flCtx, flCancel := context.WithTimeout(context.Background(), 10*time.Second)
	flOut, flErr := exec.CommandContext(flCtx, "xcodebuild", "-checkFirstLaunchStatus").CombinedOutput()
	flCancel()
	return evaluateXcodeFirstLaunchCheck(devDir, flErr, string(flOut))
}

func parsePrunedCount(raw string) int {
	for _, line := range strings.Split(raw, "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "PRUNED="); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(after)); err == nil && n >= 0 {
				return n
			}
		}
	}
	return 0
}
