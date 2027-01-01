package aquarun

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type LaunchdStatus struct {
	Loaded       bool   `json:"loaded"`
	PID          int    `json:"pid,omitempty"`
	State        string `json:"state,omitempty"`
	LastExitCode int    `json:"last_exit_code,omitempty"`
	HasLastExit  bool   `json:"has_last_exit,omitempty"`
}

func (s LaunchdStatus) Running() bool {
	if !s.Loaded {
		return false
	}
	return s.PID > 0 || strings.EqualFold(s.State, "running")
}

func ParseLaunchctlPrint(output string) LaunchdStatus {
	status := LaunchdStatus{}
	if strings.Contains(output, "Could not find service") || strings.Contains(output, "Could not find specified service") {
		return status
	}
	if strings.Contains(output, "= {") || strings.Contains(output, "active count =") || strings.Contains(output, "program =") {
		status.Loaded = true
	}
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if v, ok := strings.CutPrefix(line, "pid = "); ok {
			if pid, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && pid > 0 {
				status.PID = pid
				status.Loaded = true
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "state = "); ok {
			state := strings.TrimSpace(v)
			if state != "" {
				status.State = state
				status.Loaded = true
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "last exit code = "); ok {
			state := strings.TrimSpace(v)
			if strings.HasPrefix(state, "(") {
				continue
			}
			if code, err := strconv.Atoi(state); err == nil {
				status.LastExitCode = code
				status.HasLastExit = true
			}
			continue
		}
	}
	return status
}

type RunnerPlistSpec struct {
	ID                     string
	Label                  string
	RunnerDir              string
	HomeDir                string
	SessionType            string
	QoS                    string
	ExtraPaths             []string
	Env                    map[string]string
	LogPath                string
	ProgramArguments       []string
	SkipAmbientPassthrough bool
}

func normalizeRunnerSessionTypeValue(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), RunnerSessionBackground) {
		return RunnerSessionBackground
	}
	return RunnerSessionAqua
}

func sanitizePlistValue(s string) string {
	return strings.ReplaceAll(s, "\x00", "")
}

func BuildRunnerLaunchAgentPlist(spec RunnerPlistSpec) []byte {
	label := strings.TrimSpace(spec.Label)
	if label == "" {
		label = RunnerLabelForID(spec.ID)
	}
	sessionType := normalizeRunnerSessionTypeValue(spec.SessionType)
	runnerDir := strings.TrimSpace(spec.RunnerDir)
	logPath := strings.TrimSpace(spec.LogPath)
	if logPath == "" {
		logPath = filepath.Join(runnerDir, "_diag", "aquarun-launchd.log")
	}
	programArgs := spec.ProgramArguments
	if len(programArgs) == 0 {
		programArgs = []string{filepath.Join(runnerDir, "runsvc.sh")}
	}

	env := map[string]string{}
	env["PATH"] = BuildExecPath(spec.HomeDir, spec.ExtraPaths)
	if strings.TrimSpace(spec.HomeDir) != "" {
		env["HOME"] = spec.HomeDir
	}
	env["LANG"] = "en_US.UTF-8"
	env["LC_ALL"] = "en_US.UTF-8"
	if !spec.SkipAmbientPassthrough {
		for _, key := range passthroughEnvKeys {
			if _, exists := env[key]; exists {
				continue
			}
			if value := os.Getenv(key); value != "" {
				env[key] = value
			}
		}
	}
	for key, value := range spec.Env {
		k := strings.TrimSpace(key)
		if k == "" || strings.ContainsAny(k, "\r\n\x00") {
			continue
		}
		env[k] = value
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	qos := normalizeRunnerQoSValue(spec.QoS)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n")
	b.WriteString("<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key>\n  <string>%s</string>\n", escapeXML(label))
	fmt.Fprintf(&b, "  <key>LimitLoadToSessionType</key>\n  <string>%s</string>\n", escapeXML(sessionType))
	switch qos {
	case RunnerQoSUtility:
		b.WriteString("  <key>ProcessType</key>\n  <string>Background</string>\n")
		b.WriteString("  <key>Nice</key>\n  <integer>5</integer>\n")
		b.WriteString("  <key>LowPriorityBackgroundIO</key>\n  <true/>\n")
	case RunnerQoSBackground:
		b.WriteString("  <key>ProcessType</key>\n  <string>Background</string>\n")
		b.WriteString("  <key>Nice</key>\n  <integer>10</integer>\n")
		b.WriteString("  <key>LowPriorityIO</key>\n  <true/>\n")
	default:
		b.WriteString("  <key>ProcessType</key>\n  <string>Interactive</string>\n")
	}
	fmt.Fprintf(&b, "  <key>WorkingDirectory</key>\n  <string>%s</string>\n", escapeXML(runnerDir))
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, arg := range programArgs {
		fmt.Fprintf(&b, "    <string>%s</string>\n", escapeXML(sanitizePlistValue(arg)))
	}
	b.WriteString("  </array>\n")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n  <dict>\n    <key>SuccessfulExit</key>\n    <false/>\n  </dict>\n")
	b.WriteString("  <key>ThrottleInterval</key>\n  <integer>10</integer>\n")
	b.WriteString("  <key>ExitTimeOut</key>\n  <integer>120</integer>\n")
	b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
	for _, key := range keys {
		fmt.Fprintf(&b, "    <key>%s</key>\n    <string>%s</string>\n", escapeXML(key), escapeXML(sanitizePlistValue(env[key])))
	}
	b.WriteString("  </dict>\n")
	fmt.Fprintf(&b, "  <key>StandardOutPath</key>\n  <string>%s</string>\n", escapeXML(logPath))
	fmt.Fprintf(&b, "  <key>StandardErrorPath</key>\n  <string>%s</string>\n", escapeXML(logPath))
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

func validDotEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 0 && c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

func formatDotEnvValue(value string) string {
	value = strings.ReplaceAll(sanitizePlistValue(value), "\r", "")
	value = strings.ReplaceAll(value, "\n", " ")
	if value == "" {
		return ""
	}
	safe := true
	for i := 0; i < len(value); i++ {
		c := value[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '@' || c == '%' || c == '+' || c == ',' || c == '='
		if !ok {
			safe = false
			break
		}
	}
	if safe {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func formatDotEnvLine(key, value string) string {
	return key + "=" + formatDotEnvValue(value)
}

func unquoteDotEnvValue(raw string) string {
	val := strings.TrimSpace(raw)
	if len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'' {
		inner := val[1 : len(val)-1]
		return strings.ReplaceAll(inner, `'\''`, `'`)
	}
	if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
		if u, err := strconv.Unquote(val); err == nil {
			return u
		}
		return val[1 : len(val)-1]
	}
	return val
}

func ParseDotEnv(raw string) map[string]string {
	normalized := strings.ReplaceAll(strings.TrimPrefix(raw, "\ufeff"), "\r\n", "\n")
	out := map[string]string{}
	for _, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if !validDotEnvKey(key) {
			continue
		}
		out[key] = unquoteDotEnvValue(val)
	}
	return out
}

func MergeDotEnv(existing string, additions map[string]string) string {
	existing = strings.TrimPrefix(existing, "\ufeff")
	existing = strings.ReplaceAll(existing, "\r\n", "\n")

	pending := map[string]string{}
	for key, value := range additions {
		k := strings.TrimSpace(key)
		if !validDotEnvKey(k) {
			continue
		}
		pending[k] = value
	}

	seen := map[string]bool{}
	var lines []string
	for _, rawLine := range strings.Split(existing, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			lines = append(lines, line)
			continue
		}
		key, _, hasValue := strings.Cut(line, "=")
		if !hasValue {
			lines = append(lines, line)
			continue
		}
		key = strings.TrimSpace(key)
		if value, ok := pending[key]; ok {
			if !seen[key] {
				lines = append(lines, formatDotEnvLine(key, value))
				seen[key] = true
			}
			continue
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		lines = append(lines, line)
	}

	var remaining []string
	for key := range pending {
		if !seen[key] {
			remaining = append(remaining, key)
		}
	}
	sort.Strings(remaining)
	for _, key := range remaining {
		lines = append(lines, formatDotEnvLine(key, pending[key]))
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func RemoveDotEnvKeys(existing string, keys []string) string {
	existing = strings.TrimPrefix(existing, "\ufeff")
	existing = strings.ReplaceAll(existing, "\r\n", "\n")
	drop := make(map[string]bool, len(keys))
	for _, key := range keys {
		if k := strings.TrimSpace(key); k != "" {
			drop[k] = true
		}
	}
	var lines []string
	for _, rawLine := range strings.Split(existing, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			lines = append(lines, line)
			continue
		}
		key, _, hasValue := strings.Cut(line, "=")
		if hasValue && drop[strings.TrimSpace(key)] {
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func MergeRunnerDotPath(existing, home string, extraPaths []string) string {
	var dirs []string
	seen := map[string]struct{}{}
	add := func(raw string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return
		}
		if p == "~" && home != "" {
			p = home
		} else if strings.HasPrefix(p, "~/") && home != "" {
			p = filepath.Join(home, p[2:])
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		dirs = append(dirs, p)
	}
	for _, extra := range extraPaths {
		add(extra)
	}
	cleanExisting := strings.TrimPrefix(existing, "\ufeff")
	cleanExisting = strings.ReplaceAll(cleanExisting, "\r", "")
	for _, line := range strings.Split(cleanExisting, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		for _, entry := range filepath.SplitList(line) {
			add(entry)
		}
	}
	for _, entry := range filepath.SplitList(BuildExecPath(home, extraPaths)) {
		add(entry)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}
