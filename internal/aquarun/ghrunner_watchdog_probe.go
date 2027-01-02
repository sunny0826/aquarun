package aquarun

import (
	"fmt"
	"path/filepath"
	"strings"
)

const watchdogDescriptorRefreshInterval = 10

type watchdogProbeResult struct {
	ready  bool
	detail string
}

type watchdogCachedRecord struct {
	record      RunnerRecord
	dirExists   bool
	plistExists bool
}

type watchdogCachedHost struct {
	entry   runnerHostEntry
	home    string
	records []watchdogCachedRecord
}

type watchdogBatchRunner struct {
	Record       RunnerRecord
	Launchd      LaunchdStatus
	LaunchdErr   bool
	DirExists    bool
	DirChecked   bool
	PlistExists  bool
	PlistChecked bool
	WorkerPID    int
	WorkerBusy   bool
}

type watchdogBatchScanner interface {
	BatchWatchdogScan(home string, skipRemoteWhenLocked bool) (aquaReady bool, aquaDetail string, runners []watchdogBatchRunner, skippedRemote bool, err error)
}

type watchdogProbeCache struct {
	tick            int
	hosts           map[string]*watchdogCachedHost
	hostsIncomplete bool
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
	refreshHosts := len(e.probeCache.hosts) == 0 || e.probeCache.hostsIncomplete || e.probeCache.tick%watchdogDescriptorRefreshInterval == 1

	var entries []runnerHostEntry
	var warnings []string
	if refreshHosts {
		collected, warn, err := e.Manager.collectHosts()
		warnings = append(warnings, warn...)
		if err != nil {
			e.probeCache.hostsIncomplete = true
			return nil, nil, warnings, err
		}
		incomplete := len(warn) > 0
		nextCache := make(map[string]*watchdogCachedHost, len(collected)+len(e.probeCache.hosts))
		if incomplete {
			for k, prev := range e.probeCache.hosts {
				nextCache[k] = prev
			}
		}
		for _, entry := range collected {
			k := watchdogHostCacheKey(entry.mode, entry.host.User())
			prev := e.probeCache.hosts[k]
			home, homeErr := entry.host.HomeDir()
			if homeErr != nil {
				incomplete = true
				warnings = append(warnings, fmt.Sprintf("%s: home directory: %s", entry.mode, firstLine(homeErr.Error())))
				if prev != nil {
					nextCache[k] = prev
				}
				continue
			}
			ch := &watchdogCachedHost{entry: entry, home: home}
			if prev != nil {
				ch.records = prev.records
			}
			nextCache[k] = ch
			entries = append(entries, entry)
		}
		e.probeCache.hosts = nextCache
		e.probeCache.hostsIncomplete = incomplete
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
					for _, cr := range ch.records {
						views = append(views, e.buildLockedCachedView(ch.entry, cr))
					}
					continue
				}
				recs := make([]watchdogCachedRecord, 0, len(batched))
				for _, item := range batched {
					rec := item.Record
					rec.Mode = entry.mode
					if strings.TrimSpace(rec.User) == "" {
						rec.User = user
					}
					dirExists := item.DirExists
					if !item.DirChecked {
						exists, isDir, _ := entry.host.PathExists(rec.Dir)
						dirExists = exists && isDir
					}
					plistExists := item.PlistExists
					if !item.PlistChecked {
						exists, _, _ := entry.host.PathExists(RunnerPlistPath(ch.home, rec.ID))
						plistExists = exists
					}
					recs = append(recs, watchdogCachedRecord{
						record:      rec,
						dirExists:   dirExists,
						plistExists: plistExists,
					})
					views = append(views, e.buildWatchdogView(entry, rec, ready, item.Launchd, item.LaunchdErr, dirExists, plistExists, item.WorkerPID, item.WorkerBusy))
				}
				ch.records = recs
				continue
			}
			warnings = append(warnings, fmt.Sprintf("%s: batch scan: %s", entry.mode, firstLine(batchErr.Error())))
		}

		ready, detail := entry.host.AquaSessionReady()
		probeMap[hk] = watchdogProbeResult{ready: ready, detail: detail}

		if !ready && entry.mode == RunnerModeOffscreen && e.canReuseLockedOffscreenCache(ch, user) && !refreshHosts {
			for _, cr := range ch.records {
				views = append(views, e.buildLockedCachedView(ch.entry, cr))
			}
			continue
		}

		freshLoaded := false
		if entry.mode == RunnerModeHost || refreshHosts || len(ch.records) == 0 {
			recs, scanWarns := loadWatchdogHostRecords(entry, ch.home)
			warnings = append(warnings, scanWarns...)
			ch.records = recs
			freshLoaded = true
		}
		for i := range ch.records {
			cr := &ch.records[i]
			rec := cr.record
			label := strings.TrimSpace(rec.Label)
			if label == "" {
				label = RunnerLabelForID(rec.ID)
			}
			status, printErr := entry.host.LaunchctlPrint(label)
			if printErr != nil {
				warnings = append(warnings, fmt.Sprintf("%s: launchctl print %s: %s", entry.mode, label, firstLine(printErr.Error())))
			}
			if !status.Running() && !freshLoaded {
				if updated, readErr := ReadRunnerRecord(entry.host, ch.home, rec.ID); readErr == nil {
					updated.Mode = entry.mode
					if strings.TrimSpace(updated.User) == "" {
						updated.User = user
					}
					rec = updated
					cr.record = updated
				}
				dirExists, isDir, _ := entry.host.PathExists(rec.Dir)
				plistExists, _, _ := entry.host.PathExists(RunnerPlistPath(ch.home, rec.ID))
				cr.dirExists = dirExists && isDir
				cr.plistExists = plistExists
			}
			workerPID := 0
			busy := false
			if status.Running() && cr.dirExists {
				workerPID, busy = entry.host.DetectBusyWorker(rec.Dir)
			}
			views = append(views, e.buildWatchdogView(entry, rec, ready, status, printErr != nil, cr.dirExists, cr.plistExists, workerPID, busy))
		}
	}
	sortRunnerViews(views)
	return views, probeMap, warnings, nil
}

func (e *WatchdogEngine) canReuseLockedOffscreenCache(ch *watchdogCachedHost, user string) bool {
	if ch == nil || len(ch.records) == 0 {
		return false
	}
	for _, cr := range ch.records {
		if normalizeRunnerSessionTypeValue(cr.record.SessionType) != RunnerSessionAqua {
			return false
		}
		if !cr.dirExists || !cr.plistExists {
			return false
		}
		key := WatchdogRunnerKey(ch.entry.mode, user, cr.record.ID)
		rs, ok := e.state.Runners[key]
		if !ok || rs.PendingDrain || isRunningState(rs.State) || rs.State == RunnerStateDegraded {
			return false
		}
		if !rs.PausedScreenLocked && !rs.PendingAquaResume && !rs.ManualStopped {
			return false
		}
	}
	return true
}

func (e *WatchdogEngine) buildLockedCachedView(entry runnerHostEntry, cr watchdogCachedRecord) RunnerView {
	rec := cr.record
	user := entry.host.User()
	key := WatchdogRunnerKey(entry.mode, user, rec.ID)
	rs := e.state.Runners[key]
	state := RunnerStatePendingAqua
	switch {
	case !cr.dirExists || !cr.plistExists:
		state = RunnerStateDegraded
	case rec.ManualStopped || rs.ManualStopped:
		state = RunnerStateStopped
	case rs.PausedScreenLocked:
		state = RunnerStatePausedScreenLocked
	}
	label := strings.TrimSpace(rec.Label)
	if label == "" {
		label = RunnerLabelForID(rec.ID)
	}
	return RunnerView{
		ID:            rec.ID,
		Dir:           rec.Dir,
		Mode:          entry.mode,
		User:          user,
		SessionType:   normalizeRunnerSessionTypeValue(rec.SessionType),
		QoS:           normalizeRunnerQoSValue(rec.QoS),
		Label:         label,
		State:         state,
		Managed:       true,
		ManualStopped: rec.ManualStopped,
		DirExists:     cr.dirExists,
		PlistExists:   cr.plistExists,
	}
}

func (e *WatchdogEngine) buildWatchdogView(entry runnerHostEntry, rec RunnerRecord, aquaReady bool, status LaunchdStatus, printFailed, dirExists, plistExists bool, workerPID int, busy bool) RunnerView {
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
	case !dirExists:
		state = RunnerStateDegraded
	case status.Running():
		if busy {
			state = RunnerStateRunningBusy
		} else {
			state = RunnerStateRunningIdle
		}
	case !plistExists:
		state = RunnerStateDegraded
	case printFailed:
		state = RunnerStateDegraded
	case status.Loaded && status.HasLastExit && status.LastExitCode != 0:
		state = RunnerStateDegraded
	case sessionType == RunnerSessionAqua && !aquaReady && rec.ManualStopped:
		state = RunnerStateStopped
	case sessionType == RunnerSessionAqua && !aquaReady && pausedLocked:
		state = RunnerStatePausedScreenLocked
	case sessionType == RunnerSessionAqua && !aquaReady:
		state = RunnerStatePendingAqua
	}
	return RunnerView{
		ID:            rec.ID,
		Dir:           rec.Dir,
		Mode:          entry.mode,
		User:          user,
		SessionType:   sessionType,
		QoS:           normalizeRunnerQoSValue(rec.QoS),
		Label:         label,
		State:         state,
		PID:           status.PID,
		WorkerPID:     workerPID,
		Managed:       true,
		ManualStopped: rec.ManualStopped,
		DirExists:     dirExists,
		PlistExists:   plistExists,
	}
}

func loadWatchdogHostRecords(entry runnerHostEntry, home string) ([]watchdogCachedRecord, []string) {
	var warnings []string
	pattern := filepath.Join(RunnerDescriptorsDir(home), "*.json")
	paths, err := entry.host.Glob(pattern)
	if err != nil {
		return nil, []string{fmt.Sprintf("%s: list runners: %s", entry.mode, firstLine(err.Error()))}
	}
	recs := make([]watchdogCachedRecord, 0, len(paths))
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
		dirExists, isDir, _ := entry.host.PathExists(record.Dir)
		plistExists, _, _ := entry.host.PathExists(RunnerPlistPath(home, record.ID))
		recs = append(recs, watchdogCachedRecord{
			record:      record,
			dirExists:   dirExists && isDir,
			plistExists: plistExists,
		})
	}
	return recs, warnings
}
