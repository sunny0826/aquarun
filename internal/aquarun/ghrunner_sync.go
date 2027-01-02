package aquarun

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type runnerSyncOptions struct {
	RemoveEnvKeys       []string
	RemoveExtraPaths    []string
	RecordDotEnvChange  bool
	RecordDotPathChange bool
}

type runnerManagedSyncOptions struct {
	AquarunBin                 string
	MigrateLegacyPassthrough   bool
	ExplicitlyUnsetEnv         []string
	RemoveEnvKeys              []string
	RemoveExtraPaths           []string
	RecordIsolatedDirChange    bool
	RecordDotEnvChange         bool
	RecordDotPathChange        bool
	WriteDescriptor            bool
	WriteDescriptorBeforeFiles bool
	DescriptorSummary          string
	SkipIsolated               bool
	SkipHooks                  bool
}

type optionalRunnerFileSnapshot struct {
	path    string
	raw     []byte
	existed bool
	perm    os.FileMode
}

type runnerArtifactSnapshot struct {
	files []optionalRunnerFileSnapshot
}

func captureOptionalRunnerFile(host RunnerHost, path string, defaultPerm os.FileMode) (optionalRunnerFileSnapshot, error) {
	exists, isDir, statErr := host.PathExists(path)
	if statErr != nil {
		return optionalRunnerFileSnapshot{}, fmt.Errorf("stat %s: %w", path, statErr)
	}
	if !exists {
		return optionalRunnerFileSnapshot{path: path, perm: defaultPerm}, nil
	}
	if isDir {
		return optionalRunnerFileSnapshot{}, fmt.Errorf("%s is a directory", path)
	}
	raw, readErr := host.ReadFile(path)
	if readErr != nil {
		return optionalRunnerFileSnapshot{}, fmt.Errorf("read %s: %w", path, readErr)
	}
	perm := defaultPerm
	if modeHost, ok := host.(runnerFileModeHost); ok {
		if actual, known := modeHost.FilePerm(path); known && actual != 0 {
			perm = actual
		}
	}
	return optionalRunnerFileSnapshot{
		path:    path,
		raw:     append([]byte(nil), raw...),
		existed: true,
		perm:    perm,
	}, nil
}

func captureRunnerArtifactSnapshot(host RunnerHost, home string, rec RunnerRecord, includeRunsvc bool) (runnerArtifactSnapshot, error) {
	targets := []struct {
		path string
		perm os.FileMode
	}{
		{path: RunnerDescriptorPath(home, rec.ID), perm: 0o600},
		{path: filepath.Join(rec.Dir, ".path"), perm: 0o644},
		{path: filepath.Join(rec.Dir, ".env"), perm: 0o600},
		{path: RunnerPlistPath(home, rec.ID), perm: 0o644},
		{path: RunnerStartHookScriptPath(rec.Dir), perm: 0o755},
		{path: RunnerCompleteHookScriptPath(rec.Dir), perm: 0o755},
		{path: RunnerStagedBinaryPath(rec.Dir), perm: 0o755},
	}
	if includeRunsvc {
		targets = append(targets, struct {
			path string
			perm os.FileMode
		}{path: filepath.Join(rec.Dir, "runsvc.sh"), perm: 0o755})
	}
	files := make([]optionalRunnerFileSnapshot, 0, len(targets))
	for _, target := range targets {
		snap, err := captureOptionalRunnerFile(host, target.path, target.perm)
		if err != nil {
			return runnerArtifactSnapshot{}, err
		}
		files = append(files, snap)
	}
	return runnerArtifactSnapshot{files: files}, nil
}

func (s runnerArtifactSnapshot) Restore(host RunnerHost) {
	for i := len(s.files) - 1; i >= 0; i-- {
		f := s.files[i]
		if f.existed {
			_ = host.WriteFile(f.path, f.raw, f.perm)
		} else {
			_ = host.Remove(f.path)
		}
	}
}

func reconcileRunnerManagedState(host RunnerHost, home string, rec *RunnerRecord, opts runnerManagedSyncOptions) ([]RunnerChange, error) {
	if rec == nil {
		return nil, fmt.Errorf("runner record must not be nil")
	}
	changes := make([]RunnerChange, 0, 8)
	sessionType := normalizeRunnerSessionTypeValue(rec.SessionType)
	minFreeGB := NormalizeHookMinFreeDiskGB(rec.MinFreeDiskGB)

	if !opts.SkipIsolated && !rec.NoIsolateDirs {
		if err := EnsureRunnerIsolatedDirsForHome(host, home, rec.Dir); err != nil {
			return changes, fmt.Errorf("create isolated runner directories: %w", err)
		}
		if opts.RecordIsolatedDirChange {
			changes = append(changes, RunnerChange{Kind: "dir", Action: "create", Target: RunnerIsolatedRootDir(rec.Dir), Summary: "Ensured isolated tmp/cache directories (0700)"})
		}
	}
	if !opts.SkipHooks {
		if rec.NoJobHooks {
			startExists, _, _ := host.PathExists(RunnerStartHookScriptPath(rec.Dir))
			completeExists, _, _ := host.PathExists(RunnerCompleteHookScriptPath(rec.Dir))
			if startExists || completeExists {
				RemoveRunnerHookScripts(host, rec.Dir)
				changes = append(changes, RunnerChange{Kind: "hook", Action: "delete", Target: RunnerHooksDir(rec.Dir), Summary: "Disabled Pre/Post-Job hygiene hooks"})
			}
		} else {
			hookChanges, hookErr := syncRunnerHookScripts(host, rec.Dir, opts.AquarunBin, rec.ID, sessionType, minFreeGB)
			if hookErr != nil {
				return changes, fmt.Errorf("sync runner hook scripts: %w", hookErr)
			}
			changes = append(changes, hookChanges...)
		}
	}

	migratedProxy := false
	if opts.MigrateLegacyPassthrough {
		var migrateErr error
		migratedProxy, migrateErr = migrateLegacyPlistPassthroughEnv(host, home, rec, opts.ExplicitlyUnsetEnv)
		if migrateErr != nil {
			return changes, migrateErr
		}
	}

	writeDescriptor := opts.WriteDescriptor || migratedProxy
	descriptorSummary := strings.TrimSpace(opts.DescriptorSummary)
	if descriptorSummary == "" {
		if migratedProxy && !opts.WriteDescriptor {
			descriptorSummary = "Migrated legacy plist passthrough env into runner descriptor"
		} else {
			descriptorSummary = fmt.Sprintf("Updated runner descriptor (session=%s, qos=%s, job_hooks=%t)", sessionType, normalizeRunnerQoSValue(rec.QoS), !rec.NoJobHooks)
		}
	}
	descriptorPath := RunnerDescriptorPath(home, rec.ID)

	if writeDescriptor && opts.WriteDescriptorBeforeFiles {
		if err := WriteRunnerRecord(host, home, *rec); err != nil {
			return changes, fmt.Errorf("write runner descriptor: %w", err)
		}
		changes = append(changes, RunnerChange{Kind: "descriptor", Action: "write", Target: descriptorPath, Summary: descriptorSummary})
	}

	syncChanges, syncErr := syncRunnerConfigArtifacts(host, home, *rec, runnerSyncOptions{
		RemoveEnvKeys:       opts.RemoveEnvKeys,
		RemoveExtraPaths:    opts.RemoveExtraPaths,
		RecordDotEnvChange:  opts.RecordDotEnvChange,
		RecordDotPathChange: opts.RecordDotPathChange,
	})
	changes = append(changes, syncChanges...)
	if syncErr != nil {
		return changes, syncErr
	}

	if writeDescriptor && !opts.WriteDescriptorBeforeFiles {
		if err := WriteRunnerRecord(host, home, *rec); err != nil {
			return changes, fmt.Errorf("write runner descriptor: %w", err)
		}
		changes = append(changes, RunnerChange{Kind: "descriptor", Action: "write", Target: descriptorPath, Summary: descriptorSummary})
	}

	return changes, nil
}

func readOptionalRunnerFile(host RunnerHost, path string) (string, bool, error) {
	exists, isDir, statErr := host.PathExists(path)
	if statErr != nil {
		return "", false, fmt.Errorf("stat %s: %w", path, statErr)
	}
	if !exists {
		return "", false, nil
	}
	if isDir {
		return "", true, fmt.Errorf("%s is a directory", path)
	}
	raw, readErr := host.ReadFile(path)
	if readErr != nil {
		return "", true, fmt.Errorf("read %s: %w", path, readErr)
	}
	return string(raw), true, nil
}

func restoreOptionalRunnerFile(host RunnerHost, path, raw string, existed bool, perm os.FileMode) {
	if existed {
		_ = host.WriteFile(path, []byte(raw), perm)
		return
	}
	_ = host.Remove(path)
}

func removeDotPathEntries(existing, home string, removePaths []string) string {
	if len(removePaths) == 0 || strings.TrimSpace(existing) == "" {
		return existing
	}
	drop := make(map[string]bool, len(removePaths)*2)
	for _, raw := range removePaths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		drop[p] = true
		if expanded := expandTargetHome(p, home); expanded != "" {
			drop[expanded] = true
		}
	}
	cleanExisting := strings.TrimPrefix(existing, "\ufeff")
	cleanExisting = strings.ReplaceAll(cleanExisting, "\r", "")
	var kept []string
	for _, line := range strings.Split(cleanExisting, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		for _, entry := range filepath.SplitList(line) {
			e := strings.TrimSpace(entry)
			if e == "" || drop[e] {
				continue
			}
			if expanded := expandTargetHome(e, home); expanded != "" && drop[expanded] {
				continue
			}
			kept = append(kept, e)
		}
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

func migrateLegacyPlistPassthroughEnv(host RunnerHost, home string, rec *RunnerRecord, explicitlyUnset []string) (bool, error) {
	if host == nil || rec == nil || strings.TrimSpace(rec.ID) == "" {
		return false, nil
	}
	plistPath := RunnerPlistPath(home, rec.ID)
	rawPlist, exists, readErr := readOptionalRunnerFile(host, plistPath)
	if readErr != nil {
		return false, readErr
	}
	if !exists {
		return false, nil
	}
	parsed, err := parsePlistXML([]byte(rawPlist))
	if err != nil {
		return false, nil
	}
	dict, ok := parsed.(map[string]any)
	if !ok {
		return false, nil
	}
	rawEnv, ok := dict["EnvironmentVariables"].(map[string]any)
	if !ok {
		return false, nil
	}
	unsetSet := make(map[string]bool, len(explicitlyUnset))
	for _, rawKey := range explicitlyUnset {
		if k := strings.TrimSpace(rawKey); k != "" {
			unsetSet[k] = true
		}
	}
	migrated := false
	for _, key := range passthroughEnvKeys {
		if unsetSet[key] {
			continue
		}
		if _, exists := rec.Env[key]; exists {
			continue
		}
		if val, ok := rawEnv[key].(string); ok && val != "" {
			if rec.Env == nil {
				rec.Env = map[string]string{}
			}
			rec.Env[key] = val
			migrated = true
		}
	}
	return migrated, nil
}

func captureAmbientPassthroughEnv(userEnv map[string]string) map[string]string {
	out := make(map[string]string, len(userEnv)+len(passthroughEnvKeys))
	for k, v := range userEnv {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		out[key] = v
	}
	for _, key := range passthroughEnvKeys {
		if _, exists := out[key]; exists {
			continue
		}
		if value := os.Getenv(key); value != "" {
			out[key] = value
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func isManagedRuntimeEnvKey(key string) bool {
	switch key {
	case "TMPDIR", "RUNNER_TEMP", "XDG_CACHE_HOME",
		EnvHookJobStarted, EnvHookJobCompleted, EnvAquarunRunnerID, EnvAquarunRunnerDir:
		return true
	default:
		return false
	}
}

func isBasePlistEnvKey(key string) bool {
	switch key {
	case "PATH", "HOME", "LANG", "LC_ALL":
		return true
	default:
		return false
	}
}

func isSensitiveEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	for _, marker := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "API_KEY", "APIKEY", "PRIVATE_KEY", "CREDENTIAL"} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

func runnerEffectiveEnv(home string, rec RunnerRecord) map[string]string {
	return mergeEnvMaps(
		map[string]string{
			"LANG":   defaultRunnerLocale,
			"LC_ALL": defaultRunnerLocale,
		},
		BuildRunnerIsolatedEnvForHome(home, rec.Dir, rec.Env, rec.NoIsolateDirs),
		BuildRunnerHookEnv(rec.ID, rec.Dir, rec.NoJobHooks),
	)
}

func syncRunnerConfigArtifacts(host RunnerHost, home string, rec RunnerRecord, opts runnerSyncOptions) ([]RunnerChange, error) {
	label := rec.EffectiveLabel()
	sessionType := normalizeRunnerSessionTypeValue(rec.SessionType)
	qos := normalizeRunnerQoSValue(rec.QoS)
	plistPath := RunnerPlistPath(home, rec.ID)
	envPath := filepath.Join(rec.Dir, ".env")
	dotPathFile := filepath.Join(rec.Dir, ".path")

	effectiveEnv := runnerEffectiveEnv(home, rec)

	removeSet := map[string]bool{}
	for _, k := range opts.RemoveEnvKeys {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			removeSet[trimmed] = true
		}
	}
	if rec.NoJobHooks {
		for _, k := range RunnerHookEnvKeys() {
			removeSet[k] = true
		}
	}
	if rec.NoIsolateDirs {
		for _, k := range RunnerIsolatedEnvKeys() {
			if _, keep := rec.Env[k]; !keep {
				removeSet[k] = true
			}
		}
	}
	var removeKeys []string
	for k := range removeSet {
		removeKeys = append(removeKeys, k)
	}
	sort.Strings(removeKeys)

	changes := make([]RunnerChange, 0, 3)

	existingDotPath, dotPathExisted, pathReadErr := readOptionalRunnerFile(host, dotPathFile)
	if pathReadErr != nil {
		return changes, pathReadErr
	}
	filteredDotPath := removeDotPathEntries(existingDotPath, home, opts.RemoveExtraPaths)
	newDotPath := MergeRunnerDotPath(filteredDotPath, home, rec.ExtraPaths) + "\n"
	if opts.RecordDotPathChange || !dotPathExisted || existingDotPath != newDotPath {
		if err := host.WriteFile(dotPathFile, []byte(newDotPath), 0o644); err != nil {
			return changes, fmt.Errorf("write .path: %w", err)
		}
		changes = append(changes, RunnerChange{Kind: "file", Action: "write", Target: dotPathFile, Summary: "Wrote .path"})
	}

	existingEnv, dotEnvExisted, envReadErr := readOptionalRunnerFile(host, envPath)
	if envReadErr != nil {
		return changes, envReadErr
	}
	nextEnv := existingEnv
	if len(removeKeys) > 0 {
		nextEnv = RemoveDotEnvKeys(nextEnv, removeKeys)
	}
	nextEnv = MergeDotEnv(nextEnv, effectiveEnv)
	if opts.RecordDotEnvChange || !dotEnvExisted || existingEnv != nextEnv {
		if err := host.WriteFile(envPath, []byte(nextEnv), 0o600); err != nil {
			return changes, fmt.Errorf("write .env: %w", err)
		}
		changes = append(changes, RunnerChange{Kind: "file", Action: "write", Target: envPath, Summary: "Wrote .env (0600)"})
	}

	if err := host.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return changes, fmt.Errorf("create LaunchAgents directory: %w", err)
	}
	plistBytes := BuildRunnerLaunchAgentPlist(RunnerPlistSpec{
		ID:                     rec.ID,
		Label:                  label,
		RunnerDir:              rec.Dir,
		HomeDir:                home,
		SessionType:            sessionType,
		QoS:                    qos,
		ExtraPaths:             rec.ExtraPaths,
		Env:                    effectiveEnv,
		LogPath:                filepath.Join(rec.Dir, "_diag", "aquarun-launchd.log"),
		SkipAmbientPassthrough: true,
	})
	if err := host.WriteFile(plistPath, plistBytes, 0o644); err != nil {
		return changes, fmt.Errorf("write LaunchAgent plist: %w", err)
	}
	changes = append(changes, RunnerChange{
		Kind:    "plist",
		Action:  "write",
		Target:  plistPath,
		Summary: fmt.Sprintf("Synced LaunchAgent plist (%s, %s)", sessionType, runnerPlistQoSSummary(qos)),
	})
	return changes, nil
}

func plistQoSMatches(dict map[string]any, qos string) bool {
	procType, _ := dict["ProcessType"].(string)
	nice, hasNice := dict["Nice"].(int64)
	lowBgIO, _ := dict["LowPriorityBackgroundIO"].(bool)
	lowIO, _ := dict["LowPriorityIO"].(bool)
	switch normalizeRunnerQoSValue(qos) {
	case RunnerQoSUtility:
		return procType == "Background" && hasNice && nice == 5 && lowBgIO && !lowIO
	case RunnerQoSBackground:
		return procType == "Background" && hasNice && nice == 10 && lowIO
	default:
		return procType == "Interactive" && !hasNice && !lowBgIO && !lowIO
	}
}

func sortedEnvKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			keys = append(keys, trimmed)
		}
	}
	sort.Strings(keys)
	return keys
}

func pathListContains(raw, home, target string) bool {
	want := filepath.Clean(strings.TrimSpace(target))
	if want == "" || want == "." {
		return false
	}
	cleaned := strings.TrimPrefix(raw, "\ufeff")
	cleaned = strings.ReplaceAll(cleaned, "\r", "")
	for _, line := range strings.Split(cleaned, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		for _, entry := range filepath.SplitList(line) {
			e := strings.TrimSpace(entry)
			if e == "" {
				continue
			}
			if filepath.Clean(e) == want {
				return true
			}
			if home != "" {
				if expanded := expandTargetHome(e, home); expanded != "" && filepath.Clean(expanded) == want {
					return true
				}
			}
		}
	}
	return false
}

func parseStartHookMinFreeDiskGB(raw []byte) (int, bool) {
	fields := strings.Fields(string(raw))
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "--min-free-disk-gb" {
			var n int
			if _, err := fmt.Sscanf(strings.Trim(fields[i+1], `'"`), "%d", &n); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}

func InspectRunnerConfigDrift(host RunnerHost, home string, rec RunnerRecord) []string {
	if host == nil || strings.TrimSpace(rec.ID) == "" || strings.TrimSpace(rec.Dir) == "" {
		return nil
	}
	var drift []string
	addDrift := func(msg string) {
		drift = append(drift, sanitizeRunnerEventText(msg))
	}

	plistPath := RunnerPlistPath(home, rec.ID)
	plistEnv := map[string]string{}
	plistParsed := false
	if rawPlist, exists, readErr := readOptionalRunnerFile(host, plistPath); readErr != nil {
		addDrift(fmt.Sprintf("plist unreadable: %s", firstLine(readErr.Error())))
	} else if exists {
		if parsed, parseErr := parsePlistXML([]byte(rawPlist)); parseErr != nil {
			addDrift(fmt.Sprintf("plist XML malformed: %s", firstLine(parseErr.Error())))
		} else if dict, ok := parsed.(map[string]any); !ok {
			addDrift("plist XML root is not a dictionary")
		} else {
			plistParsed = true
			wantSession := normalizeRunnerSessionTypeValue(rec.SessionType)
			if gotSession, _ := dict["LimitLoadToSessionType"].(string); gotSession != "" && gotSession != wantSession {
				addDrift(fmt.Sprintf("plist session_type=%s differs from descriptor=%s", gotSession, wantSession))
			}
			if !plistQoSMatches(dict, rec.QoS) {
				addDrift(fmt.Sprintf("plist QoS differs from descriptor=%s", normalizeRunnerQoSValue(rec.QoS)))
			}
			if rawEnv, ok := dict["EnvironmentVariables"].(map[string]any); ok {
				for k, v := range rawEnv {
					if s, ok := v.(string); ok {
						plistEnv[k] = s
					}
				}
			}
		}
	}

	envPath := filepath.Join(rec.Dir, ".env")
	dotEnv := map[string]string{}
	dotEnvExists := false
	if rawEnv, exists, readErr := readOptionalRunnerFile(host, envPath); readErr != nil {
		addDrift(fmt.Sprintf(".env unreadable: %s", firstLine(readErr.Error())))
	} else if exists {
		dotEnvExists = true
		dotEnv = ParseDotEnv(rawEnv)
	}

	recKeys := sortedEnvKeys(rec.Env)
	if !dotEnvExists && len(recKeys) > 0 {
		addDrift(fmt.Sprintf(".env missing while descriptor defines env keys: %s", strings.Join(recKeys, ", ")))
	}
	for _, key := range recKeys {
		want := rec.Env[key]
		if plistParsed {
			if got, ok := plistEnv[key]; !ok {
				addDrift(fmt.Sprintf("plist missing env %s from descriptor", key))
			} else if got != want {
				addDrift(fmt.Sprintf("plist env %s differs from descriptor", key))
			}
		}
		if dotEnvExists {
			if got, ok := dotEnv[key]; !ok {
				addDrift(fmt.Sprintf(".env missing env %s from descriptor", key))
			} else if got != want {
				addDrift(fmt.Sprintf(".env env %s differs from descriptor", key))
			}
		}
	}

	if dotEnvExists && plistParsed {
		for _, key := range sortedEnvKeys(dotEnv) {
			got := dotEnv[key]
			if _, managed := rec.Env[key]; managed {
				continue
			}
			plistVal, inPlist := plistEnv[key]
			if isManagedRuntimeEnvKey(key) {
				if inPlist && plistVal != got {
					addDrift(fmt.Sprintf(".env %s differs from plist", key))
				}
				continue
			}
			if !inPlist {
				addDrift(fmt.Sprintf(".env has unmanaged env %s absent from descriptor/plist", key))
			} else if plistVal != got {
				addDrift(fmt.Sprintf(".env env %s differs from plist", key))
			}
		}
		for _, key := range sortedEnvKeys(plistEnv) {
			if isBasePlistEnvKey(key) || isManagedRuntimeEnvKey(key) {
				continue
			}
			if _, inRec := rec.Env[key]; inRec {
				continue
			}
			if _, inDot := dotEnv[key]; !inDot {
				addDrift(fmt.Sprintf("plist has env %s absent from descriptor/.env", key))
			}
		}
	}

	if rec.NoJobHooks {
		for _, key := range []string{EnvHookJobStarted, EnvHookJobCompleted} {
			if dotEnvExists {
				if v := strings.TrimSpace(dotEnv[key]); v != "" {
					addDrift(fmt.Sprintf(".env still defines %s while job hooks are disabled", key))
				}
			}
			if plistParsed {
				if v := strings.TrimSpace(plistEnv[key]); v != "" {
					addDrift(fmt.Sprintf("plist still defines %s while job hooks are disabled", key))
				}
			}
		}
	} else {
		startPath := RunnerStartHookScriptPath(rec.Dir)
		if rawHook, err := host.ReadFile(startPath); err == nil {
			if gotGB, ok := parseStartHookMinFreeDiskGB(rawHook); ok {
				wantGB := NormalizeHookMinFreeDiskGB(rec.MinFreeDiskGB)
				if gotGB != wantGB {
					addDrift(fmt.Sprintf("hook job-started.sh min_free_disk_gb=%d differs from descriptor=%d", gotGB, wantGB))
				}
			}
		}
	}

	if len(rec.ExtraPaths) > 0 {
		dotPathRaw, dotPathExists, dotPathErr := readOptionalRunnerFile(host, filepath.Join(rec.Dir, ".path"))
		if dotPathErr != nil {
			addDrift(fmt.Sprintf(".path unreadable: %s", firstLine(dotPathErr.Error())))
		} else if dotPathExists {
			for _, ep := range rec.ExtraPaths {
				expanded := expandTargetHome(ep, home)
				if expanded != "" && !pathListContains(dotPathRaw, home, expanded) {
					addDrift(fmt.Sprintf(".path missing extra_path %s", expanded))
				}
			}
		}
	}

	if plistParsed {
		if pathVal := plistEnv["PATH"]; pathVal != "" && len(rec.ExtraPaths) > 0 {
			for _, ep := range rec.ExtraPaths {
				expanded := expandTargetHome(ep, home)
				if expanded != "" && !pathListContains(pathVal, home, expanded) {
					addDrift(fmt.Sprintf("plist PATH missing extra_path %s", expanded))
				}
			}
		}
		if !rec.NoIsolateDirs {
			if tmpDir := plistEnv["TMPDIR"]; tmpDir != "" {
				if _, explicit := rec.Env["TMPDIR"]; !explicit && len(tmpDir) > MaxRunnerIsolatedTmpDirLen {
					addDrift(fmt.Sprintf("plist TMPDIR length=%d exceeds %d-byte socket-safe budget", len(tmpDir), MaxRunnerIsolatedTmpDirLen))
				}
			}
		}
	}

	for _, hookIssue := range InspectRunnerHookHealth(host, home, rec) {
		addDrift(hookIssue)
	}

	sort.Strings(drift)
	return dedupeWarnings(drift)
}

func formatRedactedEnvArg(key, value string) string {
	if isSensitiveEnvKey(key) {
		return key + "=[REDACTED]"
	}
	return sanitizeRunnerEventText(key + "=" + value)
}

func buildRunnerRemoveRollbackCommand(target GitHubTarget, rec RunnerRecord, home string) string {
	parts := []string{
		"aquarun", "runner", "add",
		"--url", FormatShellArg(target.URL),
		"--id", FormatShellArg(rec.ID),
	}
	if mode := strings.TrimSpace(rec.Mode); mode != "" {
		parts = append(parts, "--mode", FormatShellArg(mode))
	}
	if rec.Mode == RunnerModeOffscreen && strings.TrimSpace(rec.User) != "" {
		parts = append(parts, "--user", FormatShellArg(rec.User))
	}
	defaultDir := RunnerInstallDir(home, rec.ID)
	if dir := strings.TrimSpace(rec.Dir); dir != "" && filepath.Clean(dir) != filepath.Clean(defaultDir) {
		parts = append(parts, "--dir", FormatShellArg(dir))
	}
	if normalizeRunnerSessionTypeValue(rec.SessionType) == RunnerSessionBackground {
		parts = append(parts, "--session-type", RunnerSessionBackground)
	}
	if qos := normalizeRunnerQoSValue(rec.QoS); qos != RunnerQoSDefault {
		parts = append(parts, "--qos", qos)
	}
	if rec.Ephemeral {
		parts = append(parts, "--ephemeral")
	}
	if rec.NoIsolateDirs {
		parts = append(parts, "--no-isolate-dirs")
	}
	if rec.NoJobHooks {
		parts = append(parts, "--no-job-hooks")
	}
	if rec.MinFreeDiskGB > 0 && rec.MinFreeDiskGB != DefaultHookMinFreeDiskGB {
		parts = append(parts, "--min-free-disk-gb", fmt.Sprintf("%d", rec.MinFreeDiskGB))
	}
	for _, ep := range rec.ExtraPaths {
		if trimmed := strings.TrimSpace(ep); trimmed != "" {
			parts = append(parts, "--extra-path", FormatShellArg(trimmed))
		}
	}
	for _, key := range sortedEnvKeys(rec.Env) {
		parts = append(parts, "--env", FormatShellArg(formatRedactedEnvArg(key, rec.Env[key])))
	}
	return strings.Join(parts, " ")
}

func buildRunnerUpConfigRollbackCommand(target GitHubTarget, prev, next RunnerRecord) string {
	parts := []string{
		"aquarun", "runner", "up",
		"--url", FormatShellArg(target.URL),
		"--id", FormatShellArg(prev.ID),
	}
	if mode := strings.TrimSpace(prev.Mode); mode != "" {
		parts = append(parts, "--mode", FormatShellArg(mode))
	}
	if prev.Mode == RunnerModeOffscreen && strings.TrimSpace(prev.User) != "" {
		parts = append(parts, "--user", FormatShellArg(prev.User))
	}
	if normalizeRunnerQoSValue(prev.QoS) != normalizeRunnerQoSValue(next.QoS) {
		parts = append(parts, "--qos", normalizeRunnerQoSValue(prev.QoS))
	}
	if normalizeRunnerSessionTypeValue(prev.SessionType) != normalizeRunnerSessionTypeValue(next.SessionType) {
		parts = append(parts, "--session-type", normalizeRunnerSessionTypeValue(prev.SessionType))
	}
	if prev.NoJobHooks != next.NoJobHooks {
		if prev.NoJobHooks {
			parts = append(parts, "--no-job-hooks")
		} else {
			parts = append(parts, "--no-job-hooks=false")
		}
	}
	if NormalizeHookMinFreeDiskGB(prev.MinFreeDiskGB) != NormalizeHookMinFreeDiskGB(next.MinFreeDiskGB) {
		parts = append(parts, "--min-free-disk-gb", fmt.Sprintf("%d", NormalizeHookMinFreeDiskGB(prev.MinFreeDiskGB)))
	}
	if prev.NoIsolateDirs != next.NoIsolateDirs {
		if prev.NoIsolateDirs {
			parts = append(parts, "--no-isolate-dirs")
		} else {
			parts = append(parts, "--no-isolate-dirs=false")
		}
	}
	for _, key := range sortedEnvKeys(prev.Env) {
		if nextVal, ok := next.Env[key]; !ok || nextVal != prev.Env[key] {
			parts = append(parts, "--env", FormatShellArg(formatRedactedEnvArg(key, prev.Env[key])))
		}
	}
	for _, key := range sortedEnvKeys(next.Env) {
		if _, existed := prev.Env[key]; !existed {
			parts = append(parts, "--unset-env", FormatShellArg(key))
		}
	}
	prevPaths := map[string]bool{}
	for _, p := range prev.ExtraPaths {
		prevPaths[p] = true
	}
	nextPaths := map[string]bool{}
	for _, p := range next.ExtraPaths {
		nextPaths[p] = true
	}
	removedOrReordered := false
	for _, p := range prev.ExtraPaths {
		if !nextPaths[p] {
			removedOrReordered = true
			break
		}
	}
	if !removedOrReordered && !equalStringSlices(prev.ExtraPaths, next.ExtraPaths) && len(prev.ExtraPaths) > 0 {
		removedOrReordered = true
	}
	if removedOrReordered {
		for _, p := range prev.ExtraPaths {
			parts = append(parts, "--extra-path", FormatShellArg(p))
		}
	}
	for _, p := range next.ExtraPaths {
		if !prevPaths[p] {
			parts = append(parts, "--unset-extra-path", FormatShellArg(p))
		}
	}
	return strings.Join(parts, " ")
}

func removeExtraPaths(existing, remove []string) []string {
	drop := make(map[string]bool, len(remove))
	for _, raw := range remove {
		if p := strings.TrimSpace(raw); p != "" {
			drop[p] = true
		}
	}
	var out []string
	for _, raw := range existing {
		p := strings.TrimSpace(raw)
		if p == "" || drop[p] {
			continue
		}
		out = append(out, p)
	}
	return out
}

func mergeExtraPaths(existing, additions []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, list := range [][]string{additions, existing} {
		for _, raw := range list {
			p := strings.TrimSpace(raw)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
