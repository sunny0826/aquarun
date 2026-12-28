package aquarun

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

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

func (m *RunnerManager) fillUpHostForMode(rec *RunnerReceipt, mode string) error {
	return m.fillUpHostForTarget(rec, mode, "")
}

func (m *RunnerManager) fillUpHostForTarget(rec *RunnerReceipt, mode, user string) error {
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

func selectUpManagedRunner(views []RunnerView, target GitHubTarget, explicitID, primaryMode, flagUser string, rec *RunnerReceipt) (*RunnerView, error) {
	flagUser = strings.TrimSpace(flagUser)
	matchesUser := func(v RunnerView) bool {
		return flagUser == "" || strings.TrimSpace(v.User) == flagUser
	}
	if explicitID != "" {
		for i := range views {
			if views[i].ID != explicitID || !matchesUser(views[i]) {
				continue
			}
			v := views[i]
			if raw := strings.TrimSpace(v.GitHubURL); raw != "" {
				norm, err := normalizeRunnerGitHubURL(raw)
				if err != nil {
					return nil, fmt.Errorf("runner id %q has invalid GitHub URL %q: %w", explicitID, raw, err)
				}
				if !strings.EqualFold(norm, target.URL) {
					return nil, fmt.Errorf("runner id %q is registered to %s, not %s; choose another --id or target", explicitID, norm, target.URL)
				}
			}
			return &v, nil
		}
		return nil, nil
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

func (m *RunnerManager) aquaReadyForMode(mode string) (bool, string) {
	return m.aquaReadyForTarget(mode, "")
}

func (m *RunnerManager) aquaReadyForTarget(mode, user string) (bool, string) {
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

func (m *RunnerManager) mergeRemoteOnce(rec *RunnerReceipt, target GitHubTarget, tok TokenOptions) {
	if rec == nil || rec.Runner == nil {
		return
	}
	gh := m.githubClient()
	if !gh.ProbeAuthReadiness(target).Ready {
		return
	}
	remote, err := gh.ListRemoteRunners(target, tok)
	if err != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("remote status unavailable for %s: %s", target.URL, firstLine(err.Error())))
		return
	}
	applyRemoteFields(rec.Runner, matchRemoteRunner(*rec.Runner, remote))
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
	if sub.Summary != "" {
		rec.Summary = sub.Summary
	}
	rec.Action = "up"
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
