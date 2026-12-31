package aquarun

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	screensaverReadCmd  = "defaults -currentHost read com.apple.screensaver idleTime"
	screensaverWriteCmd = "defaults -currentHost write com.apple.screensaver idleTime -int 0"
)

func ParseScreensaverIdleTime(output string) (int, bool) {
	for _, rawLine := range strings.Split(strings.TrimSpace(output), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if v, err := strconv.Atoi(line); err == nil {
			return v, true
		}
		if strings.Contains(line, "idleTime") {
			if _, after, ok := strings.Cut(line, "="); ok {
				cleaned := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(after), ";"))
				if v, err := strconv.Atoi(cleaned); err == nil {
					return v, true
				}
			}
		}
	}
	return 0, false
}

func formatScreensaverCheck(user string, out []byte, err error) DoctorCheck {
	idle, ok := ParseScreensaverIdleTime(string(out))
	if err == nil && ok && idle == 0 {
		return DoctorCheck{
			Name:   "Offscreen screensaver",
			Status: "PASS",
			Detail: fmt.Sprintf("user=%s screensaver idleTime=0 (auto-lock disabled)", user),
		}
	}
	stateDesc := "unset (macOS default auto-lock active)"
	if ok && idle > 0 {
		stateDesc = fmt.Sprintf("%ds", idle)
	}
	return DoctorCheck{
		Name:   "Offscreen screensaver",
		Status: "WARN",
		Detail: fmt.Sprintf("user=%s screensaver idleTime=%s; offscreen Aqua desktop may auto-lock on idle", user, stateDesc),
		Fix:    fmt.Sprintf("ssh %s@127.0.0.1 '%s'", FormatShellArg(user), screensaverWriteCmd),
	}
}

func CheckOffscreenScreensaverHost(host RunnerHost) DoctorCheck {
	out, err := host.Run(screensaverReadCmd, nil)
	return formatScreensaverCheck(host.User(), out, err)
}

func CheckOffscreenScreensaverSSH(user, sshKey string) DoctorCheck {
	out, err := sshRun(user, sshKey, screensaverReadCmd, nil)
	return formatScreensaverCheck(user, out, err)
}

func EnsureOffscreenScreensaverDisabled(user, sshKey string) bool {
	if strings.TrimSpace(user) == "" {
		return false
	}
	_, err := sshRun(user, sshKey, screensaverWriteCmd, nil)
	return err == nil
}

func EnsureOffscreenScreensaverDisabledHost(host RunnerHost) bool {
	if host == nil || strings.TrimSpace(host.User()) == "" {
		return false
	}
	_, err := host.Run(screensaverWriteCmd, nil)
	return err == nil
}
