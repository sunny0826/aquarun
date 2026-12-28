package aquarun

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// RunnerHost abstracts the target macOS user that owns GitHub Actions runners.
// It hides the difference between the current user ("host") and the dedicated
// offscreen user reached through loopback SSH ("offscreen").
type RunnerHost interface {
	Mode() string
	User() string
	UID() int
	HomeDir() (string, error)
	AquaSessionReady() (bool, string)

	ReadFile(path string) ([]byte, error)
	WriteFile(path string, data []byte, perm os.FileMode) error
	Remove(path string) error
	RemoveAll(path string) error
	MkdirAll(path string, perm os.FileMode) error
	PathExists(path string) (exists bool, isDir bool, err error)
	Glob(pattern string) ([]string, error)
	Run(shellCmd string, stdin []byte) ([]byte, error)
	ExtractTarGz(tarBytes []byte, destDir string) error

	LaunchctlPrint(label string) (LaunchdStatus, error)
	LaunchctlBootstrap(plistPath string) error
	LaunchctlBootout(label, plistPath string) error
	LaunchctlKickstart(label string) error

	DetectBusyWorker(runnerDir string) (workerPID int, busy bool)
	DirSizeBytes(path string) int64
}

// ResolveDefaultRunnerMode decides whether runner management targets the
// current user ("host") or the configured offscreen user ("offscreen").
// An explicit --mode flag always wins; otherwise configured offscreen users
// default to offscreen and unconfigured machines default to host.
func ResolveDefaultRunnerMode(cfgPath, envUser, flagUser, flagMode string) (string, error) {
	mode := strings.TrimSpace(flagMode)
	if mode != "" {
		switch mode {
		case RunnerModeHost, RunnerModeOffscreen:
			return mode, nil
		default:
			return "", fmt.Errorf("invalid --mode %q (expected %q or %q)", mode, RunnerModeHost, RunnerModeOffscreen)
		}
	}
	if HasExplicitConfig(cfgPath, envUser, flagUser) {
		return RunnerModeOffscreen, nil
	}
	return RunnerModeHost, nil
}

type localRunnerHost struct {
	user string
	uid  int
	home string
}

// NewLocalRunnerHost returns a RunnerHost targeting the current macOS user.
func NewLocalRunnerHost() *localRunnerHost {
	home, _ := os.UserHomeDir()
	return &localRunnerHost{
		user: CurrentUsername(),
		uid:  os.Getuid(),
		home: home,
	}
}

func (h *localRunnerHost) Mode() string { return RunnerModeHost }
func (h *localRunnerHost) User() string { return h.user }
func (h *localRunnerHost) UID() int     { return h.uid }

func (h *localRunnerHost) HomeDir() (string, error) {
	if strings.TrimSpace(h.home) == "" {
		return "", errors.New("cannot determine current user's home directory")
	}
	return h.home, nil
}

func (h *localRunnerHost) AquaSessionReady() (bool, string) {
	raw, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
	if err != nil {
		return false, fmt.Sprintf("query ioreg console users: %v", err)
	}
	if err := ParseConsoleSession(raw, h.uid, h.user, CurrentUsername()); err != nil {
		return false, firstLine(err.Error())
	}
	return true, fmt.Sprintf("Aqua session active and unlocked for %s (gui/%d)", h.user, h.uid)
}

func (h *localRunnerHost) ReadFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func (h *localRunnerHost) WriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (h *localRunnerHost) Remove(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (h *localRunnerHost) RemoveAll(path string) error {
	return os.RemoveAll(path)
}

func (h *localRunnerHost) MkdirAll(path string, perm os.FileMode) error {
	if err := os.MkdirAll(path, perm); err != nil {
		return err
	}
	return os.Chmod(path, perm)
}

func (h *localRunnerHost) PathExists(path string) (bool, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, false, nil
		}
		return false, false, err
	}
	return true, info.IsDir(), nil
}

func (h *localRunnerHost) Glob(pattern string) ([]string, error) {
	return filepath.Glob(pattern)
}

func (h *localRunnerHost) Run(shellCmd string, stdin []byte) ([]byte, error) {
	cmd := exec.Command("/bin/sh", "-c", shellCmd)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return cmd.CombinedOutput()
}

func (h *localRunnerHost) ExtractTarGz(tarBytes []byte, destDir string) error {
	cmd := exec.Command("/usr/bin/tar", "-xzf", "-", "-C", destDir)
	cmd.Stdin = bytes.NewReader(tarBytes)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("tar extract into %s: %w (%s)", destDir, err, firstLine(string(out)))
	}
	return nil
}

func (h *localRunnerHost) LaunchctlPrint(label string) (LaunchdStatus, error) {
	target := fmt.Sprintf("gui/%d/%s", h.uid, label)
	out, err := exec.Command("/bin/launchctl", "print", target).CombinedOutput()
	text := string(out)
	if err != nil {
		if isLaunchdNotLoadedOutput(text) {
			return LaunchdStatus{}, nil
		}
		return LaunchdStatus{}, fmt.Errorf("launchctl print %s: %w (%s)", target, err, firstLine(text))
	}
	return ParseLaunchctlPrint(text), nil
}

func (h *localRunnerHost) LaunchctlBootstrap(plistPath string) error {
	out, err := exec.Command("/bin/launchctl", "bootstrap", fmt.Sprintf("gui/%d", h.uid), plistPath).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl bootstrap gui/%d %s: %w (%s)", h.uid, plistPath, err, firstLine(string(out)))
	}
	return nil
}

func (h *localRunnerHost) LaunchctlBootout(label, plistPath string) error {
	target := fmt.Sprintf("gui/%d/%s", h.uid, label)
	out, err := exec.Command("/bin/launchctl", "bootout", target).CombinedOutput()
	bootedOut := err == nil || isLaunchdNotLoadedOutput(string(out))
	lastErr := fmt.Errorf("launchctl bootout %s: %w (%s)", target, err, firstLine(string(out)))
	if !bootedOut && plistPath != "" {
		out2, err2 := exec.Command("/bin/launchctl", "bootout", fmt.Sprintf("gui/%d", h.uid), plistPath).CombinedOutput()
		if err2 == nil || isLaunchdNotLoadedOutput(string(out2)) {
			bootedOut = true
		} else {
			lastErr = fmt.Errorf("launchctl bootout gui/%d %s: %w (%s)", h.uid, plistPath, err2, firstLine(string(out2)))
		}
	}
	if isLegacyActionsRunnerLabel(label) && plistPath != "" {
		if !bootedOut {
			return unloadLegacyPlist(plistPath, lastErr)
		}
		if status, printErr := h.LaunchctlPrint(label); printErr == nil && status.Loaded {
			return unloadLegacyPlist(plistPath, nil)
		}
	}
	if bootedOut {
		return nil
	}
	return lastErr
}

func (h *localRunnerHost) DirOwnerUID(path string) (int, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return int(st.Uid), true
}

func unloadLegacyPlist(plistPath string, previousErr error) error {
	out, err := exec.Command("/bin/launchctl", "unload", plistPath).CombinedOutput()
	if err == nil || isLaunchdNotLoadedOutput(string(out)) {
		return nil
	}
	if previousErr != nil {
		return fmt.Errorf("%v; launchctl unload %s: %w (%s)", previousErr, plistPath, err, firstLine(string(out)))
	}
	return fmt.Errorf("launchctl unload %s: %w (%s)", plistPath, err, firstLine(string(out)))
}

func isLegacyActionsRunnerLabel(label string) bool {
	return strings.HasPrefix(strings.TrimSpace(label), "actions.runner.")
}

func (h *localRunnerHost) LaunchctlKickstart(label string) error {
	target := fmt.Sprintf("gui/%d/%s", h.uid, label)
	out, err := exec.Command("/bin/launchctl", "kickstart", "-k", target).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl kickstart %s: %w (%s)", target, err, firstLine(string(out)))
	}
	return nil
}

func (h *localRunnerHost) DetectBusyWorker(runnerDir string) (int, bool) {
	out, err := exec.Command("/bin/ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return 0, false
	}
	return parseBusyWorkerPS(string(out), runnerDir)
}

func (h *localRunnerHost) DirSizeBytes(path string) int64 {
	out, err := exec.Command("du", "-sk", path).Output()
	if err != nil {
		return 0
	}
	return parseDuKilobytes(string(out))
}

func (h *localRunnerHost) FileSizeBytes(path string) int64 {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return 0
	}
	return info.Size()
}

func (h *localRunnerHost) FilePerm(path string) (os.FileMode, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return info.Mode().Perm(), true
}

type sshRunnerHost struct {
	user   string
	sshKey string
	uid    int
	home   string
}

// NewSSHRunnerHost returns a RunnerHost targeting a dedicated offscreen macOS
// user reached through passwordless loopback SSH.
func NewSSHRunnerHost(user, sshKey string) (*sshRunnerHost, error) {
	user = strings.TrimSpace(user)
	if err := ValidateUsername(user); err != nil {
		return nil, err
	}
	uid, err := ResolveTargetUID(user, LookupUserID, os.Getuid())
	if err != nil {
		return nil, err
	}
	out, err := sshRun(user, sshKey, `printf '%s' "$HOME"`, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to %s@127.0.0.1 via loopback SSH: %w (%s)", user, err, firstLine(string(out)))
	}
	home := strings.TrimSpace(string(out))
	if home == "" || !strings.HasPrefix(home, "/") {
		return nil, fmt.Errorf("cannot determine home directory for %s", user)
	}
	return &sshRunnerHost{user: user, sshKey: sshKey, uid: uid, home: home}, nil
}

func (h *sshRunnerHost) Mode() string { return RunnerModeOffscreen }
func (h *sshRunnerHost) User() string { return h.user }
func (h *sshRunnerHost) UID() int     { return h.uid }

func (h *sshRunnerHost) HomeDir() (string, error) {
	if h.home == "" {
		return "", fmt.Errorf("empty home directory for %s", h.user)
	}
	return h.home, nil
}

func (h *sshRunnerHost) AquaSessionReady() (bool, string) {
	raw, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
	if err != nil {
		return false, fmt.Sprintf("query ioreg console users: %v", err)
	}
	if err := ParseConsoleSession(raw, h.uid, h.user, CurrentUsername()); err != nil {
		return false, firstLine(err.Error())
	}
	probe := fmt.Sprintf("launchctl print gui/%d >/dev/null 2>&1 && echo AQUA_OK", h.uid)
	out, err := sshRun(h.user, h.sshKey, probe, nil)
	if err != nil || !strings.Contains(string(out), "AQUA_OK") {
		return false, fmt.Sprintf("gui/%d launchd domain unavailable for %s", h.uid, h.user)
	}
	return true, fmt.Sprintf("Aqua session active and unlocked for %s (gui/%d)", h.user, h.uid)
}

func (h *sshRunnerHost) ReadFile(path string) ([]byte, error) {
	out, err := sshRun(h.user, h.sshKey, "cat "+ShellQuote(path), nil)
	if err != nil {
		return nil, fmt.Errorf("read %s on %s: %w (%s)", path, h.user, err, firstLine(string(out)))
	}
	return out, nil
}

func (h *sshRunnerHost) WriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp := filepath.Join(dir, "."+filepath.Base(path)+".tmp."+randomHex(4))
	cmd := fmt.Sprintf(
		"umask 077 && mkdir -p %s && cat > %s && chmod %04o %s && mv -f %s %s",
		ShellQuote(dir), ShellQuote(tmp), perm.Perm(), ShellQuote(tmp), ShellQuote(tmp), ShellQuote(path),
	)
	out, err := sshRun(h.user, h.sshKey, cmd, data)
	if err != nil {
		_, _ = sshRun(h.user, h.sshKey, "rm -f "+ShellQuote(tmp), nil)
		return fmt.Errorf("write %s on %s: %w (%s)", path, h.user, err, firstLine(string(out)))
	}
	return nil
}

func (h *sshRunnerHost) Remove(path string) error {
	out, err := sshRun(h.user, h.sshKey, "rm -f "+ShellQuote(path), nil)
	if err != nil {
		return fmt.Errorf("remove %s on %s: %w (%s)", path, h.user, err, firstLine(string(out)))
	}
	return nil
}

func (h *sshRunnerHost) RemoveAll(path string) error {
	out, err := sshRun(h.user, h.sshKey, "rm -rf "+ShellQuote(path), nil)
	if err != nil {
		return fmt.Errorf("remove %s on %s: %w (%s)", path, h.user, err, firstLine(string(out)))
	}
	return nil
}

func (h *sshRunnerHost) MkdirAll(path string, perm os.FileMode) error {
	cmd := fmt.Sprintf("mkdir -p %s && chmod %04o %s", ShellQuote(path), perm.Perm(), ShellQuote(path))
	out, err := sshRun(h.user, h.sshKey, cmd, nil)
	if err != nil {
		return fmt.Errorf("mkdir %s on %s: %w (%s)", path, h.user, err, firstLine(string(out)))
	}
	return nil
}

func (h *sshRunnerHost) PathExists(path string) (bool, bool, error) {
	cmd := fmt.Sprintf("if [ -d %s ]; then echo DIR; elif [ -e %s ]; then echo FILE; else echo MISSING; fi", ShellQuote(path), ShellQuote(path))
	out, err := sshRun(h.user, h.sshKey, cmd, nil)
	if err != nil {
		return false, false, fmt.Errorf("stat %s on %s: %w (%s)", path, h.user, err, firstLine(string(out)))
	}
	text := strings.TrimSpace(string(out))
	switch {
	case strings.Contains(text, "DIR"):
		return true, true, nil
	case strings.Contains(text, "FILE"):
		return true, false, nil
	default:
		return false, false, nil
	}
}

func (h *sshRunnerHost) Glob(pattern string) ([]string, error) {
	script := `IFS=; for f in $1; do if [ -e "$f" ]; then printf '%s\n' "$f"; fi; done`
	cmd := "/bin/sh -c " + ShellQuote(script) + " sh " + ShellQuote(pattern)
	out, err := sshRun(h.user, h.sshKey, cmd, nil)
	if err != nil {
		return nil, fmt.Errorf("glob %s on %s: %w (%s)", pattern, h.user, err, firstLine(string(out)))
	}
	var matches []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && line != pattern {
			matches = append(matches, line)
		}
	}
	sort.Strings(matches)
	return matches, nil
}

func (h *sshRunnerHost) Run(shellCmd string, stdin []byte) ([]byte, error) {
	return sshRun(h.user, h.sshKey, shellCmd, stdin)
}

func (h *sshRunnerHost) ExtractTarGz(tarBytes []byte, destDir string) error {
	cmd := fmt.Sprintf("/usr/bin/tar -xzf - -C %s", ShellQuote(destDir))
	out, err := sshRun(h.user, h.sshKey, cmd, tarBytes)
	if err != nil {
		return fmt.Errorf("extract runner archive into %s on %s: %w (%s)", destDir, h.user, err, firstLine(string(out)))
	}
	return nil
}

func (h *sshRunnerHost) LaunchctlPrint(label string) (LaunchdStatus, error) {
	target := fmt.Sprintf("gui/%d/%s", h.uid, label)
	out, err := sshRun(h.user, h.sshKey, "launchctl print "+ShellQuote(target), nil)
	if err != nil {
		if isLaunchdNotLoadedOutput(string(out)) {
			return LaunchdStatus{}, nil
		}
		return LaunchdStatus{}, fmt.Errorf("launchctl print %s on %s: %w (%s)", target, h.user, err, firstLine(string(out)))
	}
	return ParseLaunchctlPrint(string(out)), nil
}

func (h *sshRunnerHost) LaunchctlBootstrap(plistPath string) error {
	cmd := fmt.Sprintf("launchctl bootstrap gui/%d %s", h.uid, ShellQuote(plistPath))
	out, err := sshRun(h.user, h.sshKey, cmd, nil)
	if err != nil {
		return fmt.Errorf("launchctl bootstrap gui/%d on %s: %w (%s)", h.uid, h.user, err, firstLine(string(out)))
	}
	return nil
}

func (h *sshRunnerHost) LaunchctlBootout(label, plistPath string) error {
	target := fmt.Sprintf("gui/%d/%s", h.uid, label)
	out, err := sshRun(h.user, h.sshKey, "launchctl bootout "+ShellQuote(target), nil)
	bootedOut := err == nil || isLaunchdNotLoadedOutput(string(out))
	lastErr := fmt.Errorf("launchctl bootout %s on %s: %w (%s)", target, h.user, err, firstLine(string(out)))
	if !bootedOut && plistPath != "" {
		cmd := fmt.Sprintf("launchctl bootout gui/%d %s", h.uid, ShellQuote(plistPath))
		out2, err2 := sshRun(h.user, h.sshKey, cmd, nil)
		if err2 == nil || isLaunchdNotLoadedOutput(string(out2)) {
			bootedOut = true
		} else {
			lastErr = fmt.Errorf("launchctl bootout gui/%d on %s: %w (%s)", h.uid, h.user, err2, firstLine(string(out2)))
		}
	}
	if isLegacyActionsRunnerLabel(label) && plistPath != "" {
		if !bootedOut {
			return h.unloadLegacyPlist(plistPath, lastErr)
		}
		if status, printErr := h.LaunchctlPrint(label); printErr == nil && status.Loaded {
			return h.unloadLegacyPlist(plistPath, nil)
		}
	}
	if bootedOut {
		return nil
	}
	return lastErr
}

func (h *sshRunnerHost) unloadLegacyPlist(plistPath string, previousErr error) error {
	out, err := sshRun(h.user, h.sshKey, "launchctl unload "+ShellQuote(plistPath), nil)
	if err == nil || isLaunchdNotLoadedOutput(string(out)) {
		return nil
	}
	if previousErr != nil {
		return fmt.Errorf("%v; launchctl unload %s: %w (%s)", previousErr, plistPath, err, firstLine(string(out)))
	}
	return fmt.Errorf("launchctl unload %s on %s: %w (%s)", plistPath, h.user, err, firstLine(string(out)))
}

func (h *sshRunnerHost) DirOwnerUID(path string) (int, bool) {
	out, err := sshRun(h.user, h.sshKey, "stat -f '%u' "+ShellQuote(path), nil)
	if err != nil {
		return 0, false
	}
	uid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, false
	}
	return uid, true
}

func (h *sshRunnerHost) LaunchctlKickstart(label string) error {
	target := fmt.Sprintf("gui/%d/%s", h.uid, label)
	cmd := "launchctl kickstart -k " + ShellQuote(target)
	out, err := sshRun(h.user, h.sshKey, cmd, nil)
	if err != nil {
		return fmt.Errorf("launchctl kickstart %s on %s: %w (%s)", target, h.user, err, firstLine(string(out)))
	}
	return nil
}

func (h *sshRunnerHost) DetectBusyWorker(runnerDir string) (int, bool) {
	out, err := sshRun(h.user, h.sshKey, "ps -axo pid=,command=", nil)
	if err != nil {
		return 0, false
	}
	return parseBusyWorkerPS(string(out), runnerDir)
}

func (h *sshRunnerHost) DirSizeBytes(path string) int64 {
	out, err := sshRun(h.user, h.sshKey, "du -sk "+ShellQuote(path), nil)
	if err != nil {
		return 0
	}
	return parseDuKilobytes(string(out))
}

func (h *sshRunnerHost) FileSizeBytes(path string) int64 {
	out, err := sshRun(h.user, h.sshKey, "stat -f '%z' "+ShellQuote(path), nil)
	if err != nil {
		return 0
	}
	size, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || size < 0 {
		return 0
	}
	return size
}

func (h *sshRunnerHost) FilePerm(path string) (os.FileMode, bool) {
	out, err := sshRun(h.user, h.sshKey, "stat -f '%Lp' "+ShellQuote(path), nil)
	if err != nil {
		return 0, false
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(out)), 8, 32)
	if err != nil {
		return 0, false
	}
	return os.FileMode(value).Perm(), true
}

func parseBusyWorkerPS(output, runnerDir string) (int, bool) {
	dir := filepath.Clean(runnerDir)
	if dir == "" || dir == "." {
		return 0, false
	}
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.Contains(trimmed, "Runner.Worker") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			continue
		}
		cmd := strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
		if !commandReferencesRunnerDir(cmd, dir) {
			continue
		}
		return pid, true
	}
	return 0, false
}

// commandReferencesRunnerDir matches runnerDir on path-component boundaries so
// sibling directories such as /Users/xd/runner-2 never match /Users/xd/runner.
func commandReferencesRunnerDir(cmd, dir string) bool {
	dir = filepath.Clean(strings.TrimSpace(dir))
	if dir == "" || dir == "." || dir == "/" {
		return false
	}
	for offset := 0; offset <= len(cmd)-len(dir); {
		idx := strings.Index(cmd[offset:], dir)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(dir)
		prevOK := start == 0 || isCommandPathDelimiter(cmd[start-1])
		nextOK := end == len(cmd) || cmd[end] == '/' || isCommandPathDelimiter(cmd[end])
		if prevOK && nextOK {
			return true
		}
		offset = start + 1
	}
	return false
}

func isCommandPathDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '"', '\'', '=', ':', ';', '(', ',':
		return true
	}
	return false
}

func parseDuKilobytes(output string) int64 {
	fields := strings.Fields(strings.TrimSpace(output))
	if len(fields) == 0 {
		return 0
	}
	kb, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || kb < 0 {
		return 0
	}
	return kb * 1024
}

func isLaunchdNotLoadedOutput(output string) bool {
	lower := strings.ToLower(output)
	for _, marker := range []string{
		"could not find service",
		"could not find specified service",
		"no such process",
		"service not loaded",
		"not loaded",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
