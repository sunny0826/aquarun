package aquarun

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	RunnerModeHost      = "host"
	RunnerModeOffscreen = "offscreen"

	RunnerSessionAqua       = "Aqua"
	RunnerSessionBackground = "Background"

	RunnerStateRunningIdle        = "running_idle"
	RunnerStateRunningBusy        = "running_busy"
	RunnerStateStopped            = "stopped"
	RunnerStatePendingAqua        = "pending_aqua"
	RunnerStatePausedScreenLocked = "paused_screen_locked"
	RunnerStateDegraded           = "degraded"

	RunnerLabelPrefix = "local.aquarun.runner."
	RunnerEventLimit  = 200
)

var runnerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,48}$`)

func ValidateRunnerID(id string) error {
	if id == "" {
		return errors.New("runner id must not be empty")
	}
	if strings.Contains(id, "..") {
		return fmt.Errorf("invalid runner id %q: must not contain '..'", id)
	}
	if strings.ContainsAny(id, "/\\ \t\r\n") {
		return fmt.Errorf("invalid runner id %q: must not contain path separators or whitespace", id)
	}
	if !runnerIDPattern.MatchString(id) {
		return fmt.Errorf("invalid runner id %q: must match %s", id, runnerIDPattern.String())
	}
	return nil
}

func SanitizeRunnerID(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	lastDash := false
	for _, r := range lower {
		valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if valid {
			b.WriteRune(r)
			lastDash = r == '-'
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-._")
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", ".")
	}
	out = strings.Trim(out, "-._")
	for len(out) > 0 {
		c := out[0]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			break
		}
		out = out[1:]
	}
	if len(out) > 49 {
		out = strings.TrimRight(out[:49], "-._")
	}
	if out == "" {
		return "runner"
	}
	return out
}

var forbiddenRunnerDirs = map[string]struct{}{
	"/":             {},
	"/Users":        {},
	"/System":       {},
	"/Applications": {},
	"/Library":      {},
	"/tmp":          {},
	"/var":          {},
	"/private/tmp":  {},
	"/private/var":  {},
	"/private/etc":  {},
}

func ValidateRunnerDir(dir, homeDir string) error {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return errors.New("runner directory must not be empty")
	}
	if strings.ContainsRune(trimmed, 0) {
		return errors.New("runner directory must not contain NUL bytes")
	}
	if !filepath.IsAbs(trimmed) {
		return fmt.Errorf("runner directory %q must be an absolute path", dir)
	}
	for _, part := range strings.Split(trimmed, "/") {
		if part == ".." {
			return fmt.Errorf("runner directory %q must not contain '..'", dir)
		}
	}
	clean := filepath.Clean(trimmed)
	if clean == "/" {
		return fmt.Errorf("refusing to use %q as runner directory", clean)
	}
	if _, bad := forbiddenRunnerDirs[clean]; bad {
		return fmt.Errorf("refusing to use restricted directory %q as runner directory", clean)
	}
	if strings.TrimSpace(homeDir) != "" && clean == filepath.Clean(homeDir) {
		return fmt.Errorf("refusing to use home directory %q as runner directory", clean)
	}
	if filepath.Dir(clean) == "/Users" {
		return fmt.Errorf("refusing to use user home directory %q as runner directory", clean)
	}
	parts := strings.Split(strings.Trim(clean, "/"), "/")
	if len(parts) < 2 {
		return fmt.Errorf("refusing to use top-level directory %q as runner directory", clean)
	}
	return nil
}

func RunnerLabelForID(id string) string {
	return RunnerLabelPrefix + id
}

func TargetRunnersDir(home string) string {
	return filepath.Join(home, ".local", "share", "aquarun", "runners")
}

func RunnerInstallDir(home, id string) string {
	return filepath.Join(TargetRunnersDir(home), id)
}

func RunnerDescriptorsDir(home string) string {
	return filepath.Join(home, ".local", "share", "aquarun", "runners.d")
}

func RunnerDescriptorPath(home, id string) string {
	return filepath.Join(RunnerDescriptorsDir(home), id+".json")
}

func RunnerBackupPlistsDir(home string) string {
	return filepath.Join(home, ".local", "share", "aquarun", "backup-plists")
}

func RunnerPlistPath(home, id string) string {
	return filepath.Join(home, "Library", "LaunchAgents", RunnerLabelForID(id)+".plist")
}

func RunnerVersionFilePath(dir string) string {
	return filepath.Join(dir, ".aquarun-version")
}

func NormalizeRunnerVersion(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	s = strings.TrimPrefix(s, "v")
	return strings.TrimSpace(s)
}

var runnerDepsVersionRE = regexp.MustCompile(`Runner\.(?:Listener|Worker)/([0-9]+\.[0-9]+\.[0-9]+)`)

func ParseRunnerVersionFromDeps(raw []byte) string {
	var parsed struct {
		Libraries map[string]json.RawMessage `json:"libraries"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(bytes.TrimPrefix(raw, utf8BOM)), &parsed); err == nil {
		for key := range parsed.Libraries {
			if ver, ok := strings.CutPrefix(key, "Runner.Listener/"); ok {
				ver = NormalizeRunnerVersion(ver)
				if ver != "" {
					return ver
				}
			}
		}
	}
	if m := runnerDepsVersionRE.FindSubmatch(raw); len(m) == 2 {
		return string(m[1])
	}
	return ""
}

func readInstalledRunnerVersion(host RunnerHost, dir string) string {
	if raw, err := host.ReadFile(RunnerVersionFilePath(dir)); err == nil {
		if ver := NormalizeRunnerVersion(string(raw)); ver != "" {
			return ver
		}
	}
	depsPath := filepath.Join(dir, "bin", "Runner.Listener.deps.json")
	if raw, err := host.ReadFile(depsPath); err == nil {
		return ParseRunnerVersionFromDeps(raw)
	}
	return ""
}

func RunnerDownloadCacheDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "aquarun-runner-cache")
	}
	return filepath.Join(home, ".cache", "aquarun", "actions-runner")
}

func DefaultRunnerEventsPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "aquarun-runner-events.jsonl")
	}
	return filepath.Join(home, ".local", "share", "aquarun", "runner-events.jsonl")
}

func expandTargetHome(raw, home string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if trimmed == "~" && home != "" {
		return home
	}
	if strings.HasPrefix(trimmed, "~/") && home != "" {
		return filepath.Join(home, trimmed[2:])
	}
	return ExpandHome(trimmed)
}

type RunnerRecord struct {
	ID                  string            `json:"id"`
	Dir                 string            `json:"dir"`
	Mode                string            `json:"mode"`
	User                string            `json:"user"`
	SessionType         string            `json:"session_type"`
	Label               string            `json:"label"`
	Adopted             bool              `json:"adopted,omitempty"`
	LegacyPlistBackup   string            `json:"legacy_plist_backup,omitempty"`
	LegacyPlistOrigPath string            `json:"legacy_plist_orig_path,omitempty"`
	LegacyServiceBackup string            `json:"legacy_service_backup,omitempty"`
	ExtraPaths          []string          `json:"extra_paths,omitempty"`
	Env                 map[string]string `json:"env,omitempty"`
	Ephemeral           bool              `json:"ephemeral,omitempty"`
	NoIsolateDirs       bool              `json:"no_isolate_dirs,omitempty"`
	QoS                 string            `json:"qos,omitempty"`
	NoJobHooks          bool              `json:"no_job_hooks,omitempty"`
	MinFreeDiskGB       int               `json:"min_free_disk_gb,omitempty"`
	ManualStopped       bool              `json:"manual_stopped,omitempty"`
	CreatedAt           string            `json:"created_at"`
}

func (r RunnerRecord) EffectiveLabel() string {
	if label := strings.TrimSpace(r.Label); label != "" {
		return label
	}
	return RunnerLabelForID(r.ID)
}

func (r RunnerRecord) Clone() RunnerRecord {
	out := r
	out.Env = cloneStringMap(r.Env)
	if len(r.ExtraPaths) > 0 {
		out.ExtraPaths = append([]string(nil), r.ExtraPaths...)
	} else {
		out.ExtraPaths = nil
	}
	return out
}

func WriteRunnerRecord(host RunnerHost, home string, rec RunnerRecord) error {
	if err := ValidateRunnerID(rec.ID); err != nil {
		return err
	}
	if err := host.MkdirAll(RunnerDescriptorsDir(home), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return host.WriteFile(RunnerDescriptorPath(home, rec.ID), raw, 0o600)
}

func ReadRunnerRecord(host RunnerHost, home, id string) (RunnerRecord, error) {
	raw, err := host.ReadFile(RunnerDescriptorPath(home, id))
	if err != nil {
		return RunnerRecord{}, err
	}
	var rec RunnerRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return RunnerRecord{}, fmt.Errorf("parse runner descriptor %s: %w", id, err)
	}
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = id
	}
	if strings.TrimSpace(rec.Label) == "" {
		rec.Label = RunnerLabelForID(rec.ID)
	}
	if strings.TrimSpace(rec.SessionType) == "" {
		rec.SessionType = RunnerSessionAqua
	}
	return rec, nil
}

type DotRunnerConfig struct {
	AgentID    string `json:"agent_id,omitempty"`
	AgentName  string `json:"agent_name,omitempty"`
	PoolID     string `json:"pool_id,omitempty"`
	PoolName   string `json:"pool_name,omitempty"`
	ServerURL  string `json:"server_url,omitempty"`
	GitHubURL  string `json:"github_url,omitempty"`
	WorkFolder string `json:"work_folder,omitempty"`
}

var utf8BOM = []byte{0xef, 0xbb, 0xbf}

func ParseDotRunnerConfig(raw []byte) (DotRunnerConfig, error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, utf8BOM))
	if len(trimmed) == 0 {
		return DotRunnerConfig{}, errors.New("empty .runner file")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return DotRunnerConfig{}, fmt.Errorf("parse .runner: %w", err)
	}
	flex := func(key string) string {
		value, ok := fields[key]
		if !ok {
			return ""
		}
		s := strings.TrimSpace(string(value))
		if s == "" || s == "null" {
			return ""
		}
		if unquoted, err := strconv.Unquote(s); err == nil {
			return unquoted
		}
		return s
	}
	return DotRunnerConfig{
		AgentID:    flex("agentId"),
		AgentName:  flex("agentName"),
		PoolID:     flex("poolId"),
		PoolName:   flex("poolName"),
		ServerURL:  flex("serverUrl"),
		GitHubURL:  flex("gitHubUrl"),
		WorkFolder: flex("workFolder"),
	}, nil
}

type RunnerEvent struct {
	Time            string         `json:"time"`
	Actor           string         `json:"actor,omitempty"`
	Action          string         `json:"action"`
	RunnerID        string         `json:"runner_id,omitempty"`
	Mode            string         `json:"mode,omitempty"`
	User            string         `json:"user,omitempty"`
	Status          string         `json:"status,omitempty"`
	Message         string         `json:"message,omitempty"`
	DryRun          bool           `json:"dry_run,omitempty"`
	Changes         []RunnerChange `json:"changes,omitempty"`
	RollbackCommand string         `json:"rollback_command,omitempty"`
}

var (
	runnerSecretTokenRE       = regexp.MustCompile(`(?i)\b(gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,})\b`)
	runnerSecretAssignRE      = regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*(?:token|secret|password|passwd|api[_-]?key)[A-Za-z0-9_]*)=([^\s]+)`)
	runnerSecretURLUserinfoRE = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s@]+)@`)
)

func sanitizeRunnerEventText(s string) string {
	s = runnerSecretTokenRE.ReplaceAllString(s, "[REDACTED]")
	s = runnerSecretAssignRE.ReplaceAllString(s, "$1=[REDACTED]")
	s = runnerSecretURLUserinfoRE.ReplaceAllString(s, "$1[REDACTED]@")
	return s
}

func sanitizeRunnerEvent(ev RunnerEvent) RunnerEvent {
	ev.Actor = sanitizeRunnerEventText(strings.TrimSpace(ev.Actor))
	ev.Action = strings.TrimSpace(ev.Action)
	ev.RunnerID = strings.TrimSpace(ev.RunnerID)
	ev.Mode = strings.TrimSpace(ev.Mode)
	ev.User = strings.TrimSpace(ev.User)
	ev.Status = sanitizeRunnerEventText(strings.TrimSpace(ev.Status))
	ev.Message = sanitizeRunnerEventText(strings.TrimSpace(ev.Message))
	ev.RollbackCommand = sanitizeRunnerEventText(strings.TrimSpace(ev.RollbackCommand))
	if len(ev.Changes) > 0 {
		changes := make([]RunnerChange, len(ev.Changes))
		for i, c := range ev.Changes {
			changes[i] = RunnerChange{
				Kind:    strings.TrimSpace(c.Kind),
				Action:  strings.TrimSpace(c.Action),
				Target:  sanitizeRunnerEventText(strings.TrimSpace(c.Target)),
				Summary: sanitizeRunnerEventText(strings.TrimSpace(c.Summary)),
			}
		}
		ev.Changes = changes
	}
	return ev
}

var runnerEventsMu sync.Mutex

func lockRunnerEventsFile(path string) (func(), error) {
	clean := filepath.Clean(path)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	dir := filepath.Dir(clean)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func AppendRunnerEvent(path string, ev RunnerEvent) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("runner event path must not be empty")
	}
	ev = sanitizeRunnerEvent(ev)
	if strings.TrimSpace(ev.Time) == "" {
		ev.Time = time.Now().UTC().Format(time.RFC3339)
	}
	runnerEventsMu.Lock()
	defer runnerEventsMu.Unlock()
	if unlock, lockErr := lockRunnerEventsFile(path); lockErr == nil {
		defer unlock()
	}
	events, err := ReadRunnerEvents(path, 0)
	if err != nil {
		return err
	}
	events = append(events, ev)
	if len(events) > RunnerEventLimit {
		events = events[len(events)-RunnerEventLimit:]
	}
	var buf bytes.Buffer
	for _, item := range events {
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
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
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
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

func ParseRunnerEvents(raw []byte) []RunnerEvent {
	var events []RunnerEvent
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev RunnerEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		events = append(events, ev)
	}
	return events
}

func ReadRunnerEvents(path string, limit int) ([]RunnerEvent, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	events := ParseRunnerEvents(raw)
	if limit > 0 && len(events) > limit {
		events = events[len(events)-limit:]
	}
	return events, nil
}

func MergeRunnerEvents(groups [][]RunnerEvent, limit int) []RunnerEvent {
	seen := map[string]bool{}
	var merged []RunnerEvent
	for _, group := range groups {
		for _, ev := range group {
			key := ev.Time + "\x00" + ev.Actor + "\x00" + ev.Action + "\x00" + ev.RunnerID + "\x00" + ev.Status + "\x00" + ev.Message
			if seen[key] {
				continue
			}
			seen[key] = true
			merged = append(merged, ev)
		}
	}
	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].Time < merged[j].Time
	})
	if limit > 0 && len(merged) > limit {
		merged = merged[len(merged)-limit:]
	}
	return merged
}

type RunnerAction struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Summary string `json:"summary"`
	Command string `json:"command,omitempty"`
	URL     string `json:"url,omitempty"`
}

type RunnerChange struct {
	Kind    string `json:"kind"`
	Action  string `json:"action"`
	Target  string `json:"target,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type RunnerView struct {
	ID                   string   `json:"id"`
	Dir                  string   `json:"dir"`
	Mode                 string   `json:"mode"`
	User                 string   `json:"user,omitempty"`
	SessionType          string   `json:"session_type,omitempty"`
	QoS                  string   `json:"qos,omitempty"`
	Label                string   `json:"label,omitempty"`
	State                string   `json:"state"`
	PID                  int      `json:"pid,omitempty"`
	WorkerPID            int      `json:"worker_pid,omitempty"`
	Managed              bool     `json:"managed"`
	ManualStopped        bool     `json:"manual_stopped,omitempty"`
	Adopted              bool     `json:"adopted,omitempty"`
	Ephemeral            bool     `json:"ephemeral,omitempty"`
	IsolatedDirs         bool     `json:"isolated_dirs,omitempty"`
	JobHooks             bool     `json:"job_hooks,omitempty"`
	MinFreeDiskGB        int      `json:"min_free_disk_gb,omitempty"`
	KeepAwakeActive      bool     `json:"keep_awake_active,omitempty"`
	WatchdogActive       bool     `json:"watchdog_active,omitempty"`
	LastTransitionReason string   `json:"last_transition_reason,omitempty"`
	LastTransitionAt     string   `json:"last_transition_at,omitempty"`
	DirExists            bool     `json:"dir_exists"`
	PlistExists          bool     `json:"plist_exists"`
	AgentName            string   `json:"agent_name,omitempty"`
	GitHubURL            string   `json:"github_url,omitempty"`
	WorkFolder           string   `json:"work_folder,omitempty"`
	InstalledVersion     string   `json:"installed_version,omitempty"`
	RemoteStatus         string   `json:"remote_status,omitempty"`
	RemoteBusy           *bool    `json:"remote_busy,omitempty"`
	RemoteLabels         []string `json:"remote_labels,omitempty"`
	LastExitCode         int      `json:"last_exit_code,omitempty"`
	DiskBytes            int64    `json:"disk_bytes,omitempty"`
	EnvKeys              []string `json:"env_keys,omitempty"`
	ConfigDrift          []string `json:"config_drift,omitempty"`
	Warnings             []string `json:"warnings,omitempty"`

	agentID string
}

type RunnerReceipt struct {
	OK                   bool               `json:"ok"`
	Action               string             `json:"action"`
	DryRun               bool               `json:"dry_run,omitempty"`
	Mode                 string             `json:"mode,omitempty"`
	User                 string             `json:"user,omitempty"`
	UID                  int                `json:"uid,omitempty"`
	HomeDir              string             `json:"home_dir,omitempty"`
	Actor                string             `json:"actor,omitempty"`
	RunnerID             string             `json:"runner_id,omitempty"`
	Status               string             `json:"status,omitempty"`
	Code                 string             `json:"code,omitempty"`
	ExitCode             int                `json:"exit_code"`
	Summary              string             `json:"summary,omitempty"`
	Error                string             `json:"error,omitempty"`
	Warnings             []string           `json:"warnings,omitempty"`
	AquaReady            bool               `json:"aqua_ready,omitempty"`
	AquaDetail           string             `json:"aqua_detail,omitempty"`
	Target               *GitHubTarget      `json:"target,omitempty"`
	Auth                 *AuthReadiness     `json:"auth,omitempty"`
	Changes              []RunnerChange     `json:"changes,omitempty"`
	PlannedChanges       []RunnerChange     `json:"planned_changes,omitempty"`
	NextActions          []RunnerAction     `json:"next_actions,omitempty"`
	RollbackCommand      string             `json:"rollback_command,omitempty"`
	InstalledVersion     string             `json:"installed_version,omitempty"`
	TargetVersion        string             `json:"target_version,omitempty"`
	UpdateAvailable      *bool              `json:"update_available,omitempty"`
	ReleasedBytes        int64              `json:"released_bytes,omitempty"`
	Runner               *RunnerView        `json:"runner,omitempty"`
	Runners              []RunnerView       `json:"runners,omitempty"`
	Discovered           []DiscoveredRunner `json:"discovered,omitempty"`
	Events               []RunnerEvent      `json:"events,omitempty"`
	LogPath              string             `json:"log_path,omitempty"`
	LogLines             []string           `json:"log_lines,omitempty"`
	TokenSource          string             `json:"token_source,omitempty"`
	WorkerPID            int                `json:"worker_pid,omitempty"`
	KeepAwakeActive      *bool              `json:"keep_awake_active,omitempty"`
	LastTransitionReason string             `json:"last_transition_reason,omitempty"`
	Watchdog             *WatchdogStatus    `json:"watchdog,omitempty"`
}

func sortRunnerViews(views []RunnerView) {
	sort.Slice(views, func(i, j int) bool {
		if views[i].ID != views[j].ID {
			return views[i].ID < views[j].ID
		}
		if views[i].Mode != views[j].Mode {
			return views[i].Mode < views[j].Mode
		}
		return views[i].User < views[j].User
	})
}
