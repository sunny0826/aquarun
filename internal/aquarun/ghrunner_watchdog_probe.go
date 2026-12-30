package aquarun

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

const watchdogDescriptorRefreshInterval = 10

type watchdogProbeResult struct {
	ready  bool
	detail string
}

type watchdogCachedHost struct {
	entry   runnerHostEntry
	home    string
	records []RunnerRecord
}

type watchdogBatchRunner struct {
	Record     RunnerRecord
	Launchd    LaunchdStatus
	WorkerPID  int
	WorkerBusy bool
}

type watchdogBatchScanner interface {
	BatchWatchdogScan(home string, skipRemoteWhenLocked bool) (aquaReady bool, aquaDetail string, runners []watchdogBatchRunner, skippedRemote bool, err error)
}

type watchdogProbeCache struct {
	tick  int
	hosts map[string]*watchdogCachedHost
}

func watchdogHostCacheKey(mode, user string) string {
	return strings.TrimSpace(mode) + ":" + strings.TrimSpace(user)
}

func (e *WatchdogEngine) scanForTick() ([]RunnerView, map[string]watchdogProbeResult, []string, error) {
	if e.ScanRunnersFn != nil {
		views, warnings, err := e.ScanRunnersFn()
		return views, nil, warnings, err
	}
	if e.Manager == nil {
		return nil, nil, nil, nil
	}
	if e.probeCache == nil {
		e.probeCache = &watchdogProbeCache{hosts: map[string]*watchdogCachedHost{}}
	}
	e.probeCache.tick++
	refreshHosts := len(e.probeCache.hosts) == 0 || e.probeCache.tick%watchdogDescriptorRefreshInterval == 1

	var entries []runnerHostEntry
	var warnings []string
	if refreshHosts {
		collected, warn, err := e.Manager.collectHosts()
		warnings = append(warnings, warn...)
		if err != nil {
			return nil, nil, warnings, err
		}
		entries = collected
		nextCache := make(map[string]*watchdogCachedHost, len(entries))
		for _, entry := range entries {
			k := watchdogHostCacheKey(entry.mode, entry.host.User())
			prev := e.probeCache.hosts[k]
			home, homeErr := entry.host.HomeDir()
			if homeErr != nil {
				warnings = append(warnings, fmt.Sprintf("%s: home directory: %s", entry.mode, firstLine(homeErr.Error())))
				continue
			}
			ch := &watchdogCachedHost{entry: entry, home: home}
			if prev != nil {
				ch.records = prev.records
			}
			nextCache[k] = ch
		}
		e.probeCache.hosts = nextCache
	} else {
		for _, ch := range e.probeCache.hosts {
			entries = append(entries, ch.entry)
		}
	}

	probeMap := make(map[string]watchdogProbeResult, len(entries))
	var views []RunnerView
	for _, entry := range entries {
		user := entry.host.User()
		hk := watchdogHostCacheKey(entry.mode, user)
		ch := e.probeCache.hosts[hk]
		if ch == nil {
			continue
		}
		if batchHost, ok := entry.host.(watchdogBatchScanner); ok {
			canSkip := entry.mode == RunnerModeOffscreen && e.canReuseLockedOffscreenCache(ch, user) && !refreshHosts
			ready, detail, batched, skipped, batchErr := batchHost.BatchWatchdogScan(ch.home, canSkip)
			if batchErr == nil {
				probeMap[hk] = watchdogProbeResult{ready: ready, detail: detail}
				if skipped {
					for _, rec := range ch.records {
						views = append(views, e.buildLockedCachedView(ch.entry, rec))
					}
					continue
				}
				recs := make([]RunnerRecord, 0, len(batched))
				for _, item := range batched {
					rec := item.Record
					rec.Mode = entry.mode
					if strings.TrimSpace(rec.User) == "" {
						rec.User = user
					}
					recs = append(recs, rec)
					views = append(views, e.buildWatchdogView(entry, rec, ready, item.Launchd, item.WorkerPID, item.WorkerBusy))
				}
				ch.records = recs
				continue
			}
			warnings = append(warnings, fmt.Sprintf("%s: batch scan: %s", entry.mode, firstLine(batchErr.Error())))
		}

		ready, detail := entry.host.AquaSessionReady()
		probeMap[hk] = watchdogProbeResult{ready: ready, detail: detail}

		if !ready && entry.mode == RunnerModeOffscreen && e.canReuseLockedOffscreenCache(ch, user) && !refreshHosts {
			for _, rec := range ch.records {
				views = append(views, e.buildLockedCachedView(ch.entry, rec))
			}
			continue
		}

		if refreshHosts || len(ch.records) == 0 {
			recs, scanWarns := loadWatchdogHostRecords(entry, ch.home)
			warnings = append(warnings, scanWarns...)
			ch.records = recs
		}
		for _, rec := range ch.records {
			label := strings.TrimSpace(rec.Label)
			if label == "" {
				label = RunnerLabelForID(rec.ID)
			}
			status, printErr := entry.host.LaunchctlPrint(label)
			if printErr != nil {
				warnings = append(warnings, fmt.Sprintf("%s: launchctl print %s: %s", entry.mode, label, firstLine(printErr.Error())))
			}
			workerPID := 0
			busy := false
			if status.Running() {
				workerPID, busy = entry.host.DetectBusyWorker(rec.Dir)
			}
			views = append(views, e.buildWatchdogView(entry, rec, ready, status, workerPID, busy))
		}
	}
	sortRunnerViews(views)
	return views, probeMap, warnings, nil
}

func (e *WatchdogEngine) canReuseLockedOffscreenCache(ch *watchdogCachedHost, user string) bool {
	if ch == nil || len(ch.records) == 0 {
		return false
	}
	for _, rec := range ch.records {
		if normalizeRunnerSessionTypeValue(rec.SessionType) != RunnerSessionAqua {
			return false
		}
		key := WatchdogRunnerKey(ch.entry.mode, user, rec.ID)
		rs, ok := e.state.Runners[key]
		if !ok || rs.PendingDrain || isRunningState(rs.State) {
			return false
		}
		if !rs.PausedScreenLocked && !rs.PendingAquaResume && !rs.ManualStopped {
			return false
		}
	}
	return true
}

func (e *WatchdogEngine) buildLockedCachedView(entry runnerHostEntry, rec RunnerRecord) RunnerView {
	user := entry.host.User()
	key := WatchdogRunnerKey(entry.mode, user, rec.ID)
	rs := e.state.Runners[key]
	state := RunnerStatePendingAqua
	if rs.PausedScreenLocked {
		state = RunnerStatePausedScreenLocked
	}
	label := strings.TrimSpace(rec.Label)
	if label == "" {
		label = RunnerLabelForID(rec.ID)
	}
	return RunnerView{
		ID:          rec.ID,
		Dir:         rec.Dir,
		Mode:        entry.mode,
		User:        user,
		SessionType: normalizeRunnerSessionTypeValue(rec.SessionType),
		QoS:         normalizeRunnerQoSValue(rec.QoS),
		Label:       label,
		State:       state,
		Managed:     true,
	}
}

func (e *WatchdogEngine) buildWatchdogView(entry runnerHostEntry, rec RunnerRecord, aquaReady bool, status LaunchdStatus, workerPID int, busy bool) RunnerView {
	user := entry.host.User()
	label := strings.TrimSpace(rec.Label)
	if label == "" {
		label = RunnerLabelForID(rec.ID)
	}
	sessionType := normalizeRunnerSessionTypeValue(rec.SessionType)
	key := WatchdogRunnerKey(entry.mode, user, rec.ID)
	pausedLocked := e.state.Runners[key].PausedScreenLocked
	state := RunnerStateStopped
	switch {
	case status.Running():
		if busy {
			state = RunnerStateRunningBusy
		} else {
			state = RunnerStateRunningIdle
		}
	case status.Loaded && status.HasLastExit && status.LastExitCode != 0:
		state = RunnerStateDegraded
	case sessionType == RunnerSessionAqua && !aquaReady && pausedLocked:
		state = RunnerStatePausedScreenLocked
	case sessionType == RunnerSessionAqua && !aquaReady:
		state = RunnerStatePendingAqua
	}
	return RunnerView{
		ID:          rec.ID,
		Dir:         rec.Dir,
		Mode:        entry.mode,
		User:        user,
		SessionType: sessionType,
		QoS:         normalizeRunnerQoSValue(rec.QoS),
		Label:       label,
		State:       state,
		PID:         status.PID,
		WorkerPID:   workerPID,
		Managed:     true,
	}
}

func loadWatchdogHostRecords(entry runnerHostEntry, home string) ([]RunnerRecord, []string) {
	var warnings []string
	pattern := filepath.Join(RunnerDescriptorsDir(home), "*.json")
	paths, err := entry.host.Glob(pattern)
	if err != nil {
		return nil, []string{fmt.Sprintf("%s: list runners: %s", entry.mode, firstLine(err.Error()))}
	}
	recs := make([]RunnerRecord, 0, len(paths))
	for _, path := range paths {
		id := strings.TrimSuffix(filepath.Base(path), ".json")
		if err := ValidateRunnerID(id); err != nil {
			continue
		}
		record, readErr := ReadRunnerRecord(entry.host, home, id)
		if readErr != nil {
			warnings = append(warnings, fmt.Sprintf("%s: read descriptor %s: %s", entry.mode, path, firstLine(readErr.Error())))
			continue
		}
		record.Mode = entry.mode
		if strings.TrimSpace(record.User) == "" {
			record.User = entry.host.User()
		}
		recs = append(recs, record)
	}
	return recs, warnings
}

func (h *sshRunnerHost) BatchWatchdogScan(home string, skipRemoteWhenLocked bool) (bool, string, []watchdogBatchRunner, bool, error) {
	consoleReady := true
	consoleDetail := ""
	rawIoreg, ioregErr := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
	if ioregErr != nil {
		consoleReady = false
		consoleDetail = fmt.Sprintf("query ioreg console users: %v", ioregErr)
	} else if parseErr := ParseConsoleSession(rawIoreg, h.uid, h.user, CurrentUsername()); parseErr != nil {
		consoleReady = false
		consoleDetail = firstLine(parseErr.Error())
	}
	if !consoleReady && skipRemoteWhenLocked {
		return false, consoleDetail, nil, true, nil
	}

	descDir := RunnerDescriptorsDir(home)
	inner := fmt.Sprintf(`dir=%s
if launchctl print "gui/%d" >/dev/null 2>&1; then printf '===AQUA_OK===\n'; fi
printf '===PS===\n'
ps -axo pid=,command= || true
if [ -d "$dir" ]; then
  for f in "$dir"/*.json; do
    [ -e "$f" ] || continue
    printf '===REC_FILE===%%s\n' "$f"
    cat "$f"
    printf '\n===REC_END===\n'
  done
fi
printf '===LAUNCHCTL_LIST===\n'
if [ -d "$dir" ]; then
  for f in "$dir"/*.json; do
    [ -e "$f" ] || continue
    base=$(basename "$f" .json)
    lbl="local.aquarun.runner.$base"
    printf '===LC_START===%%s\n' "$lbl"
    launchctl print "gui/%d/$lbl" 2>&1 || true
    printf '\n===LC_END===\n'
  done
fi`, ShellQuote(descDir), h.uid, h.uid)
	out, err := sshRun(h.user, h.sshKey, "/bin/sh -c "+ShellQuote(inner), nil)
	if err != nil {
		return false, "", nil, false, fmt.Errorf("batch watchdog scan on %s: %w (%s)", h.user, err, firstLine(string(out)))
	}
	guiOK, items := parseWatchdogBatchOutput(string(out), h.user)
	if !consoleReady {
		return false, consoleDetail, items, false, nil
	}
	if !guiOK {
		return false, fmt.Sprintf("gui/%d launchd domain unavailable for %s", h.uid, h.user), items, false, nil
	}
	return true, fmt.Sprintf("Aqua session active and unlocked for %s (gui/%d)", h.user, h.uid), items, false, nil
}

func parseWatchdogBatchOutput(raw, user string) (bool, []watchdogBatchRunner) {
	guiOK := strings.Contains(raw, "===AQUA_OK===")
	psText := ""
	if idx := strings.Index(raw, "===PS===\n"); idx >= 0 {
		rest := raw[idx+len("===PS===\n"):]
		if end := strings.Index(rest, "===REC_FILE==="); end >= 0 {
			psText = rest[:end]
		} else if end := strings.Index(rest, "===LAUNCHCTL_LIST==="); end >= 0 {
			psText = rest[:end]
		}
	}
	launchdByLabel := map[string]LaunchdStatus{}
	lcSection := raw
	if idx := strings.Index(raw, "===LAUNCHCTL_LIST==="); idx >= 0 {
		lcSection = raw[idx:]
	}
	for {
		start := strings.Index(lcSection, "===LC_START===")
		if start < 0 {
			break
		}
		lcSection = lcSection[start+len("===LC_START==="):]
		nl := strings.IndexByte(lcSection, '\n')
		if nl < 0 {
			break
		}
		lbl := strings.TrimSpace(lcSection[:nl])
		lcSection = lcSection[nl+1:]
		end := strings.Index(lcSection, "===LC_END===")
		if end < 0 {
			break
		}
		body := lcSection[:end]
		lcSection = lcSection[end+len("===LC_END==="):]
		if lbl != "" {
			launchdByLabel[lbl] = ParseLaunchctlPrint(body)
		}
	}

	var results []watchdogBatchRunner
	recSection := raw
	for {
		start := strings.Index(recSection, "===REC_FILE===")
		if start < 0 {
			break
		}
		recSection = recSection[start+len("===REC_FILE==="):]
		nl := strings.IndexByte(recSection, '\n')
		if nl < 0 {
			break
		}
		path := strings.TrimSpace(recSection[:nl])
		recSection = recSection[nl+1:]
		end := strings.Index(recSection, "===REC_END===")
		if end < 0 {
			break
		}
		body := strings.TrimSpace(recSection[:end])
		recSection = recSection[end+len("===REC_END==="):]
		id := strings.TrimSuffix(filepath.Base(path), ".json")
		if err := ValidateRunnerID(id); err != nil {
			continue
		}
		var rec RunnerRecord
		if err := json.Unmarshal([]byte(body), &rec); err != nil {
			continue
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
		rec.Mode = RunnerModeOffscreen
		if strings.TrimSpace(rec.User) == "" {
			rec.User = user
		}
		status := launchdByLabel[rec.Label]
		workerPID := 0
		busy := false
		if status.Running() {
			workerPID, busy = parseBusyWorkerPS(psText, rec.Dir)
		}
		results = append(results, watchdogBatchRunner{
			Record:     rec,
			Launchd:    status,
			WorkerPID:  workerPID,
			WorkerBusy: busy,
		})
	}
	return guiOK, results
}
