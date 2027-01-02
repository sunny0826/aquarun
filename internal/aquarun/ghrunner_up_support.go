package aquarun

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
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

type upResolveError struct{ error }

func (e upResolveError) Unwrap() error { return e.error }

func upResolveExitCode(err error) int {
	var resolveErr upResolveError
	if errors.As(err, &resolveErr) {
		return 1
	}
	return 2
}

func (m *RunnerManager) fillUpHost(rec *RunnerReceipt, mode string, host RunnerHost) error {
	home, err := host.HomeDir()
	if err != nil {
		return err
	}
	aquaReady, aquaDetail := host.AquaSessionReady()
	rec.Mode = mode
	rec.User = host.User()
	rec.UID = host.UID()
	rec.HomeDir = home
	rec.AquaReady = aquaReady
	rec.AquaDetail = aquaDetail
	return nil
}

func (m *RunnerManager) fillUpHostForTarget(rec *RunnerReceipt, mode, user string) error {
	if mode == RunnerModeHost {
		user = ""
	}
	host, err := m.hostForTarget(mode, user)
	if err != nil {
		return err
	}
	return m.fillUpHost(rec, mode, host)
}

func normalizeRunnerGitHubURL(raw string) (string, error) {
	normalized, err := NormalizeRunnerTargetInput(raw)
	if err != nil {
		return "", err
	}
	target, err := ParseGitHubRunnerURL(normalized)
	if err != nil {
		return "", err
	}
	return target.URL, nil
}

func selectUpManagedRunner(views []RunnerView, target GitHubTarget, explicitID, primaryMode, flagUser, envUser string, rec *RunnerReceipt) (*RunnerView, error) {
	flagUser = strings.TrimSpace(flagUser)
	envUser = strings.TrimSpace(envUser)
	matchesUser := func(v RunnerView) bool {
		return flagUser == "" || strings.TrimSpace(v.User) == flagUser
	}
	if explicitID != "" {
		var matched *RunnerView
		for i := range views {
			if views[i].ID != explicitID || !matchesUser(views[i]) {
				continue
			}
			v := views[i]
			if matched == nil || (flagUser == "" && envUser != "" && strings.TrimSpace(v.User) == envUser) {
				copyV := v
				matched = &copyV
				if flagUser == "" && envUser != "" && strings.TrimSpace(v.User) == envUser {
					break
				}
			}
		}
		if matched == nil {
			return nil, nil
		}
		if raw := strings.TrimSpace(matched.GitHubURL); raw != "" {
			norm, err := normalizeRunnerGitHubURL(raw)
			if err != nil {
				return nil, fmt.Errorf("runner id %q has invalid GitHub URL %q: %w", explicitID, redactURLCredentials(raw), err)
			}
			if !strings.EqualFold(norm, target.URL) {
				return nil, fmt.Errorf("runner id %q is registered to %s, not %s; choose another --id or target", explicitID, norm, target.URL)
			}
		}
		return matched, nil
	}
	var candidates []RunnerView
	for _, v := range views {
		if !matchesUser(v) {
			continue
		}
		norm, err := normalizeRunnerGitHubURL(v.GitHubURL)
		if err != nil || !strings.EqualFold(norm, target.URL) {
			continue
		}
		candidates = append(candidates, v)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	best, bestScore := 0, -1
	for i, v := range candidates {
		score := 0
		if flagUser == "" && envUser != "" && strings.TrimSpace(v.User) == envUser {
			score += 4
		}
		if v.Mode == primaryMode {
			score += 2
		}
		if isRunningState(v.State) {
			score++
		}
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	if len(candidates) > 1 {
		ids := make([]string, len(candidates))
		for i, v := range candidates {
			ids[i] = v.ID
		}
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("multiple managed runners target %s (%s); selected %q", target.URL, strings.Join(ids, ", "), candidates[best].ID))
	}
	v := candidates[best]
	return &v, nil
}

func (m *RunnerManager) aquaReadyForTarget(mode, user string) (bool, string) {
	if mode == RunnerModeHost {
		user = ""
	}
	host, err := m.hostForTarget(mode, user)
	if err != nil {
		return false, err.Error()
	}
	return host.AquaSessionReady()
}

func isRunningState(state string) bool {
	return state == RunnerStateRunningIdle || state == RunnerStateRunningBusy
}

func applyRemoteFields(view *RunnerView, matched *RemoteRunnerInfo) {
	if view == nil || matched == nil {
		return
	}
	view.RemoteStatus = matched.Status
	busy := matched.Busy
	view.RemoteBusy = &busy
	view.RemoteLabels = append([]string(nil), matched.Labels...)
}

func (m *RunnerManager) waitForRemoteOnline(rec *RunnerReceipt, target GitHubTarget, waitSec int, tok TokenOptions) {
	if rec == nil || rec.Runner == nil || rec.DryRun || waitSec <= 0 || !isRunningState(rec.Runner.State) {
		return
	}
	gh := m.githubClient()
	if !gh.ProbeAuthReadiness(target).Ready {
		return
	}
	var lastErr error
	for elapsed := 0; elapsed < waitSec; elapsed++ {
		remote, err := gh.ListRemoteRunners(target, tok)
		if err != nil {
			lastErr = err
			break
		}
		matched := matchRemoteRunner(*rec.Runner, remote)
		if matched != nil {
			applyRemoteFields(rec.Runner, matched)
			if strings.EqualFold(strings.TrimSpace(matched.Status), "online") {
				return
			}
		}
		if elapsed < waitSec-1 {
			m.sleep(time.Second)
		}
	}
	if lastErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("remote status check failed for %s: %s", target.URL, firstLine(lastErr.Error())))
		return
	}
	rec.Warnings = append(rec.Warnings, fmt.Sprintf("timed out waiting for runner %q to appear online on GitHub after %ds", rec.Runner.ID, waitSec))
}

func mergeUpReceipt(rec *RunnerReceipt, sub RunnerReceipt, err error) {
	if sub.Mode != "" {
		rec.Mode = sub.Mode
	}
	if sub.User != "" {
		rec.User = sub.User
	}
	if sub.UID != 0 {
		rec.UID = sub.UID
	}
	if sub.HomeDir != "" {
		rec.HomeDir = sub.HomeDir
	}
	rec.AquaReady = sub.AquaReady
	if sub.AquaDetail != "" {
		rec.AquaDetail = sub.AquaDetail
	}
	if sub.Target != nil {
		rec.Target = sub.Target
	}
	if sub.RunnerID != "" {
		rec.RunnerID = sub.RunnerID
	}
	if sub.Runner != nil {
		rec.Runner = sub.Runner
	}
	if len(sub.Discovered) > 0 {
		rec.Discovered = sub.Discovered
	}
	rec.Status = sub.Status
	rec.Code = sub.Code
	rec.OK = sub.OK
	rec.ExitCode = sub.ExitCode
	if err != nil {
		rec.OK = false
		if rec.ExitCode == 0 {
			rec.ExitCode = 1
		}
		if sub.Error != "" {
			rec.Error = sub.Error
		} else {
			rec.Error = err.Error()
		}
	} else if sub.Error != "" {
		rec.Error = sub.Error
	}
	rec.Warnings = dedupeWarnings(append(rec.Warnings, sub.Warnings...))
	rec.Changes = append(rec.Changes, sub.Changes...)
	rec.PlannedChanges = append(rec.PlannedChanges, sub.PlannedChanges...)
	rec.NextActions = append(rec.NextActions, sub.NextActions...)
	if sub.RollbackCommand != "" {
		rec.RollbackCommand = sub.RollbackCommand
	}
	if sub.Auth != nil {
		rec.Auth = sub.Auth
	}
	if sub.InstalledVersion != "" {
		rec.InstalledVersion = sub.InstalledVersion
	}
	if sub.TargetVersion != "" {
		rec.TargetVersion = sub.TargetVersion
	}
	if sub.TokenSource != "" {
		rec.TokenSource = sub.TokenSource
	}
	if sub.Watchdog != nil {
		rec.Watchdog = sub.Watchdog
	}
	if sub.KeepAwakeActive != nil {
		rec.KeepAwakeActive = sub.KeepAwakeActive
	}
	if sub.LastTransitionReason != "" {
		rec.LastTransitionReason = sub.LastTransitionReason
	}
	if sub.Summary != "" {
		rec.Summary = sub.Summary
	}
	rec.Action = "up"
}

func (m *RunnerManager) applyUpWatchdog(rec *RunnerReceipt, opts UpOptions) {
	if opts.KeepAwake == nil && opts.AquaWatchdog == nil && strings.TrimSpace(opts.NotifyCmd) == "" {
		return
	}
	wdRec, wdErr := m.WatchdogStart(WatchdogOptions{
		KeepAwake:    opts.KeepAwake,
		AquaWatchdog: opts.AquaWatchdog,
		NotifyCmd:    opts.NotifyCmd,
		DryRun:       opts.DryRun,
	})
	if wdErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("watchdog: %s", firstLine(wdErr.Error())))
		return
	}
	rec.Changes = append(rec.Changes, wdRec.Changes...)
	rec.PlannedChanges = append(rec.PlannedChanges, wdRec.PlannedChanges...)
	rec.Watchdog = wdRec.Watchdog
	rec.KeepAwakeActive = wdRec.KeepAwakeActive
}

func validateRunnerEnvMutation(env map[string]string, unsetEnv []string) error {
	setKeys := make(map[string]bool, len(env))
	for rawKey := range env {
		k := strings.TrimSpace(rawKey)
		if !validDotEnvKey(k) {
			return fmt.Errorf("invalid --env key %q", rawKey)
		}
		setKeys[k] = true
	}
	for _, rawKey := range unsetEnv {
		k := strings.TrimSpace(rawKey)
		if !validDotEnvKey(k) {
			return fmt.Errorf("invalid --unset-env key %q", rawKey)
		}
		if setKeys[k] {
			return fmt.Errorf("env key %q cannot be passed to both --env and --unset-env", k)
		}
	}
	return nil
}

func validateRunnerExtraPathMutation(addPaths, unsetPaths []string) error {
	added := make(map[string]bool, len(addPaths))
	for _, raw := range addPaths {
		if p := strings.TrimSpace(raw); p != "" {
			added[p] = true
		}
	}
	for _, raw := range unsetPaths {
		p := strings.TrimSpace(raw)
		if p == "" {
			return errors.New("invalid empty --unset-extra-path")
		}
		if added[p] {
			return fmt.Errorf("extra path %q cannot be passed to both --extra-path and --unset-extra-path", p)
		}
	}
	return nil
}

type upConfigOverrides struct {
	QoS                   string
	SessionType           string
	SessionTypeExplicit   bool
	Env                   map[string]string
	UnsetEnv              []string
	ExtraPaths            []string
	UnsetExtraPaths       []string
	NoIsolateDirs         bool
	NoIsolateDirsExplicit bool
	NoJobHooks            bool
	JobHooksExplicit      bool
	MinFreeDiskGB         int
}

type upReconcilePlan struct {
	nextRecord        RunnerRecord
	removeEnvKeys     []string
	removeExtraPaths  []string
	qosChanged        bool
	sessionChanged    bool
	isolateChanged    bool
	envChanged        bool
	extraPathsChanged bool
	hooksChanged      bool
	driftDetected     bool
	changed           bool
}

func planUpConfigReconcile(host RunnerHost, home string, cur RunnerRecord, ov upConfigOverrides) (upReconcilePlan, error) {
	wantQoSExplicit := strings.TrimSpace(ov.QoS) != ""
	wantSessionExplicit := ov.SessionTypeExplicit || strings.TrimSpace(ov.SessionType) != ""
	wantIsolateExplicit := ov.NoIsolateDirsExplicit || ov.NoIsolateDirs
	wantJobHooksExplicit := ov.JobHooksExplicit || ov.NoJobHooks
	wantEnvExplicit := len(ov.Env) > 0
	wantUnsetExplicit := len(ov.UnsetEnv) > 0
	wantExtraPathsExplicit := len(ov.ExtraPaths) > 0
	wantUnsetExtraPathsExplicit := len(ov.UnsetExtraPaths) > 0
	wantMinGBExplicit := ov.MinFreeDiskGB > 0

	curQoS := normalizeRunnerQoSValue(cur.QoS)
	targetQoS := curQoS
	if wantQoSExplicit {
		targetQoS = normalizeRunnerQoSValue(ov.QoS)
	}
	curSession := normalizeRunnerSessionTypeValue(cur.SessionType)
	targetSession := curSession
	if wantSessionExplicit {
		targetSession = normalizeRunnerSessionTypeValue(ov.SessionType)
	}
	targetNoIsolate := cur.NoIsolateDirs
	if wantIsolateExplicit {
		targetNoIsolate = ov.NoIsolateDirs
	}
	targetNoHooks := cur.NoJobHooks
	if wantJobHooksExplicit {
		targetNoHooks = ov.NoJobHooks
	}
	curMinGB := NormalizeHookMinFreeDiskGB(cur.MinFreeDiskGB)
	targetMinGB := curMinGB
	if wantMinGBExplicit {
		targetMinGB = NormalizeHookMinFreeDiskGB(ov.MinFreeDiskGB)
	}

	nextEnv := cloneStringMap(cur.Env)
	envChanged := false
	if wantEnvExplicit {
		if nextEnv == nil {
			nextEnv = make(map[string]string, len(ov.Env))
		}
		for _, k := range sortedEnvKeys(ov.Env) {
			v := ov.Env[k]
			if curVal, exists := nextEnv[k]; !exists || curVal != v {
				nextEnv[k] = v
				envChanged = true
			}
		}
	}
	var removeEnvKeys []string
	if wantUnsetExplicit {
		existingDotEnvRaw, _, readErr := readOptionalRunnerFile(host, cur.Dir+"/.env")
		if readErr != nil {
			return upReconcilePlan{}, readErr
		}
		existingDotEnv := ParseDotEnv(existingDotEnvRaw)
		for _, rawKey := range ov.UnsetEnv {
			k := strings.TrimSpace(rawKey)
			if k == "" {
				continue
			}
			removeEnvKeys = append(removeEnvKeys, k)
			if _, exists := nextEnv[k]; exists {
				delete(nextEnv, k)
				envChanged = true
			}
		}
		if len(nextEnv) == 0 {
			nextEnv = nil
		}
		if !envChanged {
			preview := cur.Clone()
			preview.NoIsolateDirs = targetNoIsolate
			preview.NoJobHooks = targetNoHooks
			preview.Env = nextEnv
			wantEffective := runnerEffectiveEnv(home, preview)
			for _, k := range removeEnvKeys {
				if existingVal, exists := existingDotEnv[k]; exists {
					if wantVal, keep := wantEffective[k]; !keep || existingVal != wantVal {
						envChanged = true
						break
					}
				}
			}
		}
	}

	nextExtraPaths := append([]string(nil), cur.ExtraPaths...)
	extraPathsChanged := false
	if wantExtraPathsExplicit {
		merged := mergeExtraPaths(nextExtraPaths, cleanExtraPaths(ov.ExtraPaths))
		if !slices.Equal(merged, nextExtraPaths) {
			nextExtraPaths = merged
			extraPathsChanged = true
		}
	}
	var removeExtraPathList []string
	if wantUnsetExtraPathsExplicit {
		removeExtraPathList = cleanExtraPaths(ov.UnsetExtraPaths)
		filtered := removeExtraPaths(nextExtraPaths, removeExtraPathList)
		if !slices.Equal(filtered, nextExtraPaths) {
			nextExtraPaths = filtered
			extraPathsChanged = true
		}
		existingDotPathRaw, _, readErr := readOptionalRunnerFile(host, cur.Dir+"/.path")
		if readErr != nil {
			return upReconcilePlan{}, readErr
		}
		if removeDotPathEntries(existingDotPathRaw, home, removeExtraPathList) != strings.TrimRight(existingDotPathRaw, "\r\n") {
			extraPathsChanged = true
		}
	}

	missingHooks := false
	if !targetNoHooks {
		startExists, _, _ := host.PathExists(RunnerStartHookScriptPath(cur.Dir))
		completeExists, _, _ := host.PathExists(RunnerCompleteHookScriptPath(cur.Dir))
		if !startExists || !completeExists || len(InspectRunnerHookIssues(host, home, cur)) > 0 {
			missingHooks = true
		}
	}

	qosChanged := targetQoS != curQoS
	sessionChanged := targetSession != curSession
	isolateChanged := targetNoIsolate != cur.NoIsolateDirs
	hooksChanged := targetNoHooks != cur.NoJobHooks || (wantMinGBExplicit && targetMinGB != curMinGB) || missingHooks || (sessionChanged && !targetNoHooks)
	explicitConfigRequested := wantQoSExplicit || wantSessionExplicit || wantIsolateExplicit || wantEnvExplicit || wantUnsetExplicit || wantExtraPathsExplicit || wantUnsetExtraPathsExplicit || wantJobHooksExplicit || wantMinGBExplicit
	driftDetected := false
	if explicitConfigRequested {
		driftDetected = len(InspectRunnerConfigDrift(host, home, cur)) > 0
	}

	nextRecord := cur.Clone()
	nextRecord.QoS = targetQoS
	nextRecord.SessionType = targetSession
	nextRecord.NoIsolateDirs = targetNoIsolate
	nextRecord.NoJobHooks = targetNoHooks
	nextRecord.MinFreeDiskGB = targetMinGB
	nextRecord.Env = nextEnv
	nextRecord.ExtraPaths = nextExtraPaths

	return upReconcilePlan{
		nextRecord:        nextRecord,
		removeEnvKeys:     removeEnvKeys,
		removeExtraPaths:  removeExtraPathList,
		qosChanged:        qosChanged,
		sessionChanged:    sessionChanged,
		isolateChanged:    isolateChanged,
		envChanged:        envChanged,
		extraPathsChanged: extraPathsChanged,
		hooksChanged:      hooksChanged,
		driftDetected:     driftDetected,
		changed:           qosChanged || sessionChanged || isolateChanged || envChanged || extraPathsChanged || hooksChanged || driftDetected,
	}, nil
}

func (m *RunnerManager) reconcileUpExistingConfig(matched RunnerView, target GitHubTarget, opts UpOptions) (bool, RunnerReceipt, error) {
	rec := RunnerReceipt{Action: "up", DryRun: opts.DryRun, Actor: m.actor(), RunnerID: matched.ID}
	overrides := upConfigOverrides{
		QoS:                   opts.QoS,
		SessionType:           opts.SessionType,
		SessionTypeExplicit:   opts.SessionTypeExplicit,
		Env:                   opts.Env,
		UnsetEnv:              opts.UnsetEnv,
		ExtraPaths:            opts.ExtraPaths,
		UnsetExtraPaths:       opts.UnsetExtraPaths,
		NoIsolateDirs:         opts.NoIsolateDirs,
		NoIsolateDirsExplicit: opts.NoIsolateDirsExplicit,
		NoJobHooks:            opts.NoJobHooks,
		JobHooksExplicit:      opts.JobHooksExplicit,
		MinFreeDiskGB:         opts.MinFreeDiskGB,
	}
	wantAnyConfig := strings.TrimSpace(overrides.QoS) != "" ||
		overrides.SessionTypeExplicit || strings.TrimSpace(overrides.SessionType) != "" ||
		overrides.NoIsolateDirsExplicit || overrides.NoIsolateDirs ||
		len(overrides.Env) > 0 || len(overrides.UnsetEnv) > 0 ||
		len(overrides.ExtraPaths) > 0 || len(overrides.UnsetExtraPaths) > 0 ||
		overrides.JobHooksExplicit || overrides.NoJobHooks ||
		overrides.MinFreeDiskGB > 0
	watchdogRequested := opts.KeepAwake != nil || opts.AquaWatchdog != nil || strings.TrimSpace(opts.NotifyCmd) != ""
	stopped := !isRunningState(matched.State)
	if !stopped && !wantAnyConfig && !watchdogRequested {
		return false, rec, nil
	}
	loc, warnings, err := m.locateRunnerOn(matched.ID, matched.Mode, matched.User)
	if err != nil {
		rec.Warnings = append(rec.Warnings, warnings...)
		failRec, failErr := failRunnerReceipt(rec, err, 1)
		return true, failRec, failErr
	}
	m.fillLocatedReceipt(&rec, loc, warnings)
	diskPrevRecord := loc.record.Clone()
	prevRecord := diskPrevRecord.Clone()
	migratedProxy, migrateErr := migrateLegacyPlistPassthroughEnv(loc.entry.host, loc.home, &loc.record, overrides.UnsetEnv)
	if migrateErr != nil {
		return true, rec, migrateErr
	}
	if migratedProxy {
		prevRecord.Env = cloneStringMap(loc.record.Env)
	}

	plan, planErr := planUpConfigReconcile(loc.entry.host, loc.home, loc.record, overrides)
	if planErr != nil {
		return true, rec, planErr
	}
	if !plan.changed {
		return false, rec, nil
	}

	nextRecord := plan.nextRecord
	label := nextRecord.EffectiveLabel()
	plistPath := RunnerPlistPath(loc.home, matched.ID)
	descriptorPath := RunnerDescriptorPath(loc.home, matched.ID)
	targetSession := normalizeRunnerSessionTypeValue(nextRecord.SessionType)
	targetQoS := normalizeRunnerQoSValue(nextRecord.QoS)
	rec.RollbackCommand = buildRunnerUpConfigRollbackCommand(target, prevRecord, nextRecord)

	if opts.DryRun {
		planned := []RunnerChange{}
		if plan.hooksChanged {
			if nextRecord.NoJobHooks {
				planned = append(planned, RunnerChange{Kind: "hook", Action: "delete", Target: RunnerHooksDir(loc.record.Dir), Summary: "Would remove Pre/Post-Job hook scripts and .env entries"})
			} else {
				planned = append(planned, RunnerChange{Kind: "hook", Action: "write", Target: RunnerHooksDir(loc.record.Dir), Summary: "Would write Pre/Post-Job hook scripts and .env entries"})
			}
		}
		if plan.envChanged || plan.isolateChanged || plan.hooksChanged || plan.driftDetected {
			planned = append(planned, RunnerChange{Kind: "file", Action: "write", Target: loc.record.Dir + "/.env", Summary: "Would sync .env with runner descriptor (0600)"})
		}
		if plan.extraPathsChanged || plan.driftDetected {
			planned = append(planned, RunnerChange{Kind: "file", Action: "write", Target: loc.record.Dir + "/.path", Summary: "Would sync .path with runner descriptor"})
		}
		planned = append(planned,
			RunnerChange{Kind: "descriptor", Action: "write", Target: descriptorPath, Summary: fmt.Sprintf("Would update runner descriptor (session=%s, qos=%s, job_hooks=%t)", targetSession, targetQoS, !nextRecord.NoJobHooks)},
			RunnerChange{Kind: "plist", Action: "write", Target: plistPath, Summary: fmt.Sprintf("Would re-render LaunchAgent plist (%s, %s)", targetSession, runnerPlistQoSSummary(targetQoS))},
		)
		rec.PlannedChanges = planned
		rec.OK = true
		rec.ExitCode = 0
		rec.Status = matched.State
		rec.Runner = &matched
		return true, rec, nil
	}
	if workerPID, busy := loc.entry.host.DetectBusyWorker(loc.record.Dir); busy {
		busyRec, busyErr := m.busyFailure(rec, matched.ID, loc, workerPID)
		return true, busyRec, busyErr
	}
	snap, snapErr := captureRunnerArtifactSnapshot(loc.entry.host, loc.home, diskPrevRecord, false)
	if snapErr != nil {
		return true, rec, snapErr
	}
	rec.Changes = make([]RunnerChange, 0, 8)
	loc.record = nextRecord

	syncChanges, syncErr := reconcileRunnerManagedState(loc.entry.host, loc.home, &loc.record, runnerManagedSyncOptions{
		AquarunBin:                 m.resolveAquarunBin(),
		RemoveEnvKeys:              plan.removeEnvKeys,
		RemoveExtraPaths:           plan.removeExtraPaths,
		RecordDotEnvChange:         plan.envChanged || plan.hooksChanged || plan.isolateChanged,
		RecordDotPathChange:        plan.extraPathsChanged,
		WriteDescriptor:            true,
		WriteDescriptorBeforeFiles: true,
		SkipHooks:                  !plan.hooksChanged,
	})
	rec.Changes = append(rec.Changes, syncChanges...)
	if syncErr != nil {
		snap.Restore(loc.entry.host)
		return true, rec, syncErr
	}

	status, _ := loc.entry.host.LaunchctlPrint(label)
	if status.Loaded || status.Running() {
		shouldStart := targetSession == RunnerSessionBackground || loc.aquaReady
		bootedOut, started, err := rebootstrapLaunchAgent(loc.entry.host, label, plistPath, true, shouldStart, m.sleep)
		if bootedOut {
			rec.Changes = append(rec.Changes, RunnerChange{Kind: "launchd", Action: "stop", Target: label, Summary: "Booted out LaunchAgent to apply updated config"})
		}
		if err != nil {
			if !bootedOut {
				snap.Restore(loc.entry.host)
			}
			return true, rec, err
		}
		if started {
			rec.Changes = append(rec.Changes, RunnerChange{Kind: "launchd", Action: "start", Target: label, Summary: "Bootstrapped updated LaunchAgent"})
		}
	}
	view := m.inspectRunner(loc.entry, loc.record, loc.home, loc.aquaReady, false)
	rec.Runner = &view
	rec.Status = view.State
	rec.OK = true
	rec.ExitCode = 0
	return true, rec, nil
}

func dedupeWarnings(items []string) []string {
	if len(items) < 2 {
		return items
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}
