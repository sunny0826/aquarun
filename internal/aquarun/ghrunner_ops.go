package aquarun

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func (m *RunnerManager) applyRemoteState(views []RunnerView) []string {
	if len(views) == 0 {
		return nil
	}
	type remoteGroup struct {
		target  GitHubTarget
		indexes []int
	}
	var groups []*remoteGroup
	indexByKey := map[string]int{}
	var warnings []string
	for i := range views {
		raw := strings.TrimSpace(views[i].GitHubURL)
		if raw == "" {
			continue
		}
		target, err := ParseGitHubRunnerURL(raw)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("remote status for runner %q skipped: %s", views[i].ID, firstLine(err.Error())))
			continue
		}
		key := strings.ToLower(target.URL)
		idx, ok := indexByKey[key]
		if !ok {
			idx = len(groups)
			indexByKey[key] = idx
			groups = append(groups, &remoteGroup{target: target})
		}
		groups[idx].indexes = append(groups[idx].indexes, i)
	}
	for _, group := range groups {
		remote, err := m.githubClient().ListRemoteRunners(group.target, TokenOptions{})
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("remote status unavailable for %s: %s", group.target.URL, firstLine(err.Error())))
			continue
		}
		for _, idx := range group.indexes {
			matched := matchRemoteRunner(views[idx], remote)
			if matched == nil {
				continue
			}
			views[idx].RemoteStatus = matched.Status
			busy := matched.Busy
			views[idx].RemoteBusy = &busy
			views[idx].RemoteLabels = append([]string(nil), matched.Labels...)
		}
	}
	return warnings
}

func matchRemoteRunner(view RunnerView, remote []RemoteRunnerInfo) *RemoteRunnerInfo {
	if view.agentID != "" {
		for i := range remote {
			if strconv.FormatInt(remote[i].ID, 10) == view.agentID {
				return &remote[i]
			}
		}
	}
	if view.AgentName != "" {
		for i := range remote {
			if remote[i].Name == view.AgentName {
				return &remote[i]
			}
		}
	}
	return nil
}

type UpdateOptions struct {
	ID      string
	All     bool
	Check   bool
	Version string
	WaitSec int
	Force   bool
	DryRun  bool
}

func (m *RunnerManager) Update(opts UpdateOptions) (RunnerReceipt, error) {
	id := strings.TrimSpace(opts.ID)
	if opts.All {
		if id != "" {
			return failRunnerReceipt(RunnerReceipt{Action: "update", DryRun: opts.DryRun, Actor: m.actor()}, errors.New("runner id cannot be combined with --all"), 2)
		}
		return m.updateAll(opts)
	}
	if id == "" {
		return failRunnerReceipt(RunnerReceipt{Action: "update", DryRun: opts.DryRun, Actor: m.actor()}, errors.New("runner id is required (or use --all)"), 2)
	}
	return m.updateOne(id, opts)
}

func (m *RunnerManager) updateAll(opts UpdateOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "update", DryRun: opts.DryRun, Actor: m.actor()}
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
	anyAvailable := false
	var errs []string
	for _, view := range views {
		sub, subErr := m.updateRunnerOn(view.ID, view.Mode, view.User, opts)
		rec.Changes = append(rec.Changes, sub.Changes...)
		rec.PlannedChanges = append(rec.PlannedChanges, sub.PlannedChanges...)
		rec.NextActions = append(rec.NextActions, sub.NextActions...)
		rec.Warnings = append(rec.Warnings, sub.Warnings...)
		if sub.Runner != nil {
			rec.Runners = append(rec.Runners, *sub.Runner)
		}
		if sub.UpdateAvailable != nil && *sub.UpdateAvailable {
			anyAvailable = true
		}
		if subErr != nil || !sub.OK {
			ok = false
			if sub.Code == "runner_busy" {
				rec.Code = "runner_busy"
				exitCode = 3
			} else if exitCode == 0 {
				if sub.ExitCode != 0 {
					exitCode = sub.ExitCode
				} else {
					exitCode = 1
				}
			}
			if sub.Error != "" {
				errs = append(errs, view.ID+": "+sub.Error)
			}
		}
	}
	if opts.Check {
		rec.UpdateAvailable = &anyAvailable
	}
	if ok {
		rec.OK = true
		rec.ExitCode = 0
		switch {
		case opts.Check && anyAvailable:
			rec.Summary = fmt.Sprintf("update available for %d managed runner(s)", len(views))
		case opts.Check:
			rec.Summary = fmt.Sprintf("all %d managed runner(s) up to date", len(views))
		case opts.DryRun:
			rec.Summary = fmt.Sprintf("dry-run: would update %d runner(s)", len(views))
		default:
			rec.Summary = fmt.Sprintf("update completed for %d runner(s)", len(views))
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

func (m *RunnerManager) updateOne(id string, opts UpdateOptions) (RunnerReceipt, error) {
	return m.updateRunnerOn(id, "", "", opts)
}

func (m *RunnerManager) updateRunnerOn(id, mode, user string, opts UpdateOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "update", DryRun: opts.DryRun, Actor: m.actor(), RunnerID: id}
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
	view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
	current := view.InstalledVersion

	if !opts.Check {
		dirExists, isDir, dirErr := loc.entry.host.PathExists(loc.record.Dir)
		if dirErr != nil {
			return m.failWithEvent(rec, fmt.Errorf("stat runner directory: %w", dirErr), 1)
		}
		if !dirExists || !isDir {
			return m.failWithEvent(rec, fmt.Errorf("runner directory is missing: %s", loc.record.Dir), 1)
		}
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
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("forcing update while Runner.Worker pid=%d is active", workerPID))
		}
	}

	asset, err := m.githubClient().ResolveRunnerRelease(opts.Version, m.goarch())
	if err != nil {
		wrapped := fmt.Errorf("resolve actions/runner release: %w", err)
		if opts.Check {
			return failRunnerReceipt(rec, wrapped, 1)
		}
		return m.failWithEvent(rec, wrapped, 1)
	}
	targetVersion := NormalizeRunnerVersion(asset.Version)
	rec.InstalledVersion = current
	rec.TargetVersion = targetVersion
	available := current != targetVersion
	rec.UpdateAvailable = &available

	if opts.Check {
		rec.OK = true
		rec.ExitCode = 0
		if available {
			rec.Summary = fmt.Sprintf("update available for runner %q: %s -> %s", id, runnerDash(current), targetVersion)
			rec.NextActions = append(rec.NextActions, RunnerAction{
				ID:      "runner_update",
				Kind:    "agent_auto",
				Summary: fmt.Sprintf("Update runner %q to actions/runner %s", id, targetVersion),
				Command: fmt.Sprintf("aquarun runner update --id %s --version %s", FormatShellArg(id), FormatShellArg(targetVersion)),
			})
		} else {
			rec.Summary = fmt.Sprintf("runner %q is up to date (%s)", id, targetVersion)
		}
		return rec, nil
	}

	_, printErr := loc.entry.host.LaunchctlPrint(label)
	if printErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("launchctl print: %s", firstLine(printErr.Error())))
	}
	sessionType := normalizeRunnerSessionTypeValue(loc.record.SessionType)
	qos := normalizeRunnerQoSValue(loc.record.QoS)
	versionPath := RunnerVersionFilePath(loc.record.Dir)
	runsvcSrc := filepath.Join(loc.record.Dir, "bin", "runsvc.sh")
	runsvcDst := filepath.Join(loc.record.Dir, "runsvc.sh")
	if current != "" {
		rec.RollbackCommand = fmt.Sprintf("aquarun runner update --id %s --version %s", FormatShellArg(id), FormatShellArg(current))
	} else {
		rec.RollbackCommand = "aquarun runner restart --id " + FormatShellArg(id)
	}

	if opts.DryRun {
		bootstrap := sessionType == RunnerSessionBackground || loc.aquaReady
		planned := []RunnerChange{
			{Kind: "launchd", Action: "stop", Target: label, Summary: fmt.Sprintf("Would bootout LaunchAgent %s", label)},
			{Kind: "runner_package", Action: "update", Target: loc.record.Dir, Summary: "Would download, SHA-256 verify, and extract " + asset.Name},
			{Kind: "file", Action: "copy", Target: runsvcDst, Summary: "Would refresh runsvc.sh from bin/runsvc.sh (0755)"},
			{Kind: "file", Action: "write", Target: versionPath, Summary: fmt.Sprintf("Would write .aquarun-version (%s)", targetVersion)},
		}
		if !loc.record.NoJobHooks {
			planned = append(planned, RunnerChange{Kind: "hook", Action: "write", Target: RunnerHooksDir(loc.record.Dir), Summary: "Would sync Pre/Post-Job hygiene hook scripts"})
		}
		planned = append(planned,
			RunnerChange{Kind: "file", Action: "write", Target: filepath.Join(loc.record.Dir, ".path"), Summary: "Would sync .path from runner descriptor"},
			RunnerChange{Kind: "file", Action: "write", Target: filepath.Join(loc.record.Dir, ".env"), Summary: "Would sync .env from runner descriptor (0600)"},
			RunnerChange{Kind: "plist", Action: "write", Target: plistPath, Summary: fmt.Sprintf("Would re-render LaunchAgent plist (%s, %s)", sessionType, runnerPlistQoSSummary(qos))},
		)
		if bootstrap {
			planned = append(planned, RunnerChange{Kind: "launchd", Action: "start", Target: label, Summary: "Would bootstrap LaunchAgent"})
		} else {
			planned = append(planned, RunnerChange{Kind: "launchd", Action: "defer", Target: label, Summary: "Would defer bootstrap until Aqua is ready (pending_aqua)"})
		}
		rec.PlannedChanges = planned
		rec.OK = true
		rec.ExitCode = 0
		rec.Summary = fmt.Sprintf("dry-run: would update runner %q from %s to %s", id, runnerDash(current), targetVersion)
		return rec, nil
	}

	_, tarBytes, err := m.githubClient().DownloadAndVerifyRunner(m.cacheDir(), asset)
	if err != nil {
		return m.failWithEvent(rec, fmt.Errorf("download actions/runner: %w", err), 1)
	}

	if !opts.Force {
		if workerPID, busy := m.waitForWorkerIdle(loc.entry.host, loc.record.Dir, opts.WaitSec); busy {
			return m.busyFailure(rec, id, loc, workerPID)
		}
	}

	changes := make([]RunnerChange, 0, 10)
	if !loc.record.NoIsolateDirs {
		if err := EnsureRunnerIsolatedDirsForHome(loc.entry.host, loc.home, loc.record.Dir); err != nil {
			return m.failWithEvent(rec, fmt.Errorf("create isolated runner directories: %w", err), 1)
		}
		changes = append(changes, RunnerChange{Kind: "dir", Action: "create", Target: RunnerIsolatedRootDir(loc.record.Dir), Summary: "Ensured isolated tmp/cache directories (0700)"})
	}
	if _, err := bootoutLaunchAgentAndWait(loc.entry.host, label, plistPath, m.sleep); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, err, 1)
	}
	changes = append(changes, RunnerChange{Kind: "launchd", Action: "stop", Target: label, Summary: "Booted out LaunchAgent"})
	if err := loc.entry.host.ExtractTarGz(tarBytes, loc.record.Dir); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, fmt.Errorf("extract actions/runner archive: %w", err), 1)
	}
	changes = append(changes, RunnerChange{Kind: "runner_package", Action: "update", Target: loc.record.Dir, Summary: "Extracted " + asset.Name})

	copyCmd := fmt.Sprintf("cp %s %s && chmod 755 %s", ShellQuote(runsvcSrc), ShellQuote(runsvcDst), ShellQuote(runsvcDst))
	if out, err := loc.entry.host.Run(copyCmd, nil); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, fmt.Errorf("refresh runsvc.sh: %w (%s)", err, firstLine(string(out))), 1)
	}
	changes = append(changes, RunnerChange{Kind: "file", Action: "copy", Target: runsvcDst, Summary: "Refreshed runsvc.sh from bin/runsvc.sh (0755)"})

	if err := loc.entry.host.WriteFile(versionPath, []byte(targetVersion+"\n"), 0o644); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, fmt.Errorf("write .aquarun-version: %w", err), 1)
	}
	changes = append(changes, RunnerChange{Kind: "file", Action: "write", Target: versionPath, Summary: "Wrote .aquarun-version (" + targetVersion + ")"})

	syncChanges, syncErr := reconcileRunnerManagedState(loc.entry.host, loc.home, &loc.record, runnerManagedSyncOptions{
		AquarunBin:                 m.resolveAquarunBin(),
		MigrateLegacyPassthrough:   true,
		SkipIsolated:               true,
		WriteDescriptorBeforeFiles: true,
	})
	changes = append(changes, syncChanges...)
	if syncErr != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, syncErr, 1)
	}
	if err := m.setRunnerManualStopped(&loc, false); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, err, 1)
	}

	bootstrap := sessionType == RunnerSessionBackground || loc.aquaReady
	if !bootstrap {
		rec.Changes = changes
		rec.OK = false
		rec.Code = "pending_aqua"
		rec.ExitCode = 1
		rec.Status = RunnerStatePendingAqua
		rec.Error = "Aqua session not ready: " + firstLine(loc.aquaDetail)
		rec.NextActions = m.pendingAquaActions(loc.entry.mode, loc.entry.host.User(), id)
		updatedView := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
		updatedView.State = RunnerStatePendingAqua
		rec.Runner = &updatedView
		rec.Summary = fmt.Sprintf("Runner %q updated to %s; restart deferred until Aqua is ready", id, targetVersion)
		m.appendEvent(&rec, RunnerEvent{Action: "update", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: RunnerStatePendingAqua, Message: rec.Error})
		return rec, errors.New(rec.Error)
	}
	if err := bootstrapLaunchAgentWithRetry(loc.entry.host, label, plistPath, m.sleep); err != nil {
		rec.Changes = changes
		return m.failWithEvent(rec, err, 1)
	}
	changes = append(changes, RunnerChange{Kind: "launchd", Action: "start", Target: label, Summary: "Bootstrapped LaunchAgent"})
	rec.Changes = changes
	updatedView := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
	rec.Runner = &updatedView
	rec.Status = updatedView.State
	rec.InstalledVersion = targetVersion
	rec.OK = true
	rec.ExitCode = 0
	rec.Summary = fmt.Sprintf("Runner %q updated from %s to %s (%s)", id, runnerDash(current), targetVersion, updatedView.State)
	m.appendEvent(&rec, RunnerEvent{Action: "update", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: rec.Status, Message: rec.Summary})
	return rec, nil
}

type CleanOptions struct {
	ID      string
	All     bool
	Work    bool
	Cache   bool
	DryRun  bool
	WaitSec int
	Force   bool
}

type runnerFileSizeHost interface {
	FileSizeBytes(path string) int64
}

func runnerFileSize(host RunnerHost, path string) int64 {
	if sizer, ok := host.(runnerFileSizeHost); ok {
		return sizer.FileSizeBytes(path)
	}
	return host.DirSizeBytes(path)
}

func (m *RunnerManager) Clean(opts CleanOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "clean", DryRun: opts.DryRun, Actor: m.actor()}
	id := strings.TrimSpace(opts.ID)
	if id == "" && !opts.All && !opts.Cache {
		return failRunnerReceipt(rec, errors.New("runner id is required (or use --all or --cache)"), 2)
	}
	if opts.All && id != "" {
		return failRunnerReceipt(rec, errors.New("runner id cannot be combined with --all"), 2)
	}
	ok := true
	exitCode := 0
	cleanedRunners := 0
	var errs []string
	merge := func(sub RunnerReceipt, subErr error) {
		rec.Changes = append(rec.Changes, sub.Changes...)
		rec.PlannedChanges = append(rec.PlannedChanges, sub.PlannedChanges...)
		rec.NextActions = append(rec.NextActions, sub.NextActions...)
		rec.Warnings = append(rec.Warnings, sub.Warnings...)
		rec.ReleasedBytes += sub.ReleasedBytes
		if sub.Runner != nil {
			rec.Runners = append(rec.Runners, *sub.Runner)
		}
		if subErr != nil || !sub.OK {
			ok = false
			if sub.Code == "runner_busy" {
				rec.Code = "runner_busy"
				exitCode = 3
			} else if exitCode == 0 {
				if sub.ExitCode != 0 {
					exitCode = sub.ExitCode
				} else {
					exitCode = 1
				}
			}
			if sub.Error != "" {
				errs = append(errs, sub.Error)
			}
			return
		}
		if sub.RunnerID != "" {
			cleanedRunners++
		}
	}

	if opts.Cache {
		sub, subErr := m.cleanCache(opts)
		merge(sub, subErr)
	}
	if opts.All {
		views, warnings, err := m.scanRunners(false)
		rec.Warnings = append(rec.Warnings, warnings...)
		if err != nil {
			rec.OK = false
			rec.ExitCode = 1
			rec.Error = err.Error()
			return rec, err
		}
		for _, view := range views {
			sub, subErr := m.cleanRunnerOn(view.ID, view.Mode, view.User, opts)
			merge(sub, subErr)
		}
		if len(views) == 0 && !opts.Cache {
			rec.OK = true
			rec.ExitCode = 0
			rec.Summary = "no managed runners"
			return rec, nil
		}
	} else if id != "" {
		sub, subErr := m.cleanOne(id, opts)
		merge(sub, subErr)
	}

	if !ok {
		rec.OK = false
		rec.ExitCode = exitCode
		rec.Error = strings.Join(errs, "; ")
		if rec.Code == "runner_busy" {
			return rec, fmt.Errorf("%w: %s", ErrRunnerBusy, rec.Error)
		}
		return rec, errors.New(rec.Error)
	}
	rec.OK = true
	rec.ExitCode = 0
	var parts []string
	if cleanedRunners > 0 {
		parts = append(parts, fmt.Sprintf("%d runner(s)", cleanedRunners))
	}
	if opts.Cache {
		parts = append(parts, "download cache")
	}
	target := strings.Join(parts, " + ")
	if target == "" {
		target = "runner files"
	}
	if opts.DryRun {
		rec.Summary = fmt.Sprintf("dry-run: would free %d byte(s) from %s", rec.ReleasedBytes, target)
	} else {
		rec.Summary = fmt.Sprintf("released %d byte(s) from %s", rec.ReleasedBytes, target)
	}
	return rec, nil
}

func (m *RunnerManager) cleanOne(id string, opts CleanOptions) (RunnerReceipt, error) {
	return m.cleanRunnerOn(id, "", "", opts)
}

func (m *RunnerManager) cleanRunnerOn(id, mode, user string, opts CleanOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "clean", DryRun: opts.DryRun, Actor: m.actor(), RunnerID: id}
	loc, warnings, err := m.locateRunnerOn(id, mode, user)
	if err != nil {
		rec.Warnings = append(rec.Warnings, warnings...)
		return failRunnerReceipt(rec, err, 1)
	}
	m.fillLocatedReceipt(&rec, loc, warnings)
	if err := ValidateRunnerDir(loc.record.Dir, loc.home); err != nil {
		return failRunnerReceipt(rec, err, 2)
	}
	dirExists, isDir, dirErr := loc.entry.host.PathExists(loc.record.Dir)
	if dirErr != nil {
		return m.failWithEvent(rec, fmt.Errorf("stat runner directory: %w", dirErr), 1)
	}
	if !dirExists || !isDir {
		return m.failWithEvent(rec, fmt.Errorf("runner directory does not exist: %s", loc.record.Dir), 1)
	}

	if opts.Work {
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
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("forcing clean --work while Runner.Worker pid=%d is active", workerPID))
		}
	}

	type cleanTarget struct {
		kind    string
		path    string
		size    int64
		summary string
	}
	var targets []cleanTarget
	diagDir := filepath.Join(loc.record.Dir, "_diag")
	for _, pattern := range []string{
		filepath.Join(diagDir, "Runner_*.log"),
		filepath.Join(diagDir, "Worker_*.log"),
	} {
		matches, globErr := loc.entry.host.Glob(pattern)
		if globErr != nil {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("scan %s: %s", pattern, firstLine(globErr.Error())))
			continue
		}
		sort.Strings(matches)
		for _, path := range matches {
			if filepath.Base(path) == "aquarun-launchd.log" {
				continue
			}
			size := runnerFileSize(loc.entry.host, path)
			targets = append(targets, cleanTarget{
				kind:    "log",
				path:    path,
				size:    size,
				summary: fmt.Sprintf("Delete historical diagnostic log %s (%d bytes)", filepath.Base(path), size),
			})
		}
	}
	if opts.Work {
		workDir := filepath.Join(loc.record.Dir, "_work")
		if !pathWithinDir(workDir, loc.record.Dir) || filepath.Clean(workDir) == filepath.Clean(loc.record.Dir) {
			return m.failWithEvent(rec, fmt.Errorf("refusing to clean unsafe work directory %s", workDir), 2)
		}
		exists, workIsDir, statErr := loc.entry.host.PathExists(workDir)
		if statErr != nil {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("stat %s: %s", workDir, firstLine(statErr.Error())))
		} else if exists && workIsDir {
			size := loc.entry.host.DirSizeBytes(workDir)
			targets = append(targets, cleanTarget{
				kind:    "work",
				path:    workDir,
				size:    size,
				summary: fmt.Sprintf("Delete _work directory (%d bytes)", size),
			})
		}
		for _, isoTmp := range RunnerIsolatedTmpDirsForHome(loc.home, loc.record.Dir) {
			if !isAllowedRunnerTmpCleanupDir(isoTmp, loc.home, loc.record.Dir) {
				continue
			}
			if exists, isDir, statErr := loc.entry.host.PathExists(isoTmp); statErr == nil && exists && isDir {
				size := loc.entry.host.DirSizeBytes(isoTmp)
				targets = append(targets, cleanTarget{
					kind:    "isolated_tmp",
					path:    isoTmp,
					size:    size,
					summary: fmt.Sprintf("Delete isolated tmp directory (%d bytes)", size),
				})
			}
		}
	}
	var total int64
	for _, t := range targets {
		total += t.size
	}
	rec.ReleasedBytes = total

	if opts.DryRun {
		planned := make([]RunnerChange, 0, len(targets))
		for _, t := range targets {
			planned = append(planned, RunnerChange{Kind: t.kind, Action: "delete", Target: t.path, Summary: t.summary})
		}
		rec.PlannedChanges = planned
		rec.OK = true
		rec.ExitCode = 0
		if len(targets) == 0 {
			rec.Summary = fmt.Sprintf("dry-run: nothing to clean for runner %q", id)
		} else {
			rec.Summary = fmt.Sprintf("dry-run: would free %d byte(s) for runner %q", total, id)
		}
		return rec, nil
	}

	changes := make([]RunnerChange, 0, len(targets))
	removedIsolatedTmp := false
	for _, t := range targets {
		var removeErr error
		if t.kind == "work" || t.kind == "isolated_tmp" {
			removeErr = loc.entry.host.RemoveAll(t.path)
		} else {
			removeErr = loc.entry.host.Remove(t.path)
		}
		if removeErr != nil {
			rec.Changes = changes
			return m.failWithEvent(rec, fmt.Errorf("remove %s: %w", t.path, removeErr), 1)
		}
		if t.kind == "isolated_tmp" {
			removedIsolatedTmp = true
		}
		changes = append(changes, RunnerChange{Kind: t.kind, Action: "delete", Target: t.path, Summary: t.summary})
	}
	if opts.Work && !loc.record.NoIsolateDirs {
		for _, tmpDir := range RunnerIsolatedTmpDirsForHome(loc.home, loc.record.Dir) {
			if err := loc.entry.host.MkdirAll(tmpDir, 0o700); err != nil {
				rec.Changes = changes
				return m.failWithEvent(rec, fmt.Errorf("recreate isolated tmp directory %s: %w", tmpDir, err), 1)
			}
			if removedIsolatedTmp {
				changes = append(changes, RunnerChange{Kind: "isolated_tmp", Action: "create", Target: tmpDir, Summary: "Recreated empty isolated tmp directory"})
			}
		}
	}
	rec.Changes = changes
	rec.OK = true
	rec.ExitCode = 0
	rec.Status = "cleaned"
	if len(targets) == 0 {
		rec.Summary = fmt.Sprintf("Runner %q: nothing to clean", id)
	} else {
		rec.Summary = fmt.Sprintf("Runner %q: freed %d byte(s) across %d target(s)", id, total, len(targets))
	}
	m.appendEvent(&rec, RunnerEvent{Action: "clean", RunnerID: id, Mode: loc.entry.mode, User: loc.entry.host.User(), Status: "cleaned", Message: rec.Summary})
	return rec, nil
}

func (m *RunnerManager) cleanCache(opts CleanOptions) (RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "clean", DryRun: opts.DryRun, Actor: m.actor()}
	dir := m.cacheDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			rec.OK = true
			rec.ExitCode = 0
			rec.Summary = "runner download cache is empty"
			return rec, nil
		}
		return failRunnerReceipt(rec, fmt.Errorf("read runner cache %s: %w", dir, err), 1)
	}
	type cacheFile struct {
		path string
		size int64
	}
	var files []cacheFile
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tar.gz") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		files = append(files, cacheFile{path: filepath.Join(dir, entry.Name()), size: info.Size()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	for _, f := range files {
		rec.ReleasedBytes += f.size
	}
	if opts.DryRun {
		planned := make([]RunnerChange, 0, len(files))
		for _, f := range files {
			planned = append(planned, RunnerChange{
				Kind:    "cache",
				Action:  "delete",
				Target:  f.path,
				Summary: fmt.Sprintf("Delete cached runner archive %s (%d bytes)", filepath.Base(f.path), f.size),
			})
		}
		rec.PlannedChanges = planned
		rec.OK = true
		rec.ExitCode = 0
		if len(files) == 0 {
			rec.Summary = "dry-run: runner download cache is empty"
		} else {
			rec.Summary = fmt.Sprintf("dry-run: would free %d byte(s) from runner download cache", rec.ReleasedBytes)
		}
		return rec, nil
	}
	changes := make([]RunnerChange, 0, len(files))
	for _, f := range files {
		if removeErr := os.Remove(f.path); removeErr != nil {
			rec.Changes = changes
			return failRunnerReceipt(rec, fmt.Errorf("remove cache file %s: %w", f.path, removeErr), 1)
		}
		changes = append(changes, RunnerChange{
			Kind:    "cache",
			Action:  "delete",
			Target:  f.path,
			Summary: fmt.Sprintf("Deleted cached runner archive %s (%d bytes)", filepath.Base(f.path), f.size),
		})
	}
	rec.Changes = changes
	rec.OK = true
	rec.ExitCode = 0
	rec.Status = "cleaned"
	if len(files) == 0 {
		rec.Summary = "runner download cache: nothing to clean"
	} else {
		rec.Summary = fmt.Sprintf("runner download cache: freed %d byte(s)", rec.ReleasedBytes)
	}
	m.appendEvent(&rec, RunnerEvent{Action: "clean", Status: "cleaned", Message: rec.Summary})
	return rec, nil
}

type DoctorOptions struct{}

type RunnerDoctorReport struct {
	OK     bool          `json:"ok"`
	Checks []DoctorCheck `json:"checks"`
	Fixed  []string      `json:"fixed,omitempty"`
}

func (r RunnerDoctorReport) ExitCode() int {
	if r.OK {
		return 0
	}
	return 1
}

const runnerDoctorMinFreeBytes uint64 = 15 << 30

func (m *RunnerManager) pmsetOutput() (string, error) {
	if m.PMSetFn != nil {
		return m.PMSetFn()
	}
	out, err := exec.Command("pmset", "-g", "custom").Output()
	if err != nil {
		out2, err2 := exec.Command("pmset", "-g").Output()
		if err2 != nil {
			return "", err
		}
		return string(out2), nil
	}
	return string(out), nil
}

func (m *RunnerManager) diskFree(path string) (uint64, error) {
	if m.DiskFreeFn != nil {
		return m.DiskFreeFn(path)
	}
	return defaultDiskFreeBytes(path)
}

func defaultDiskFreeBytes(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}

func ParsePMSetACSleep(output string) (int, bool) {
	section := ""
	acSleep, haveAC := 0, false
	globalSleep, haveGlobal := 0, false
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasSuffix(line, ":") {
			switch {
			case strings.HasPrefix(lower, "ac power"):
				section = "ac"
			case strings.HasPrefix(lower, "battery power"), strings.HasPrefix(lower, "ups power"):
				section = "other"
			default:
				section = ""
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "sleep" {
			continue
		}
		value, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		switch section {
		case "ac":
			acSleep, haveAC = value, true
		case "":
			if !haveGlobal {
				globalSleep, haveGlobal = value, true
			}
		}
	}
	if haveAC {
		return acSleep, true
	}
	if haveGlobal {
		return globalSleep, true
	}
	return 0, false
}

type doctorOffscreenTarget struct {
	user string
	host RunnerHost
	err  error
}

func (m *RunnerManager) doctorOffscreenTargets(views []RunnerView, hostEntries []runnerHostEntry) []doctorOffscreenTarget {
	if strings.TrimSpace(m.FlagMode) == RunnerModeHost {
		return nil
	}
	hasOffscreen := false
	for _, v := range views {
		if v.Mode == RunnerModeOffscreen {
			hasOffscreen = true
			break
		}
	}
	flagUser := strings.TrimSpace(m.FlagUser)
	envUser := strings.TrimSpace(m.EnvUser)
	configuredOffscreen := flagUser != "" || envUser != "" || HasExplicitConfig(m.ConfigPath, m.EnvUser, m.FlagUser)
	if !hasOffscreen && !configuredOffscreen {
		return nil
	}
	existingByUser := map[string]RunnerHost{}
	var users []string
	seen := map[string]bool{}
	addUser := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		users = append(users, u)
	}
	for _, entry := range hostEntries {
		if entry.mode != RunnerModeOffscreen || entry.host == nil {
			continue
		}
		u := strings.TrimSpace(entry.host.User())
		if u == "" {
			u = strings.TrimSpace(entry.user)
		}
		if u != "" {
			existingByUser[u] = entry.host
			addUser(u)
		}
	}
	for _, v := range views {
		if v.Mode == RunnerModeOffscreen {
			addUser(v.User)
		}
	}
	if flagUser != "" {
		addUser(flagUser)
	} else if configuredOffscreen {
		addUser(envUser)
		for _, item := range m.Config.AllOffscreenUsers() {
			addUser(item.User)
		}
		if len(users) == 0 {
			addUser(m.offscreenUser())
		}
	}
	if len(users) == 0 {
		host, err := m.hostForMode(RunnerModeOffscreen)
		user := strings.TrimSpace(m.offscreenUser())
		if host != nil && strings.TrimSpace(host.User()) != "" {
			user = strings.TrimSpace(host.User())
		}
		return []doctorOffscreenTarget{{user: user, host: host, err: err}}
	}
	out := make([]doctorOffscreenTarget, 0, len(users))
	resolvedUsers := map[string]bool{}
	for _, u := range users {
		if h, ok := existingByUser[u]; ok {
			resolvedUsers[u] = true
			out = append(out, doctorOffscreenTarget{user: u, host: h})
			continue
		}
		h, err := m.hostForTarget(RunnerModeOffscreen, u)
		if err != nil {
			out = append(out, doctorOffscreenTarget{user: u, err: err})
			continue
		}
		actualUser := strings.TrimSpace(h.User())
		if actualUser == "" {
			actualUser = u
		}
		if resolvedUsers[actualUser] {
			continue
		}
		resolvedUsers[actualUser] = true
		out = append(out, doctorOffscreenTarget{user: actualUser, host: h})
	}
	return out
}

func (m *RunnerManager) Doctor(_ ...DoctorOptions) (RunnerDoctorReport, error) {
	report := RunnerDoctorReport{Checks: []DoctorCheck{}}
	add := func(name, status, detail, fix string) {
		report.Checks = append(report.Checks, DoctorCheck{Name: name, Status: status, Detail: detail, Fix: fix})
	}

	if m.goos() != "darwin" {
		add("macOS platform", "FAIL", "unsupported platform: "+m.goos(), "")
	} else {
		add("macOS platform", "PASS", "darwin/"+m.goarch(), "")
	}

	hostEntries, _, hostErr := m.collectHosts()
	hostByMode := map[string]RunnerHost{}
	hostByTarget := map[string]RunnerHost{}
	if hostErr == nil {
		for _, entry := range hostEntries {
			hostByMode[entry.mode] = entry.host
			hostByTarget[entry.mode+"\x00"+entry.host.User()] = entry.host
		}
	}
	resolveDoctorHost := func(v RunnerView) (RunnerHost, bool) {
		if h, ok := hostByTarget[v.Mode+"\x00"+v.User]; ok {
			return h, true
		}
		h, ok := hostByMode[v.Mode]
		return h, ok
	}
	views, _, scanErr := m.scanRunners(false)
	var hookProblems []string
	switch {
	case scanErr != nil:
		add("Managed runners", "FAIL", "scan managed runners: "+firstLine(scanErr.Error()), "aquarun runner list")
	case len(views) == 0:
		add("Managed runners", "PASS", "no managed runners", "")
	default:
		var problems []string
		for _, v := range views {
			var reasons []string
			if !v.DirExists {
				reasons = append(reasons, "directory missing")
			} else if host, ok := resolveDoctorHost(v); !ok {
				reasons = append(reasons, "host unavailable")
			} else {
				runnerFile := filepath.Join(v.Dir, ".runner")
				if exists, isDir, err := host.PathExists(runnerFile); err != nil || !exists || isDir {
					reasons = append(reasons, ".runner unreadable")
				} else if raw, readErr := host.ReadFile(runnerFile); readErr != nil {
					reasons = append(reasons, ".runner unreadable")
				} else if _, parseErr := ParseDotRunnerConfig(raw); parseErr != nil {
					reasons = append(reasons, ".runner unreadable")
				}
				runsvc := filepath.Join(v.Dir, "runsvc.sh")
				if exists, isDir, err := host.PathExists(runsvc); err != nil || !exists || isDir {
					reasons = append(reasons, "runsvc.sh missing")
				} else if !runnerPathExecutable(host, runsvc) {
					reasons = append(reasons, "runsvc.sh not executable")
				}
				if home, homeErr := host.HomeDir(); homeErr == nil {
					rec, recErr := ReadRunnerRecord(host, home, v.ID)
					if recErr != nil {
						rec = RunnerRecord{ID: v.ID, Dir: v.Dir, Mode: v.Mode, User: v.User, SessionType: v.SessionType}
					}
					for _, issue := range InspectRunnerHookIssues(host, home, rec) {
						reasons = append(reasons, issue.Reason)
						hookProblems = append(hookProblems, fmt.Sprintf("%s: %s", v.ID, issue.Reason))
					}
				}
			}
			if !v.PlistExists {
				reasons = append(reasons, "plist missing")
			}
			if v.State == RunnerStateDegraded {
				reasons = append(reasons, "state degraded")
			}
			if len(reasons) > 0 {
				problems = append(problems, fmt.Sprintf("%s: %s", v.ID, strings.Join(reasons, ", ")))
			}
		}
		if len(problems) > 0 {
			fixCmd := "aquarun runner status <id> && aquarun runner restart --id <id>"
			if len(hookProblems) > 0 {
				fixCmd = "aquarun runner doctor --fix (or aquarun runner restart --id <id>)"
			}
			add("Managed runners", "FAIL", strings.Join(problems, "; "), fixCmd)
		} else {
			add("Managed runners", "PASS", fmt.Sprintf("%d managed runner(s) healthy", len(views)), "")
		}
	}

	offscreenTargets := m.doctorOffscreenTargets(views, hostEntries)
	if len(offscreenTargets) == 1 {
		t := offscreenTargets[0]
		if t.err != nil {
			add("Offscreen session", "WARN", fmt.Sprintf("offscreen host %s unavailable: %s", runnerDash(t.user), firstLine(t.err.Error())), "aquarun init --user "+FormatShellArg(t.user))
		} else {
			if ready, detail := t.host.AquaSessionReady(); ready {
				add("Offscreen session", "PASS", fmt.Sprintf("user=%s SSH ok, %s", t.host.User(), detail), "")
			} else {
				add("Offscreen session", "WARN", fmt.Sprintf("user=%s SSH ok but Aqua session offline: %s", t.host.User(), firstLine(detail)), "aquarun connect --wait 0")
			}
			ssCheck := CheckOffscreenScreensaverHost(t.host)
			add(ssCheck.Name, ssCheck.Status, ssCheck.Detail, ssCheck.Fix)
		}
	} else if len(offscreenTargets) > 1 {
		sessionStatus := "PASS"
		sessionFix := ""
		var sessionDetails []string
		ssStatus := "PASS"
		ssFix := ""
		var ssDetails []string
		for _, t := range offscreenTargets {
			if t.err != nil {
				sessionStatus = "WARN"
				sessionDetails = append(sessionDetails, fmt.Sprintf("offscreen host %s unavailable: %s", runnerDash(t.user), firstLine(t.err.Error())))
				if sessionFix == "" {
					sessionFix = "aquarun init --user " + FormatShellArg(t.user)
				}
				continue
			}
			if ready, detail := t.host.AquaSessionReady(); ready {
				sessionDetails = append(sessionDetails, fmt.Sprintf("user=%s SSH ok, %s", t.host.User(), detail))
			} else {
				sessionStatus = "WARN"
				sessionDetails = append(sessionDetails, fmt.Sprintf("user=%s SSH ok but Aqua session offline: %s", t.host.User(), firstLine(detail)))
				if sessionFix == "" {
					sessionFix = "aquarun connect --user " + FormatShellArg(t.host.User()) + " --wait 0"
				}
			}
			ssCheck := CheckOffscreenScreensaverHost(t.host)
			ssDetails = append(ssDetails, ssCheck.Detail)
			if ssCheck.Status != "PASS" {
				ssStatus = "WARN"
				if ssFix == "" {
					ssFix = ssCheck.Fix
				}
			}
		}
		add("Offscreen session", sessionStatus, strings.Join(sessionDetails, "; "), sessionFix)
		if len(ssDetails) > 0 {
			add("Offscreen screensaver", ssStatus, strings.Join(ssDetails, "; "), ssFix)
		}
	}

	discovered, _, discoverErr := m.DiscoverLegacyRunners()
	if discoverErr != nil {
		add("Legacy LaunchAgents", "WARN", "discover legacy runners: "+firstLine(discoverErr.Error()), "aquarun runner adopt --scan")
	} else {
		var unmanaged []DiscoveredRunner
		for _, item := range discovered {
			if !item.AlreadyManaged {
				unmanaged = append(unmanaged, item)
			}
		}
		if len(unmanaged) > 0 {
			dirs := make([]string, 0, len(unmanaged))
			fix := ""
			for _, item := range unmanaged {
				dirs = append(dirs, item.Dir)
				if fix == "" {
					if item.SuggestedAdoptCommand != "" {
						fix = item.SuggestedAdoptCommand
					} else {
						fix = "aquarun runner adopt " + ShellQuote(item.Dir)
					}
				}
			}
			add("Legacy LaunchAgents", "WARN", fmt.Sprintf("%d unmanaged legacy actions.runner LaunchAgent(s): %s", len(unmanaged), strings.Join(dirs, ", ")), fix)
		} else {
			add("Legacy LaunchAgents", "PASS", "no unmanaged legacy actions.runner LaunchAgents", "")
		}
	}

	output, pErr := m.pmsetOutput()
	if pErr != nil {
		add("Power sleep", "WARN", "unable to read pmset: "+firstLine(pErr.Error()), "sudo pmset -c sleep 0")
	} else if sleepSec, ok := ParsePMSetACSleep(output); !ok {
		add("Power sleep", "WARN", "could not determine AC power sleep setting", "sudo pmset -c sleep 0")
	} else if sleepSec > 0 {
		add("Power sleep", "WARN", fmt.Sprintf("AC power sleep=%ds; the Mac may sleep during CI jobs", sleepSec), "sudo pmset -c sleep 0")
	} else {
		add("Power sleep", "PASS", "AC power sleep=0 (no sleep)", "")
	}

	diskPath, _ := os.UserHomeDir()
	if strings.TrimSpace(diskPath) == "" {
		diskPath = string(os.PathSeparator)
	}
	freeBytes, diskErr := m.diskFree(diskPath)
	switch {
	case diskErr != nil:
		add("Disk space", "WARN", "disk free check failed: "+firstLine(diskErr.Error()), "aquarun runner clean --all --work")
	case freeBytes < runnerDoctorMinFreeBytes:
		add("Disk space", "WARN", fmt.Sprintf("%.1f GiB free (< 15 GiB threshold)", float64(freeBytes)/(1<<30)), "aquarun runner clean --all --work or aquarun runner clean --cache")
	default:
		add("Disk space", "PASS", fmt.Sprintf("%.1f GiB free", float64(freeBytes)/(1<<30)), "")
	}

	if len(views) > 0 {
		var qosSummary []string
		hooksEnabled := 0
		for _, v := range views {
			qosSummary = append(qosSummary, fmt.Sprintf("%s=%s", v.ID, normalizeRunnerQoSValue(v.QoS)))
			if v.JobHooks {
				hooksEnabled++
			}
		}
		if len(hookProblems) > 0 {
			add("Runner QoS & hooks", "FAIL", strings.Join(hookProblems, "; "), "aquarun runner doctor --fix")
		} else {
			add("Runner QoS & hooks", "PASS", fmt.Sprintf("qos=[%s], job_hooks=%d/%d enabled", strings.Join(qosSummary, ", "), hooksEnabled, len(views)), "")
		}

		var drifted []string
		firstDriftID := ""
		for _, v := range views {
			if len(v.ConfigDrift) == 0 {
				continue
			}
			if firstDriftID == "" {
				firstDriftID = v.ID
			}
			drifted = append(drifted, fmt.Sprintf("%s: %s", v.ID, strings.Join(v.ConfigDrift, "; ")))
		}
		if len(drifted) > 0 {
			add("Runner config sync", "WARN", strings.Join(drifted, " | "), fmt.Sprintf("aquarun runner up --id %s --env KEY=VALUE / --unset-env KEY (or aquarun runner restart --id %s)", FormatShellArg(firstDriftID), FormatShellArg(firstDriftID)))
		} else {
			add("Runner config sync", "PASS", fmt.Sprintf("descriptor, .env, and LaunchAgent plist in sync for %d runner(s)", len(views)), "")
		}
	}

	hasOffscreenAqua := false
	pausedCount := 0
	for _, v := range views {
		if v.Mode == RunnerModeOffscreen && normalizeRunnerSessionTypeValue(v.SessionType) == RunnerSessionAqua {
			hasOffscreenAqua = true
		}
		if v.State == RunnerStatePausedScreenLocked {
			pausedCount++
		}
	}
	if ws := m.InspectWatchdogStatus(); ws != nil && (ws.Installed || ws.Running || hasOffscreenAqua) {
		var wdBinIssues []string
		if wdHost, ok := m.watchdogHost(); ok && wdHost != nil {
			if wdHome, hErr := wdHost.HomeDir(); hErr == nil {
				wdBinIssues = InspectWatchdogBinaryHealth(wdHost, wdHome)
			}
		}
		switch {
		case len(wdBinIssues) > 0:
			add("Aqua watchdog", "FAIL", strings.Join(wdBinIssues, "; "), "aquarun runner watchdog start")
		case pausedCount > 0:
			add("Aqua watchdog", "WARN", fmt.Sprintf("running=%t keep_awake_active=%t paused_screen_locked=%d (%s)", ws.Running, ws.KeepAwakeActive, pausedCount, runnerDash(ws.LastTransitionReason)), "aquarun connect --wait 0")
		case ws.Running && strings.TrimSpace(ws.BinaryVersion) != "" && Version != "dev" && ws.BinaryVersion != Version:
			add("Aqua watchdog", "WARN", fmt.Sprintf("running pid=%d binary_version=%s differs from CLI %s", ws.PID, ws.BinaryVersion, Version), "aquarun runner watchdog restart")
		case ws.Running:
			verSuffix := ""
			if strings.TrimSpace(ws.BinaryVersion) != "" {
				verSuffix = " version=" + ws.BinaryVersion
			}
			add("Aqua watchdog", "PASS", fmt.Sprintf("running pid=%d%s keep_awake_active=%t aqua_watchdog=%t", ws.PID, verSuffix, ws.KeepAwakeActive, ws.AquaWatchdogEnabled), "")
		default:
			add("Aqua watchdog", "WARN", fmt.Sprintf("not running (installed=%t); offscreen Aqua runners will not auto-pause on screen lock", ws.Installed), "aquarun runner watchdog start --keep-awake --aqua-watchdog")
		}
		if ws.Running && len(ws.HeadlessKeepalive) > 0 {
			var authBad []string
			for u, hs := range ws.HeadlessKeepalive {
				if hs.State == HeadlessStateAuthErr {
					authBad = append(authBad, fmt.Sprintf("%s (%s)", u, runnerDash(hs.LastError)))
				}
			}
			sort.Strings(authBad)
			if len(authBad) > 0 {
				add("Headless keepalive", "WARN", "RFB auth failed: "+strings.Join(authBad, ", "), "aquarun connect --save-keychain")
			} else {
				add("Headless keepalive", "PASS", FormatHeadlessKeepaliveSummary(ws.HeadlessKeepalive), "")
			}
		}
	}

	authTarget := GitHubTarget{Host: githubComHost, Kind: "org", Scheme: "https", WebBase: "https://github.com", APIBase: githubComAPIBase}
	for _, v := range views {
		if target, err := ParseGitHubRunnerURL(v.GitHubURL); err == nil {
			authTarget = target
			break
		}
	}
	auth := m.githubClient().ProbeAuthReadiness(authTarget)
	if auth.Ready {
		add("GitHub auth", "PASS", fmt.Sprintf("ready via %s for %s", runnerDash(auth.Source), authTarget.Host), "")
	} else {
		add("GitHub auth", "WARN", auth.Detail, fmt.Sprintf("gh auth login --hostname %s (or pass --token / set GITHUB_TOKEN)", authTarget.Host))
	}

	report.OK = true
	for _, chk := range report.Checks {
		if chk.Status == "FAIL" {
			report.OK = false
		}
	}
	return report, nil
}

func tryRunnerDoctorHeadlessUnlock(
	user string,
	ws *WatchdogStatus,
	isReady func() bool,
	signalWake func(int) error,
	readFailure func(string, time.Time) (HeadlessKeepaliveStatus, bool),
	sleep func(time.Duration),
	now func() time.Time,
) bool {
	if !watchdogSupportsSIGUSR1(ws) || !watchdogManagesOffscreenUser(ws, user) {
		return false
	}
	if now == nil {
		now = time.Now
	}
	attemptStartedAt := now().UTC()
	if err := signalWake(ws.PID); err != nil {
		return false
	}
	unlocked, _, _ := waitForHeadlessWatchdogUnlock(headlessUnlockWaitOptions{
		User:             user,
		AttemptStartedAt: attemptStartedAt,
		Timeout:          10 * time.Second,
		PollInterval:     500 * time.Millisecond,
		IsReady:          isReady,
		ReadFailure:      readFailure,
		Sleep:            sleep,
		Now:              now,
	})
	return unlocked
}

func (m *RunnerManager) DoctorFix() (RunnerDoctorReport, error) {
	return m.doctorFix(false)
}

func (m *RunnerManager) doctorFix(skipHeadlessUnlock bool) (RunnerDoctorReport, error) {
	var fixed []string
	fixMgr := *m
	if strings.TrimSpace(fixMgr.Actor) == "" {
		fixMgr.Actor = "doctor-fix"
	}

	views, _, _ := fixMgr.scanRunners(false)
	hostEntries, _, _ := fixMgr.collectHosts()
	hasOffscreenAqua := false
	for _, v := range views {
		if v.Mode == RunnerModeOffscreen && normalizeRunnerSessionTypeValue(v.SessionType) == RunnerSessionAqua {
			hasOffscreenAqua = true
		}
	}
	offscreenTargets := fixMgr.doctorOffscreenTargets(views, hostEntries)
	for _, t := range offscreenTargets {
		if t.err != nil || t.host == nil {
			continue
		}
		ssChk := CheckOffscreenScreensaverHost(t.host)
		if ssChk.Status != "PASS" {
			if EnsureOffscreenScreensaverDisabledHost(t.host) {
				fixed = append(fixed, fmt.Sprintf("Disabled offscreen screensaver auto-lock for %s (idleTime=0)", t.host.User()))
			}
		}
	}

	if ws := fixMgr.InspectWatchdogStatus(); ws != nil && (ws.Installed || ws.Running || hasOffscreenAqua) {
		wdBinBad := false
		wdHost, hasWDHost := fixMgr.watchdogHost()
		wdHome := ""
		if hasWDHost && wdHost != nil {
			if h, hErr := wdHost.HomeDir(); hErr == nil {
				wdHome = h
				if len(InspectWatchdogBinaryHealth(wdHost, wdHome)) > 0 {
					wdBinBad = true
				}
			}
		}
		switch {
		case wdBinBad:
			if repaired, err := fixMgr.repairWatchdogPlistBinary(wdHost, wdHome, ws, true); err == nil && repaired {
				fixed = append(fixed, fmt.Sprintf("Repaired %s plist binary", WatchdogLabel))
			}
		case !ws.Running:
			if ws.Installed && hasWDHost && wdHost != nil && wdHome != "" {
				if repaired, err := fixMgr.repairWatchdogPlistBinary(wdHost, wdHome, ws, true); err == nil && repaired {
					fixed = append(fixed, fmt.Sprintf("Started %s", WatchdogLabel))
					break
				}
			}
			wdOpts := watchdogOptionsFromExisting(wdHost, wdHome, ws, hasOffscreenAqua, true)
			if rec, err := fixMgr.WatchdogStart(wdOpts); err == nil && rec.OK {
				fixed = append(fixed, fmt.Sprintf("Started %s", WatchdogLabel))
			}
		case strings.TrimSpace(ws.BinaryVersion) != "" && Version != "dev" && ws.BinaryVersion != Version:
			if rec, err := fixMgr.WatchdogRestart(false); err == nil && rec.OK {
				fixed = append(fixed, fmt.Sprintf("Reloaded outdated %s (%s -> %s)", WatchdogLabel, ws.BinaryVersion, Version))
			}
		}
	}

	for _, v := range views {
		if !v.DirExists {
			continue
		}
		loc, _, locErr := fixMgr.locateRunnerOn(v.ID, v.Mode, v.User)
		if locErr != nil || loc.record.NoJobHooks {
			continue
		}
		if len(InspectRunnerHookIssues(loc.entry.host, loc.home, loc.record)) == 0 {
			continue
		}
		if _, busy := loc.entry.host.DetectBusyWorker(loc.record.Dir); busy {
			continue
		}
		resolvedStart, resolvedComplete, _ := resolveConfiguredHookPaths(loc.entry.host, loc.home, loc.record)
		hookPathDrifted := filepath.Clean(resolvedStart) != filepath.Clean(RunnerStartHookScriptPath(loc.record.Dir)) ||
			filepath.Clean(resolvedComplete) != filepath.Clean(RunnerCompleteHookScriptPath(loc.record.Dir))
		var (
			hookChanges []RunnerChange
			hookErr     error
		)
		if hookPathDrifted {
			snap, snapErr := captureRunnerArtifactSnapshot(loc.entry.host, loc.home, loc.record, false)
			if snapErr != nil {
				hookErr = snapErr
			} else {
				hookChanges, hookErr = reconcileRunnerManagedState(loc.entry.host, loc.home, &loc.record, runnerManagedSyncOptions{
					AquarunBin:                 fixMgr.resolveAquarunBin(),
					MigrateLegacyPassthrough:   true,
					RecordDotEnvChange:         true,
					WriteDescriptorBeforeFiles: true,
				})
				if hookErr != nil {
					snap.Restore(loc.entry.host)
				} else {
					label := loc.record.EffectiveLabel()
					plistPath := RunnerPlistPath(loc.home, v.ID)
					if st, printErr := loc.entry.host.LaunchctlPrint(label); printErr != nil {
						snap.Restore(loc.entry.host)
						hookErr = printErr
					} else if st.Loaded || st.Running() {
						shouldStart := normalizeRunnerSessionTypeValue(loc.record.SessionType) == RunnerSessionBackground || loc.aquaReady
						bootedOut, started, reErr := rebootstrapLaunchAgent(loc.entry.host, label, plistPath, true, shouldStart, fixMgr.sleep)
						if bootedOut {
							hookChanges = append(hookChanges, RunnerChange{Kind: "launchd", Action: "stop", Target: label, Summary: "Booted out LaunchAgent to apply repaired hook config"})
						}
						if reErr != nil {
							if !bootedOut {
								snap.Restore(loc.entry.host)
							}
							hookErr = reErr
						} else if started {
							hookChanges = append(hookChanges, RunnerChange{Kind: "launchd", Action: "start", Target: label, Summary: "Bootstrapped LaunchAgent with repaired hook config"})
						}
					}
				}
			}
		} else {
			hookChanges, hookErr = syncRunnerHookScripts(
				loc.entry.host,
				loc.record.Dir,
				fixMgr.resolveAquarunBin(),
				v.ID,
				normalizeRunnerSessionTypeValue(loc.record.SessionType),
				loc.record.MinFreeDiskGB,
			)
		}
		if hookErr != nil {
			repairRec := RunnerReceipt{Action: "hook_repair", Actor: fixMgr.actor(), RunnerID: v.ID, Changes: hookChanges}
			fixMgr.appendEvent(&repairRec, RunnerEvent{
				Action:   "hook_repair",
				RunnerID: v.ID,
				Mode:     loc.entry.mode,
				User:     loc.entry.host.User(),
				Status:   "failed",
				Message:  fmt.Sprintf("Repair runner hooks for %s failed: %s", v.ID, firstLine(hookErr.Error())),
			})
			continue
		}
		if len(hookChanges) > 0 {
			repairRec := RunnerReceipt{Action: "hook_repair", Actor: fixMgr.actor(), RunnerID: v.ID, Changes: hookChanges}
			fixMgr.appendEvent(&repairRec, RunnerEvent{
				Action:   "hook_repair",
				RunnerID: v.ID,
				Mode:     loc.entry.mode,
				User:     loc.entry.host.User(),
				Status:   "ok",
				Message:  fmt.Sprintf("Repaired runner hooks for %s", v.ID),
			})
			fixed = append(fixed, fmt.Sprintf("Repaired runner hooks for %s (%s/%s)", v.ID, v.Mode, v.User))
		}
	}

	isRealHost := fixMgr.HostFactory == nil && fixMgr.HostFactoryForUser == nil && fixMgr.WatchdogHost == nil
	if !skipHeadlessUnlock && isRealHost && len(offscreenTargets) > 0 {
		ws := fixMgr.InspectWatchdogStatus()
		for _, t := range offscreenTargets {
			if t.err != nil || t.host == nil {
				continue
			}
			host := t.host
			if ready, _ := host.AquaSessionReady(); !ready && HasOffscreenKeychainPassword(t.user) {
				if tryRunnerDoctorHeadlessUnlock(
					t.user,
					ws,
					func() bool {
						ok, _ := host.AquaSessionReady()
						return ok
					},
					signalRunningWatchdogWake,
					readHeadlessFailureSince,
					fixMgr.sleep,
					fixMgr.now,
				) {
					fixed = append(fixed, fmt.Sprintf("Unlocked offscreen Aqua session headlessly for %s", t.user))
				}
			}
		}
	}

	views, _, _ = fixMgr.scanRunners(false)
	for _, v := range views {
		if v.ManualStopped || v.State == RunnerStateDegraded || isRunningState(v.State) {
			continue
		}
		if !v.DirExists || !v.PlistExists {
			continue
		}
		if normalizeRunnerSessionTypeValue(v.SessionType) == RunnerSessionAqua {
			if ready, _ := fixMgr.aquaReadyForTarget(v.Mode, v.User); !ready {
				continue
			}
		}
		if rec, err := fixMgr.startRunnerOn(v.ID, v.Mode, v.User, false); err == nil && rec.OK {
			fixed = append(fixed, fmt.Sprintf("Started runner %s (%s/%s)", v.ID, v.Mode, v.User))
		}
	}

	report, err := m.Doctor()
	if err != nil {
		return report, err
	}
	report.Fixed = fixed
	return report, nil
}

type runnerFileModeHost interface {
	FilePerm(path string) (os.FileMode, bool)
}

func runnerPathExecutable(host RunnerHost, path string) bool {
	if modeHost, ok := host.(runnerFileModeHost); ok {
		if perm, known := modeHost.FilePerm(path); known {
			return perm&0o111 != 0
		}
	}
	_, err := host.Run("test -x "+ShellQuote(path), nil)
	return err == nil
}

type RunnerStatusSummary struct {
	Total              int `json:"total"`
	RunningIdle        int `json:"running_idle"`
	RunningBusy        int `json:"running_busy"`
	PendingAqua        int `json:"pending_aqua"`
	PausedScreenLocked int `json:"paused_screen_locked"`
	Stopped            int `json:"stopped"`
	Degraded           int `json:"degraded"`
}

func (s RunnerStatusSummary) Compact() string {
	var parts []string
	add := func(label string, n int) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", label, n))
		}
	}
	add("running_idle", s.RunningIdle)
	add("running_busy", s.RunningBusy)
	add("paused_screen_locked", s.PausedScreenLocked)
	add("pending_aqua", s.PendingAqua)
	add("degraded", s.Degraded)
	add("stopped", s.Stopped)
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

func addRunnerStateToSummary(summary *RunnerStatusSummary, state string) {
	summary.Total++
	switch state {
	case RunnerStateRunningIdle:
		summary.RunningIdle++
	case RunnerStateRunningBusy:
		summary.RunningBusy++
	case RunnerStatePendingAqua:
		summary.PendingAqua++
	case RunnerStatePausedScreenLocked:
		summary.PausedScreenLocked++
	case RunnerStateDegraded:
		summary.Degraded++
	default:
		summary.Stopped++
	}
}

func watchdogStateSnapshotFresh(st WatchdogState, now time.Time) bool {
	if st.PID <= 0 || !defaultProcessAlive(st.PID) {
		return false
	}
	ts, err := time.Parse(time.RFC3339, strings.TrimSpace(st.UpdatedAt))
	if err != nil {
		return false
	}
	interval := time.Duration(st.IntervalSec) * time.Second
	if interval <= 0 {
		interval = time.Duration(DefaultWatchdogIntervalSec) * time.Second
	}
	maxAge := 3 * interval
	if maxAge < 2*time.Minute {
		maxAge = 2 * time.Minute
	}
	age := now.Sub(ts)
	return age >= -time.Minute && age <= maxAge
}

func quickLocalRunnerStatus(home string) (RunnerStatusSummary, bool) {
	if strings.TrimSpace(home) == "" {
		return RunnerStatusSummary{}, false
	}
	host := &localRunnerHost{user: CurrentUsername(), uid: os.Getuid(), home: home}
	return quickLocalRunnerStatusOn(host, home)
}

func quickLocalRunnerStatusOn(host RunnerHost, home string) (RunnerStatusSummary, bool) {
	var summary RunnerStatusSummary
	if host == nil || strings.TrimSpace(home) == "" {
		return summary, false
	}
	seenKeys := map[string]bool{}
	paths, err := host.Glob(filepath.Join(RunnerDescriptorsDir(home), "*.json"))
	if err == nil && len(paths) > 0 {
		aquaReady, _ := host.AquaSessionReady()
		mgr := &RunnerManager{GOOS: runtime.GOOS}
		entry := runnerHostEntry{mode: RunnerModeHost, host: host}
		for _, path := range paths {
			id := strings.TrimSuffix(filepath.Base(path), ".json")
			if err := ValidateRunnerID(id); err != nil {
				continue
			}
			record, readErr := ReadRunnerRecord(host, home, id)
			if readErr != nil {
				continue
			}
			record.Mode = RunnerModeHost
			if strings.TrimSpace(record.User) == "" {
				record.User = host.User()
			}
			view := mgr.inspectRunner(entry, record, home, aquaReady, false)
			seenKeys[WatchdogRunnerKey(RunnerModeHost, record.User, id)] = true
			addRunnerStateToSummary(&summary, view.State)
		}
	}
	if wdState, wdErr := ReadWatchdogState(WatchdogStatePath(home)); wdErr == nil && len(wdState.Runners) > 0 && watchdogStateSnapshotFresh(wdState, time.Now()) {
		for key, rs := range wdState.Runners {
			if seenKeys[key] {
				continue
			}
			normKey := WatchdogRunnerKey(rs.Mode, rs.User, rs.ID)
			if seenKeys[normKey] {
				continue
			}
			seenKeys[normKey] = true
			state := rs.State
			if rs.PausedScreenLocked {
				state = RunnerStatePausedScreenLocked
			}
			addRunnerStateToSummary(&summary, state)
		}
	}
	return summary, summary.Total > 0
}

func quickLocalLegacyPlistCount(home string) int {
	if strings.TrimSpace(home) == "" {
		return 0
	}
	matches, err := filepath.Glob(filepath.Join(home, "Library", "LaunchAgents", "actions.runner.*.plist"))
	if err != nil {
		return 0
	}
	return len(matches)
}
