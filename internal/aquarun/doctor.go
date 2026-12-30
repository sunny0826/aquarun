package aquarun

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	failed := false
	for _, chk := range checks {
		if chk.Status == "FAIL" {
			failed = true
		}
	}
	payload := struct {
		OK     bool          `json:"ok"`
		Checks []DoctorCheck `json:"checks"`
	}{OK: !failed, Checks: checks}
	raw, _ := json.MarshalIndent(payload, "", "  ")
	if failed {
		return 1, string(raw)
	}
	return 0, string(raw)
}

func RunDoctor(user, sshKey, sharedRoot string) int {
	return RunDoctorWithOptions(user, sshKey, sharedRoot, false)
}

func RunDoctorWithOptions(user, sshKey, sharedRoot string, asJSON bool) int {
	var checks []DoctorCheck
	caller := CurrentUsername()
	keyHint := ExpandHome(sshKey)
	if keyHint == "" {
		home, _ := os.UserHomeDir()
		keyHint = filepath.Join(home, ".ssh", fmt.Sprintf("id_%s_local", user))
	}

	if runtime.GOOS != "darwin" {
		checks = append(checks, DoctorCheck{Name: "macOS host", Status: "FAIL", Detail: "unsupported platform: " + runtime.GOOS})
		return printDoctorResult(checks, asJSON)
	}
	checks = append(checks, DoctorCheck{Name: "macOS host", Status: "PASS", Detail: "darwin/" + runtime.GOARCH})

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

	return printDoctorResult(checks, asJSON)
}

func printDoctorResult(checks []DoctorCheck, asJSON bool) int {
	if asJSON {
		rc, out := FormatDoctorJSON(checks)
		fmt.Println(out)
		return rc
	}
	rc, out := formatDoctorWithTTY(checks, isTTY(os.Stdout))
	fmt.Println(out)
	return rc
}
