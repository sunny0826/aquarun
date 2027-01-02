package aquarun

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

var ErrRunnerBusy = errors.New("runner is busy running a job")

type RunnerManager struct {
	ConfigPath string
	Config     Config
	EnvUser    string
	FlagUser   string
	SSHKey     string
	FlagMode   string
	Actor      string

	GitHub            *GitHubClient
	EventsPath        string
	CacheDir          string
	WatchdogHost      RunnerHost
	WatchdogStatePath string
	AquarunBin        string

	HostFactory        func(mode string) (RunnerHost, error)
	HostFactoryForUser func(mode, user string) (RunnerHost, error)
	Now                func() time.Time
	Sleep              func(time.Duration)
	Stdout             io.Writer
	GOARCH             string
	GOOS               string
	PMSetFn            func() (string, error)
	DiskFreeFn         func(path string) (uint64, error)
	CwdFn              func() (string, error)
	GitRemoteURLFn     func(dir, remote string) (string, error)
	EnsureAquaFn       func(mode, user string) error
}

func NewRunnerManager(cfgPath string, cfg Config, envUser, flagUser, sshKey, flagMode, actor string) *RunnerManager {
	return &RunnerManager{
		ConfigPath: cfgPath,
		Config:     cfg,
		EnvUser:    envUser,
		FlagUser:   flagUser,
		SSHKey:     sshKey,
		FlagMode:   flagMode,
		Actor:      actor,
	}
}

type PlanOptions struct {
	URL           string
	ID            string
	Name          string
	Labels        []string
	RunnerGroup   string
	WorkFolder    string
	Dir           string
	SessionType   string
	QoS           string
	Ephemeral     bool
	NoJobHooks    bool
	MinFreeDiskGB int
	KeepAwake     *bool
	AquaWatchdog  *bool
	NotifyCmd     string
}

type AddOptions struct {
	ID            string
	URL           string
	Name          string
	Labels        []string
	RunnerGroup   string
	WorkFolder    string
	Dir           string
	SessionType   string
	QoS           string
	Ephemeral     bool
	NoIsolateDirs bool
	NoJobHooks    bool
	MinFreeDiskGB int
	KeepAwake     *bool
	AquaWatchdog  *bool
	NotifyCmd     string
	Replace       bool
	DisableUpdate bool
	ExtraPaths    []string
	Env           map[string]string
	UnsetEnv      []string
	TokenOptions  TokenOptions
	DryRun        bool
	Version       string
}

type RemoveOptions struct {
	Force        bool
	KeepDir      bool
	WaitSec      int
	DryRun       bool
	TokenOptions TokenOptions
}

func (m *RunnerManager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *RunnerManager) sleep(d time.Duration) {
	if m.Sleep != nil {
		m.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (m *RunnerManager) stdout() io.Writer {
	if m.Stdout != nil {
		return m.Stdout
	}
	return os.Stdout
}

func (m *RunnerManager) githubClient() *GitHubClient {
	if m.GitHub != nil {
		return m.GitHub
	}
	return &GitHubClient{}
}

func (m *RunnerManager) eventsPath() string {
	if strings.TrimSpace(m.EventsPath) != "" {
		return m.EventsPath
	}
	return DefaultRunnerEventsPath()
}

func (m *RunnerManager) cacheDir() string {
	if strings.TrimSpace(m.CacheDir) != "" {
		return m.CacheDir
	}
	return RunnerDownloadCacheDir()
}

func (m *RunnerManager) actor() string {
	if a := strings.TrimSpace(m.Actor); a != "" {
		return a
	}
	return CurrentUsername()
}

func (m *RunnerManager) offscreenUser() string {
	if u := strings.TrimSpace(m.FlagUser); u != "" {
		return u
	}
	if u := strings.TrimSpace(m.EnvUser); u != "" {
		return u
	}
	return m.Config.User
}

func (m *RunnerManager) sshKey() string {
	if k := strings.TrimSpace(m.SSHKey); k != "" {
		return k
	}
	return ExpandHome(m.Config.SSHKey)
}

func (m *RunnerManager) goarch() string {
	if a := strings.TrimSpace(m.GOARCH); a != "" {
		return a
	}
	return runtime.GOARCH
}

func (m *RunnerManager) goos() string {
	if osName := strings.TrimSpace(m.GOOS); osName != "" {
		return osName
	}
	return runtime.GOOS
}

func (m *RunnerManager) hostForMode(mode string) (RunnerHost, error) {
	user := ""
	if mode == RunnerModeOffscreen {
		user = m.offscreenUser()
	}
	return m.hostForTarget(mode, user)
}

func (m *RunnerManager) resolveMode() (string, error) {
	return ResolveDefaultRunnerMode(m.ConfigPath, m.EnvUser, m.FlagUser, m.FlagMode)
}

func (m *RunnerManager) selectedHost() (string, RunnerHost, error) {
	mode, err := m.resolveMode()
	if err != nil {
		return "", nil, err
	}
	host, err := m.hostForMode(mode)
	if err != nil {
		return mode, nil, err
	}
	return mode, host, nil
}

type runnerHostEntry struct {
	mode string
	user string
	host RunnerHost
}

func (m *RunnerManager) collectHosts() ([]runnerHostEntry, []string, error) {
	primary, err := m.resolveMode()
	if err != nil {
		return nil, nil, err
	}
	type hostTarget struct{ mode, user string }
	var targets []hostTarget
	add := func(mode, user string) {
		user = strings.TrimSpace(user)
		for _, t := range targets {
			if t.mode == mode && t.user == user {
				return
			}
		}
		targets = append(targets, hostTarget{mode: mode, user: user})
	}
	flagMode := strings.TrimSpace(m.FlagMode)
	flagUser := strings.TrimSpace(m.FlagUser)
	envUser := strings.TrimSpace(m.EnvUser)
	offscreenUsers := func() []string {
		if flagUser != "" {
			return []string{flagUser}
		}
		var out []string
		if envUser != "" {
			out = append(out, envUser)
		}
		for _, u := range m.Config.AllOffscreenUsers() {
			if u.User != "" && u.User != envUser {
				out = append(out, u.User)
			}
		}
		if len(out) == 0 {
			if u := strings.TrimSpace(m.offscreenUser()); u != "" {
				out = []string{u}
			}
		}
		return out
	}
	switch {
	case flagMode == RunnerModeHost:
		add(RunnerModeHost, "")
	case flagMode != "":
		for _, u := range offscreenUsers() {
			add(RunnerModeOffscreen, u)
		}
	case primary == RunnerModeHost:
		add(RunnerModeHost, "")
		if HasExplicitConfig(m.ConfigPath, m.EnvUser, m.FlagUser) {
			for _, u := range offscreenUsers() {
				add(RunnerModeOffscreen, u)
			}
		}
	default:
		for _, u := range offscreenUsers() {
			add(RunnerModeOffscreen, u)
		}
		add(RunnerModeHost, "")
	}
	entries := make([]runnerHostEntry, 0, len(targets))
	var warnings []string
	for _, t := range targets {
		host, err := m.hostForTarget(t.mode, t.user)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s mode unavailable: %s", t.mode, firstLine(err.Error())))
			continue
		}
		entries = append(entries, runnerHostEntry{mode: t.mode, user: t.user, host: host})
	}
	if len(entries) == 0 {
		return nil, warnings, fmt.Errorf("no reachable runner host: %s", strings.Join(warnings, "; "))
	}
	return entries, warnings, nil
}

func (m *RunnerManager) appendEvent(rec *RunnerReceipt, ev RunnerEvent) {
	if rec == nil || rec.DryRun {
		return
	}
	if strings.TrimSpace(ev.Time) == "" {
		ev.Time = m.now().UTC().Format(time.RFC3339)
	}
	if strings.TrimSpace(ev.Actor) == "" {
		ev.Actor = m.actor()
	}
	if strings.TrimSpace(ev.Action) == "" {
		ev.Action = rec.Action
	}
	if len(ev.Changes) == 0 && len(rec.Changes) > 0 {
		ev.Changes = append([]RunnerChange(nil), rec.Changes...)
	}
	if strings.TrimSpace(ev.RollbackCommand) == "" {
		ev.RollbackCommand = rec.RollbackCommand
	}
	if err := AppendRunnerEvent(m.eventsPath(), ev); err != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("append runner audit event: %s", firstLine(err.Error())))
	}
}

func failRunnerReceipt(rec RunnerReceipt, err error, exitCode int) (RunnerReceipt, error) {
	rec.OK = false
	if err != nil {
		rec.Error = err.Error()
	}
	if exitCode == 0 {
		exitCode = 1
	}
	rec.ExitCode = exitCode
	return rec, err
}

func (m *RunnerManager) failWithEvent(rec RunnerReceipt, err error, exitCode int) (RunnerReceipt, error) {
	rec.OK = false
	if err != nil {
		rec.Error = err.Error()
	}
	if exitCode == 0 {
		exitCode = 1
	}
	rec.ExitCode = exitCode
	if err != nil {
		m.appendEvent(&rec, RunnerEvent{
			Action:   rec.Action,
			RunnerID: rec.RunnerID,
			Mode:     rec.Mode,
			User:     rec.User,
			Status:   "failed",
			Message:  err.Error(),
		})
	}
	return rec, err
}

func normalizeRunnerSessionType(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return RunnerSessionAqua, nil
	}
	switch strings.ToLower(trimmed) {
	case "aqua":
		return RunnerSessionAqua, nil
	case "background":
		return RunnerSessionBackground, nil
	default:
		return "", fmt.Errorf("invalid --session-type %q (expected %q or %q)", raw, RunnerSessionAqua, RunnerSessionBackground)
	}
}

func cleanRunnerLabels(raw []string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			label := strings.TrimSpace(part)
			if label == "" {
				continue
			}
			if _, ok := seen[label]; ok {
				continue
			}
			seen[label] = struct{}{}
			out = append(out, label)
		}
	}
	return out
}

func buildRunnerAddCommand(target GitHubTarget, id, name string, labels []string, sessionType, qos string, opts PlanOptions) string {
	parts := []string{
		"aquarun", "runner", "add",
		"--url", FormatShellArg(target.URL),
		"--id", FormatShellArg(id),
		"--name", FormatShellArg(name),
	}
	if len(labels) > 0 {
		parts = append(parts, "--labels", FormatShellArg(strings.Join(labels, ",")))
	}
	if sessionType == RunnerSessionBackground {
		parts = append(parts, "--session-type", RunnerSessionBackground)
	}
	if normQoS := normalizeRunnerQoSValue(qos); normQoS != RunnerQoSDefault {
		parts = append(parts, "--qos", normQoS)
	}
	if opts.Ephemeral {
		parts = append(parts, "--ephemeral")
	}
	if opts.NoJobHooks {
		parts = append(parts, "--no-job-hooks")
	}
	if opts.MinFreeDiskGB > 0 {
		parts = append(parts, "--min-free-disk-gb", fmt.Sprintf("%d", opts.MinFreeDiskGB))
	}
	if opts.KeepAwake != nil {
		if *opts.KeepAwake {
			parts = append(parts, "--keep-awake")
		} else {
			parts = append(parts, "--no-keep-awake")
		}
	}
	if opts.AquaWatchdog != nil {
		if *opts.AquaWatchdog {
			parts = append(parts, "--aqua-watchdog")
		} else {
			parts = append(parts, "--no-aqua-watchdog")
		}
	}
	if cmd := strings.TrimSpace(opts.NotifyCmd); cmd != "" {
		parts = append(parts, "--notify-cmd", FormatShellArg(cmd))
	}
	return strings.Join(parts, " ")
}

func BuildRunnerRemoveCommand(id string) string {
	return "aquarun runner remove --id " + FormatShellArg(id) + " --force"
}

func (m *RunnerManager) aquaNextAction(mode, user, id string) RunnerAction {
	trimmedID := strings.TrimSpace(id)
	if mode == RunnerModeOffscreen {
		cmd := BuildConnectCommand(user, m.ConfigPath)
		summary := fmt.Sprintf("Connect the offscreen Aqua desktop for %q (run 'aquarun connect')", user)
		if trimmedID != "" {
			summary = fmt.Sprintf("Connect the offscreen Aqua desktop for %q (run 'aquarun connect'), then start runner %q", user, trimmedID)
		}
		return RunnerAction{
			ID:      "connect_aqua",
			Kind:    "user_gui",
			Summary: summary,
			Command: cmd,
		}
	}
	summary := fmt.Sprintf("Log into the macOS GUI session for %q so LaunchAgents can run", user)
	if trimmedID != "" {
		summary = fmt.Sprintf("Log into the macOS GUI session for %q so LaunchAgents can run, then run 'aquarun runner start --id %s'", user, FormatShellArg(trimmedID))
	}
	return RunnerAction{
		ID:      "login_gui",
		Kind:    "user_gui",
		Summary: summary,
	}
}

func (m *RunnerManager) authNextAction(target GitHubTarget) RunnerAction {
	return RunnerAction{
		ID:      "github_auth",
		Kind:    "user_auth",
		Summary: fmt.Sprintf("Authenticate GitHub CLI for %s or export GITHUB_TOKEN/GH_TOKEN (or supply a runner token via --token-stdin / AQUARUN_RUNNER_TOKEN)", target.Host),
		Command: "gh auth login --hostname " + FormatShellArg(target.Host),
		URL:     target.NewRunnerWebURL(),
	}
}

func (m *RunnerManager) pendingAquaActions(mode, user, id string) []RunnerAction {
	return []RunnerAction{
		m.aquaNextAction(mode, user, id),
		{
			ID:      "start_runner",
			Kind:    "agent_auto",
			Summary: fmt.Sprintf("Start runner %q after the Aqua session is ready", id),
			Command: "aquarun runner start --id " + FormatShellArg(id),
		},
	}
}

func buildPlannedAddChanges(id, dir, home, sessionType, qos, targetURL string, bootstrap bool, hostUID int, jobHooks bool) []RunnerChange {
	label := RunnerLabelForID(id)
	changes := []RunnerChange{
		{Kind: "dir", Action: "create", Target: dir, Summary: "Create runner directory (0700)"},
		{Kind: "runner_package", Action: "install", Target: dir, Summary: "Download, SHA-256 verify, and extract actions/runner"},
		{Kind: "file", Action: "write", Target: RunnerVersionFilePath(dir), Summary: "Write .aquarun-version"},
		{Kind: "github_registration", Action: "register", Target: targetURL, Summary: fmt.Sprintf("Register runner %q with %s", id, targetURL)},
		{Kind: "file", Action: "write", Target: filepath.Join(dir, ".path"), Summary: "Write .path"},
	}
	if jobHooks {
		changes = append(changes, RunnerChange{Kind: "hook", Action: "write", Target: RunnerHooksDir(dir), Summary: "Write Pre/Post-Job hygiene hook scripts (0755)"})
	}
	changes = append(changes,
		RunnerChange{Kind: "file", Action: "write", Target: filepath.Join(dir, ".env"), Summary: "Write .env (0600)"},
		RunnerChange{Kind: "plist", Action: "write", Target: RunnerPlistPath(home, id), Summary: fmt.Sprintf("Write LaunchAgent plist (%s, %s)", sessionType, runnerPlistQoSSummary(qos))},
		RunnerChange{Kind: "descriptor", Action: "write", Target: RunnerDescriptorPath(home, id), Summary: "Write thin runner descriptor (0600)"},
	)
	if bootstrap {
		changes = append(changes, RunnerChange{
			Kind:    "launchd",
			Action:  "start",
			Target:  label,
			Summary: fmt.Sprintf("Bootstrap LaunchAgent gui/%d/%s", hostUID, label),
		})
	} else {
		changes = append(changes, RunnerChange{
			Kind:    "launchd",
			Action:  "defer",
			Target:  label,
			Summary: "Defer LaunchAgent bootstrap until Aqua session is ready (pending_aqua)",
		})
	}
	return changes
}

func (m *RunnerManager) inspectRunner(entry runnerHostEntry, record RunnerRecord, home string, aquaReady bool, withSize bool) RunnerView {
	label := strings.TrimSpace(record.Label)
	if label == "" {
		label = RunnerLabelForID(record.ID)
	}
	sessionType := normalizeRunnerSessionTypeValue(record.SessionType)
	qos := normalizeRunnerQoSValue(record.QoS)
	view := RunnerView{
		ID:            record.ID,
		Dir:           record.Dir,
		Mode:          entry.mode,
		User:          entry.host.User(),
		SessionType:   sessionType,
		QoS:           qos,
		Label:         label,
		Managed:       true,
		ManualStopped: record.ManualStopped,
		Adopted:       record.Adopted,
		Ephemeral:     record.Ephemeral,
		IsolatedDirs:  !record.NoIsolateDirs,
	}
	ws := m.InspectWatchdogStatus()
	pausedLocked := false
	if ws != nil {
		view.WatchdogActive = ws.Running && ws.AquaWatchdogEnabled
		view.KeepAwakeActive = ws.KeepAwakeActive
		if rs, found := lookupWatchdogRunnerState(ws, entry.mode, entry.host.User(), record.ID); found {
			view.LastTransitionReason = rs.LastTransitionReason
			view.LastTransitionAt = rs.LastTransitionAt
			pausedLocked = rs.PausedScreenLocked
		}
	}
	dirExists, isDir, dirErr := entry.host.PathExists(record.Dir)
	if dirErr != nil {
		view.Warnings = append(view.Warnings, fmt.Sprintf("stat runner dir: %s", firstLine(dirErr.Error())))
	}
	view.DirExists = dirExists && isDir
	if !record.NoJobHooks && view.DirExists {
		startOK, _, _ := entry.host.PathExists(RunnerStartHookScriptPath(record.Dir))
		completeOK, _, _ := entry.host.PathExists(RunnerCompleteHookScriptPath(record.Dir))
		if startOK && completeOK {
			view.JobHooks = true
			view.MinFreeDiskGB = NormalizeHookMinFreeDiskGB(record.MinFreeDiskGB)
		}
	}
	plistPath := RunnerPlistPath(home, record.ID)
	plistExists, _, plistErr := entry.host.PathExists(plistPath)
	if plistErr != nil {
		view.Warnings = append(view.Warnings, fmt.Sprintf("stat plist: %s", firstLine(plistErr.Error())))
	}
	view.PlistExists = plistExists

	if view.DirExists {
		runnerFile := filepath.Join(record.Dir, ".runner")
		if exists, isDir, err := entry.host.PathExists(runnerFile); err == nil && exists && !isDir {
			raw, readErr := entry.host.ReadFile(runnerFile)
			if readErr != nil {
				view.Warnings = append(view.Warnings, fmt.Sprintf("read .runner: %s", firstLine(readErr.Error())))
			} else if dot, parseErr := ParseDotRunnerConfig(raw); parseErr != nil {
				view.Warnings = append(view.Warnings, fmt.Sprintf("parse .runner: %v", parseErr))
			} else {
				view.AgentName = dot.AgentName
				view.agentID = dot.AgentID
				view.GitHubURL = dot.GitHubURL
				view.WorkFolder = dot.WorkFolder
			}
		}
		view.InstalledVersion = readInstalledRunnerVersion(entry.host, record.Dir)
	}

	launchStatus, printErr := entry.host.LaunchctlPrint(label)
	if printErr != nil {
		view.Warnings = append(view.Warnings, fmt.Sprintf("launchctl print: %s", firstLine(printErr.Error())))
	}
	view.PID = launchStatus.PID
	if launchStatus.HasLastExit {
		view.LastExitCode = launchStatus.LastExitCode
	}
	busy := false
	if launchStatus.Running() && view.DirExists {
		if workerPID, isBusy := entry.host.DetectBusyWorker(record.Dir); isBusy {
			view.WorkerPID = workerPID
			busy = true
		}
	}
	if withSize && view.DirExists {
		view.DiskBytes = entry.host.DirSizeBytes(filepath.Join(record.Dir, "_work"))
	}
	view.EnvKeys = sortedEnvKeys(record.Env)
	hookFatal := false
	if view.DirExists && !record.NoJobHooks {
		for _, item := range InspectRunnerHookIssues(entry.host, home, record) {
			if item.Fatal {
				hookFatal = true
				break
			}
		}
	}
	if view.DirExists && view.PlistExists {
		if drift := InspectRunnerConfigDrift(entry.host, home, record); len(drift) > 0 {
			view.ConfigDrift = drift
			for _, item := range drift {
				view.Warnings = append(view.Warnings, "config drift: "+item)
			}
		}
	}

	switch {
	case !view.DirExists:
		view.State = RunnerStateDegraded
	case hookFatal && !busy:
		view.State = RunnerStateDegraded
	case launchStatus.Running():
		if busy {
			view.State = RunnerStateRunningBusy
		} else {
			view.State = RunnerStateRunningIdle
		}
	case !view.PlistExists:
		view.State = RunnerStateDegraded
	case printErr != nil:
		view.State = RunnerStateDegraded
	case launchStatus.Loaded && launchStatus.HasLastExit && launchStatus.LastExitCode != 0:
		view.State = RunnerStateDegraded
	case sessionType == RunnerSessionAqua && !aquaReady && record.ManualStopped:
		view.State = RunnerStateStopped
	case sessionType == RunnerSessionAqua && !aquaReady && pausedLocked:
		view.State = RunnerStatePausedScreenLocked
	case sessionType == RunnerSessionAqua && !aquaReady:
		view.State = RunnerStatePendingAqua
	default:
		view.State = RunnerStateStopped
	}
	return view
}

func (m *RunnerManager) scanRunners(withSize bool) ([]RunnerView, []string, error) {
	entries, warnings, err := m.collectHosts()
	if err != nil {
		return nil, warnings, err
	}
	var views []RunnerView
	for _, entry := range entries {
		home, err := entry.host.HomeDir()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: home directory: %s", entry.mode, firstLine(err.Error())))
			continue
		}
		aquaReady, _ := entry.host.AquaSessionReady()
		pattern := filepath.Join(RunnerDescriptorsDir(home), "*.json")
		paths, err := entry.host.Glob(pattern)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: list runners: %s", entry.mode, firstLine(err.Error())))
			continue
		}
		for _, path := range paths {
			id := strings.TrimSuffix(filepath.Base(path), ".json")
			if err := ValidateRunnerID(id); err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: ignoring descriptor %s: %v", entry.mode, path, err))
				continue
			}
			record, err := ReadRunnerRecord(entry.host, home, id)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: read descriptor %s: %s", entry.mode, path, firstLine(err.Error())))
				continue
			}
			record.Mode = entry.mode
			if strings.TrimSpace(record.User) == "" {
				record.User = entry.host.User()
			}
			views = append(views, m.inspectRunner(entry, record, home, aquaReady, withSize))
		}
	}
	sortRunnerViews(views)
	return views, warnings, nil
}

type locatedRunner struct {
	entry      runnerHostEntry
	record     RunnerRecord
	home       string
	aquaReady  bool
	aquaDetail string
}

func (m *RunnerManager) locateRunner(id string) (locatedRunner, []string, error) {
	return m.locateRunnerOn(id, "", "")
}

func (m *RunnerManager) locateRunnerOn(id, mode, user string) (locatedRunner, []string, error) {
	if err := ValidateRunnerID(id); err != nil {
		return locatedRunner{}, nil, err
	}
	entries, warnings, err := m.collectHosts()
	if err != nil {
		return locatedRunner{}, warnings, err
	}
	mode = strings.TrimSpace(mode)
	user = strings.TrimSpace(user)
	for _, entry := range entries {
		if mode != "" && entry.mode != mode {
			continue
		}
		if user != "" && strings.TrimSpace(entry.host.User()) != user {
			continue
		}
		home, err := entry.host.HomeDir()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: home directory: %s", entry.mode, firstLine(err.Error())))
			continue
		}
		descriptor := RunnerDescriptorPath(home, id)
		exists, isDir, err := entry.host.PathExists(descriptor)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: stat descriptor: %s", entry.mode, firstLine(err.Error())))
			continue
		}
		if !exists || isDir {
			continue
		}
		record, err := ReadRunnerRecord(entry.host, home, id)
		if err != nil {
			return locatedRunner{}, warnings, err
		}
		record.ID = id
		record.Mode = entry.mode
		if strings.TrimSpace(record.User) == "" {
			record.User = entry.host.User()
		}
		aquaReady, aquaDetail := entry.host.AquaSessionReady()
		return locatedRunner{
			entry:      entry,
			record:     record,
			home:       home,
			aquaReady:  aquaReady,
			aquaDetail: aquaDetail,
		}, warnings, nil
	}
	return locatedRunner{}, warnings, fmt.Errorf("runner %q not found", id)
}

func (m *RunnerManager) Plan(opts PlanOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "plan", Actor: m.actor()}
	mode, host, err := m.selectedHost()
	if err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	rec.Mode = mode
	rec.User = host.User()
	rec.UID = host.UID()
	home, err := host.HomeDir()
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	rec.HomeDir = home
	aquaReady, aquaDetail := host.AquaSessionReady()
	rec.AquaReady = aquaReady
	rec.AquaDetail = aquaDetail
	ws := m.InspectWatchdogStatus()
	rec.Watchdog = ws
	kaActive := ws != nil && ws.KeepAwakeActive
	rec.KeepAwakeActive = &kaActive
	if ws != nil {
		rec.LastTransitionReason = ws.LastTransitionReason
	}
	qos, qosErr := NormalizeRunnerQoS(opts.QoS)
	if qosErr != nil {
		return failRunnerReceipt(rec, qosErr, 2)
	}
	if opts.MinFreeDiskGB < 0 {
		return failRunnerReceipt(rec, fmt.Errorf("invalid --min-free-disk-gb %d (expected >= 0)", opts.MinFreeDiskGB), 2)
	}

	views, warnings, scanErr := m.scanRunners(false)
	rec.Runners = views
	rec.Warnings = append(rec.Warnings, warnings...)
	if scanErr != nil {
		rec.Warnings = append(rec.Warnings, scanErr.Error())
	}
	discovered, discoverWarnings, discoverErr := m.DiscoverLegacyRunners()
	rec.Warnings = append(rec.Warnings, discoverWarnings...)
	if discoverErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("discover legacy runners: %s", firstLine(discoverErr.Error())))
	} else {
		for _, item := range discovered {
			if item.AlreadyManaged {
				continue
			}
			rec.Discovered = append(rec.Discovered, item)
			actionID := "adopt_" + item.SuggestedID
			if strings.TrimSpace(item.SuggestedID) == "" {
				actionID = fmt.Sprintf("adopt_discovered_%d", len(rec.Discovered))
			}
			rec.NextActions = append(rec.NextActions, RunnerAction{
				ID:      actionID,
				Kind:    "confirm_user",
				Summary: fmt.Sprintf("Discovered existing unmanaged runner at %s (agent %s); confirm whether to adopt it in place as %q instead of creating a new registration", item.Dir, runnerDash(item.AgentName), item.SuggestedID),
				Command: item.SuggestedAdoptCommand,
			})
		}
	}

	if strings.TrimSpace(opts.URL) == "" {
		if opts.KeepAwake != nil || opts.AquaWatchdog != nil || strings.TrimSpace(opts.NotifyCmd) != "" {
			if wdDry, wdErr := m.WatchdogStart(WatchdogOptions{
				KeepAwake:    opts.KeepAwake,
				AquaWatchdog: opts.AquaWatchdog,
				NotifyCmd:    opts.NotifyCmd,
				DryRun:       true,
			}); wdErr == nil {
				rec.PlannedChanges = append(rec.PlannedChanges, wdDry.PlannedChanges...)
			}
		}
		if !aquaReady {
			rec.NextActions = append(rec.NextActions, m.aquaNextAction(mode, host.User(), opts.ID))
		}
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = fmt.Sprintf("Planned environment inspection for %s@%s (Aqua ready: %t)", host.User(), mode, aquaReady)
		return rec, nil
	}

	target, err := ParseGitHubRunnerURL(opts.URL)
	if err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	rec.Target = &target
	auth := m.githubClient().ProbeAuthReadiness(target)
	rec.Auth = &auth

	id := strings.TrimSpace(opts.ID)
	if id == "" {
		id = target.DefaultID
	}
	if err := ValidateRunnerID(id); err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	rec.RunnerID = id
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		dir = RunnerInstallDir(home, id)
	} else {
		dir = expandTargetHome(dir, home)
	}
	if err := ValidateRunnerDir(dir, home); err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	sessionType, err := normalizeRunnerSessionType(opts.SessionType)
	if err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = id
	}
	labels := cleanRunnerLabels(opts.Labels)

	for _, check := range []struct {
		path string
		desc string
	}{
		{RunnerDescriptorPath(home, id), "runner id " + id + " is already registered"},
		{dir, "install directory already exists: " + dir},
		{RunnerPlistPath(home, id), "launch agent plist already exists: " + RunnerPlistPath(home, id)},
	} {
		exists, _, err := host.PathExists(check.path)
		if err != nil {
			return failRunnerReceipt(rec, fmt.Errorf("check %s: %w", check.path, err), 1)
		}
		if exists {
			return failRunnerReceipt(rec, errors.New(check.desc), 1)
		}
	}

	bootstrap := sessionType == RunnerSessionBackground || aquaReady
	rec.PlannedChanges = buildPlannedAddChanges(id, dir, home, sessionType, qos, target.URL, bootstrap, host.UID(), !opts.NoJobHooks)
	if opts.KeepAwake != nil || opts.AquaWatchdog != nil || strings.TrimSpace(opts.NotifyCmd) != "" {
		if wdDry, wdErr := m.WatchdogStart(WatchdogOptions{
			KeepAwake:    opts.KeepAwake,
			AquaWatchdog: opts.AquaWatchdog,
			NotifyCmd:    opts.NotifyCmd,
			DryRun:       true,
		}); wdErr == nil {
			rec.PlannedChanges = append(rec.PlannedChanges, wdDry.PlannedChanges...)
		}
	}

	if sessionType == RunnerSessionAqua && !aquaReady {
		rec.NextActions = append(rec.NextActions, m.aquaNextAction(mode, host.User(), id))
	}
	if !auth.Ready {
		rec.NextActions = append(rec.NextActions, m.authNextAction(target))
	}
	rec.NextActions = append(rec.NextActions, RunnerAction{
		ID:      "runner_add",
		Kind:    "agent_auto",
		Summary: fmt.Sprintf("Add and register runner %q with %s", id, target.URL),
		Command: buildRunnerAddCommand(target, id, name, labels, sessionType, qos, opts),
		URL:     target.NewRunnerWebURL(),
	})
	rec.OK = true
	rec.ExitCode = 0
	rec.Summary = fmt.Sprintf("Planned runner %q for %s in %s mode", id, target.URL, mode)
	return rec, nil
}

func buildRunnerConfigCommand(dir string, target GitHubTarget, name string, labels []string, runnerGroup, workFolder string, ephemeral, replace, disableUpdate bool) string {
	args := []string{"--unattended", "--url", target.URL, "--name", name}
	if len(labels) > 0 {
		args = append(args, "--labels", strings.Join(labels, ","))
	}
	if strings.TrimSpace(runnerGroup) != "" {
		args = append(args, "--runnergroup", strings.TrimSpace(runnerGroup))
	}
	if strings.TrimSpace(workFolder) != "" {
		args = append(args, "--work", strings.TrimSpace(workFolder))
	}
	if ephemeral {
		args = append(args, "--ephemeral")
	}
	if replace {
		args = append(args, "--replace")
	}
	if disableUpdate {
		args = append(args, "--disableupdate")
	}
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = FormatShellArg(arg)
	}
	return fmt.Sprintf("cd %s && IFS= read -r ACTIONS_RUNNER_INPUT_TOKEN && export ACTIONS_RUNNER_INPUT_TOKEN && ./config.sh %s", ShellQuote(dir), strings.Join(quoted, " "))
}

func (m *RunnerManager) Add(opts AddOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "add", DryRun: opts.DryRun, Actor: m.actor()}
	mode, host, err := m.selectedHost()
	if err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	rec.Mode = mode
	rec.User = host.User()
	rec.UID = host.UID()
	home, err := host.HomeDir()
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	rec.HomeDir = home

	target, err := ParseGitHubRunnerURL(opts.URL)
	if err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	rec.Target = &target
	id := strings.TrimSpace(opts.ID)
	if id == "" {
		id = target.DefaultID
	}
	if err := ValidateRunnerID(id); err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	rec.RunnerID = id
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		dir = RunnerInstallDir(home, id)
	} else {
		dir = expandTargetHome(dir, home)
	}
	if err := ValidateRunnerDir(dir, home); err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	sessionType, err := normalizeRunnerSessionType(opts.SessionType)
	if err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	qos, err := NormalizeRunnerQoS(opts.QoS)
	if err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	if opts.MinFreeDiskGB < 0 {
		return failRunnerReceipt(rec, fmt.Errorf("invalid --min-free-disk-gb %d (expected >= 0)", opts.MinFreeDiskGB), 2)
	}
	if err := validateRunnerEnvMutation(opts.Env, opts.UnsetEnv); err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	minFreeGB := NormalizeHookMinFreeDiskGB(opts.MinFreeDiskGB)
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = id
	}
	labels := cleanRunnerLabels(opts.Labels)
	workFolder := strings.TrimSpace(opts.WorkFolder)
	if workFolder == "" {
		workFolder = "_work"
	}
	label := RunnerLabelForID(id)
	plistPath := RunnerPlistPath(home, id)
	descriptorPath := RunnerDescriptorPath(home, id)

	for _, check := range []struct {
		path string
		desc string
	}{
		{descriptorPath, "runner id " + id + " already exists"},
		{dir, "install directory already exists: " + dir},
		{plistPath, "launch agent plist already exists: " + plistPath},
	} {
		exists, _, err := host.PathExists(check.path)
		if err != nil {
			return failRunnerReceipt(rec, fmt.Errorf("check %s: %w", check.path, err), 1)
		}
		if exists {
			return failRunnerReceipt(rec, errors.New(check.desc), 1)
		}
	}

	aquaReady, aquaDetail := host.AquaSessionReady()
	rec.AquaReady = aquaReady
	rec.AquaDetail = aquaDetail
	ws := m.InspectWatchdogStatus()
	rec.Watchdog = ws
	kaActive := ws != nil && ws.KeepAwakeActive
	rec.KeepAwakeActive = &kaActive
	if ws != nil {
		rec.LastTransitionReason = ws.LastTransitionReason
	}
	bootstrapPlanned := sessionType == RunnerSessionBackground || aquaReady

	ghClient := m.githubClient()
	asset, err := ghClient.ResolveRunnerRelease(opts.Version, m.goarch())
	if err != nil {
		return m.failWithEvent(rec, fmt.Errorf("resolve actions/runner release: %w", err), 1)
	}

	rec.RollbackCommand = BuildRunnerRemoveCommand(id)

	if opts.DryRun {
		auth := ghClient.ProbeAuthReadiness(target)
		rec.Auth = &auth
		rec.PlannedChanges = buildPlannedAddChanges(id, dir, home, sessionType, qos, target.URL, bootstrapPlanned, host.UID(), !opts.NoJobHooks)
		if opts.KeepAwake != nil || opts.AquaWatchdog != nil || strings.TrimSpace(opts.NotifyCmd) != "" {
			if wdDry, wdErr := m.WatchdogStart(WatchdogOptions{
				KeepAwake:    opts.KeepAwake,
				AquaWatchdog: opts.AquaWatchdog,
				NotifyCmd:    opts.NotifyCmd,
				DryRun:       true,
			}); wdErr == nil {
				rec.PlannedChanges = append(rec.PlannedChanges, wdDry.PlannedChanges...)
			}
		}
		if sessionType == RunnerSessionAqua && !aquaReady {
			rec.NextActions = append(rec.NextActions, m.aquaNextAction(mode, host.User(), id))
		}
		if !auth.Ready {
			rec.NextActions = append(rec.NextActions, m.authNextAction(target))
		}
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = fmt.Sprintf("dry-run: would add runner %q in %s mode using %s", id, mode, asset.Name)
		return rec, nil
	}

	_, tarBytes, err := ghClient.DownloadAndVerifyRunner(m.cacheDir(), asset)
	if err != nil {
		return m.failWithEvent(rec, fmt.Errorf("download actions/runner: %w", err), 1)
	}

	token, tokenSource, err := ghClient.ResolveRunnerToken(target, "registration", opts.TokenOptions)
	if err != nil {
		return m.failWithEvent(rec, fmt.Errorf("resolve runner registration token: %w", err), 1)
	}
	rec.TokenSource = tokenSource

	abort := func(cause error) (RunnerReceipt, error) {
		_ = host.LaunchctlBootout(label, plistPath)
		_ = host.Remove(descriptorPath)
		_ = host.Remove(plistPath)
		_ = host.RemoveAll(dir)
		return m.failWithEvent(rec, fmt.Errorf("%w (rolled back partial installation)", cause), 1)
	}

	changes := make([]RunnerChange, 0, 12)
	if err := host.MkdirAll(dir, 0o700); err != nil {
		return abort(fmt.Errorf("create runner directory %s: %w", dir, err))
	}
	changes = append(changes, RunnerChange{Kind: "dir", Action: "create", Target: dir, Summary: "Created runner directory (0700)"})
	if err := host.MkdirAll(filepath.Join(dir, "_diag"), 0o755); err != nil {
		return abort(fmt.Errorf("create diagnostics directory: %w", err))
	}
	if !opts.NoIsolateDirs {
		if err := EnsureRunnerIsolatedDirsForHome(host, home, dir); err != nil {
			return abort(fmt.Errorf("create isolated runner directories: %w", err))
		}
		changes = append(changes, RunnerChange{Kind: "dir", Action: "create", Target: RunnerIsolatedRootDir(dir), Summary: "Created isolated tmp/cache directories (0700)"})
	}
	if !opts.NoJobHooks {
		hookChanges, hookErr := syncRunnerHookScripts(host, dir, m.AquarunBin, id, sessionType, minFreeGB)
		if hookErr != nil {
			return abort(fmt.Errorf("sync runner hook scripts: %w", hookErr))
		}
		changes = append(changes, hookChanges...)
	}
	persistedEnv := captureAmbientPassthroughEnv(opts.Env)
	for _, rawKey := range opts.UnsetEnv {
		if k := strings.TrimSpace(rawKey); k != "" {
			delete(persistedEnv, k)
		}
	}
	if len(persistedEnv) == 0 {
		persistedEnv = nil
	}
	if err := host.ExtractTarGz(tarBytes, dir); err != nil {
		return abort(fmt.Errorf("extract actions/runner archive: %w", err))
	}
	changes = append(changes, RunnerChange{Kind: "runner_package", Action: "install", Target: dir, Summary: "Extracted " + asset.Name})

	runsvcSrc := filepath.Join(dir, "bin", "runsvc.sh")
	runsvcDst := filepath.Join(dir, "runsvc.sh")
	copyCmd := fmt.Sprintf("cp %s %s && chmod 755 %s", ShellQuote(runsvcSrc), ShellQuote(runsvcDst), ShellQuote(runsvcDst))
	if out, err := host.Run(copyCmd, nil); err != nil {
		return abort(fmt.Errorf("install runsvc.sh: %w (%s)", err, firstLine(string(out))))
	}
	version := NormalizeRunnerVersion(asset.Version)
	versionPath := RunnerVersionFilePath(dir)
	if err := host.WriteFile(versionPath, []byte(version+"\n"), 0o644); err != nil {
		return abort(fmt.Errorf("write .aquarun-version: %w", err))
	}
	changes = append(changes, RunnerChange{Kind: "file", Action: "write", Target: versionPath, Summary: "Wrote .aquarun-version (" + version + ")"})

	configCmd := buildRunnerConfigCommand(dir, target, name, labels, opts.RunnerGroup, workFolder, opts.Ephemeral, opts.Replace, opts.DisableUpdate)
	out, err := host.Run(configCmd, []byte(token+"\n"))
	if err != nil {
		safeOut := firstLine(strings.ReplaceAll(strings.ReplaceAll(string(out), token, "[REDACTED]"), "\n", " "))
		return abort(fmt.Errorf("config.sh failed: %w (%s)", err, safeOut))
	}
	changes = append(changes, RunnerChange{Kind: "github_registration", Action: "register", Target: target.URL, Summary: "Registered runner with GitHub"})

	record := RunnerRecord{
		ID:            id,
		Dir:           dir,
		Mode:          mode,
		User:          host.User(),
		SessionType:   sessionType,
		QoS:           qos,
		Label:         label,
		ExtraPaths:    cleanExtraPaths(opts.ExtraPaths),
		Env:           persistedEnv,
		Ephemeral:     opts.Ephemeral,
		NoIsolateDirs: opts.NoIsolateDirs,
		NoJobHooks:    opts.NoJobHooks,
		MinFreeDiskGB: minFreeGB,
		CreatedAt:     m.now().UTC().Format(time.RFC3339),
	}
	syncChanges, syncErr := syncRunnerConfigArtifacts(host, home, record, runnerSyncOptions{
		RemoveEnvKeys:       opts.UnsetEnv,
		RecordDotEnvChange:  true,
		RecordDotPathChange: true,
	})
	if syncErr != nil {
		return abort(syncErr)
	}
	changes = append(changes, syncChanges...)

	if err := WriteRunnerRecord(host, home, record); err != nil {
		return abort(fmt.Errorf("write runner descriptor: %w", err))
	}
	changes = append(changes, RunnerChange{Kind: "descriptor", Action: "write", Target: descriptorPath, Summary: "Wrote thin runner descriptor (0600)"})

	if bootstrapPlanned {
		if err := bootstrapLaunchAgentWithRetry(host, label, plistPath, m.sleep); err != nil {
			return abort(fmt.Errorf("bootstrap launch agent: %w", err))
		}
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "start", Target: label, Summary: "Bootstrapped LaunchAgent"})
	} else {
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "defer", Target: label, Summary: "Queued until Aqua session is ready (pending_aqua)"})
	}
	rec.Changes = changes

	if opts.KeepAwake != nil || opts.AquaWatchdog != nil || strings.TrimSpace(opts.NotifyCmd) != "" {
		wdRec, wdErr := m.WatchdogStart(WatchdogOptions{
			KeepAwake:    opts.KeepAwake,
			AquaWatchdog: opts.AquaWatchdog,
			NotifyCmd:    opts.NotifyCmd,
		})
		if wdErr != nil {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("start watchdog: %s", firstLine(wdErr.Error())))
		} else {
			rec.Changes = append(rec.Changes, wdRec.Changes...)
			rec.Watchdog = wdRec.Watchdog
			rec.KeepAwakeActive = wdRec.KeepAwakeActive
		}
	}

	view := m.inspectRunner(runnerHostEntry{mode: mode, host: host}, record, home, aquaReady, false)
	if !bootstrapPlanned {
		view.State = RunnerStatePendingAqua
		if len(rec.Changes) > 0 {
			last := &rec.Changes[len(rec.Changes)-1]
			if last.Kind == "launchd" {
				last.Summary = "Deferred LaunchAgent bootstrap until Aqua session is ready (pending_aqua)"
			}
		}
	}
	rec.Runner = &view
	rec.Status = view.State
	if !bootstrapPlanned {
		rec.NextActions = m.pendingAquaActions(mode, host.User(), id)
	}
	rec.OK = true
	rec.ExitCode = 0
	rec.Summary = fmt.Sprintf("Runner %q added in %s mode (%s)", id, mode, rec.Status)
	m.appendEvent(&rec, RunnerEvent{
		Action:   "add",
		RunnerID: id,
		Mode:     mode,
		User:     host.User(),
		Status:   rec.Status,
		Message:  rec.Summary,
	})
	m.rememberOffscreenUser(&rec, mode, host.User())
	return rec, nil
}

type ListOptions struct {
	Discover bool
	Remote   bool
	WithSize bool
}

type StatusOptions struct {
	Remote bool
}

func (m *RunnerManager) List(opts ...ListOptions) (RunnerReceipt, error) {
	var opt ListOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	rec := RunnerReceipt{Action: "list", Actor: m.actor()}
	views, warnings, err := m.scanRunners(opt.WithSize)
	rec.Runners = views
	rec.Warnings = warnings
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	if opt.Remote {
		rec.Warnings = append(rec.Warnings, m.applyRemoteState(rec.Runners)...)
	}
	if mode, modeErr := m.resolveMode(); modeErr == nil {
		rec.Mode = mode
	}
	if opt.Discover {
		discovered, discoverWarnings, discoverErr := m.DiscoverLegacyRunners()
		rec.Warnings = append(rec.Warnings, discoverWarnings...)
		if discoverErr != nil {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("discover legacy runners: %s", firstLine(discoverErr.Error())))
		} else {
			rec.Discovered = discovered
		}
	}
	rec.OK = true
	rec.ExitCode = 0
	if opt.Discover {
		unmanaged := 0
		for _, item := range rec.Discovered {
			if !item.AlreadyManaged {
				unmanaged++
			}
		}
		rec.Summary = fmt.Sprintf("%d managed runner(s), %d unmanaged legacy runner(s) discovered", len(views), unmanaged)
	} else {
		rec.Summary = fmt.Sprintf("%d managed runner(s)", len(views))
	}
	return rec, nil
}

func (m *RunnerManager) Status(id string, opts ...StatusOptions) (RunnerReceipt, error) {
	var opt StatusOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	rec := RunnerReceipt{Action: "status", Actor: m.actor()}
	id = strings.TrimSpace(id)
	if id == "" {
		return failRunnerReceipt(rec, errors.New("runner id is required"), 2)
	}
	loc, warnings, err := m.locateRunner(id)
	if err != nil {
		rec.Warnings = append(rec.Warnings, warnings...)
		return failRunnerReceipt(rec, err, 1)
	}
	rec.Mode = loc.entry.mode
	rec.User = loc.entry.host.User()
	rec.UID = loc.entry.host.UID()
	rec.HomeDir = loc.home
	rec.RunnerID = id
	rec.AquaReady = loc.aquaReady
	rec.AquaDetail = loc.aquaDetail
	rec.Warnings = append(rec.Warnings, warnings...)
	view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, true)
	if opt.Remote {
		views := []RunnerView{view}
		rec.Warnings = append(rec.Warnings, m.applyRemoteState(views)...)
		view = views[0]
	}
	rec.Runner = &view
	rec.Status = view.State
	ws := m.InspectWatchdogStatus()
	rec.Watchdog = ws
	kaActive := ws != nil && ws.KeepAwakeActive
	rec.KeepAwakeActive = &kaActive
	if view.LastTransitionReason != "" {
		rec.LastTransitionReason = view.LastTransitionReason
	} else if ws != nil {
		rec.LastTransitionReason = ws.LastTransitionReason
	}
	rec.OK = true
	rec.ExitCode = 0
	rec.Summary = fmt.Sprintf("Runner %q is %s", id, view.State)
	return rec, nil
}

func (m *RunnerManager) waitForWorkerIdle(host RunnerHost, dir string, waitSec int) (int, bool) {
	if waitSec <= 0 {
		return host.DetectBusyWorker(dir)
	}
	for elapsed := 0; elapsed <= waitSec; elapsed++ {
		pid, busy := host.DetectBusyWorker(dir)
		if !busy {
			return 0, false
		}
		if elapsed == waitSec {
			return pid, true
		}
		m.sleep(time.Second)
	}
	return host.DetectBusyWorker(dir)
}

func (m *RunnerManager) busyFailure(rec RunnerReceipt, id string, loc locatedRunner, workerPID int) (RunnerReceipt, error) {
	rec.OK = false
	rec.Code = "runner_busy"
	rec.ExitCode = 3
	rec.WorkerPID = workerPID
	rec.Status = RunnerStateRunningBusy
	rec.Error = fmt.Sprintf("runner %q is running an active job (Runner.Worker pid=%d); rerun with --wait <sec> or --force", id, workerPID)
	view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
	if view.WorkerPID == 0 {
		view.WorkerPID = workerPID
	}
	view.State = RunnerStateRunningBusy
	rec.Runner = &view
	m.appendEvent(&rec, RunnerEvent{
		Action:   rec.Action,
		RunnerID: id,
		Mode:     loc.entry.mode,
		User:     loc.entry.host.User(),
		Status:   "busy",
		Message:  rec.Error,
	})
	return rec, fmt.Errorf("%w: runner %q (pid=%d)", ErrRunnerBusy, id, workerPID)
}

func (m *RunnerManager) fillLocatedReceipt(rec *RunnerReceipt, loc locatedRunner, warnings []string) {
	rec.Mode = loc.entry.mode
	rec.User = loc.entry.host.User()
	rec.UID = loc.entry.host.UID()
	rec.HomeDir = loc.home
	rec.AquaReady = loc.aquaReady
	rec.AquaDetail = loc.aquaDetail
	rec.Warnings = append(rec.Warnings, warnings...)
}

func (m *RunnerManager) setRunnerManualStopped(loc *locatedRunner, stopped bool) error {
	if loc == nil || m.actor() == "watchdog" || loc.record.ManualStopped == stopped {
		return nil
	}
	updated := loc.record
	updated.ManualStopped = stopped
	if err := WriteRunnerRecord(loc.entry.host, loc.home, updated); err != nil {
		return fmt.Errorf("persist runner manual_stopped=%t: %w", stopped, err)
	}
	loc.record = updated
	return nil
}

func (m *RunnerManager) forEachRunner(rec RunnerReceipt, fn func(mode, user, id string) (RunnerReceipt, error)) (RunnerReceipt, error) {
	views, warnings, err := m.scanRunners(false)
	rec.Warnings = append(rec.Warnings, warnings...)
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	if len(views) == 0 {
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = "no managed runners"
		return rec, nil
	}
	ok := true
	exitCode := 0
	var errs []string
	for _, view := range views {
		sub, subErr := fn(view.Mode, view.User, view.ID)
		rec.Changes = append(rec.Changes, sub.Changes...)
		rec.PlannedChanges = append(rec.PlannedChanges, sub.PlannedChanges...)
		rec.NextActions = append(rec.NextActions, sub.NextActions...)
		rec.Warnings = append(rec.Warnings, sub.Warnings...)
		if sub.Runner != nil {
			rec.Runners = append(rec.Runners, *sub.Runner)
		}
		rec.ReleasedBytes += sub.ReleasedBytes
		if subErr != nil || !sub.OK {
			ok = false
			if sub.Code == "runner_busy" {
				rec.Code = "runner_busy"
				exitCode = 3
			} else if exitCode == 0 {
				exitCode = 1
			}
			if sub.Error != "" {
				errs = append(errs, view.ID+": "+sub.Error)
			}
		}
	}
	if ok {
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = fmt.Sprintf("%s completed for %d runner(s)", rec.Action, len(views))
		return rec, nil
	}
	rec.OK = false
	rec.ExitCode = exitCode
	rec.Error = strings.Join(errs, "; ")
	if rec.Code == "runner_busy" {
		return rec, fmt.Errorf("%w: %s", ErrRunnerBusy, rec.Error)
	}
	return rec, errors.New(rec.Error)
}

func (m *RunnerManager) Start(id string, all bool, dryRun bool) (RunnerReceipt, error) {
	id = strings.TrimSpace(id)
	if all {
		if id != "" {
			return failRunnerReceipt(RunnerReceipt{Action: "start", DryRun: dryRun, Actor: m.actor()}, errors.New("runner id cannot be combined with --all"), 2)
		}
		return m.forEachRunner(RunnerReceipt{Action: "start", DryRun: dryRun, Actor: m.actor()}, func(mode, user, rid string) (RunnerReceipt, error) {
			return m.startRunnerOn(rid, mode, user, dryRun)
		})
	}
	if id == "" {
		return failRunnerReceipt(RunnerReceipt{Action: "start", DryRun: dryRun, Actor: m.actor()}, errors.New("runner id is required (or use --all)"), 2)
	}
	return m.startOne(id, dryRun)
}

func (m *RunnerManager) startOne(id string, dryRun bool) (RunnerReceipt, error) {
	return m.startRunnerOn(id, "", "", dryRun)
}

func (m *RunnerManager) startRunnerOn(id, mode, user string, dryRun bool) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "start", DryRun: dryRun, Actor: m.actor(), RunnerID: id}
	loc, warnings, err := m.locateRunnerOn(id, mode, user)
	if err != nil {
		rec.Warnings = append(rec.Warnings, warnings...)
		return failRunnerReceipt(rec, err, 1)
	}
	m.fillLocatedReceipt(&rec, loc, warnings)
	label := strings.TrimSpace(loc.record.Label)
	if label == "" {
		label = RunnerLabelForID(id)
	}
	plistPath := RunnerPlistPath(loc.home, id)
	dirExists, isDir, dirErr := loc.entry.host.PathExists(loc.record.Dir)
	if dirErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("stat runner dir: %s", firstLine(dirErr.Error())))
	}
	if !dirExists || !isDir {
		view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
		view.State = RunnerStateDegraded
		rec.Runner = &view
		rec.Status = RunnerStateDegraded
		return m.failWithEvent(rec, fmt.Errorf("runner directory is missing: %s", loc.record.Dir), 1)
	}
	plistExists, _, plistErr := loc.entry.host.PathExists(plistPath)
	if plistErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("stat plist: %s", firstLine(plistErr.Error())))
	}
	status, printErr := loc.entry.host.LaunchctlPrint(label)
	if printErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("launchctl print: %s", firstLine(printErr.Error())))
	}
	if status.Running() {
		if !dryRun {
			if err := m.setRunnerManualStopped(&loc, false); err != nil {
				return m.failWithEvent(rec, err, 1)
			}
		}
		view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
		rec.OK = true
		rec.ExitCode = 0
		rec.Status = view.State
		rec.Runner = &view
		rec.Summary = fmt.Sprintf("Runner %q is already running (%s)", id, view.State)
		m.appendEvent(&rec, RunnerEvent{Action: "start", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: "already_running", Message: rec.Summary})
		return rec, nil
	}
	if !plistExists {
		view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
		view.State = RunnerStateDegraded
		rec.Runner = &view
		rec.Status = RunnerStateDegraded
		return m.failWithEvent(rec, fmt.Errorf("launch agent plist is missing for runner %q (%s)", id, plistPath), 1)
	}
	sessionType := normalizeRunnerSessionTypeValue(loc.record.SessionType)
	if sessionType == RunnerSessionAqua && !loc.aquaReady {
		if !dryRun {
			if err := m.setRunnerManualStopped(&loc, false); err != nil {
				return m.failWithEvent(rec, err, 1)
			}
		}
		rec.OK = false
		rec.Code = "pending_aqua"
		rec.ExitCode = 1
		rec.Status = RunnerStatePendingAqua
		rec.Error = "Aqua session not ready: " + firstLine(loc.aquaDetail)
		rec.NextActions = m.pendingAquaActions(loc.entry.mode, loc.entry.host.User(), id)
		view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
		view.State = RunnerStatePendingAqua
		rec.Runner = &view
		m.appendEvent(&rec, RunnerEvent{Action: "start", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: RunnerStatePendingAqua, Message: rec.Error})
		return rec, errors.New(rec.Error)
	}
	action := "bootstrap"
	if status.Loaded {
		action = "kickstart"
	}
	if dryRun {
		rec.OK = true
		rec.ExitCode = 0
		rec.PlannedChanges = []RunnerChange{{
			Kind:    "launchd",
			Action:  action,
			Target:  label,
			Summary: fmt.Sprintf("Would %s LaunchAgent %s", action, label),
		}}
		rec.RollbackCommand = "aquarun runner stop --id " + FormatShellArg(id)
		rec.Summary = fmt.Sprintf("dry-run: would %s runner %q", action, id)
		return rec, nil
	}
	if !loc.record.NoIsolateDirs {
		if err := EnsureRunnerIsolatedDirsForHome(loc.entry.host, loc.home, loc.record.Dir); err != nil {
			return m.failWithEvent(rec, err, 1)
		}
	}
	var change RunnerChange
	if status.Loaded {
		if err := loc.entry.host.LaunchctlKickstart(label); err != nil {
			return m.failWithEvent(rec, err, 1)
		}
		change = RunnerChange{Kind: "launchd", Action: "kickstart", Target: label, Summary: "Kickstarted LaunchAgent"}
	} else {
		if err := bootstrapLaunchAgentWithRetry(loc.entry.host, label, plistPath, m.sleep); err != nil {
			return m.failWithEvent(rec, err, 1)
		}
		change = RunnerChange{Kind: "launchd", Action: "start", Target: label, Summary: "Bootstrapped LaunchAgent"}
	}
	rec.Changes = []RunnerChange{change}
	if err := m.setRunnerManualStopped(&loc, false); err != nil {
		return m.failWithEvent(rec, err, 1)
	}
	rec.RollbackCommand = "aquarun runner stop --id " + FormatShellArg(id)
	view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
	rec.Runner = &view
	rec.Status = view.State
	rec.OK = true
	rec.ExitCode = 0
	rec.Summary = fmt.Sprintf("Runner %q started (%s)", id, view.State)
	m.appendEvent(&rec, RunnerEvent{Action: "start", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: rec.Status, Message: rec.Summary})
	return rec, nil
}

func (m *RunnerManager) Stop(id string, all bool, waitSec int, force bool, dryRun bool) (RunnerReceipt, error) {
	id = strings.TrimSpace(id)
	if all {
		if id != "" {
			return failRunnerReceipt(RunnerReceipt{Action: "stop", DryRun: dryRun, Actor: m.actor()}, errors.New("runner id cannot be combined with --all"), 2)
		}
		return m.forEachRunner(RunnerReceipt{Action: "stop", DryRun: dryRun, Actor: m.actor()}, func(mode, user, rid string) (RunnerReceipt, error) {
			return m.stopRunnerOn(rid, mode, user, waitSec, force, dryRun)
		})
	}
	if id == "" {
		return failRunnerReceipt(RunnerReceipt{Action: "stop", DryRun: dryRun, Actor: m.actor()}, errors.New("runner id is required (or use --all)"), 2)
	}
	return m.stopOne(id, waitSec, force, dryRun)
}

func (m *RunnerManager) stopOne(id string, waitSec int, force, dryRun bool) (RunnerReceipt, error) {
	return m.stopRunnerOn(id, "", "", waitSec, force, dryRun)
}

func (m *RunnerManager) stopRunnerOn(id, mode, user string, waitSec int, force, dryRun bool) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "stop", DryRun: dryRun, Actor: m.actor(), RunnerID: id}
	loc, warnings, err := m.locateRunnerOn(id, mode, user)
	if err != nil {
		rec.Warnings = append(rec.Warnings, warnings...)
		return failRunnerReceipt(rec, err, 1)
	}
	m.fillLocatedReceipt(&rec, loc, warnings)
	label := strings.TrimSpace(loc.record.Label)
	if label == "" {
		label = RunnerLabelForID(id)
	}
	plistPath := RunnerPlistPath(loc.home, id)
	status, printErr := loc.entry.host.LaunchctlPrint(label)
	if printErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("launchctl print: %s", firstLine(printErr.Error())))
	}
	dirExists, isDir, _ := loc.entry.host.PathExists(loc.record.Dir)
	if dirExists && isDir {
		var workerPID int
		var busy bool
		if force {
			workerPID, busy = loc.entry.host.DetectBusyWorker(loc.record.Dir)
		} else {
			workerPID, busy = m.waitForWorkerIdle(loc.entry.host, loc.record.Dir, waitSec)
		}
		if busy && !force {
			return m.busyFailure(rec, id, loc, workerPID)
		}
		if busy && force {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("forcing stop while Runner.Worker pid=%d is active", workerPID))
		}
	}
	if !status.Loaded && !status.Running() {
		if !dryRun {
			if err := m.setRunnerManualStopped(&loc, true); err != nil {
				return m.failWithEvent(rec, err, 1)
			}
		}
		view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
		rec.Runner = &view
		rec.Status = view.State
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = fmt.Sprintf("Runner %q is already stopped", id)
		m.appendEvent(&rec, RunnerEvent{Action: "stop", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: "already_stopped", Message: rec.Summary})
		return rec, nil
	}
	if dryRun {
		rec.OK = true
		rec.ExitCode = 0
		rec.PlannedChanges = []RunnerChange{{
			Kind:    "launchd",
			Action:  "stop",
			Target:  label,
			Summary: fmt.Sprintf("Would bootout LaunchAgent %s", label),
		}}
		rec.RollbackCommand = "aquarun runner start --id " + FormatShellArg(id)
		rec.Summary = fmt.Sprintf("dry-run: would stop runner %q", id)
		return rec, nil
	}
	if err := loc.entry.host.LaunchctlBootout(label, plistPath); err != nil {
		return m.failWithEvent(rec, err, 1)
	}
	rec.Changes = []RunnerChange{{
		Kind:    "launchd",
		Action:  "stop",
		Target:  label,
		Summary: "Booted out LaunchAgent",
	}}
	rec.RollbackCommand = "aquarun runner start --id " + FormatShellArg(id)
	var (
		after    LaunchdStatus
		afterErr error
	)
	const stopWaitAttempts = 25
	for attempt := 0; attempt < stopWaitAttempts; attempt++ {
		after, afterErr = loc.entry.host.LaunchctlPrint(label)
		if !after.Running() {
			break
		}
		if attempt < stopWaitAttempts-1 {
			m.sleep(200 * time.Millisecond)
		}
	}
	if afterErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("launchctl print after stop: %s", firstLine(afterErr.Error())))
	}
	if after.Running() {
		return m.failWithEvent(rec, fmt.Errorf("runner %q is still running after bootout", id), 1)
	}
	if err := m.setRunnerManualStopped(&loc, true); err != nil {
		return m.failWithEvent(rec, err, 1)
	}
	view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
	rec.Runner = &view
	rec.Status = view.State
	rec.OK = true
	rec.ExitCode = 0
	rec.Summary = fmt.Sprintf("Runner %q stopped", id)
	m.appendEvent(&rec, RunnerEvent{Action: "stop", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: rec.Status, Message: rec.Summary})
	return rec, nil
}

func (m *RunnerManager) Restart(id string, all bool, waitSec int, force bool, dryRun bool) (RunnerReceipt, error) {
	id = strings.TrimSpace(id)
	if all {
		if id != "" {
			return failRunnerReceipt(RunnerReceipt{Action: "restart", DryRun: dryRun, Actor: m.actor()}, errors.New("runner id cannot be combined with --all"), 2)
		}
		return m.forEachRunner(RunnerReceipt{Action: "restart", DryRun: dryRun, Actor: m.actor()}, func(mode, user, rid string) (RunnerReceipt, error) {
			return m.restartRunnerOn(rid, mode, user, waitSec, force, dryRun)
		})
	}
	if id == "" {
		return failRunnerReceipt(RunnerReceipt{Action: "restart", DryRun: dryRun, Actor: m.actor()}, errors.New("runner id is required (or use --all)"), 2)
	}
	return m.restartOne(id, waitSec, force, dryRun)
}

func (m *RunnerManager) restartOne(id string, waitSec int, force, dryRun bool) (RunnerReceipt, error) {
	return m.restartRunnerOn(id, "", "", waitSec, force, dryRun)
}

func (m *RunnerManager) restartRunnerOn(id, mode, user string, waitSec int, force, dryRun bool) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "restart", DryRun: dryRun, Actor: m.actor(), RunnerID: id}
	loc, warnings, err := m.locateRunnerOn(id, mode, user)
	if err != nil {
		rec.Warnings = append(rec.Warnings, warnings...)
		return failRunnerReceipt(rec, err, 1)
	}
	m.fillLocatedReceipt(&rec, loc, warnings)
	label := strings.TrimSpace(loc.record.Label)
	if label == "" {
		label = RunnerLabelForID(id)
	}
	plistPath := RunnerPlistPath(loc.home, id)
	dirExists, isDir, _ := loc.entry.host.PathExists(loc.record.Dir)
	if !dirExists || !isDir {
		view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
		view.State = RunnerStateDegraded
		rec.Runner = &view
		rec.Status = RunnerStateDegraded
		return m.failWithEvent(rec, fmt.Errorf("runner directory is missing: %s", loc.record.Dir), 1)
	}
	status, printErr := loc.entry.host.LaunchctlPrint(label)
	if printErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("launchctl print: %s", firstLine(printErr.Error())))
	}
	var workerPID int
	var busy bool
	if force {
		workerPID, busy = loc.entry.host.DetectBusyWorker(loc.record.Dir)
	} else {
		workerPID, busy = m.waitForWorkerIdle(loc.entry.host, loc.record.Dir, waitSec)
	}
	if busy && !force {
		return m.busyFailure(rec, id, loc, workerPID)
	}
	if busy && force {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("forcing restart while Runner.Worker pid=%d is active", workerPID))
	}
	sessionType := normalizeRunnerSessionTypeValue(loc.record.SessionType)
	qos := normalizeRunnerQoSValue(loc.record.QoS)
	bootstrap := sessionType == RunnerSessionBackground || loc.aquaReady
	if dryRun {
		planned := []RunnerChange{}
		if !loc.record.NoJobHooks && len(InspectRunnerHookIssues(loc.entry.host, loc.home, loc.record)) > 0 {
			planned = append(planned, RunnerChange{Kind: "hook", Action: "write", Target: RunnerHooksDir(loc.record.Dir), Summary: "Would repair/sync Pre/Post-Job hygiene hook scripts"})
		}
		planned = append(planned,
			RunnerChange{Kind: "file", Action: "write", Target: filepath.Join(loc.record.Dir, ".env"), Summary: "Would sync .env from runner descriptor (0600)"},
			RunnerChange{Kind: "plist", Action: "write", Target: plistPath, Summary: fmt.Sprintf("Would re-render LaunchAgent plist (%s, %s)", sessionType, runnerPlistQoSSummary(qos))},
		)
		if status.Loaded || status.Running() {
			planned = append(planned, RunnerChange{Kind: "launchd", Action: "stop", Target: label, Summary: "Would bootout LaunchAgent"})
		}
		if bootstrap {
			planned = append(planned, RunnerChange{Kind: "launchd", Action: "start", Target: label, Summary: "Would bootstrap LaunchAgent"})
		} else {
			planned = append(planned, RunnerChange{Kind: "launchd", Action: "defer", Target: label, Summary: "Would defer bootstrap until Aqua is ready (pending_aqua)"})
		}
		rec.OK = true
		rec.ExitCode = 0
		rec.PlannedChanges = planned
		rec.RollbackCommand = "aquarun runner start --id " + FormatShellArg(id)
		rec.Summary = fmt.Sprintf("dry-run: would restart runner %q", id)
		return rec, nil
	}

	changes := make([]RunnerChange, 0, 6)
	if !loc.record.NoIsolateDirs {
		if err := EnsureRunnerIsolatedDirsForHome(loc.entry.host, loc.home, loc.record.Dir); err != nil {
			return m.failWithEvent(rec, err, 1)
		}
	}
	if !loc.record.NoJobHooks {
		hookChanges, hookErr := syncRunnerHookScripts(loc.entry.host, loc.record.Dir, m.AquarunBin, id, sessionType, loc.record.MinFreeDiskGB)
		if hookErr != nil {
			rec.Changes = changes
			return m.failWithEvent(rec, fmt.Errorf("sync runner hook scripts: %w", hookErr), 1)
		}
		changes = append(changes, hookChanges...)
	}
	migratedProxy, migrateErr := migrateLegacyPlistPassthroughEnv(loc.entry.host, loc.home, &loc.record, nil)
	if migrateErr != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, migrateErr, 1)
	}
	if migratedProxy {
		if err := WriteRunnerRecord(loc.entry.host, loc.home, loc.record); err != nil {
			rec.Changes = changes
			return m.failWithEvent(rec, fmt.Errorf("persist migrated runner env: %w", err), 1)
		}
		changes = append(changes, RunnerChange{Kind: "descriptor", Action: "write", Target: RunnerDescriptorPath(loc.home, id), Summary: "Migrated legacy plist passthrough env into runner descriptor"})
	}
	syncChanges, syncErr := syncRunnerConfigArtifacts(loc.entry.host, loc.home, loc.record, runnerSyncOptions{})
	changes = append(changes, syncChanges...)
	if syncErr != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, syncErr, 1)
	}

	wasLoaded := status.Loaded || status.Running()
	bootedOut, started, reErr := rebootstrapLaunchAgent(loc.entry.host, label, plistPath, wasLoaded, bootstrap, m.sleep)
	if bootedOut {
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "stop", Target: label, Summary: "Booted out LaunchAgent"})
	}
	if reErr != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, reErr, 1)
	}
	if err := m.setRunnerManualStopped(&loc, false); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, err, 1)
	}
	if !bootstrap {
		rec.Changes = changes
		rec.OK = false
		rec.Code = "pending_aqua"
		rec.ExitCode = 1
		rec.Status = RunnerStatePendingAqua
		rec.Error = "Aqua session not ready: " + firstLine(loc.aquaDetail)
		rec.NextActions = m.pendingAquaActions(loc.entry.mode, loc.entry.host.User(), id)
		rec.RollbackCommand = "aquarun runner start --id " + FormatShellArg(id)
		view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
		view.State = RunnerStatePendingAqua
		rec.Runner = &view
		rec.Summary = fmt.Sprintf("Runner %q plist updated; restart deferred until Aqua is ready", id)
		m.appendEvent(&rec, RunnerEvent{Action: "restart", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: RunnerStatePendingAqua, Message: rec.Error})
		return rec, errors.New(rec.Error)
	}
	if started {
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "start", Target: label, Summary: "Bootstrapped LaunchAgent"})
	}
	rec.Changes = changes
	rec.RollbackCommand = "aquarun runner start --id " + FormatShellArg(id)
	view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
	rec.Runner = &view
	rec.Status = view.State
	rec.OK = true
	rec.ExitCode = 0
	rec.Summary = fmt.Sprintf("Runner %q restarted (%s)", id, view.State)
	m.appendEvent(&rec, RunnerEvent{Action: "restart", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: rec.Status, Message: rec.Summary})
	return rec, nil
}

func splitLogLines(raw string) []string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.TrimRight(raw, "\n")
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], "\r")
	}
	return lines
}

func tailLines(lines []string, n int) []string {
	if n <= 0 || len(lines) <= n {
		return lines
	}
	return lines[len(lines)-n:]
}

func (m *RunnerManager) Logs(id string, lines int, follow, diag bool) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "logs", Actor: m.actor(), RunnerID: strings.TrimSpace(id)}
	loc, warnings, err := m.locateRunner(strings.TrimSpace(id))
	if err != nil {
		rec.Warnings = append(rec.Warnings, warnings...)
		return failRunnerReceipt(rec, err, 1)
	}
	m.fillLocatedReceipt(&rec, loc, warnings)
	logDir := filepath.Join(loc.record.Dir, "_diag")
	launchdLog := filepath.Join(logDir, "aquarun-launchd.log")
	latestDiagLog := func() string {
		matches, globErr := loc.entry.host.Glob(filepath.Join(logDir, "Runner_*.log"))
		if globErr == nil && len(matches) > 0 {
			sort.Strings(matches)
			return matches[len(matches)-1]
		}
		return ""
	}
	path := launchdLog
	if diag {
		if diagPath := latestDiagLog(); diagPath != "" {
			path = diagPath
		}
	}
	raw, readErr := loc.entry.host.ReadFile(path)
	if readErr != nil {
		if diag && path != launchdLog {
			if fallback, fbErr := loc.entry.host.ReadFile(launchdLog); fbErr == nil {
				path = launchdLog
				raw = fallback
				readErr = nil
			}
		} else if !diag {
			if diagPath := latestDiagLog(); diagPath != "" {
				if fallback, fbErr := loc.entry.host.ReadFile(diagPath); fbErr == nil {
					path = diagPath
					raw = fallback
					readErr = nil
				}
			}
		}
	}
	if readErr != nil {
		return m.failWithEvent(rec, fmt.Errorf("read log %s: %s", path, firstLine(readErr.Error())), 1)
	}
	allLines := splitLogLines(string(raw))
	if lines <= 0 {
		lines = 200
	}
	tail := tailLines(allLines, lines)
	rec.LogPath = path
	rec.LogLines = tail
	rec.OK = true
	rec.ExitCode = 0
	rec.Summary = fmt.Sprintf("Showing %d line(s) from %s", len(tail), path)

	if follow {
		out := m.stdout()
		for _, line := range tail {
			fmt.Fprintln(out, line)
		}
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt)
		defer signal.Stop(sigCh)
		printed := len(allLines)
		for {
			select {
			case <-sigCh:
				return rec, nil
			case <-time.After(time.Second):
			}
			raw, err := loc.entry.host.ReadFile(path)
			if err != nil {
				continue
			}
			current := splitLogLines(string(raw))
			if len(current) > printed {
				for _, line := range current[printed:] {
					fmt.Fprintln(out, line)
				}
				printed = len(current)
			} else if len(current) < printed {
				printed = len(current)
			}
		}
	}
	return rec, nil
}

func runnerTargetFromDotRunner(host RunnerHost, dir string) (*GitHubTarget, error) {
	runnerFile := filepath.Join(dir, ".runner")
	exists, isDir, err := host.PathExists(runnerFile)
	if err != nil {
		return nil, err
	}
	if !exists || isDir {
		return nil, nil
	}
	raw, err := host.ReadFile(runnerFile)
	if err != nil {
		return nil, err
	}
	dot, err := ParseDotRunnerConfig(raw)
	if err != nil {
		return nil, err
	}
	url := strings.TrimSpace(dot.GitHubURL)
	if url == "" {
		return nil, nil
	}
	target, err := ParseGitHubRunnerURL(url)
	if err != nil {
		return nil, err
	}
	return &target, nil
}

func (m *RunnerManager) Remove(id string, opts RemoveOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "remove", DryRun: opts.DryRun, Actor: m.actor(), RunnerID: strings.TrimSpace(id)}
	id = strings.TrimSpace(id)
	if id == "" {
		return failRunnerReceipt(rec, errors.New("runner id is required"), 2)
	}
	loc, warnings, err := m.locateRunner(id)
	if err != nil {
		rec.Warnings = append(rec.Warnings, warnings...)
		return failRunnerReceipt(rec, err, 1)
	}
	m.fillLocatedReceipt(&rec, loc, warnings)
	label := strings.TrimSpace(loc.record.Label)
	if label == "" {
		label = RunnerLabelForID(id)
	}
	plistPath := RunnerPlistPath(loc.home, id)
	descriptorPath := RunnerDescriptorPath(loc.home, id)
	status, printErr := loc.entry.host.LaunchctlPrint(label)
	if printErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("launchctl print: %s", firstLine(printErr.Error())))
	}
	dirExists, isDir, dirErr := loc.entry.host.PathExists(loc.record.Dir)
	if dirErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("stat runner dir: %s", firstLine(dirErr.Error())))
	}
	dirExists = dirExists && isDir
	plistExists, _, _ := loc.entry.host.PathExists(plistPath)

	if dirExists {
		var workerPID int
		var busy bool
		if opts.Force {
			workerPID, busy = loc.entry.host.DetectBusyWorker(loc.record.Dir)
		} else {
			workerPID, busy = m.waitForWorkerIdle(loc.entry.host, loc.record.Dir, opts.WaitSec)
		}
		if busy && !opts.Force {
			return m.busyFailure(rec, id, loc, workerPID)
		}
		if busy && opts.Force {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("forcing remove while Runner.Worker pid=%d is active", workerPID))
		}
	}

	var target *GitHubTarget
	skipDeregister := true
	if dirExists {
		t, targetErr := runnerTargetFromDotRunner(loc.entry.host, loc.record.Dir)
		switch {
		case targetErr != nil:
			if !opts.Force {
				return m.failWithEvent(rec, fmt.Errorf("cannot determine GitHub target from %s/.runner: %w (use --force to remove locally)", loc.record.Dir, targetErr), 1)
			}
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("skipped GitHub deregistration: %s", firstLine(targetErr.Error())))
		case t == nil:
			if !opts.Force {
				return m.failWithEvent(rec, fmt.Errorf("cannot determine GitHub URL from %s (missing .runner or gitHubUrl); use --force to remove locally", loc.record.Dir), 1)
			}
			rec.Warnings = append(rec.Warnings, "skipped GitHub deregistration: no GitHub URL recorded in .runner")
		default:
			target = t
			skipDeregister = false
		}
	}
	if !skipDeregister && target != nil {
		configSH := filepath.Join(loc.record.Dir, "config.sh")
		if exists, isFileDir, err := loc.entry.host.PathExists(configSH); err != nil || !exists || isFileDir {
			if !opts.Force {
				return m.failWithEvent(rec, fmt.Errorf("config.sh is missing in %s; use --force to remove locally", loc.record.Dir), 1)
			}
			rec.Warnings = append(rec.Warnings, "skipped GitHub deregistration: config.sh is missing")
			skipDeregister = true
			target = nil
		}
	}

	var token string
	if !opts.DryRun && !skipDeregister && target != nil {
		tok, source, tokErr := m.githubClient().ResolveRunnerToken(*target, "remove", opts.TokenOptions)
		if tokErr != nil {
			if !opts.Force {
				rec.NextActions = []RunnerAction{
					{
						ID:      "provide_remove_token",
						Kind:    "user_auth",
						Summary: fmt.Sprintf("Provide a GitHub runner remove token for %s via --token-stdin, --token, AQUARUN_RUNNER_TOKEN, or authenticate gh", target.Host),
						Command: "gh auth login --hostname " + FormatShellArg(target.Host),
						URL:     target.NewRunnerWebURL(),
					},
					{
						ID:      "force_remove",
						Kind:    "confirm_user",
						Summary: "Or rerun with --force to delete local files without GitHub deregistration",
						Command: "aquarun runner remove --id " + FormatShellArg(id) + " --force",
					},
				}
				return m.failWithEvent(rec, fmt.Errorf("resolve remove token: %w", tokErr), 1)
			}
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("skipped GitHub deregistration: %s", firstLine(tokErr.Error())))
			skipDeregister = true
		} else {
			token = tok
			rec.TokenSource = source
		}
	}

	if opts.DryRun {
		planned := make([]RunnerChange, 0, 5)
		if status.Loaded || status.Running() || plistExists {
			planned = append(planned, RunnerChange{Kind: "launchd", Action: "stop", Target: label, Summary: fmt.Sprintf("Would bootout LaunchAgent %s", label)})
		}
		if !skipDeregister && target != nil {
			planned = append(planned, RunnerChange{Kind: "github_registration", Action: "deregister", Target: target.URL, Summary: "Would deregister runner from GitHub via ./config.sh remove"})
		}
		if plistExists {
			planned = append(planned, RunnerChange{Kind: "plist", Action: "delete", Target: plistPath, Summary: "Would delete LaunchAgent plist"})
		}
		planned = append(planned, RunnerChange{Kind: "descriptor", Action: "delete", Target: descriptorPath, Summary: "Would delete runner descriptor"})
		if dirExists && !opts.KeepDir {
			planned = append(planned, RunnerChange{Kind: "dir", Action: "delete", Target: loc.record.Dir, Summary: "Would delete runner directory"})
		}
		rec.OK = true
		rec.ExitCode = 0
		rec.PlannedChanges = planned
		if target != nil {
			rec.RollbackCommand = buildRunnerRemoveRollbackCommand(*target, loc.record, loc.home)
		}
		if dirExists && opts.KeepDir {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("directory %s will be retained (--keep-dir); move or remove it before running rollback add", loc.record.Dir))
		}
		rec.Summary = fmt.Sprintf("dry-run: would remove runner %q", id)
		return rec, nil
	}

	if dirExists && !opts.Force {
		if workerPID, busy := m.waitForWorkerIdle(loc.entry.host, loc.record.Dir, opts.WaitSec); busy {
			return m.busyFailure(rec, id, loc, workerPID)
		}
	}

	changes := make([]RunnerChange, 0, 5)
	if status.Loaded || status.Running() || plistExists {
		if err := loc.entry.host.LaunchctlBootout(label, plistPath); err != nil {
			return m.failWithEvent(rec, err, 1)
		}
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "stop", Target: label, Summary: "Booted out LaunchAgent"})
	}

	if !skipDeregister && target != nil && token != "" {
		removeCmd := fmt.Sprintf("cd %s && IFS= read -r ACTIONS_RUNNER_INPUT_TOKEN && export ACTIONS_RUNNER_INPUT_TOKEN && ./config.sh remove", ShellQuote(loc.record.Dir))
		out, err := loc.entry.host.Run(removeCmd, []byte(token+"\n"))
		if err != nil {
			safeOut := firstLine(strings.ReplaceAll(strings.ReplaceAll(string(out), token, "[REDACTED]"), "\n", " "))
			if !opts.Force {
				rec.Changes = changes
				rec.RollbackCommand = "aquarun runner start --id " + FormatShellArg(id)
				return m.failWithEvent(rec, fmt.Errorf("config.sh remove failed: %w (%s); local files retained", err, safeOut), 1)
			}
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("config.sh remove failed: %v (%s); continuing due to --force", err, safeOut))
		} else {
			changes = append(changes, RunnerChange{Kind: "github_registration", Action: "deregister", Target: target.URL, Summary: "Deregistered runner from GitHub"})
		}
	}

	if err := loc.entry.host.Remove(plistPath); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, fmt.Errorf("remove LaunchAgent plist: %w", err), 1)
	}
	changes = append(changes, RunnerChange{Kind: "plist", Action: "delete", Target: plistPath, Summary: "Deleted LaunchAgent plist"})
	if err := loc.entry.host.Remove(descriptorPath); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, fmt.Errorf("remove runner descriptor: %w", err), 1)
	}
	changes = append(changes, RunnerChange{Kind: "descriptor", Action: "delete", Target: descriptorPath, Summary: "Deleted runner descriptor"})

	if dirExists && !opts.KeepDir {
		if err := loc.entry.host.RemoveAll(loc.record.Dir); err != nil {
			rec.Changes = changes
			return m.failWithEvent(rec, fmt.Errorf("remove runner directory: %w", err), 1)
		}
		changes = append(changes, RunnerChange{Kind: "dir", Action: "delete", Target: loc.record.Dir, Summary: "Deleted runner directory"})
	} else if dirExists && opts.KeepDir {
		changes = append(changes, RunnerChange{Kind: "dir", Action: "retain", Target: loc.record.Dir, Summary: "Kept runner directory (--keep-dir)"})
	}

	rec.Changes = changes
	rec.Status = "removed"
	rec.OK = true
	rec.ExitCode = 0
	if target != nil {
		rec.RollbackCommand = buildRunnerRemoveRollbackCommand(*target, loc.record, loc.home)
	}
	if dirExists && opts.KeepDir {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("directory %s was retained (--keep-dir); move or remove it before running rollback add", loc.record.Dir))
	}
	if opts.KeepDir {
		rec.Summary = fmt.Sprintf("Runner %q removed (directory kept)", id)
	} else {
		rec.Summary = fmt.Sprintf("Runner %q removed", id)
	}
	m.appendEvent(&rec, RunnerEvent{Action: "remove", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: "removed", Message: rec.Summary})
	return rec, nil
}

func (m *RunnerManager) History(limit int) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "history", Actor: m.actor()}
	if limit <= 0 {
		limit = 20
	}
	localEvents, err := ReadRunnerEvents(m.eventsPath(), 0)
	if err != nil {
		return failRunnerReceipt(rec, fmt.Errorf("read runner history: %w", err), 1)
	}
	groups := [][]RunnerEvent{localEvents}
	if entries, _, hostErr := m.collectHosts(); hostErr == nil {
		for _, entry := range entries {
			if entry.mode != RunnerModeOffscreen {
				continue
			}
			home, homeErr := entry.host.HomeDir()
			if homeErr != nil || strings.TrimSpace(home) == "" {
				continue
			}
			remotePath := filepath.Join(home, ".local", "share", "aquarun", "runner-events.jsonl")
			if raw, readErr := entry.host.ReadFile(remotePath); readErr == nil && len(raw) > 0 {
				groups = append(groups, ParseRunnerEvents(raw))
			}
		}
	}
	events := MergeRunnerEvents(groups, limit)
	rec.Events = events
	rec.OK = true
	rec.ExitCode = 0
	rec.Summary = fmt.Sprintf("%d runner event(s)", len(events))
	return rec, nil
}
