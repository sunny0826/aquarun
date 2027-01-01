package aquarun

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type HookProcessInfo struct {
	PID     int
	PPID    int
	UID     int
	Command string
	EnvText string
	CWD     string
}

type HookCompleteOptions struct {
	ID            string
	RunnerDir     string
	EventsPath    string
	SelfPID       int
	TargetUID     int
	JobTag        string
	GitHubRunID   string
	Now           func() time.Time
	Sleep         func(time.Duration)
	ListProcsFn   func(uid int) ([]HookProcessInfo, error)
	SignalFn      func(pid int, sig syscall.Signal) error
	AliveFn       func(pid int) bool
	HdiutilInfoFn func() ([]byte, error)
	DetachDMGFn   func(target string, force bool) error
	CleanTmpFn    func(tmpDir string) (int, error)
}

var protectedHookProcessMarkers = []string{
	"Runner.Worker",
	"Runner.Listener",
	"runsvc.sh",
	"sshd",
	"launchd",
	"loginwindow",
	"WindowServer",
	"Finder.app",
	"Dock.app",
	"cfprefsd",
	"distnoted",
	"UserEventAgent",
}

func isProtectedHookProcess(cmd string) bool {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return false
	}
	if strings.Contains(trimmed, "aquarun") && strings.Contains(trimmed, "watchdog") {
		return true
	}
	fields := strings.Fields(trimmed)
	if len(fields) > 0 {
		base := filepath.Base(fields[0])
		if base == "sshd" || base == "launchd" || base == "loginwindow" || base == "WindowServer" {
			return true
		}
	}
	for _, marker := range protectedHookProcessMarkers {
		if strings.Contains(trimmed, marker) {
			return true
		}
	}
	return false
}

func extractEnvValue(envText, key string) (string, bool) {
	if strings.TrimSpace(envText) == "" || strings.TrimSpace(key) == "" {
		return "", false
	}
	prefix := key + "="
	for offset := 0; offset <= len(envText)-len(prefix); {
		idx := strings.Index(envText[offset:], prefix)
		if idx < 0 {
			return "", false
		}
		start := offset + idx
		prevOK := start == 0 || envText[start-1] == ' ' || envText[start-1] == '\t' || envText[start-1] == '\n' || envText[start-1] == '\x00'
		if prevOK {
			valStart := start + len(prefix)
			valEnd := valStart
			for valEnd < len(envText) && envText[valEnd] != ' ' && envText[valEnd] != '\t' && envText[valEnd] != '\n' && envText[valEnd] != '\x00' {
				valEnd++
			}
			return envText[valStart:valEnd], true
		}
		offset = start + 1
	}
	return "", false
}

func envContainsKeyValue(envText, key, value string) bool {
	if strings.TrimSpace(value) == "" {
		return false
	}
	got, ok := extractEnvValue(envText, key)
	return ok && got == value
}

func BuildProtectedPIDSet(procs []HookProcessInfo, selfPID int) map[int]bool {
	ppidByPID := make(map[int]int, len(procs))
	for _, p := range procs {
		if p.PID > 0 {
			ppidByPID[p.PID] = p.PPID
		}
	}
	protected := map[int]bool{0: true, 1: true}
	protectChain := func(startPID int) {
		cur := startPID
		for steps := 0; cur > 1 && steps < len(procs)+4; steps++ {
			if protected[cur] {
				break
			}
			protected[cur] = true
			next, ok := ppidByPID[cur]
			if !ok || next == cur {
				break
			}
			cur = next
		}
	}
	if selfPID > 0 {
		protectChain(selfPID)
	}
	for _, p := range procs {
		if p.PID > 0 && isProtectedHookProcess(p.Command) {
			protectChain(p.PID)
		}
	}
	return protected
}

func resolveRunnerHomeForHook(runnerDir string) string {
	if homeDir, err := os.UserHomeDir(); err == nil && strings.TrimSpace(homeDir) != "" {
		return homeDir
	}
	return inferUserHomeFromRunnerDir(runnerDir)
}

func SelectOrphanProcesses(procs []HookProcessInfo, selfPID, targetUID int, runnerID, runnerDir, jobTag, githubRunID string) []HookProcessInfo {
	protected := BuildProtectedPIDSet(procs, selfPID)
	workDir := ""
	isoDir := ""
	sockTmpDir := ""
	if strings.TrimSpace(runnerDir) != "" {
		cleanDir := filepath.Clean(runnerDir)
		workDir = filepath.Join(cleanDir, "_work")
		isoDir = RunnerIsolatedRootDir(cleanDir)
		hookHome := resolveRunnerHomeForHook(cleanDir)
		if candidate := RunnerSocketSafeTmpDir(hookHome, cleanDir); candidate != "" && filepath.Clean(candidate) != filepath.Clean(RunnerIsolatedTmpDir(cleanDir)) {
			sockTmpDir = candidate
		}
	}
	var victims []HookProcessInfo
	for _, p := range procs {
		if p.PID <= 1 || protected[p.PID] {
			continue
		}
		if p.UID != targetUID {
			continue
		}
		if runnerID != "" {
			if otherID, hasID := extractEnvValue(p.EnvText, EnvAquarunRunnerID); hasID && otherID != "" && otherID != runnerID {
				continue
			}
		}
		if jobTag != "" {
			if otherTag, hasTag := extractEnvValue(p.EnvText, EnvAquarunJobTag); hasTag && otherTag != "" && otherTag != jobTag {
				continue
			}
		}
		matched := false
		switch {
		case jobTag != "" && envContainsKeyValue(p.EnvText, EnvAquarunJobTag, jobTag):
			matched = true
		case runnerID != "" && envContainsKeyValue(p.EnvText, EnvAquarunRunnerID, runnerID):
			matched = true
		case workDir != "" && (commandReferencesRunnerDir(p.Command, workDir) || pathWithinDir(p.CWD, workDir)):
			matched = true
		case isoDir != "" && (commandReferencesRunnerDir(p.Command, isoDir) || pathWithinDir(p.CWD, isoDir)):
			matched = true
		case sockTmpDir != "" && (commandReferencesRunnerDir(p.Command, sockTmpDir) || pathWithinDir(p.CWD, sockTmpDir)):
			matched = true
		}
		if matched {
			victims = append(victims, p)
		}
	}
	sort.Slice(victims, func(i, j int) bool { return victims[i].PID > victims[j].PID })
	return victims
}

func SelectRunnerDMGDetachTargets(plistXML []byte, runnerDir string) ([]string, error) {
	if strings.TrimSpace(runnerDir) == "" {
		return nil, nil
	}
	cleanDir := filepath.Clean(runnerDir)
	allowedRoots := []string{
		filepath.Join(cleanDir, "_work"),
		RunnerIsolatedRootDir(cleanDir),
	}
	hookHome := resolveRunnerHomeForHook(cleanDir)
	if sockTmp := RunnerSocketSafeTmpDir(hookHome, cleanDir); sockTmp != "" && filepath.Clean(sockTmp) != filepath.Clean(RunnerIsolatedTmpDir(cleanDir)) {
		allowedRoots = append(allowedRoots, filepath.Clean(sockTmp))
	}
	if resolved, err := filepath.EvalSymlinks(cleanDir); err == nil && resolved != "" && filepath.Clean(resolved) != cleanDir {
		resolvedClean := filepath.Clean(resolved)
		allowedRoots = append(allowedRoots,
			filepath.Join(resolvedClean, "_work"),
			RunnerIsolatedRootDir(resolvedClean),
		)
	}
	isAllowedMount := func(mp string) bool {
		clean := filepath.Clean(strings.TrimSpace(mp))
		if clean == "" || clean == "/" || clean == "." {
			return false
		}
		if pathWithinDir(clean, "/Volumes") {
			return false
		}
		for _, root := range allowedRoots {
			if pathWithinDir(clean, root) {
				return true
			}
		}
		return false
	}

	parsed, err := parsePlistXML(plistXML)
	if err != nil {
		return nil, fmt.Errorf("parse hdiutil plist: %w", err)
	}
	root, ok := parsed.(map[string]any)
	if !ok {
		return nil, nil
	}
	images, _ := root["images"].([]any)
	seen := map[string]bool{}
	var targets []string
	for _, item := range images {
		img, ok := item.(map[string]any)
		if !ok {
			continue
		}
		entities, _ := img["system-entities"].([]any)
		var mountPoints []string
		allAllowed := true
		for _, rawEnt := range entities {
			ent, ok := rawEnt.(map[string]any)
			if !ok {
				continue
			}
			mp, _ := ent["mount-point"].(string)
			mp = strings.TrimSpace(mp)
			if mp == "" {
				continue
			}
			if !isAllowedMount(mp) {
				allAllowed = false
				break
			}
			mountPoints = append(mountPoints, filepath.Clean(mp))
		}
		if !allAllowed || len(mountPoints) == 0 {
			continue
		}
		for _, mp := range mountPoints {
			if !seen[mp] {
				seen[mp] = true
				targets = append(targets, mp)
			}
		}
	}
	sort.Strings(targets)
	return targets, nil
}

func RunHookComplete(opts HookCompleteOptions) (RunnerReceipt, int) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = time.Sleep
	}
	id := strings.TrimSpace(opts.ID)
	runnerDir := strings.TrimSpace(opts.RunnerDir)
	if runnerDir == "" && id != "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if rec, readErr := ReadRunnerRecord(NewLocalRunnerHost(), home, id); readErr == nil {
				runnerDir = rec.Dir
			}
		}
	}
	if runnerDir == "" {
		runnerDir = strings.TrimSpace(os.Getenv(EnvAquarunRunnerDir))
	}
	selfPID := opts.SelfPID
	if selfPID <= 0 {
		selfPID = os.Getpid()
	}
	targetUID := opts.TargetUID
	if targetUID <= 0 {
		targetUID = os.Getuid()
	}
	jobTag := strings.TrimSpace(opts.JobTag)
	if jobTag == "" {
		jobTag = strings.TrimSpace(os.Getenv(EnvAquarunJobTag))
	}
	if jobTag == "" && runnerDir != "" {
		if raw, err := os.ReadFile(RunnerActiveJobTagPath(runnerDir)); err == nil {
			jobTag = strings.TrimSpace(string(raw))
		}
	}
	githubRunID := strings.TrimSpace(opts.GitHubRunID)
	if githubRunID == "" {
		githubRunID = strings.TrimSpace(os.Getenv("GITHUB_RUN_ID"))
	}
	eventsPath := strings.TrimSpace(opts.EventsPath)
	if eventsPath == "" {
		eventsPath = DefaultRunnerEventsPath()
	}

	rec := RunnerReceipt{
		OK:       true,
		Action:   "hook_complete",
		Actor:    "hook",
		RunnerID: id,
		User:     CurrentUsername(),
		UID:      targetUID,
		ExitCode: 0,
	}

	listProcsFn := opts.ListProcsFn
	if listProcsFn == nil {
		listProcsFn = defaultListHookProcesses
	}
	signalFn := opts.SignalFn
	if signalFn == nil {
		signalFn = syscall.Kill
	}
	aliveFn := opts.AliveFn
	if aliveFn == nil {
		aliveFn = defaultProcessAlive
	}
	hdiutilInfoFn := opts.HdiutilInfoFn
	if hdiutilInfoFn == nil {
		hdiutilInfoFn = defaultHdiutilInfoPlist
	}
	detachDMGFn := opts.DetachDMGFn
	if detachDMGFn == nil {
		detachDMGFn = defaultDetachDMG
	}
	cleanTmpFn := opts.CleanTmpFn
	if cleanTmpFn == nil {
		cleanTmpFn = defaultCleanIsolatedTmp
	}

	killedCount := 0
	if procs, err := listProcsFn(targetUID); err != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("list processes: %s", firstLine(err.Error())))
	} else {
		victims := SelectOrphanProcesses(procs, selfPID, targetUID, id, runnerDir, jobTag, githubRunID)
		if len(victims) > 0 {
			for _, v := range victims {
				if err := signalFn(v.PID, syscall.SIGTERM); err != nil && !isNoSuchProcessErr(err) {
					rec.Warnings = append(rec.Warnings, fmt.Sprintf("SIGTERM pid %d: %s", v.PID, firstLine(err.Error())))
				}
			}
			for attempt := 0; attempt < 30; attempt++ {
				anyAlive := false
				for _, v := range victims {
					if aliveFn(v.PID) {
						anyAlive = true
						break
					}
				}
				if !anyAlive {
					break
				}
				sleepFn(100 * time.Millisecond)
			}
			for _, v := range victims {
				if aliveFn(v.PID) {
					if err := signalFn(v.PID, syscall.SIGKILL); err != nil && !isNoSuchProcessErr(err) {
						rec.Warnings = append(rec.Warnings, fmt.Sprintf("SIGKILL pid %d: %s", v.PID, firstLine(err.Error())))
					}
				}
				killedCount++
				rec.Changes = append(rec.Changes, RunnerChange{
					Kind:    "orphan_process",
					Action:  "kill",
					Target:  strconv.Itoa(v.PID),
					Summary: fmt.Sprintf("Terminated orphan process pid=%d (%s)", v.PID, firstLine(v.Command)),
				})
			}
		}
	}

	detachedCount := 0
	if runnerDir != "" {
		plistRaw, err := hdiutilInfoFn()
		if err != nil {
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("hdiutil info: %s", firstLine(err.Error())))
		} else if len(plistRaw) > 0 {
			targets, parseErr := SelectRunnerDMGDetachTargets(plistRaw, runnerDir)
			if parseErr != nil {
				rec.Warnings = append(rec.Warnings, fmt.Sprintf("parse hdiutil info: %s", firstLine(parseErr.Error())))
			}
			for _, target := range targets {
				detachErr := detachDMGFn(target, false)
				forced := false
				if detachErr != nil {
					forced = true
					detachErr = detachDMGFn(target, true)
				}
				if detachErr != nil {
					rec.Warnings = append(rec.Warnings, fmt.Sprintf("detach dmg %s: %s", target, firstLine(detachErr.Error())))
					continue
				}
				detachedCount++
				mode := "detach"
				if forced {
					mode = "detach -force"
				}
				rec.Changes = append(rec.Changes, RunnerChange{
					Kind:    "dmg",
					Action:  "detach",
					Target:  target,
					Summary: fmt.Sprintf("Detached residual DMG (%s)", mode),
				})
			}
		}
	}

	cleanedTmp := 0
	if runnerDir != "" {
		homeDir := resolveRunnerHomeForHook(runnerDir)
		for _, tmpDir := range RunnerIsolatedTmpDirsForHome(homeDir, runnerDir) {
			if !isAllowedRunnerTmpCleanupDir(tmpDir, homeDir, runnerDir) {
				continue
			}
			n, cleanErr := cleanTmpFn(tmpDir)
			if cleanErr != nil {
				rec.Warnings = append(rec.Warnings, fmt.Sprintf("clean isolated tmp %s: %s", tmpDir, firstLine(cleanErr.Error())))
			} else if n > 0 {
				cleanedTmp += n
				rec.Changes = append(rec.Changes, RunnerChange{
					Kind:    "isolated_tmp",
					Action:  "clean",
					Target:  tmpDir,
					Summary: fmt.Sprintf("Cleaned %d temporary item(s) under %s", n, tmpDir),
				})
			}
		}
		_ = os.Remove(RunnerActiveJobTagPath(runnerDir))
	}

	status := "ok"
	if len(rec.Warnings) > 0 {
		status = "warn"
	}
	rec.Status = status
	rec.Summary = fmt.Sprintf("Post-job hook completed for runner %q (orphans_killed=%d, dmgs_detached=%d, tmp_cleaned=%d)", id, killedCount, detachedCount, cleanedTmp)
	msg := rec.Summary
	if len(rec.Warnings) > 0 {
		msg += "; warnings: " + strings.Join(rec.Warnings, "; ")
	}
	_ = AppendRunnerEvent(eventsPath, RunnerEvent{
		Time:     nowFn().UTC().Format(time.RFC3339),
		Actor:    "hook",
		Action:   "hook_complete",
		RunnerID: id,
		User:     rec.User,
		Status:   status,
		Message:  msg,
		Changes:  rec.Changes,
	})
	return rec, 0
}
