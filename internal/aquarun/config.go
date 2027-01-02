package aquarun

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const (
	DefaultSharedRoot = "/Users/Shared/aquarun"
	DefaultPath       = "/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	DefaultTimeout    = 2400
)

var ErrConsoleSessionLocked = errors.New("offscreen GUI session is locked")

var standardHomeToolDirs = []string{
	".local/share/mise/shims",
	".asdf/shims",
	".volta/bin",
	".pyenv/shims",
	".rbenv/shims",
	".cargo/bin",
	"go/bin",
	".local/bin",
	"bin",
}

type OffscreenUserConfig struct {
	User   string `json:"user"`
	SSHKey string `json:"ssh_key,omitempty"`
}

type Config struct {
	User            string                `json:"user"`
	SSHKey          string                `json:"ssh_key,omitempty"`
	SharedRoot      string                `json:"shared_root"`
	Timeout         int                   `json:"timeout"`
	MemoryAdmission string                `json:"memory_admission,omitempty"`
	OffscreenUsers  []OffscreenUserConfig `json:"offscreen_users,omitempty"`
	PreservePaths   []string              `json:"preserve_paths,omitempty"`
	Excludes        []string              `json:"excludes,omitempty"`
	ExtraPaths      []string              `json:"extra_paths,omitempty"`
}

func DefaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".config/aquarun/config.json"
	}
	return filepath.Join(home, ".config", "aquarun", "config.json")
}

func DefaultConfig() Config {
	return Config{
		User:            "e2e",
		SharedRoot:      DefaultSharedRoot,
		Timeout:         DefaultTimeout,
		MemoryAdmission: MemoryAdmissionCritical,
	}
}

func ExpandHome(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "~") {
		return trimmed
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return trimmed
	}
	if trimmed == "~" {
		return home
	}
	if strings.HasPrefix(trimmed, "~/") {
		return filepath.Join(home, trimmed[2:])
	}
	return trimmed
}

func cleanRelPaths(items []string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range items {
		clean := strings.Trim(strings.TrimSpace(raw), "/")
		if clean == "" {
			continue
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func LoadConfig(path string) Config {
	cfg := DefaultConfig()
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	var parsed Config
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return cfg
	}
	if u := strings.TrimSpace(parsed.User); u != "" {
		cfg.User = u
	}
	cfg.SSHKey = ExpandHome(parsed.SSHKey)
	if sr := ExpandHome(parsed.SharedRoot); sr != "" {
		cfg.SharedRoot = sr
	}
	if parsed.Timeout > 0 {
		cfg.Timeout = parsed.Timeout
	}
	if normalized, normErr := NormalizeMemoryAdmission(parsed.MemoryAdmission); normErr == nil {
		cfg.MemoryAdmission = normalized
	}
	cfg.PreservePaths = cleanRelPaths(parsed.PreservePaths)
	cfg.Excludes = cleanRelPaths(parsed.Excludes)
	cfg.ExtraPaths = cleanExtraPaths(parsed.ExtraPaths)
	cfg.OffscreenUsers = cleanOffscreenUsers(parsed.OffscreenUsers)
	return cfg
}

func cleanExtraPaths(items []string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range items {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func BuildExecPath(home string, extraPaths []string) string {
	var dirs []string
	seen := map[string]struct{}{}
	add := func(dir string) {
		if dir == "" {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		dirs = append(dirs, dir)
	}
	for _, raw := range extraPaths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if p == "~" && home != "" {
			p = home
		} else if strings.HasPrefix(p, "~/") && home != "" {
			p = filepath.Join(home, p[2:])
		}
		add(p)
	}
	if home != "" {
		for _, rel := range standardHomeToolDirs {
			cand := filepath.Join(home, rel)
			if info, err := os.Stat(cand); err == nil && info.IsDir() {
				add(cand)
			}
		}
	}
	for _, sysDir := range filepath.SplitList(DefaultPath) {
		add(sysDir)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

func SSHBaseArgs(user, sshKey string) []string {
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=8",
		"-o", "StrictHostKeyChecking=accept-new",
	}
	if key := ExpandHome(sshKey); key != "" {
		args = append(args, "-i", key)
	}
	return append(args, fmt.Sprintf("%s@127.0.0.1", user))
}

func CurrentUsername() string {
	out, err := exec.Command("/usr/bin/id", "-un").Output()
	if err == nil {
		if name := strings.TrimSpace(string(out)); name != "" {
			return name
		}
	}
	if u := strings.TrimSpace(os.Getenv("USER")); u != "" {
		return u
	}
	return "unknown"
}

func LookupUserID(user string) (int, error) {
	out, err := exec.Command("/usr/bin/id", "-u", user).Output()
	if err != nil {
		return 0, fmt.Errorf("macOS user not found: %s", user)
	}
	uid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("invalid uid for user %q: %w", user, err)
	}
	return uid, nil
}

func ResolveTargetUID(user string, lookup func(string) (int, error), currentUID int) (int, error) {
	uid, err := lookup(user)
	if err != nil {
		return 0, err
	}
	if uid == currentUID {
		return 0, fmt.Errorf("offscreen user %q cannot be the same as the current user", user)
	}
	return uid, nil
}

func readIoregConsoleXML() ([]byte, error) {
	out, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
	if err != nil {
		return nil, fmt.Errorf("query ioreg console users: %w", err)
	}
	return out, nil
}

func parseIoregConsoleUsers(raw []byte) ([]map[string]any, error) {
	root, err := parsePlistXML(raw)
	if err != nil {
		return nil, fmt.Errorf("parse ioreg plist: %w", err)
	}
	if arr, ok := root.([]any); ok && len(arr) == 1 {
		root = arr[0]
	}
	dict, ok := root.(map[string]any)
	if !ok {
		return nil, errors.New("cannot determine active macOS desktop sessions from ioreg")
	}
	rawUsers, _ := dict["IOConsoleUsers"].([]any)
	users := make([]map[string]any, 0, len(rawUsers))
	for _, entry := range rawUsers {
		if s, ok := entry.(map[string]any); ok {
			users = append(users, s)
		}
	}
	return users, nil
}

func ParseConsoleSession(ioregXML []byte, uid int, user, caller string) error {
	users, err := parseIoregConsoleUsers(ioregXML)
	if err != nil {
		return err
	}
	var matched map[string]any
	for _, s := range users {
		if sid, ok := s["kCGSSessionUserIDKey"].(int64); ok && int(sid) == uid {
			matched = s
			break
		}
	}
	if matched == nil || matched["kCGSessionLoginDoneKey"] != true {
		return fmt.Errorf(
			"user %q (uid=%d) has no active GUI session.\n"+
				"Run 'aquarun connect' (or connect via Screen Sharing as %q and choose 'Log in as yourself'; caller=%s).",
			user, uid, user, caller,
		)
	}
	if locked, ok := matched["CGSSessionScreenIsLocked"].(bool); ok && locked {
		return fmt.Errorf("%w: user %q; unlock it via Screen Sharing first", ErrConsoleSessionLocked, user)
	}
	return nil
}

func CheckOffscreenSession(user, sshKey string) (int, []string, error) {
	if runtime.GOOS != "darwin" {
		return 0, nil, errors.New("aquarun requires macOS")
	}
	uid, err := ResolveTargetUID(user, LookupUserID, os.Getuid())
	if err != nil {
		return 0, nil, err
	}
	raw, err := readIoregConsoleXML()
	if err != nil {
		return 0, nil, err
	}
	var warnings []string
	if err := ParseConsoleSession(raw, uid, user, CurrentUsername()); err != nil {
		if !errors.Is(err, ErrConsoleSessionLocked) {
			return 0, nil, err
		}
		warnings = append(warnings, fmt.Sprintf("offscreen desktop for %q is locked; aquarun will attempt headless unlock before running jobs", user))
	}
	probeArgs := append(SSHBaseArgs(user, sshKey), fmt.Sprintf("launchctl print gui/%d >/dev/null 2>&1 && echo AQUA_OK", uid))
	probeOut, probeErr := exec.Command("ssh", probeArgs...).CombinedOutput()
	if probeErr != nil || !strings.Contains(string(probeOut), "AQUA_OK") {
		return 0, nil, fmt.Errorf("cannot reach %s@127.0.0.1 gui/%d via passwordless SSH: %s", user, uid, strings.TrimSpace(string(probeOut)))
	}
	if autoOut, err := exec.Command("/usr/bin/automationmodetool").CombinedOutput(); err == nil {
		if strings.Contains(strings.ToLower(string(autoOut)), "requires user authentication") {
			warnings = append(warnings, "Automation Mode requires authentication (for XCUITest run: sudo automationmodetool enable-automationmode-without-authentication)")
		}
	}
	return uid, warnings, nil
}
