package aquarun

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

func redactURLCredentials(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw
	}
	if idx := strings.Index(trimmed, "://"); idx >= 0 {
		rest := trimmed[idx+3:]
		if at := strings.Index(rest, "@"); at >= 0 {
			if slash := strings.Index(rest, "/"); slash < 0 || at < slash {
				return trimmed[:idx+3] + "[REDACTED]@" + rest[at+1:]
			}
		}
		return trimmed
	}
	if at := strings.Index(trimmed, "@"); at > 0 {
		rest := trimmed[at+1:]
		if colon := strings.Index(rest, ":"); colon > 0 {
			userinfo := trimmed[:at]
			if userinfo != "git" || strings.Contains(userinfo, ":") {
				return "[REDACTED]@" + rest
			}
		}
	}
	return trimmed
}

func urlParseReason(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err
	}
	return err
}

func NormalizeRunnerTargetInput(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("GitHub runner target must not be empty")
	}
	redacted := redactURLCredentials(raw)
	lower := strings.ToLower(s)
	var candidate string
	switch {
	case strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://"):
		candidate = s
	case strings.HasPrefix(lower, "ssh://"):
		u, err := url.Parse(s)
		if err != nil {
			return "", fmt.Errorf("invalid SSH GitHub URL %q: %w", redacted, urlParseReason(err))
		}
		if u.User != nil {
			if name := u.User.Username(); name != "" && !strings.EqualFold(name, "git") {
				return "", fmt.Errorf("invalid SSH GitHub URL %q: expected user 'git'", redacted)
			}
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("invalid SSH GitHub URL %q: query strings and fragments are not allowed", redacted)
		}
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		path := cleanRunnerTargetPath(u.Path)
		if host == "" || !strings.Contains(path, "/") {
			return "", fmt.Errorf("invalid SSH GitHub URL %q: expected ssh://git@<host>/owner/repo", redacted)
		}
		candidate = "https://" + host + "/" + path
	case strings.Contains(s, "://"):
		return "", fmt.Errorf("unsupported GitHub target URL %q: only https URLs are supported", redacted)
	case strings.Contains(s, "@") && strings.Contains(s, ":"):
		at := strings.Index(s, "@")
		rest := s[at+1:]
		colon := strings.Index(rest, ":")
		if at <= 0 || colon <= 0 {
			return "", fmt.Errorf("invalid GitHub remote %q: expected git@<host>:owner/repo", redacted)
		}
		host := rest[:colon]
		path := cleanRunnerTargetPath(rest[colon+1:])
		if strings.ContainsAny(host, "/\\@") || !strings.Contains(path, "/") {
			return "", fmt.Errorf("invalid GitHub remote %q: expected git@<host>:owner/repo", redacted)
		}
		candidate = "https://" + strings.ToLower(host) + "/" + path
	default:
		if strings.Contains(s, ":") {
			return "", fmt.Errorf("invalid GitHub target %q: expected owner/repo, enterprises/<slug>, or a GitHub URL", redacted)
		}
		path := cleanRunnerTargetPath(s)
		segs := strings.Split(path, "/")
		if len(segs) != 2 || segs[0] == "" || segs[1] == "" {
			return "", fmt.Errorf("invalid GitHub target %q: expected owner/repo, enterprises/<slug>, or a GitHub URL", redacted)
		}
		candidate = "https://github.com/" + path
	}
	target, err := ParseGitHubRunnerURL(candidate)
	if err != nil {
		return "", err
	}
	return target.URL, nil
}

func cleanRunnerTargetPath(raw string) string {
	p := strings.Trim(strings.TrimSpace(raw), "/")
	if strings.HasSuffix(strings.ToLower(p), ".git") {
		p = p[:len(p)-4]
	}
	return strings.Trim(p, "/")
}

func ResolveGitRemoteURL(dir, remoteName string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", errors.New("git directory must not be empty")
	}
	remote := strings.TrimSpace(remoteName)
	if remote == "" {
		remote = "origin"
	}
	read := func(name string) (string, error) {
		out, err := exec.Command("git", "-C", dir, "remote", "get-url", name).Output()
		if err != nil {
			return "", err
		}
		u := strings.TrimSpace(string(out))
		if u == "" {
			return "", fmt.Errorf("git remote %q in %s has an empty URL", name, dir)
		}
		return u, nil
	}
	if u, err := read(remote); err == nil {
		return u, nil
	} else if remote != "origin" {
		return "", fmt.Errorf("git remote %q not found in %s; pass owner/repo or --url", remote, dir)
	}
	out, err := exec.Command("git", "-C", dir, "remote").Output()
	if err != nil {
		return "", fmt.Errorf("list git remotes in %s: %w", dir, err)
	}
	var remotes []string
	for _, line := range strings.Split(string(out), "\n") {
		if name := strings.TrimSpace(line); name != "" {
			remotes = append(remotes, name)
		}
	}
	switch len(remotes) {
	case 0:
		return "", fmt.Errorf("no git remotes found in %s; pass owner/repo or --url", dir)
	case 1:
		u, err := read(remotes[0])
		if err != nil {
			return "", fmt.Errorf("read git remote %q in %s: %w", remotes[0], dir, err)
		}
		return u, nil
	default:
		return "", fmt.Errorf("no 'origin' git remote in %s and multiple remotes exist (%s); pass owner/repo, --url, or --remote-name", dir, strings.Join(remotes, ", "))
	}
}

type UpOptions struct {
	URL, RemoteName, ID, Name, RunnerGroup, WorkFolder, Dir, SessionType, QoS, Version, NotifyCmd string
	Labels, ExtraPaths                                                                            []string
	Env                                                                                           map[string]string
	TokenOptions                                                                                  TokenOptions
	Ephemeral, Replace, DisableUpdate, NoAdopt, NoConnect, NoIsolateDirs, NoJobHooks, DryRun      bool
	JobHooksExplicit                                                                              bool
	MinFreeDiskGB                                                                                 int
	KeepAwake, AquaWatchdog                                                                       *bool
	WaitOnlineSec                                                                                 int
}

func (m *RunnerManager) cwd() (string, error) {
	if m.CwdFn != nil {
		return m.CwdFn()
	}
	return os.Getwd()
}

func (m *RunnerManager) gitRemoteURL(dir, remote string) (string, error) {
	if m.GitRemoteURLFn != nil {
		return m.GitRemoteURLFn(dir, remote)
	}
	return ResolveGitRemoteURL(dir, remote)
}

func (m *RunnerManager) ensureAqua(mode, user string) error {
	if m.EnsureAquaFn != nil {
		return m.EnsureAquaFn(mode, user)
	}
	if mode != RunnerModeOffscreen {
		return fmt.Errorf("Aqua session is not ready for host user %q; log into the macOS GUI session and retry (or pass --no-connect)", user)
	}
	args := []string{}
	if strings.TrimSpace(m.ConfigPath) != "" {
		args = append(args, "--config", m.ConfigPath)
	}
	if strings.TrimSpace(user) != "" {
		args = append(args, "--user", user)
	}
	if key := strings.TrimSpace(m.Config.ResolveOffscreenSSHKey(user, m.SSHKey)); key != "" {
		args = append(args, "--ssh-key", key)
	}
	args = append(args, "--wait", "120")
	if rc := runConnectWithOutput(args, os.Stderr); rc != 0 {
		return fmt.Errorf("aquarun connect for user %q failed with exit code %d", user, rc)
	}
	return nil
}

func (m *RunnerManager) Up(opts UpOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "up", DryRun: opts.DryRun, Actor: m.actor()}
	target, err := m.resolveUpTarget(opts)
	if err != nil {
		return failRunnerReceipt(rec, err, upResolveExitCode(err))
	}
	rec.Target = &target
	sessionType, err := normalizeRunnerSessionType(opts.SessionType)
	if err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	if _, qosErr := NormalizeRunnerQoS(opts.QoS); qosErr != nil {
		return failRunnerReceipt(rec, qosErr, 2)
	}
	if opts.MinFreeDiskGB < 0 {
		return failRunnerReceipt(rec, fmt.Errorf("invalid --min-free-disk-gb %d (expected >= 0)", opts.MinFreeDiskGB), 2)
	}
	explicitID := strings.TrimSpace(opts.ID)
	if explicitID != "" {
		if err := ValidateRunnerID(explicitID); err != nil {
			return failRunnerReceipt(rec, err, 2)
		}
	}
	mode, host, err := m.selectedHost()
	if err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	if err := m.fillUpHost(&rec, mode, host); err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	views, warnings, err := m.scanRunners(false)
	rec.Warnings = append(rec.Warnings, warnings...)
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	matched, err := selectUpManagedRunner(views, target, explicitID, rec.Mode, strings.TrimSpace(m.FlagUser), strings.TrimSpace(m.EnvUser), &rec)
	if err != nil {
		return failRunnerReceipt(rec, err, 1)
	}
	if matched != nil {
		if matched.Mode != "" {
			if err := m.fillUpHostForTarget(&rec, matched.Mode, matched.User); err != nil {
				rec.Warnings = append(rec.Warnings, fmt.Sprintf("refresh %s host context: %s", matched.Mode, firstLine(err.Error())))
			}
		}
		return m.upExistingRunner(rec, *matched, target, opts)
	}
	if !opts.NoAdopt {
		var handled bool
		rec, handled, err = m.upLegacyRunner(rec, target, opts, sessionType)
		if handled {
			return rec, err
		}
	}
	return m.upNewRunner(rec, host, target, opts, sessionType, views)
}

func (m *RunnerManager) resolveUpTarget(opts UpOptions) (GitHubTarget, error) {
	raw := strings.TrimSpace(opts.URL)
	if raw == "" {
		dir, err := m.cwd()
		if err != nil {
			return GitHubTarget{}, upResolveError{fmt.Errorf("determine current directory: %w", err)}
		}
		remote := strings.TrimSpace(opts.RemoteName)
		if remote == "" {
			remote = "origin"
		}
		u, err := m.gitRemoteURL(dir, remote)
		if err != nil {
			return GitHubTarget{}, upResolveError{fmt.Errorf("resolve git remote URL: %w", err)}
		}
		raw = u
	}
	normalized, err := NormalizeRunnerTargetInput(raw)
	if err != nil {
		return GitHubTarget{}, err
	}
	return ParseGitHubRunnerURL(normalized)
}

func (m *RunnerManager) upExistingRunner(rec RunnerReceipt, matched RunnerView, target GitHubTarget, opts UpOptions) (RunnerReceipt, error) {
	rec.RunnerID = matched.ID
	rec.Status = matched.State
	cfgChanged, subCfg, cfgErr := m.reconcileUpExistingConfig(matched, opts)
	if cfgChanged {
		mergeUpReceipt(&rec, subCfg, cfgErr)
		if cfgErr != nil {
			return rec, cfgErr
		}
		if !opts.DryRun && rec.Runner != nil {
			matched = *rec.Runner
		}
	}
	watchdogRequested := opts.KeepAwake != nil || opts.AquaWatchdog != nil || strings.TrimSpace(opts.NotifyCmd) != ""
	if watchdogRequested {
		wdRec, wdErr := m.WatchdogStart(WatchdogOptions{
			KeepAwake:    opts.KeepAwake,
			AquaWatchdog: opts.AquaWatchdog,
			NotifyCmd:    opts.NotifyCmd,
			DryRun:       opts.DryRun,
		})
		if wdErr != nil {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("watchdog: %s", firstLine(wdErr.Error())))
		} else {
			rec.Changes = append(rec.Changes, wdRec.Changes...)
			rec.PlannedChanges = append(rec.PlannedChanges, wdRec.PlannedChanges...)
			rec.Watchdog = wdRec.Watchdog
			rec.KeepAwakeActive = wdRec.KeepAwakeActive
		}
	}
	if opts.DryRun && cfgChanged {
		rec.Summary = fmt.Sprintf("dry-run: would update configuration for runner %q", matched.ID)
		return rec, nil
	}
	if isRunningState(matched.State) {
		rec.Runner = &matched
		rec.OK, rec.ExitCode = true, 0
		if cfgChanged || len(rec.Changes) > 0 || len(rec.PlannedChanges) > 0 {
			if opts.DryRun {
				rec.Summary = fmt.Sprintf("dry-run: would update configuration for runner %q", matched.ID)
			} else {
				rec.Summary = fmt.Sprintf("Runner %q updated and running (%s)", matched.ID, matched.State)
			}
		} else {
			rec.Summary = fmt.Sprintf("Runner %q is already running (%s); no action needed", matched.ID, matched.State)
		}
		if !opts.DryRun && opts.WaitOnlineSec > 0 {
			m.waitForRemoteOnline(&rec, target, opts.WaitOnlineSec, opts.TokenOptions)
		}
		m.appendEvent(&rec, RunnerEvent{Action: "up", RunnerID: matched.ID, Mode: rec.Mode, User: rec.User, Status: matched.State, Message: rec.Summary})
		return rec, nil
	}
	if opts.DryRun {
		sub, err := m.startRunnerOn(matched.ID, matched.Mode, matched.User, true)
		mergeUpReceipt(&rec, sub, err)
		if rec.Summary == "" {
			rec.Summary = fmt.Sprintf("dry-run: would start runner %q", matched.ID)
		}
		return rec, err
	}
	if normalizeRunnerSessionTypeValue(matched.SessionType) == RunnerSessionAqua && !rec.AquaReady && !opts.NoConnect {
		if err := m.ensureAqua(rec.Mode, rec.User); err != nil {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("auto-connect Aqua session for %q failed: %s", rec.User, firstLine(err.Error())))
		} else if err := m.fillUpHostForTarget(&rec, matched.Mode, matched.User); err != nil {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("refresh host context: %s", firstLine(err.Error())))
		}
	}
	sub, err := m.startRunnerOn(matched.ID, matched.Mode, matched.User, false)
	mergeUpReceipt(&rec, sub, err)
	if err != nil {
		return rec, err
	}
	if rec.Runner != nil && isRunningState(rec.Runner.State) {
		m.waitForRemoteOnline(&rec, target, opts.WaitOnlineSec, opts.TokenOptions)
	}
	return rec, nil
}

func (m *RunnerManager) upLegacyRunner(rec RunnerReceipt, target GitHubTarget, opts UpOptions, sessionType string) (RunnerReceipt, bool, error) {
	discovered, warnings, err := m.DiscoverLegacyRunners()
	rec.Warnings = append(rec.Warnings, warnings...)
	if err != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("discover legacy runners: %s", firstLine(err.Error())))
		return rec, false, nil
	}
	var legacy []DiscoveredRunner
	flagUser := strings.TrimSpace(m.FlagUser)
	envUser := strings.TrimSpace(m.EnvUser)
	for _, item := range discovered {
		if item.AlreadyManaged || (strings.TrimSpace(m.FlagMode) != "" && item.Mode != m.FlagMode) {
			continue
		}
		if flagUser != "" && item.User != flagUser {
			continue
		}
		if norm, err := normalizeRunnerGitHubURL(item.GitHubURL); err == nil && strings.EqualFold(norm, target.URL) {
			legacy = append(legacy, item)
		}
	}
	if len(legacy) > 1 && flagUser == "" && envUser != "" {
		var envMatched []DiscoveredRunner
		for _, item := range legacy {
			if strings.TrimSpace(item.User) == envUser {
				envMatched = append(envMatched, item)
			}
		}
		if len(envMatched) > 0 {
			legacy = envMatched
		}
	}
	if len(legacy) == 0 {
		return rec, false, nil
	}
	if len(legacy) > 1 {
		rec.Discovered = legacy
		for i, item := range legacy {
			actionID := "adopt_" + item.SuggestedID
			if strings.TrimSpace(item.SuggestedID) == "" {
				actionID = fmt.Sprintf("adopt_discovered_%d", i+1)
			}
			rec.NextActions = append(rec.NextActions, RunnerAction{
				ID:      actionID,
				Kind:    "confirm_user",
				Summary: fmt.Sprintf("Adopt legacy runner at %s as %q", item.Dir, item.SuggestedID),
				Command: item.SuggestedAdoptCommand,
			})
		}
		err := fmt.Errorf("found %d unmanaged legacy runners for %s; choose one to adopt (see next_actions) or rerun with --no-adopt to register a new runner", len(legacy), target.URL)
		rec, err = failRunnerReceipt(rec, err, 1)
		return rec, true, err
	}
	item := legacy[0]
	if !opts.DryRun && sessionType == RunnerSessionAqua && !opts.NoConnect {
		if ready, _ := m.aquaReadyForTarget(item.Mode, item.User); !ready {
			if err := m.ensureAqua(item.Mode, item.User); err != nil {
				rec.Warnings = append(rec.Warnings, fmt.Sprintf("auto-connect Aqua session for %q failed: %s", item.User, firstLine(err.Error())))
			}
		}
	}
	sub, err := m.Adopt(AdoptOptions{
		Dir: item.Dir, ID: opts.ID, SessionType: opts.SessionType, QoS: opts.QoS, Mode: item.Mode, User: item.User,
		ExtraPaths: opts.ExtraPaths, Env: opts.Env, NoIsolateDirs: opts.NoIsolateDirs,
		NoJobHooks: opts.NoJobHooks, MinFreeDiskGB: opts.MinFreeDiskGB, DryRun: opts.DryRun,
	})
	mergeUpReceipt(&rec, sub, err)
	if err != nil {
		return rec, true, err
	}
	if opts.KeepAwake != nil || opts.AquaWatchdog != nil || strings.TrimSpace(opts.NotifyCmd) != "" {
		if wdRec, wdErr := m.WatchdogStart(WatchdogOptions{
			KeepAwake:    opts.KeepAwake,
			AquaWatchdog: opts.AquaWatchdog,
			NotifyCmd:    opts.NotifyCmd,
			DryRun:       opts.DryRun,
		}); wdErr == nil {
			rec.Changes = append(rec.Changes, wdRec.Changes...)
			rec.PlannedChanges = append(rec.PlannedChanges, wdRec.PlannedChanges...)
			rec.Watchdog = wdRec.Watchdog
			rec.KeepAwakeActive = wdRec.KeepAwakeActive
		} else {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("watchdog: %s", firstLine(wdErr.Error())))
		}
	}
	if opts.DryRun {
		if rec.Summary == "" {
			rec.Summary = fmt.Sprintf("dry-run: would adopt legacy runner at %s", item.Dir)
		}
		return rec, true, nil
	}
	rec.Summary = fmt.Sprintf("Adopted legacy runner at %s as %q and brought it up (%s)", item.Dir, rec.RunnerID, rec.Status)
	if rec.Runner != nil && isRunningState(rec.Runner.State) {
		m.waitForRemoteOnline(&rec, target, opts.WaitOnlineSec, opts.TokenOptions)
	}
	return rec, true, nil
}

func (m *RunnerManager) upNewRunner(rec RunnerReceipt, host RunnerHost, target GitHubTarget, opts UpOptions, sessionType string, views []RunnerView) (RunnerReceipt, error) {
	id := strings.TrimSpace(opts.ID)
	if id == "" {
		id = target.DefaultID
		used := m.runnerIDsAcrossUsers(views)
		for {
			occupied := used[id]
			for _, path := range []string{RunnerDescriptorPath(rec.HomeDir, id), RunnerPlistPath(rec.HomeDir, id)} {
				if !occupied {
					if exists, _, err := host.PathExists(path); err == nil && exists {
						occupied = true
					}
				}
			}
			if !occupied && strings.TrimSpace(opts.Dir) == "" {
				if exists, _, err := host.PathExists(RunnerInstallDir(rec.HomeDir, id)); err == nil && exists {
					occupied = true
				}
			}
			if !occupied {
				break
			}
			used[id] = true
			next := nextUniqueRunnerID(target.DefaultID, used)
			if next == id {
				break
			}
			id = next
		}
		if id != target.DefaultID {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("default runner id %q is already in use; using %q instead", target.DefaultID, id))
		}
	}
	if !opts.DryRun && sessionType == RunnerSessionAqua && !rec.AquaReady && !opts.NoConnect {
		if err := m.ensureAqua(rec.Mode, rec.User); err != nil {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("auto-connect Aqua session for %q failed: %s", rec.User, firstLine(err.Error())))
		} else if err := m.fillUpHost(&rec, rec.Mode, host); err != nil {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("refresh host context: %s", firstLine(err.Error())))
		}
	}
	sub, err := m.Add(AddOptions{
		ID: id, URL: target.URL, Name: opts.Name, Labels: opts.Labels,
		RunnerGroup: opts.RunnerGroup, WorkFolder: opts.WorkFolder, Dir: opts.Dir,
		SessionType: sessionType, QoS: opts.QoS, Ephemeral: opts.Ephemeral,
		NoIsolateDirs: opts.NoIsolateDirs, NoJobHooks: opts.NoJobHooks, MinFreeDiskGB: opts.MinFreeDiskGB,
		KeepAwake: opts.KeepAwake, AquaWatchdog: opts.AquaWatchdog, NotifyCmd: opts.NotifyCmd,
		Replace: opts.Replace, DisableUpdate: opts.DisableUpdate, ExtraPaths: opts.ExtraPaths, Env: opts.Env,
		TokenOptions: opts.TokenOptions, DryRun: opts.DryRun, Version: opts.Version,
	})
	mergeUpReceipt(&rec, sub, err)
	if err != nil {
		return rec, err
	}
	if opts.DryRun {
		if rec.Summary == "" {
			rec.Summary = fmt.Sprintf("dry-run: would add and start runner %q for %s", id, target.URL)
		}
		return rec, nil
	}
	if rec.Runner != nil && isRunningState(rec.Runner.State) {
		m.waitForRemoteOnline(&rec, target, opts.WaitOnlineSec, opts.TokenOptions)
	}
	if rec.OK && isRunningState(rec.Status) {
		rec.Summary = fmt.Sprintf("Runner %q is up for %s in %s mode (%s)", rec.RunnerID, target.URL, rec.Mode, rec.Status)
	}
	return rec, nil
}
