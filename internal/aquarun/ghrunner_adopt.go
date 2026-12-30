package aquarun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type runnerDirOwnerHost interface {
	DirOwnerUID(path string) (int, bool)
}

type DiscoveredRunner struct {
	Mode                  string   `json:"mode"`
	User                  string   `json:"user,omitempty"`
	Dir                   string   `json:"dir"`
	LegacyPlistPath       string   `json:"legacy_plist_path,omitempty"`
	LegacyLabel           string   `json:"legacy_label,omitempty"`
	AgentName             string   `json:"agent_name,omitempty"`
	GitHubURL             string   `json:"github_url,omitempty"`
	WorkFolder            string   `json:"work_folder,omitempty"`
	Running               bool     `json:"running,omitempty"`
	PID                   int      `json:"pid,omitempty"`
	Busy                  bool     `json:"busy,omitempty"`
	WorkerPID             int      `json:"worker_pid,omitempty"`
	AlreadyManaged        bool     `json:"already_managed,omitempty"`
	ManagedID             string   `json:"managed_id,omitempty"`
	SuggestedID           string   `json:"suggested_id,omitempty"`
	SuggestedAdoptCommand string   `json:"suggested_adopt_command,omitempty"`
	Warnings              []string `json:"warnings,omitempty"`
}

type AdoptOptions struct {
	Dir           string
	AllDiscovered bool
	ID            string
	SessionType   string
	QoS           string
	Mode          string
	User          string
	ExtraPaths    []string
	Env           map[string]string
	NoIsolateDirs bool
	NoJobHooks    bool
	MinFreeDiskGB int
	WaitSec       int
	Force         bool
	NoStart       bool
	DryRun        bool
}

type DetachOptions struct {
	RestoreLegacy bool
	WaitSec       int
	Force         bool
	DryRun        bool
}

type legacyPlistRef struct {
	Path  string
	Label string
}

type parsedLegacyPlist struct {
	Path             string
	Label            string
	WorkingDirectory string
	ProgramArguments []string
	RunnerDir        string
}

func pathWithinDir(path, base string) bool {
	cleanPath := filepath.Clean(strings.TrimSpace(path))
	cleanBase := filepath.Clean(strings.TrimSpace(base))
	if cleanBase == "" || cleanBase == "." || cleanBase == "/" {
		return false
	}
	return cleanPath == cleanBase || strings.HasPrefix(cleanPath, cleanBase+string(os.PathSeparator))
}

func parseLegacyRunnerPlist(path string, raw []byte) (parsedLegacyPlist, error) {
	parsed, err := parsePlistXML(raw)
	if err != nil {
		return parsedLegacyPlist{}, fmt.Errorf("parse legacy plist %s: %w", path, err)
	}
	dict, ok := parsed.(map[string]any)
	if !ok {
		return parsedLegacyPlist{}, fmt.Errorf("parse legacy plist %s: root is not a dictionary", path)
	}
	out := parsedLegacyPlist{Path: path}
	if label, ok := dict["Label"].(string); ok {
		out.Label = strings.TrimSpace(label)
	}
	if out.Label == "" {
		out.Label = strings.TrimSuffix(filepath.Base(path), ".plist")
	}
	if workDir, ok := dict["WorkingDirectory"].(string); ok {
		out.WorkingDirectory = strings.TrimSpace(workDir)
	}
	switch args := dict["ProgramArguments"].(type) {
	case []any:
		for _, item := range args {
			if s, ok := item.(string); ok {
				out.ProgramArguments = append(out.ProgramArguments, s)
			}
		}
	case []string:
		out.ProgramArguments = append(out.ProgramArguments, args...)
	}
	out.RunnerDir = deriveLegacyRunnerDir(out.WorkingDirectory, out.ProgramArguments)
	return out, nil
}

func deriveLegacyRunnerDir(workDir string, args []string) string {
	if strings.TrimSpace(workDir) != "" && filepath.IsAbs(workDir) {
		return filepath.Clean(workDir)
	}
	for _, arg := range args {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			continue
		}
		if filepath.Base(arg) == "runsvc.sh" {
			dir := filepath.Dir(arg)
			if filepath.Base(dir) == "bin" {
				dir = filepath.Dir(dir)
			}
			return filepath.Clean(dir)
		}
	}
	if len(args) > 0 {
		arg := strings.TrimSpace(args[0])
		if arg != "" && filepath.IsAbs(arg) {
			dir := filepath.Dir(arg)
			if filepath.Base(dir) == "bin" {
				dir = filepath.Dir(dir)
			}
			return filepath.Clean(dir)
		}
	}
	return ""
}

func (m *RunnerManager) collectManagedRefs(entries []runnerHostEntry) (map[string]string, map[string]bool, []string) {
	byDir := map[string]string{}
	usedIDs := map[string]bool{}
	var warnings []string
	for _, entry := range entries {
		home, err := entry.host.HomeDir()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: home directory: %s", entry.mode, firstLine(err.Error())))
			continue
		}
		paths, err := entry.host.Glob(filepath.Join(RunnerDescriptorsDir(home), "*.json"))
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: list managed runners: %s", entry.mode, firstLine(err.Error())))
			continue
		}
		for _, path := range paths {
			id := strings.TrimSuffix(filepath.Base(path), ".json")
			if err := ValidateRunnerID(id); err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: ignoring descriptor %s: %v", entry.mode, path, err))
				continue
			}
			rec, err := ReadRunnerRecord(entry.host, home, id)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: read descriptor %s: %s", entry.mode, path, firstLine(err.Error())))
				continue
			}
			usedIDs[id] = true
			if strings.TrimSpace(rec.Dir) != "" {
				byDir[filepath.Clean(rec.Dir)] = id
			}
		}
	}
	return byDir, usedIDs, warnings
}

func nextUniqueRunnerID(base string, used map[string]bool) string {
	base = SanitizeRunnerID(base)
	if !used[base] {
		return base
	}
	for i := 2; ; i++ {
		suffix := "-" + strconv.Itoa(i)
		trimmed := base
		if max := 49 - len(suffix); max > 0 && len(trimmed) > max {
			trimmed = strings.TrimRight(trimmed[:max], "-._")
		}
		if trimmed == "" {
			trimmed = "runner"
		}
		candidate := trimmed + suffix
		if !used[candidate] && ValidateRunnerID(candidate) == nil {
			return candidate
		}
	}
}

func buildRunnerAdoptCommand(dir, id, mode, user string) string {
	parts := []string{"aquarun", "runner", "adopt"}
	if strings.TrimSpace(id) != "" {
		parts = append(parts, "--id", FormatShellArg(id))
	}
	if mode == RunnerModeOffscreen {
		parts = append(parts, "--mode", RunnerModeOffscreen)
		if strings.TrimSpace(user) != "" {
			parts = append(parts, "--user", FormatShellArg(user))
		}
	}
	parts = append(parts, ShellQuote(dir))
	return strings.Join(parts, " ")
}

func (m *RunnerManager) adoptHostEntries() ([]runnerHostEntry, []string, error) {
	entries, warnings, err := m.collectHosts()
	if err != nil {
		entries = nil
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		seen[entry.mode] = true
	}
	for _, mode := range []string{RunnerModeHost, RunnerModeOffscreen} {
		if seen[mode] {
			continue
		}
		if mode == RunnerModeOffscreen && m.HostFactory == nil &&
			!HasExplicitConfig(m.ConfigPath, m.EnvUser, m.FlagUser) &&
			strings.TrimSpace(m.FlagMode) != RunnerModeOffscreen {
			continue
		}
		host, hostErr := m.hostForMode(mode)
		if hostErr != nil {
			continue
		}
		seen[mode] = true
		entries = append(entries, runnerHostEntry{mode: mode, host: host})
	}
	if len(entries) == 0 {
		if err != nil {
			return nil, warnings, err
		}
		return nil, warnings, errors.New("no reachable runner host")
	}
	return entries, warnings, nil
}

func detectDirOwner(dir string, entries []runnerHostEntry) (runnerHostEntry, bool) {
	clean := filepath.Clean(dir)
	var pathMatches []runnerHostEntry
	for _, entry := range entries {
		home, err := entry.host.HomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			continue
		}
		if pathWithinDir(clean, home) {
			pathMatches = append(pathMatches, entry)
		}
	}
	if len(pathMatches) == 1 {
		return pathMatches[0], true
	}
	if len(pathMatches) > 1 {
		for _, entry := range pathMatches {
			if owner, ok := entry.host.(runnerDirOwnerHost); ok {
				if uid, found := owner.DirOwnerUID(clean); found && uid == entry.host.UID() {
					return entry, true
				}
			}
		}
		return pathMatches[0], true
	}
	for _, entry := range entries {
		owner, ok := entry.host.(runnerDirOwnerHost)
		if !ok {
			continue
		}
		if uid, found := owner.DirOwnerUID(clean); found && uid == entry.host.UID() {
			return entry, true
		}
	}
	return runnerHostEntry{}, false
}

func (m *RunnerManager) DiscoverLegacyRunners() ([]DiscoveredRunner, []string, error) {
	entries, warnings, err := m.collectHosts()
	if err != nil {
		return nil, warnings, err
	}
	managedByDir, usedIDs, managedWarnings := m.collectManagedRefs(entries)
	warnings = append(warnings, managedWarnings...)

	var out []DiscoveredRunner
	seen := map[string]bool{}
	for _, entry := range entries {
		home, err := entry.host.HomeDir()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: home directory: %s", entry.mode, firstLine(err.Error())))
			continue
		}
		pattern := filepath.Join(home, "Library", "LaunchAgents", "actions.runner.*.plist")
		paths, err := entry.host.Glob(pattern)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: scan legacy LaunchAgents: %s", entry.mode, firstLine(err.Error())))
			continue
		}
		sort.Strings(paths)
		for _, path := range paths {
			raw, err := entry.host.ReadFile(path)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: read legacy plist %s: %s", entry.mode, path, firstLine(err.Error())))
				continue
			}
			parsed, err := parseLegacyRunnerPlist(path, raw)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: %v", entry.mode, err))
				continue
			}
			dir := strings.TrimSpace(parsed.RunnerDir)
			if dir == "" {
				warnings = append(warnings, fmt.Sprintf("%s: legacy plist %s has no WorkingDirectory or runsvc ProgramArguments", entry.mode, path))
				continue
			}
			dir = filepath.Clean(dir)
			dedupeKey := entry.mode + "\x00" + dir
			if seen[dedupeKey] {
				continue
			}
			seen[dedupeKey] = true

			item := DiscoveredRunner{
				Mode:            entry.mode,
				User:            entry.host.User(),
				Dir:             dir,
				LegacyPlistPath: path,
				LegacyLabel:     parsed.Label,
			}
			runnerFile := filepath.Join(dir, ".runner")
			if exists, isDir, statErr := entry.host.PathExists(runnerFile); statErr != nil {
				item.Warnings = append(item.Warnings, fmt.Sprintf("stat .runner: %s", firstLine(statErr.Error())))
			} else if !exists || isDir {
				item.Warnings = append(item.Warnings, "missing .runner in runner directory")
			} else if dotRaw, readErr := entry.host.ReadFile(runnerFile); readErr != nil {
				item.Warnings = append(item.Warnings, fmt.Sprintf("read .runner: %s", firstLine(readErr.Error())))
			} else if dot, parseErr := ParseDotRunnerConfig(dotRaw); parseErr != nil {
				item.Warnings = append(item.Warnings, fmt.Sprintf("parse .runner: %v", parseErr))
			} else {
				item.AgentName = dot.AgentName
				item.GitHubURL = dot.GitHubURL
				item.WorkFolder = dot.WorkFolder
			}
			if status, printErr := entry.host.LaunchctlPrint(parsed.Label); printErr != nil {
				item.Warnings = append(item.Warnings, fmt.Sprintf("launchctl print %s: %s", parsed.Label, firstLine(printErr.Error())))
			} else {
				item.Running = status.Running()
				item.PID = status.PID
			}
			if workerPID, busy := entry.host.DetectBusyWorker(dir); busy {
				item.Busy = true
				item.WorkerPID = workerPID
			}
			if managedID, ok := managedByDir[dir]; ok {
				item.AlreadyManaged = true
				item.ManagedID = managedID
			} else {
				base := strings.TrimSpace(item.AgentName)
				if base == "" {
					base = filepath.Base(dir)
				}
				item.SuggestedID = nextUniqueRunnerID(SanitizeRunnerID(base), usedIDs)
				usedIDs[item.SuggestedID] = true
				item.SuggestedAdoptCommand = buildRunnerAdoptCommand(dir, item.SuggestedID, entry.mode, entry.host.User())
			}
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Mode != out[j].Mode {
			return out[i].Mode < out[j].Mode
		}
		if out[i].Dir != out[j].Dir {
			return out[i].Dir < out[j].Dir
		}
		return out[i].LegacyPlistPath < out[j].LegacyPlistPath
	})
	return out, warnings, nil
}

func (m *RunnerManager) ScanLegacyRunners() (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "adopt", Actor: m.actor()}
	discovered, warnings, err := m.DiscoverLegacyRunners()
	rec.Warnings = append(rec.Warnings, warnings...)
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	rec.Discovered = discovered
	unmanaged := 0
	for _, item := range discovered {
		if item.AlreadyManaged {
			continue
		}
		unmanaged++
		actionID := "adopt_" + item.SuggestedID
		if strings.TrimSpace(item.SuggestedID) == "" {
			actionID = fmt.Sprintf("adopt_discovered_%d", unmanaged)
		}
		rec.NextActions = append(rec.NextActions, RunnerAction{
			ID:      actionID,
			Kind:    "confirm_user",
			Summary: fmt.Sprintf("Adopt existing runner at %s (agent %s) in place as %q", item.Dir, runnerDash(item.AgentName), item.SuggestedID),
			Command: item.SuggestedAdoptCommand,
		})
	}
	rec.OK = true
	rec.ExitCode = 0
	rec.Summary = fmt.Sprintf("%d legacy runner(s) discovered, %d unmanaged", len(discovered), unmanaged)
	return rec, nil
}

func (m *RunnerManager) Adopt(opts AdoptOptions) (RunnerReceipt, error) {
	if opts.AllDiscovered {
		return m.adoptAllDiscovered(opts)
	}
	rec := RunnerReceipt{Action: "adopt", DryRun: opts.DryRun, Actor: m.actor()}
	rawDir := strings.TrimSpace(opts.Dir)
	if rawDir == "" {
		return failRunnerReceipt(rec, errors.New("runner directory is required (or use --scan / --all-discovered)"), 2)
	}
	rawDir = ExpandHome(rawDir)
	if !filepath.IsAbs(rawDir) {
		return failRunnerReceipt(rec, fmt.Errorf("runner directory %q must be an absolute path", opts.Dir), 2)
	}
	dir := filepath.Clean(rawDir)
	entries, warnings, err := m.adoptHostEntries()
	rec.Warnings = append(rec.Warnings, warnings...)
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}

	flagMode := strings.TrimSpace(m.FlagMode)
	targetMode := strings.TrimSpace(opts.Mode)
	targetUser := strings.TrimSpace(opts.User)
	var entry runnerHostEntry
	if targetMode != "" || targetUser != "" {
		for _, candidate := range entries {
			if targetMode != "" && candidate.mode != targetMode {
				continue
			}
			if targetUser != "" && strings.TrimSpace(candidate.host.User()) != targetUser {
				continue
			}
			entry = candidate
			break
		}
		if entry.host == nil {
			return failRunnerReceipt(rec, fmt.Errorf("runner host for mode=%q user=%q is unavailable", targetMode, targetUser), 1)
		}
	} else if flagMode != "" {
		if flagMode != RunnerModeHost && flagMode != RunnerModeOffscreen {
			return failRunnerReceipt(rec, fmt.Errorf("invalid --mode %q (expected %q or %q)", flagMode, RunnerModeHost, RunnerModeOffscreen), 2)
		}
		for _, candidate := range entries {
			if candidate.mode == flagMode {
				entry = candidate
				break
			}
		}
		if entry.host == nil {
			return failRunnerReceipt(rec, fmt.Errorf("%s mode host is unavailable", flagMode), 1)
		}
		if owner, ok := detectDirOwner(dir, entries); ok {
			if owner.mode != flagMode {
				return m.adoptModeConflict(rec, dir, entry, owner)
			}
			entry = owner
		}
	} else if owner, ok := detectDirOwner(dir, entries); ok {
		entry = owner
	} else {
		var holders []runnerHostEntry
		for _, candidate := range entries {
			exists, isDir, statErr := candidate.host.PathExists(filepath.Join(dir, ".runner"))
			if statErr == nil && exists && !isDir {
				holders = append(holders, candidate)
			}
		}
		if len(holders) > 0 {
			entry = holders[0]
		} else {
			mode, modeErr := m.resolveMode()
			if modeErr != nil {
				mode = entries[0].mode
			}
			for _, candidate := range entries {
				if candidate.mode == mode {
					entry = candidate
					break
				}
			}
			if entry.host == nil {
				entry = entries[0]
			}
		}
	}
	return m.adoptOne(entry, opts, dir, rec)
}

func (m *RunnerManager) adoptModeConflict(rec RunnerReceipt, dir string, target, owner runnerHostEntry) (RunnerReceipt, error) {
	targetHome, _ := target.host.HomeDir()
	rec.Mode = target.mode
	rec.User = target.host.User()
	rec.UID = target.host.UID()
	rec.HomeDir = targetHome

	var dot DotRunnerConfig
	for _, entry := range []runnerHostEntry{owner, target} {
		if raw, err := entry.host.ReadFile(filepath.Join(dir, ".runner")); err == nil {
			if parsed, parseErr := ParseDotRunnerConfig(raw); parseErr == nil {
				dot = parsed
				break
			}
		}
	}
	url := strings.TrimSpace(dot.GitHubURL)
	if url == "" {
		url = "<url>"
	}
	name := strings.TrimSpace(dot.AgentName)
	if name == "" {
		name = "<name>"
	}
	shellValue := func(s string) string {
		if strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">") {
			return s
		}
		return FormatShellArg(s)
	}
	addCmd := fmt.Sprintf("aquarun runner add --mode %s --url %s --name %s --replace", target.mode, shellValue(url), shellValue(name))
	cleanupID := ""
	if byDir, _, _ := m.collectManagedRefs([]runnerHostEntry{owner, target}); true {
		cleanupID = byDir[filepath.Clean(dir)]
	}
	cleanupCmd := fmt.Sprintf("cd %s && ./svc.sh stop && ./svc.sh uninstall", ShellQuote(dir))
	if cleanupID != "" {
		cleanupCmd = fmt.Sprintf("aquarun runner detach --id %s --force", FormatShellArg(cleanupID))
	}
	rec.NextActions = []RunnerAction{
		{
			ID:      "register_target_user_runner",
			Kind:    "agent_auto",
			Summary: fmt.Sprintf("Register a fresh runner under --mode %s (%s) with --replace; aquarun will not chown %s across users", target.mode, target.host.User(), dir),
			Command: addCmd,
		},
		{
			ID:      "detach_or_remove_old_runner",
			Kind:    "confirm_user",
			Summary: fmt.Sprintf("Then stop and detach/remove the old runner at %s (user %s, mode %s); it is not owned by the requested user", dir, owner.host.User(), owner.mode),
			Command: cleanupCmd,
		},
	}
	rec.Code = "mode_ownership_conflict"
	err := fmt.Errorf("runner directory %q belongs to %s user %q (uid %d), not requested --mode %s user %q (uid %d); aquarun never chowns runner directories across users; register a new runner under --mode %s with --replace, then stop and detach/remove the old runner",
		dir, owner.mode, owner.host.User(), owner.host.UID(), target.mode, target.host.User(), target.host.UID(), target.mode)
	return m.failWithEvent(rec, err, 2)
}

func (m *RunnerManager) findLegacyPlistsForDir(host RunnerHost, home, dir string) ([]legacyPlistRef, []string) {
	cleanDir := filepath.Clean(dir)
	var refs []legacyPlistRef
	seen := map[string]bool{}
	var warnings []string
	addPath := func(path string) {
		path = filepath.Clean(path)
		if seen[path] {
			return
		}
		raw, err := host.ReadFile(path)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("read legacy plist %s: %s", path, firstLine(err.Error())))
			return
		}
		parsed, err := parseLegacyRunnerPlist(path, raw)
		if err != nil {
			warnings = append(warnings, err.Error())
			return
		}
		label := strings.TrimSpace(parsed.Label)
		if label == "" {
			label = strings.TrimSuffix(filepath.Base(path), ".plist")
		}
		seen[path] = true
		refs = append(refs, legacyPlistRef{Path: path, Label: label})
	}

	pattern := filepath.Join(home, "Library", "LaunchAgents", "actions.runner.*.plist")
	paths, globErr := host.Glob(pattern)
	if globErr != nil {
		warnings = append(warnings, fmt.Sprintf("glob legacy LaunchAgents: %s", firstLine(globErr.Error())))
	} else {
		sort.Strings(paths)
		for _, path := range paths {
			raw, err := host.ReadFile(path)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("read legacy plist %s: %s", path, firstLine(err.Error())))
				continue
			}
			parsed, err := parseLegacyRunnerPlist(path, raw)
			if err != nil {
				warnings = append(warnings, err.Error())
				continue
			}
			if parsed.RunnerDir != "" && filepath.Clean(parsed.RunnerDir) == cleanDir {
				addPath(path)
			}
		}
	}

	servicePath := filepath.Join(cleanDir, ".service")
	exists, isDir, statErr := host.PathExists(servicePath)
	if statErr != nil {
		warnings = append(warnings, fmt.Sprintf("stat .service: %s", firstLine(statErr.Error())))
	} else if exists && !isDir {
		raw, readErr := host.ReadFile(servicePath)
		if readErr != nil {
			warnings = append(warnings, fmt.Sprintf("read .service: %s", firstLine(readErr.Error())))
		} else {
			value := strings.TrimSpace(string(raw))
			if idx := strings.IndexAny(value, "\r\n"); idx >= 0 {
				value = strings.TrimSpace(value[:idx])
			}
			if value != "" {
				if value == "~" {
					value = home
				} else if strings.HasPrefix(value, "~/") {
					value = filepath.Join(home, value[2:])
				}
				var candidates []string
				if filepath.IsAbs(value) {
					candidates = append(candidates, value)
					if !strings.HasSuffix(value, ".plist") {
						candidates = append(candidates, value+".plist")
					}
				} else {
					candidates = append(candidates,
						filepath.Join(home, "Library", "LaunchAgents", value),
						filepath.Join(home, "Library", "LaunchAgents", value+".plist"),
					)
				}
				for _, candidate := range candidates {
					if candExists, candIsDir, err := host.PathExists(candidate); err == nil && candExists && !candIsDir {
						addPath(candidate)
						break
					}
				}
			}
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Path < refs[j].Path })
	return refs, warnings
}

func (m *RunnerManager) adoptOne(entry runnerHostEntry, opts AdoptOptions, dir string, rec RunnerReceipt) (RunnerReceipt, error) {
	mode := entry.mode
	host := entry.host
	rec.Mode = mode
	rec.User = host.User()
	rec.UID = host.UID()
	home, err := host.HomeDir()
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	rec.HomeDir = home

	if err := ValidateRunnerDir(dir, home); err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	dirExists, isDir, err := host.PathExists(dir)
	if err != nil {
		return failRunnerReceipt(rec, fmt.Errorf("stat runner directory: %w", err), 1)
	}
	if !dirExists || !isDir {
		return failRunnerReceipt(rec, fmt.Errorf("runner directory does not exist: %s", dir), 1)
	}
	dotPath := filepath.Join(dir, ".runner")
	exists, dotIsDir, err := host.PathExists(dotPath)
	if err != nil {
		return failRunnerReceipt(rec, fmt.Errorf("stat .runner: %w", err), 1)
	}
	if !exists || dotIsDir {
		return failRunnerReceipt(rec, fmt.Errorf("missing .runner in %s; cannot adopt an unregistered directory", dir), 1)
	}
	dotRaw, err := host.ReadFile(dotPath)
	if err != nil {
		return failRunnerReceipt(rec, fmt.Errorf("read %s: %w", dotPath, err), 1)
	}
	dot, err := ParseDotRunnerConfig(dotRaw)
	if err != nil {
		return failRunnerReceipt(rec, fmt.Errorf("parse %s: %w", dotPath, err), 1)
	}
	credPath := filepath.Join(dir, ".credentials")
	credExists, credIsDir, err := host.PathExists(credPath)
	if err != nil {
		return failRunnerReceipt(rec, fmt.Errorf("stat .credentials: %w", err), 1)
	}
	if !credExists || credIsDir {
		return failRunnerReceipt(rec, fmt.Errorf("missing .credentials in %s; runner registration is incomplete", dir), 1)
	}

	entries, entryWarnings, _ := m.adoptHostEntries()
	rec.Warnings = append(rec.Warnings, entryWarnings...)
	managedByDir, usedIDs, managedWarnings := m.collectManagedRefs(entries)
	rec.Warnings = append(rec.Warnings, managedWarnings...)
	cleanDir := filepath.Clean(dir)
	if existing, ok := managedByDir[cleanDir]; ok {
		return failRunnerReceipt(rec, fmt.Errorf("runner directory %q is already managed as runner %q; use 'aquarun runner detach --id %s' first", dir, existing, FormatShellArg(existing)), 1)
	}
	id := strings.TrimSpace(opts.ID)
	if id != "" {
		if err := ValidateRunnerID(id); err != nil {
			return failRunnerReceipt(rec, err, 2)
		}
		if usedIDs[id] {
			return failRunnerReceipt(rec, fmt.Errorf("runner id %q is already managed", id), 1)
		}
	} else {
		base := strings.TrimSpace(dot.AgentName)
		if base == "" {
			base = filepath.Base(dir)
		}
		id = nextUniqueRunnerID(SanitizeRunnerID(base), usedIDs)
	}
	rec.RunnerID = id

	label := RunnerLabelForID(id)
	plistPath := RunnerPlistPath(home, id)
	descriptorPath := RunnerDescriptorPath(home, id)
	for _, check := range []struct {
		path string
		desc string
	}{
		{descriptorPath, "runner id " + id + " already exists"},
		{plistPath, "launch agent plist already exists: " + plistPath},
	} {
		pathExists, _, statErr := host.PathExists(check.path)
		if statErr != nil {
			return failRunnerReceipt(rec, fmt.Errorf("check %s: %w", check.path, statErr), 1)
		}
		if pathExists {
			return failRunnerReceipt(rec, errors.New(check.desc), 1)
		}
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
	minFreeGB := NormalizeHookMinFreeDiskGB(opts.MinFreeDiskGB)

	aquaReady, aquaDetail := host.AquaSessionReady()
	rec.AquaReady = aquaReady
	rec.AquaDetail = aquaDetail
	bootstrapPlanned := !opts.NoStart && (sessionType == RunnerSessionBackground || aquaReady)
	effectiveEnv := mergeEnvMaps(
		BuildRunnerIsolatedEnv(dir, opts.Env, opts.NoIsolateDirs),
		BuildRunnerHookEnv(id, dir, opts.NoJobHooks),
	)

	var workerPID int
	var busy bool
	if opts.Force {
		workerPID, busy = host.DetectBusyWorker(dir)
	} else {
		workerPID, busy = m.waitForWorkerIdle(host, dir, opts.WaitSec)
	}
	if busy && !opts.Force {
		rec.OK = false
		rec.Code = "runner_busy"
		rec.ExitCode = 3
		rec.WorkerPID = workerPID
		rec.Status = RunnerStateRunningBusy
		rec.Error = fmt.Sprintf("runner %q at %s is running an active job (Runner.Worker pid=%d); rerun with --wait <sec> or --force", id, dir, workerPID)
		rec.Runner = &RunnerView{
			ID:          id,
			Dir:         dir,
			Mode:        mode,
			User:        host.User(),
			SessionType: sessionType,
			Label:       label,
			State:       RunnerStateRunningBusy,
			DirExists:   true,
			AgentName:   dot.AgentName,
			GitHubURL:   dot.GitHubURL,
			WorkFolder:  dot.WorkFolder,
			WorkerPID:   workerPID,
		}
		m.appendEvent(&rec, RunnerEvent{
			Action:   "adopt",
			RunnerID: id,
			Mode:     mode,
			User:     host.User(),
			Status:   "busy",
			Message:  rec.Error,
		})
		return rec, fmt.Errorf("%w: runner %q (pid=%d)", ErrRunnerBusy, id, workerPID)
	}
	if busy && opts.Force {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("forcing adopt while Runner.Worker pid=%d is active", workerPID))
	}

	legacyRefs, legacyWarnings := m.findLegacyPlistsForDir(host, home, dir)
	rec.Warnings = append(rec.Warnings, legacyWarnings...)

	type legacyPlan struct {
		ref        legacyPlistRef
		raw        []byte
		backupPath string
		wasRunning bool
	}
	plans := make([]legacyPlan, 0, len(legacyRefs))
	ts := m.now().Unix()
	for _, ref := range legacyRefs {
		raw, err := host.ReadFile(ref.Path)
		if err != nil {
			return failRunnerReceipt(rec, fmt.Errorf("read legacy plist %s: %w", ref.Path, err), 1)
		}
		ldStatus, _ := host.LaunchctlPrint(ref.Label)
		backupPath := filepath.Join(RunnerBackupPlistsDir(home), filepath.Base(ref.Path)+"."+strconv.FormatInt(ts, 10))
		plans = append(plans, legacyPlan{ref: ref, raw: raw, backupPath: backupPath, wasRunning: ldStatus.Running()})
	}
	legacyBackupPrimary := ""
	legacyOrigPrimary := ""
	if len(plans) > 0 {
		legacyBackupPrimary = plans[0].backupPath
		legacyOrigPrimary = plans[0].ref.Path
	}

	serviceMarkerPath := filepath.Join(dir, ".service")
	serviceMarkerExists, serviceMarkerIsDir, err := host.PathExists(serviceMarkerPath)
	if err != nil {
		return failRunnerReceipt(rec, fmt.Errorf("stat .service: %w", err), 1)
	}
	hasServiceMarker := serviceMarkerExists && !serviceMarkerIsDir
	var serviceMarkerRaw []byte
	serviceBackupPath := ""
	if hasServiceMarker {
		serviceMarkerRaw, err = host.ReadFile(serviceMarkerPath)
		if err != nil {
			return failRunnerReceipt(rec, fmt.Errorf("read .service: %w", err), 1)
		}
		serviceBackupPath = filepath.Join(RunnerBackupPlistsDir(home), "service."+id+"."+strconv.FormatInt(ts, 10))
	}

	rollbackCmd := "aquarun runner detach --id " + FormatShellArg(id)
	if legacyBackupPrimary != "" || serviceBackupPath != "" {
		rollbackCmd += " --restore-legacy"
	}
	rec.RollbackCommand = rollbackCmd

	runsvcDst := filepath.Join(dir, "runsvc.sh")
	runsvcExists, runsvcIsDir, err := host.PathExists(runsvcDst)
	if err != nil {
		return failRunnerReceipt(rec, fmt.Errorf("stat runsvc.sh: %w", err), 1)
	}
	needRunsvcCopy := !runsvcExists || runsvcIsDir

	if opts.DryRun {
		planned := make([]RunnerChange, 0, 12)
		for _, plan := range plans {
			planned = append(planned,
				RunnerChange{Kind: "launchd", Action: "stop", Target: plan.ref.Label, Summary: fmt.Sprintf("Would boot out legacy LaunchAgent %s (%s)", plan.ref.Label, plan.ref.Path)},
				RunnerChange{Kind: "plist", Action: "backup", Target: plan.backupPath, Summary: fmt.Sprintf("Would back up legacy plist %s", plan.ref.Path)},
				RunnerChange{Kind: "plist", Action: "delete", Target: plan.ref.Path, Summary: "Would remove legacy plist from LaunchAgents to avoid duplicate locks"},
			)
		}
		if hasServiceMarker {
			planned = append(planned,
				RunnerChange{Kind: "file", Action: "backup", Target: serviceBackupPath, Summary: "Would back up legacy .service marker"},
				RunnerChange{Kind: "file", Action: "delete", Target: serviceMarkerPath, Summary: "Would remove legacy .service marker so config.sh remove can succeed"},
			)
		}
		if needRunsvcCopy {
			planned = append(planned, RunnerChange{Kind: "file", Action: "copy", Target: runsvcDst, Summary: "Would copy bin/runsvc.sh to runsvc.sh (0755)"})
		} else {
			planned = append(planned, RunnerChange{Kind: "file", Action: "retain", Target: runsvcDst, Summary: "Would keep existing runsvc.sh"})
		}
		planned = append(planned, RunnerChange{Kind: "file", Action: "write", Target: filepath.Join(dir, ".path"), Summary: "Would write .path"})
		if !opts.NoIsolateDirs {
			planned = append(planned, RunnerChange{Kind: "dir", Action: "create", Target: RunnerIsolatedRootDir(dir), Summary: "Would create isolated tmp/cache directories (0700)"})
		}
		if !opts.NoJobHooks {
			planned = append(planned, RunnerChange{Kind: "hook", Action: "write", Target: RunnerHooksDir(dir), Summary: "Would write Pre/Post-Job hygiene hook scripts (0755)"})
		}
		if len(opts.Env) > 0 || !opts.NoIsolateDirs || !opts.NoJobHooks {
			planned = append(planned, RunnerChange{Kind: "file", Action: "write", Target: filepath.Join(dir, ".env"), Summary: "Would preserve existing .env and merge --env overrides (0600)"})
		}
		planned = append(planned,
			RunnerChange{Kind: "plist", Action: "write", Target: plistPath, Summary: fmt.Sprintf("Would write LaunchAgent plist (%s, %s)", sessionType, runnerPlistQoSSummary(qos))},
			RunnerChange{Kind: "descriptor", Action: "write", Target: descriptorPath, Summary: "Would write thin runner descriptor (0600, adopted=true)"},
		)
		switch {
		case opts.NoStart:
			planned = append(planned, RunnerChange{Kind: "launchd", Action: "skip", Target: label, Summary: "Would skip LaunchAgent bootstrap (--no-start)"})
			rec.Status = RunnerStateStopped
		case bootstrapPlanned:
			planned = append(planned, RunnerChange{Kind: "launchd", Action: "start", Target: label, Summary: "Would bootstrap LaunchAgent (expected state: running)"})
			rec.Status = "running"
		default:
			planned = append(planned, RunnerChange{Kind: "launchd", Action: "defer", Target: label, Summary: "Would defer bootstrap until Aqua session is ready (pending_aqua)"})
			rec.Status = RunnerStatePendingAqua
		}
		rec.PlannedChanges = planned
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = fmt.Sprintf("dry-run: would adopt existing runner %q at %s in %s mode", id, dir, mode)
		return rec, nil
	}

	changes := make([]RunnerChange, 0, 14)
	changes = append(changes, RunnerChange{Kind: "dir", Action: "adopt", Target: dir, Summary: "Adopted existing runner directory in place (no chown)"})

	var stopped []legacyPlan
	var removed []legacyPlan
	serviceRemoved := false
	newPlistWritten := false
	descriptorWritten := false
	bootstrapAttempted := false
	restoreLegacy := func() {
		if bootstrapAttempted {
			_ = host.LaunchctlBootout(label, plistPath)
		}
		if newPlistWritten {
			_ = host.Remove(plistPath)
		}
		if descriptorWritten {
			_ = host.Remove(descriptorPath)
		}
		if serviceRemoved {
			_ = host.WriteFile(serviceMarkerPath, serviceMarkerRaw, 0o644)
		}
		for i := len(removed) - 1; i >= 0; i-- {
			_ = host.WriteFile(removed[i].ref.Path, removed[i].raw, 0o644)
		}
		for i := len(stopped) - 1; i >= 0; i-- {
			if stopped[i].wasRunning {
				_ = bootstrapLaunchAgentWithRetry(host, stopped[i].ref.Label, stopped[i].ref.Path, m.sleep)
			}
		}
	}
	abort := func(cause error) (RunnerReceipt, error) {
		restoreLegacy()
		rec.Changes = changes
		return m.failWithEvent(rec, fmt.Errorf("%w (rolled back legacy runner state)", cause), 1)
	}
	if !opts.NoIsolateDirs {
		if err := EnsureRunnerIsolatedDirs(host, dir); err != nil {
			return abort(fmt.Errorf("create isolated runner directories: %w", err))
		}
		changes = append(changes, RunnerChange{Kind: "dir", Action: "create", Target: RunnerIsolatedRootDir(dir), Summary: "Created isolated tmp/cache directories (0700)"})
	}
	if !opts.NoJobHooks {
		hookBin, binErr := resolveHookBinary(host, dir, m.AquarunBin)
		if binErr != nil {
			return abort(fmt.Errorf("resolve hook binary: %w", binErr))
		}
		if hookErr := EnsureRunnerHookScripts(host, hookBin, id, dir, sessionType, minFreeGB); hookErr != nil {
			return abort(fmt.Errorf("write runner hook scripts: %w", hookErr))
		}
		changes = append(changes, RunnerChange{Kind: "hook", Action: "write", Target: RunnerHooksDir(dir), Summary: "Wrote Pre/Post-Job hygiene hook scripts (0755)"})
	}

	for _, plan := range plans {
		if err := host.LaunchctlBootout(plan.ref.Label, plan.ref.Path); err != nil {
			return abort(fmt.Errorf("stop legacy LaunchAgent %s: %w", plan.ref.Label, err))
		}
		stopped = append(stopped, plan)
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "stop", Target: plan.ref.Label, Summary: fmt.Sprintf("Booted out legacy LaunchAgent (%s)", plan.ref.Path)})
	}
	if len(plans) > 0 || hasServiceMarker {
		if err := host.MkdirAll(RunnerBackupPlistsDir(home), 0o700); err != nil {
			return abort(fmt.Errorf("create legacy plist backup directory: %w", err))
		}
	}
	for _, plan := range plans {
		if err := host.WriteFile(plan.backupPath, plan.raw, 0o600); err != nil {
			return abort(fmt.Errorf("back up legacy plist %s: %w", plan.ref.Path, err))
		}
		changes = append(changes, RunnerChange{Kind: "plist", Action: "backup", Target: plan.backupPath, Summary: fmt.Sprintf("Backed up legacy plist %s", plan.ref.Path)})
	}
	for _, plan := range plans {
		if err := host.Remove(plan.ref.Path); err != nil {
			return abort(fmt.Errorf("remove legacy plist %s: %w", plan.ref.Path, err))
		}
		removed = append(removed, plan)
		changes = append(changes, RunnerChange{Kind: "plist", Action: "delete", Target: plan.ref.Path, Summary: "Removed legacy plist from LaunchAgents to avoid duplicate locks"})
	}
	if hasServiceMarker {
		if err := host.WriteFile(serviceBackupPath, serviceMarkerRaw, 0o600); err != nil {
			return abort(fmt.Errorf("back up .service marker: %w", err))
		}
		changes = append(changes, RunnerChange{Kind: "file", Action: "backup", Target: serviceBackupPath, Summary: "Backed up legacy .service marker"})
		if err := host.Remove(serviceMarkerPath); err != nil {
			return abort(fmt.Errorf("remove .service marker: %w", err))
		}
		serviceRemoved = true
		changes = append(changes, RunnerChange{Kind: "file", Action: "delete", Target: serviceMarkerPath, Summary: "Removed legacy .service marker"})
	}

	if needRunsvcCopy {
		src := filepath.Join(dir, "bin", "runsvc.sh")
		srcExists, srcIsDir, statErr := host.PathExists(src)
		if statErr != nil {
			return abort(fmt.Errorf("stat %s: %w", src, statErr))
		}
		if !srcExists || srcIsDir {
			return abort(fmt.Errorf("cannot adopt %s: runsvc.sh is missing and %s does not exist", dir, src))
		}
		data, readErr := host.ReadFile(src)
		if readErr != nil {
			return abort(fmt.Errorf("read %s: %w", src, readErr))
		}
		if writeErr := host.WriteFile(runsvcDst, data, 0o755); writeErr != nil {
			return abort(fmt.Errorf("copy runsvc.sh: %w", writeErr))
		}
		changes = append(changes, RunnerChange{Kind: "file", Action: "copy", Target: runsvcDst, Summary: "Copied bin/runsvc.sh to runsvc.sh (0755)"})
	} else {
		changes = append(changes, RunnerChange{Kind: "file", Action: "retain", Target: runsvcDst, Summary: "Kept existing runsvc.sh"})
	}

	envPath := filepath.Join(dir, ".env")
	existingEnv := ""
	if raw, readErr := host.ReadFile(envPath); readErr == nil {
		existingEnv = string(raw)
	}
	envAdditions := mergeEnvMaps(
		AdoptIsolatedEnvAdditions(existingEnv, opts.Env, dir, opts.NoIsolateDirs),
		BuildRunnerHookEnv(id, dir, opts.NoJobHooks),
	)
	if existingEnv != "" || len(envAdditions) > 0 {
		merged := MergeDotEnv(existingEnv, envAdditions)
		if writeErr := host.WriteFile(envPath, []byte(merged), 0o600); writeErr != nil {
			return abort(fmt.Errorf("write .env: %w", writeErr))
		}
		changes = append(changes, RunnerChange{Kind: "file", Action: "write", Target: envPath, Summary: "Preserved existing .env and merged --env overrides (0600)"})
	}
	pathFile := filepath.Join(dir, ".path")
	existingDotPath := ""
	if raw, readErr := host.ReadFile(pathFile); readErr == nil {
		existingDotPath = string(raw)
	}
	mergedDotPath := MergeRunnerDotPath(existingDotPath, home, opts.ExtraPaths)
	if writeErr := host.WriteFile(pathFile, []byte(mergedDotPath+"\n"), 0o644); writeErr != nil {
		return abort(fmt.Errorf("write .path: %w", writeErr))
	}
	changes = append(changes, RunnerChange{Kind: "file", Action: "write", Target: pathFile, Summary: "Preserved and updated .path"})

	if mkErr := host.MkdirAll(filepath.Dir(plistPath), 0o755); mkErr != nil {
		return abort(fmt.Errorf("create LaunchAgents directory: %w", mkErr))
	}
	plistBytes := BuildRunnerLaunchAgentPlist(RunnerPlistSpec{
		ID:          id,
		Label:       label,
		RunnerDir:   dir,
		HomeDir:     home,
		SessionType: sessionType,
		QoS:         qos,
		ExtraPaths:  opts.ExtraPaths,
		Env:         effectiveEnv,
		LogPath:     filepath.Join(dir, "_diag", "aquarun-launchd.log"),
	})
	if writeErr := host.WriteFile(plistPath, plistBytes, 0o644); writeErr != nil {
		return abort(fmt.Errorf("write LaunchAgent plist: %w", writeErr))
	}
	newPlistWritten = true
	changes = append(changes, RunnerChange{Kind: "plist", Action: "write", Target: plistPath, Summary: fmt.Sprintf("Wrote LaunchAgent plist (%s, %s)", sessionType, runnerPlistQoSSummary(qos))})

	record := RunnerRecord{
		ID:                  id,
		Dir:                 dir,
		Mode:                mode,
		User:                host.User(),
		SessionType:         sessionType,
		QoS:                 qos,
		Label:               label,
		Adopted:             true,
		LegacyPlistBackup:   legacyBackupPrimary,
		LegacyPlistOrigPath: legacyOrigPrimary,
		LegacyServiceBackup: serviceBackupPath,
		ExtraPaths:          cleanExtraPaths(opts.ExtraPaths),
		Env:                 opts.Env,
		NoIsolateDirs:       opts.NoIsolateDirs,
		NoJobHooks:          opts.NoJobHooks,
		MinFreeDiskGB:       minFreeGB,
		ManualStopped:       opts.NoStart,
		CreatedAt:           m.now().UTC().Format(time.RFC3339),
	}
	if writeErr := WriteRunnerRecord(host, home, record); writeErr != nil {
		return abort(fmt.Errorf("write runner descriptor: %w", writeErr))
	}
	descriptorWritten = true
	changes = append(changes, RunnerChange{Kind: "descriptor", Action: "write", Target: descriptorPath, Summary: "Wrote thin runner descriptor (0600, adopted=true)"})

	pendingAqua := false
	switch {
	case opts.NoStart:
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "skip", Target: label, Summary: "Skipped LaunchAgent bootstrap (--no-start)"})
	case !bootstrapPlanned:
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "defer", Target: label, Summary: "Deferred LaunchAgent bootstrap until Aqua session is ready (pending_aqua)"})
		pendingAqua = true
	default:
		bootstrapAttempted = true
		if bootErr := bootstrapLaunchAgentWithRetry(host, label, plistPath, m.sleep); bootErr != nil {
			return abort(fmt.Errorf("bootstrap launch agent: %w", bootErr))
		}
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "start", Target: label, Summary: "Bootstrapped LaunchAgent"})
	}

	rec.Changes = changes
	rec.RollbackCommand = rollbackCmd
	view := m.inspectRunner(entry, record, home, aquaReady, false)
	if pendingAqua {
		view.State = RunnerStatePendingAqua
	}
	rec.Runner = &view
	rec.Status = view.State
	rec.OK = true
	rec.ExitCode = 0
	if pendingAqua {
		rec.Code = RunnerStatePendingAqua
		rec.NextActions = append(rec.NextActions, m.pendingAquaActions(mode, host.User(), id)...)
	}
	rec.Summary = fmt.Sprintf("Adopted existing runner %q at %s in %s mode (%s)", id, dir, mode, rec.Status)
	m.appendEvent(&rec, RunnerEvent{
		Action:   "adopt",
		RunnerID: id,
		Mode:     mode,
		User:     host.User(),
		Status:   rec.Status,
		Message:  rec.Summary,
	})
	m.rememberOffscreenUser(&rec, mode, host.User())
	return rec, nil
}

func (m *RunnerManager) adoptAllDiscovered(opts AdoptOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "adopt", DryRun: opts.DryRun, Actor: m.actor()}
	discovered, warnings, err := m.DiscoverLegacyRunners()
	rec.Warnings = append(rec.Warnings, warnings...)
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	var candidates []DiscoveredRunner
	for _, item := range discovered {
		if !item.AlreadyManaged {
			candidates = append(candidates, item)
		}
	}
	rec.Discovered = candidates
	if len(candidates) == 0 {
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = "no unmanaged legacy runners discovered"
		return rec, nil
	}
	entries, entryWarnings, entryErr := m.adoptHostEntries()
	rec.Warnings = append(rec.Warnings, entryWarnings...)
	if entryErr != nil {
		return failRunnerReceipt(rec, entryErr, 1)
	}

	ok := true
	exitCode := 0
	var errs []string
	for _, item := range candidates {
		var entry runnerHostEntry
		for _, candidate := range entries {
			if candidate.mode != item.Mode {
				continue
			}
			if itemUser := strings.TrimSpace(item.User); itemUser != "" && strings.TrimSpace(candidate.host.User()) != itemUser {
				continue
			}
			entry = candidate
			break
		}
		if entry.host == nil {
			ok = false
			if exitCode == 0 {
				exitCode = 1
			}
			errs = append(errs, fmt.Sprintf("%s: %s mode host unavailable", item.Dir, item.Mode))
			continue
		}
		subOpts := opts
		subOpts.AllDiscovered = false
		subOpts.Dir = item.Dir
		subOpts.ID = strings.TrimSpace(item.SuggestedID)
		if subOpts.ID == "" {
			subOpts.ID = strings.TrimSpace(opts.ID)
		}
		subRec := RunnerReceipt{Action: "adopt", DryRun: opts.DryRun, Actor: m.actor()}
		sub, subErr := m.adoptOne(entry, subOpts, filepath.Clean(item.Dir), subRec)
		rec.Changes = append(rec.Changes, sub.Changes...)
		rec.PlannedChanges = append(rec.PlannedChanges, sub.PlannedChanges...)
		rec.NextActions = append(rec.NextActions, sub.NextActions...)
		rec.Warnings = append(rec.Warnings, sub.Warnings...)
		if sub.Runner != nil {
			rec.Runners = append(rec.Runners, *sub.Runner)
		}
		if subErr != nil || !sub.OK {
			ok = false
			if sub.Code == "runner_busy" {
				rec.Code = "runner_busy"
				exitCode = 3
			} else if exitCode == 0 {
				exitCode = sub.ExitCode
				if exitCode == 0 {
					exitCode = 1
				}
			}
			msg := sub.Error
			if msg == "" && subErr != nil {
				msg = subErr.Error()
			}
			if msg == "" {
				msg = "adopt failed"
			}
			errs = append(errs, fmt.Sprintf("%s: %s", item.Dir, msg))
		}
	}
	if ok {
		rec.OK = true
		rec.ExitCode = 0
		if opts.DryRun {
			rec.Summary = fmt.Sprintf("dry-run: would adopt %d legacy runner(s)", len(candidates))
		} else {
			rec.Summary = fmt.Sprintf("adopted %d legacy runner(s)", len(rec.Runners))
		}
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

func legacyRestorePath(home string, rec RunnerRecord) string {
	if path := strings.TrimSpace(rec.LegacyPlistOrigPath); path != "" {
		return filepath.Clean(path)
	}
	base := filepath.Base(strings.TrimSpace(rec.LegacyPlistBackup))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	if idx := strings.LastIndex(base, "."); idx > 0 {
		if _, err := strconv.ParseInt(base[idx+1:], 10, 64); err == nil {
			base = base[:idx]
		}
	}
	return filepath.Join(home, "Library", "LaunchAgents", base)
}

func (m *RunnerManager) legacyPendingAquaActions(mode, user, plistPath, label string, uid int) []RunnerAction {
	var actions []RunnerAction
	if mode == RunnerModeOffscreen {
		actions = append(actions, RunnerAction{
			ID:      "connect_aqua",
			Kind:    "user_gui",
			Summary: fmt.Sprintf("Connect the offscreen Aqua desktop for %q (run 'aquarun connect'), then bootstrap restored legacy LaunchAgent %q", user, label),
			Command: BuildConnectCommand(user, m.ConfigPath),
		})
	} else {
		actions = append(actions, RunnerAction{
			ID:      "login_gui",
			Kind:    "user_gui",
			Summary: fmt.Sprintf("Log into the macOS GUI session for %q so restored legacy LaunchAgent %q can start", user, label),
		})
	}
	actions = append(actions, RunnerAction{
		ID:      "bootstrap_legacy",
		Kind:    "agent_auto",
		Summary: fmt.Sprintf("Bootstrap restored legacy LaunchAgent %q", label),
		Command: fmt.Sprintf("launchctl bootstrap gui/%d %s", uid, ShellQuote(plistPath)),
	})
	return actions
}

func (m *RunnerManager) Detach(id string, opts DetachOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "detach", DryRun: opts.DryRun, Actor: m.actor(), RunnerID: strings.TrimSpace(id)}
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
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("forcing detach while Runner.Worker pid=%d is active", workerPID))
		}
	}

	restoreRequested := opts.RestoreLegacy && strings.TrimSpace(loc.record.LegacyPlistBackup) != ""
	restoreServiceRequested := opts.RestoreLegacy && dirExists && strings.TrimSpace(loc.record.LegacyServiceBackup) != ""
	var restoreServiceRaw []byte
	if restoreServiceRequested {
		raw, readErr := loc.entry.host.ReadFile(loc.record.LegacyServiceBackup)
		if readErr != nil {
			return m.failWithEvent(rec, fmt.Errorf("read legacy .service backup %s: %w", loc.record.LegacyServiceBackup, readErr), 1)
		}
		restoreServiceRaw = raw
	}
	restorePath := ""
	var restoreRaw []byte
	restoreLabel := ""
	if restoreRequested {
		restorePath = legacyRestorePath(loc.home, loc.record)
		if strings.TrimSpace(restorePath) == "" {
			return failRunnerReceipt(rec, fmt.Errorf("cannot derive legacy plist restore path from backup %q", loc.record.LegacyPlistBackup), 1)
		}
		raw, readErr := loc.entry.host.ReadFile(loc.record.LegacyPlistBackup)
		if readErr != nil {
			return m.failWithEvent(rec, fmt.Errorf("read legacy plist backup %s: %w", loc.record.LegacyPlistBackup, readErr), 1)
		}
		restoreRaw = raw
		if parsed, parseErr := parseLegacyRunnerPlist(restorePath, raw); parseErr == nil {
			restoreLabel = strings.TrimSpace(parsed.Label)
		}
		if restoreLabel == "" {
			restoreLabel = strings.TrimSuffix(filepath.Base(restorePath), ".plist")
		}
	} else if opts.RestoreLegacy && !restoreServiceRequested {
		rec.Warnings = append(rec.Warnings, "no legacy plist backup recorded for runner; --restore-legacy skipped")
	}

	rec.RollbackCommand = buildRunnerAdoptCommand(loc.record.Dir, id, loc.entry.mode, loc.entry.host.User())

	if opts.DryRun {
		planned := make([]RunnerChange, 0, 8)
		if status.Loaded || status.Running() || plistExists {
			planned = append(planned, RunnerChange{Kind: "launchd", Action: "stop", Target: label, Summary: fmt.Sprintf("Would boot out LaunchAgent %s", label)})
		}
		if plistExists {
			planned = append(planned, RunnerChange{Kind: "plist", Action: "delete", Target: plistPath, Summary: "Would delete aquarun LaunchAgent plist"})
		}
		planned = append(planned, RunnerChange{Kind: "descriptor", Action: "delete", Target: descriptorPath, Summary: "Would delete runner descriptor (runner directory and .runner retained)"})
		if restoreServiceRequested {
			planned = append(planned, RunnerChange{Kind: "file", Action: "restore", Target: filepath.Join(loc.record.Dir, ".service"), Summary: fmt.Sprintf("Would restore legacy .service marker from %s", loc.record.LegacyServiceBackup)})
		}
		if restoreRequested {
			planned = append(planned, RunnerChange{Kind: "plist", Action: "restore", Target: restorePath, Summary: fmt.Sprintf("Would restore legacy plist from %s", loc.record.LegacyPlistBackup)})
			if loc.aquaReady {
				planned = append(planned, RunnerChange{Kind: "launchd", Action: "start", Target: restoreLabel, Summary: "Would bootstrap restored legacy LaunchAgent"})
			} else {
				planned = append(planned, RunnerChange{Kind: "launchd", Action: "defer", Target: restoreLabel, Summary: "Would defer legacy LaunchAgent bootstrap until Aqua session is ready (pending_aqua)"})
				rec.Status = RunnerStatePendingAqua
			}
		}
		rec.PlannedChanges = planned
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = fmt.Sprintf("dry-run: would detach runner %q (runner directory retained)", id)
		return rec, nil
	}

	changes := make([]RunnerChange, 0, 8)
	if status.Loaded || status.Running() || plistExists {
		if err := loc.entry.host.LaunchctlBootout(label, plistPath); err != nil {
			return m.failWithEvent(rec, err, 1)
		}
		changes = append(changes, RunnerChange{Kind: "launchd", Action: "stop", Target: label, Summary: "Booted out LaunchAgent"})
	}
	if err := loc.entry.host.Remove(plistPath); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, fmt.Errorf("remove LaunchAgent plist: %w", err), 1)
	}
	if plistExists {
		changes = append(changes, RunnerChange{Kind: "plist", Action: "delete", Target: plistPath, Summary: "Deleted aquarun LaunchAgent plist"})
	}
	if err := loc.entry.host.Remove(descriptorPath); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, fmt.Errorf("remove runner descriptor: %w", err), 1)
	}
	changes = append(changes, RunnerChange{Kind: "descriptor", Action: "delete", Target: descriptorPath, Summary: "Deleted runner descriptor (runner directory and .runner retained)"})

	pendingAqua := false
	if restoreServiceRequested {
		svcPath := filepath.Join(loc.record.Dir, ".service")
		if err := loc.entry.host.WriteFile(svcPath, restoreServiceRaw, 0o644); err != nil {
			rec.Changes = changes
			return m.failWithEvent(rec, fmt.Errorf("restore legacy .service marker %s: %w", svcPath, err), 1)
		}
		changes = append(changes, RunnerChange{Kind: "file", Action: "restore", Target: svcPath, Summary: fmt.Sprintf("Restored legacy .service marker from %s", loc.record.LegacyServiceBackup)})
	}
	if restoreRequested {
		if err := loc.entry.host.WriteFile(restorePath, restoreRaw, 0o644); err != nil {
			rec.Changes = changes
			return m.failWithEvent(rec, fmt.Errorf("restore legacy plist %s: %w", restorePath, err), 1)
		}
		changes = append(changes, RunnerChange{Kind: "plist", Action: "restore", Target: restorePath, Summary: fmt.Sprintf("Restored legacy plist from %s", loc.record.LegacyPlistBackup)})
		if loc.aquaReady {
			if err := bootstrapLaunchAgentWithRetry(loc.entry.host, restoreLabel, restorePath, m.sleep); err != nil {
				rec.Changes = changes
				return m.failWithEvent(rec, fmt.Errorf("bootstrap restored legacy LaunchAgent: %w", err), 1)
			}
			changes = append(changes, RunnerChange{Kind: "launchd", Action: "start", Target: restoreLabel, Summary: "Bootstrapped restored legacy LaunchAgent"})
		} else {
			pendingAqua = true
			changes = append(changes, RunnerChange{Kind: "launchd", Action: "defer", Target: restoreLabel, Summary: "Deferred legacy LaunchAgent bootstrap until Aqua session is ready (pending_aqua)"})
		}
	}

	rec.Changes = changes
	rec.Status = "detached"
	if pendingAqua {
		rec.Status = RunnerStatePendingAqua
		rec.NextActions = append(rec.NextActions, m.legacyPendingAquaActions(loc.entry.mode, loc.entry.host.User(), restorePath, restoreLabel, loc.entry.host.UID())...)
	}
	rec.OK = true
	rec.ExitCode = 0
	if restoreRequested {
		rec.Summary = fmt.Sprintf("Runner %q detached (runner directory retained; legacy LaunchAgent restored)", id)
		if pendingAqua {
			rec.Summary += " — pending_aqua"
		}
	} else {
		rec.Summary = fmt.Sprintf("Runner %q detached (runner directory and .runner retained)", id)
	}
	m.appendEvent(&rec, RunnerEvent{
		Action:   "detach",
		RunnerID: id,
		Mode:     loc.entry.mode,
		User:     loc.entry.host.User(),
		Status:   rec.Status,
		Message:  rec.Summary,
	})
	return rec, nil
}
