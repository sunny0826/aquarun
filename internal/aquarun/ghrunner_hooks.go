package aquarun

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var selfExecutableFn = os.Executable

const (
	DefaultHookMinFreeDiskGB = 30

	EnvHookJobStarted   = "ACTIONS_RUNNER_HOOK_JOB_STARTED"
	EnvHookJobCompleted = "ACTIONS_RUNNER_HOOK_JOB_COMPLETED"
	EnvAquarunRunnerID  = "AQUARUN_RUNNER_ID"
	EnvAquarunRunnerDir = "AQUARUN_RUNNER_DIR"
	EnvAquarunJobTag    = "AQUARUN_JOB_TAG"
)

func NormalizeHookMinFreeDiskGB(gb int) int {
	if gb <= 0 {
		return DefaultHookMinFreeDiskGB
	}
	return gb
}

func RunnerHooksDir(runnerDir string) string {
	return filepath.Join(RunnerIsolatedRootDir(runnerDir), "hooks")
}

func RunnerStartHookScriptPath(runnerDir string) string {
	return filepath.Join(RunnerHooksDir(runnerDir), "job-started.sh")
}

func RunnerCompleteHookScriptPath(runnerDir string) string {
	return filepath.Join(RunnerHooksDir(runnerDir), "job-completed.sh")
}

func RunnerActiveJobTagPath(runnerDir string) string {
	return filepath.Join(RunnerIsolatedRootDir(runnerDir), "active-job-tag")
}

func RunnerStagedBinaryPath(runnerDir string) string {
	return filepath.Join(RunnerIsolatedRootDir(runnerDir), "bin", "aquarun")
}

func WatchdogStagedBinaryPath(home string) string {
	return filepath.Join(home, ".local", "share", "aquarun", "bin", "aquarun")
}

func pathHasPrefixDir(path, prefix string) bool {
	p := filepath.Clean(strings.TrimSpace(path))
	pref := filepath.Clean(strings.TrimSpace(prefix))
	if p == "" || pref == "" || pref == "." || pref == "/" {
		return false
	}
	return p == pref || strings.HasPrefix(p, pref+string(os.PathSeparator))
}

func isEphemeralPathCandidate(p string) bool {
	clean := filepath.Clean(strings.TrimSpace(p))
	if clean == "" || clean == "." {
		return false
	}
	ephemeralRoots := []string{
		"/tmp",
		"/private/tmp",
		"/var/tmp",
		"/private/var/tmp",
		"/var/folders",
		"/private/var/folders",
	}
	if tmpDir := filepath.Clean(strings.TrimSpace(os.TempDir())); tmpDir != "" && tmpDir != "/" && tmpDir != "." {
		ephemeralRoots = append(ephemeralRoots, tmpDir)
		if resolvedTmp, err := filepath.EvalSymlinks(tmpDir); err == nil && resolvedTmp != "" {
			ephemeralRoots = append(ephemeralRoots, filepath.Clean(resolvedTmp))
		}
	}
	for _, root := range ephemeralRoots {
		if pathHasPrefixDir(clean, root) {
			return true
		}
	}
	for _, seg := range strings.Split(filepath.ToSlash(clean), "/") {
		if strings.HasPrefix(seg, "go-build") {
			return true
		}
	}
	return false
}

func IsEphemeralBinaryPath(path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}
	if isEphemeralPathCandidate(trimmed) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(trimmed); err == nil && resolved != "" && resolved != trimmed {
		if isEphemeralPathCandidate(resolved) {
			return true
		}
	}
	return false
}

func isEphemeralHookBinaryForRunner(binPath, runnerDir string) bool {
	trimmed := strings.TrimSpace(binPath)
	if trimmed == "" {
		return false
	}
	if strings.TrimSpace(runnerDir) != "" && filepath.Clean(trimmed) == filepath.Clean(RunnerStagedBinaryPath(runnerDir)) {
		return false
	}
	return IsEphemeralBinaryPath(trimmed)
}

func isEphemeralWatchdogBinaryForHome(binPath, home string) bool {
	trimmed := strings.TrimSpace(binPath)
	if trimmed == "" {
		return false
	}
	if strings.TrimSpace(home) != "" && filepath.Clean(trimmed) == filepath.Clean(WatchdogStagedBinaryPath(home)) {
		return false
	}
	return IsEphemeralBinaryPath(trimmed)
}

func runnerBinaryExecutable(host RunnerHost, path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}
	if host == nil {
		info, err := os.Stat(trimmed)
		return err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0
	}
	switch host.(type) {
	case *sshRunnerHost, *localRunnerHost:
		_, err := host.Run("test -f "+ShellQuote(trimmed)+" && test -x "+ShellQuote(trimmed), nil)
		return err == nil
	default:
		if exists, isDir, err := host.PathExists(trimmed); err == nil && exists {
			if isDir {
				return false
			}
			if modeHost, ok := host.(runnerFileModeHost); ok {
				if perm, known := modeHost.FilePerm(trimmed); known {
					return perm&0o111 != 0
				}
			}
			return true
		}
		_, err := host.Run("test -f "+ShellQuote(trimmed)+" && test -x "+ShellQuote(trimmed), nil)
		return err == nil
	}
}

func runnerCommandResolvable(host RunnerHost, name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	if host == nil {
		_, err := exec.LookPath(trimmed)
		return err == nil
	}
	_, err := host.Run("command -v "+ShellQuote(trimmed)+" >/dev/null 2>&1", nil)
	return err == nil
}

func stageBinaryToHost(host RunnerHost, srcPath, dstPath string) (bool, error) {
	if host == nil {
		return false, fmt.Errorf("cannot stage binary %s without target host", srcPath)
	}
	data, readErr := os.ReadFile(srcPath)
	if readErr != nil {
		return false, fmt.Errorf("read aquarun binary %s: %w", srcPath, readErr)
	}
	if existing, err := host.ReadFile(dstPath); err == nil && bytes.Equal(existing, data) && runnerBinaryExecutable(host, dstPath) {
		return false, nil
	}
	if err := host.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return false, fmt.Errorf("create staged binary directory: %w", err)
	}
	if err := host.WriteFile(dstPath, data, 0o755); err != nil {
		return false, fmt.Errorf("write staged binary %s: %w", dstPath, err)
	}
	return true, nil
}

func resolveCandidateBinary(configuredBin string) (string, error) {
	exe := strings.TrimSpace(configuredBin)
	if exe == "" {
		var err error
		exe, err = selfExecutableFn()
		if err != nil {
			return "aquarun", nil
		}
	}
	if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil && resolved != "" {
		exe = resolved
	}
	return exe, nil
}

func resolveWatchdogBinary(host RunnerHost, home, configuredBin string, dryRun bool) (string, bool, error) {
	exe, err := resolveCandidateBinary(configuredBin)
	if err != nil {
		return "", false, err
	}
	if isEphemeralWatchdogBinaryForHome(exe, home) {
		if host == nil || strings.TrimSpace(home) == "" {
			return "", false, fmt.Errorf("refusing to persist ephemeral watchdog binary %s", exe)
		}
		staged := WatchdogStagedBinaryPath(home)
		if dryRun {
			info, statErr := os.Stat(exe)
			if statErr != nil || info.IsDir() {
				if statErr == nil {
					statErr = fmt.Errorf("%s is a directory", exe)
				}
				return "", false, fmt.Errorf("stat ephemeral watchdog binary %s: %w", exe, statErr)
			}
			return staged, false, nil
		}
		changed, stageErr := stageBinaryToHost(host, exe, staged)
		if stageErr != nil {
			return "", false, fmt.Errorf("stage ephemeral watchdog binary %s: %w", exe, stageErr)
		}
		return staged, changed, nil
	}
	return exe, false, nil
}

func RunnerHookEnvKeys() []string {
	return []string{
		EnvHookJobStarted,
		EnvHookJobCompleted,
		EnvAquarunRunnerID,
		EnvAquarunRunnerDir,
	}
}

func BuildRunnerHookEnv(runnerID, runnerDir string, disabled bool) map[string]string {
	if disabled || strings.TrimSpace(runnerID) == "" || strings.TrimSpace(runnerDir) == "" {
		return nil
	}
	cleanDir := filepath.Clean(runnerDir)
	return map[string]string{
		EnvHookJobStarted:   RunnerStartHookScriptPath(cleanDir),
		EnvHookJobCompleted: RunnerCompleteHookScriptPath(cleanDir),
		EnvAquarunRunnerID:  strings.TrimSpace(runnerID),
		EnvAquarunRunnerDir: cleanDir,
	}
}

func mergeEnvMaps(base map[string]string, extras ...map[string]string) map[string]string {
	out := make(map[string]string, len(base)+8)
	for k, v := range base {
		out[k] = v
	}
	for _, extra := range extras {
		for k, v := range extra {
			out[k] = v
		}
	}
	return out
}

func RenderRunnerStartHookScript(binPath, runnerID, runnerDir, sessionType string, minFreeDiskGB int) []byte {
	bin := strings.TrimSpace(binPath)
	if bin == "" {
		bin = "aquarun"
	}
	session := normalizeRunnerSessionTypeValue(sessionType)
	minGB := NormalizeHookMinFreeDiskGB(minFreeDiskGB)
	line := fmt.Sprintf(
		"exec %s runner hook start --id %s --runner-dir %s --session-type %s --min-free-disk-gb %d",
		ShellQuote(bin),
		ShellQuote(strings.TrimSpace(runnerID)),
		ShellQuote(filepath.Clean(runnerDir)),
		ShellQuote(session),
		minGB,
	)
	return []byte("#!/bin/sh\n" + line + "\n")
}

func RenderRunnerCompleteHookScript(binPath, runnerID, runnerDir string) []byte {
	bin := strings.TrimSpace(binPath)
	if bin == "" {
		bin = "aquarun"
	}
	line := fmt.Sprintf(
		"%s runner hook complete --id %s --runner-dir %s || true",
		ShellQuote(bin),
		ShellQuote(strings.TrimSpace(runnerID)),
		ShellQuote(filepath.Clean(runnerDir)),
	)
	return []byte("#!/bin/sh\n" + line + "\nexit 0\n")
}

func resolveHookBinary(host RunnerHost, runnerDir, configuredBin string) (string, bool, error) {
	exe, err := resolveCandidateBinary(configuredBin)
	if err != nil {
		return "", false, err
	}
	if isEphemeralHookBinaryForRunner(exe, runnerDir) {
		if host == nil {
			return "", false, fmt.Errorf("refusing to persist ephemeral hook binary %s without target host", exe)
		}
		staged := RunnerStagedBinaryPath(runnerDir)
		changed, stageErr := stageBinaryToHost(host, exe, staged)
		if stageErr != nil {
			return "", false, fmt.Errorf("stage ephemeral aquarun binary %s for runner hook: %w", exe, stageErr)
		}
		return staged, changed, nil
	}
	if host == nil {
		return exe, false, nil
	}
	switch host.(type) {
	case *sshRunnerHost:
		if runnerBinaryExecutable(host, exe) {
			return exe, false, nil
		}
		staged := RunnerStagedBinaryPath(runnerDir)
		changed, stageErr := stageBinaryToHost(host, exe, staged)
		if stageErr != nil {
			return "", false, fmt.Errorf("stage aquarun binary %s for offscreen hook: %w", exe, stageErr)
		}
		return staged, changed, nil
	case *localRunnerHost:
		if filepath.IsAbs(exe) && !runnerBinaryExecutable(host, exe) {
			staged := RunnerStagedBinaryPath(runnerDir)
			if changed, stageErr := stageBinaryToHost(host, exe, staged); stageErr == nil {
				return staged, changed, nil
			}
		}
		return exe, false, nil
	default:
		return exe, false, nil
	}
}

func syncRunnerHookScripts(host RunnerHost, runnerDir, configuredBin, runnerID, sessionType string, minFreeDiskGB int) ([]RunnerChange, error) {
	if strings.TrimSpace(runnerDir) == "" {
		return nil, fmt.Errorf("runner directory must not be empty")
	}
	hookBin, stagedChanged, binErr := resolveHookBinary(host, runnerDir, configuredBin)
	if binErr != nil {
		return nil, binErr
	}
	startPath := RunnerStartHookScriptPath(runnerDir)
	completePath := RunnerCompleteHookScriptPath(runnerDir)
	startBytes := RenderRunnerStartHookScript(hookBin, runnerID, runnerDir, sessionType, minFreeDiskGB)
	completeBytes := RenderRunnerCompleteHookScript(hookBin, runnerID, runnerDir)

	existingStart, startExisted, startReadErr := readOptionalRunnerFile(host, startPath)
	if startReadErr != nil {
		return nil, startReadErr
	}
	existingComplete, completeExisted, completeReadErr := readOptionalRunnerFile(host, completePath)
	if completeReadErr != nil {
		return nil, completeReadErr
	}
	startPerm := os.FileMode(0o755)
	if modeHost, ok := host.(runnerFileModeHost); ok {
		if perm, known := modeHost.FilePerm(startPath); known {
			startPerm = perm
		}
	}
	startOK := startExisted && existingStart == string(startBytes) && runnerBinaryExecutable(host, startPath)
	completeOK := completeExisted && existingComplete == string(completeBytes) && runnerBinaryExecutable(host, completePath)
	if startOK && completeOK {
		if stagedChanged {
			return []RunnerChange{{
				Kind:    "hook",
				Action:  "write",
				Target:  hookBin,
				Summary: fmt.Sprintf("Updated staged runner hook binary (%s)", hookBin),
			}}, nil
		}
		return nil, nil
	}
	if err := host.MkdirAll(RunnerHooksDir(runnerDir), 0o700); err != nil {
		return nil, fmt.Errorf("create runner hooks directory: %w", err)
	}
	if err := host.WriteFile(startPath, startBytes, 0o755); err != nil {
		return nil, fmt.Errorf("write start hook script: %w", err)
	}
	if err := host.WriteFile(completePath, completeBytes, 0o755); err != nil {
		var restoreErr error
		if startExisted {
			restoreErr = host.WriteFile(startPath, []byte(existingStart), startPerm)
		} else {
			restoreErr = host.Remove(startPath)
		}
		if restoreErr != nil {
			return nil, fmt.Errorf("write complete hook script: %w (rollback start hook failed: %v)", err, restoreErr)
		}
		return nil, fmt.Errorf("write complete hook script: %w", err)
	}
	return []RunnerChange{{
		Kind:    "hook",
		Action:  "write",
		Target:  RunnerHooksDir(runnerDir),
		Summary: fmt.Sprintf("Synced Pre/Post-Job hygiene hook scripts (binary=%s)", hookBin),
	}}, nil
}

func extractNextShellToken(s string) (string, string, bool) {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i >= len(s) {
		return "", "", false
	}
	var b strings.Builder
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			break
		}
		if c == '\'' {
			i++
			closed := false
			for i < len(s) {
				if s[i] == '\'' {
					i++
					closed = true
					break
				}
				b.WriteByte(s[i])
				i++
			}
			if !closed {
				return "", "", false
			}
			continue
		}
		if c == '"' {
			i++
			closed := false
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					i++
					b.WriteByte(s[i])
					i++
					continue
				}
				if s[i] == '"' {
					i++
					closed = true
					break
				}
				b.WriteByte(s[i])
				i++
			}
			if !closed {
				return "", "", false
			}
			continue
		}
		if c == '\\' && i+1 < len(s) {
			i++
			b.WriteByte(s[i])
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	tok := b.String()
	if tok == "" {
		return "", "", false
	}
	return tok, s[i:], true
}

func ParseRunnerHookBinary(script []byte) (string, bool) {
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(script), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		tok, rest, ok := extractNextShellToken(line)
		if !ok {
			return "", false
		}
		if tok == "exec" {
			tok, _, ok = extractNextShellToken(rest)
			if !ok {
				return "", false
			}
		}
		return tok, true
	}
	return "", false
}

type RunnerHookIssue struct {
	Script string
	Binary string
	Reason string
	Fatal  bool
}

func resolveConfiguredHookPaths(host RunnerHost, home string, rec RunnerRecord) (startPath, completePath string, configured bool) {
	startPath = RunnerStartHookScriptPath(rec.Dir)
	completePath = RunnerCompleteHookScriptPath(rec.Dir)
	if host == nil {
		return startPath, completePath, false
	}
	startSet := false
	completeSet := false
	if rawEnv, err := host.ReadFile(filepath.Join(rec.Dir, ".env")); err == nil {
		dotEnv := ParseDotEnv(string(rawEnv))
		if v := strings.TrimSpace(dotEnv[EnvHookJobStarted]); v != "" {
			startPath = v
			startSet = true
		}
		if v := strings.TrimSpace(dotEnv[EnvHookJobCompleted]); v != "" {
			completePath = v
			completeSet = true
		}
	}
	if rawPlist, err := host.ReadFile(RunnerPlistPath(home, rec.ID)); err == nil {
		if parsed, parseErr := parsePlistXML(rawPlist); parseErr == nil {
			if dict, ok := parsed.(map[string]any); ok {
				if rawEnv, ok := dict["EnvironmentVariables"].(map[string]any); ok {
					if v, ok := rawEnv[EnvHookJobStarted].(string); ok && strings.TrimSpace(v) != "" {
						if !startSet {
							startPath = strings.TrimSpace(v)
						}
						startSet = true
					}
					if v, ok := rawEnv[EnvHookJobCompleted].(string); ok && strings.TrimSpace(v) != "" {
						if !completeSet {
							completePath = strings.TrimSpace(v)
						}
						completeSet = true
					}
				}
			}
		}
	}
	configured = startSet || completeSet
	if !configured {
		sExists, _, _ := host.PathExists(startPath)
		cExists, _, _ := host.PathExists(completePath)
		configured = sExists || cExists
	}
	return startPath, completePath, configured
}

func InspectRunnerHookIssues(host RunnerHost, home string, rec RunnerRecord) []RunnerHookIssue {
	if host == nil || rec.NoJobHooks || strings.TrimSpace(rec.Dir) == "" {
		return nil
	}
	startPath, completePath, configured := resolveConfiguredHookPaths(host, home, rec)
	if !configured {
		return nil
	}
	specs := []struct {
		name string
		path string
	}{
		{name: "job-started.sh", path: startPath},
		{name: "job-completed.sh", path: completePath},
	}
	var issues []RunnerHookIssue
	for _, spec := range specs {
		exists, isDir, statErr := host.PathExists(spec.path)
		if statErr != nil || !exists || isDir {
			issues = append(issues, RunnerHookIssue{
				Script: spec.name,
				Reason: fmt.Sprintf("hook %s missing (%s)", spec.name, spec.path),
				Fatal:  true,
			})
			continue
		}
		if !runnerBinaryExecutable(host, spec.path) {
			issues = append(issues, RunnerHookIssue{
				Script: spec.name,
				Reason: fmt.Sprintf("hook %s is not executable (%s)", spec.name, spec.path),
				Fatal:  true,
			})
			continue
		}
		raw, readErr := host.ReadFile(spec.path)
		if readErr != nil {
			issues = append(issues, RunnerHookIssue{
				Script: spec.name,
				Reason: fmt.Sprintf("hook %s unreadable (%s)", spec.name, spec.path),
				Fatal:  true,
			})
			continue
		}
		bin, ok := ParseRunnerHookBinary(raw)
		if !ok {
			issues = append(issues, RunnerHookIssue{
				Script: spec.name,
				Reason: fmt.Sprintf("hook %s has missing or unparseable binary command", spec.name),
				Fatal:  true,
			})
			continue
		}
		ephemeral := isEphemeralHookBinaryForRunner(bin, rec.Dir)
		var execOK bool
		if filepath.IsAbs(bin) {
			execOK = runnerBinaryExecutable(host, bin)
		} else {
			execOK = runnerCommandResolvable(host, bin)
		}
		if !execOK {
			reason := fmt.Sprintf("hook %s binary missing or not executable: %s", spec.name, bin)
			if ephemeral {
				reason = fmt.Sprintf("hook %s references missing ephemeral binary %s", spec.name, bin)
			}
			issues = append(issues, RunnerHookIssue{
				Script: spec.name,
				Binary: bin,
				Reason: reason,
				Fatal:  true,
			})
			continue
		}
		if ephemeral {
			issues = append(issues, RunnerHookIssue{
				Script: spec.name,
				Binary: bin,
				Reason: fmt.Sprintf("hook %s references ephemeral binary %s", spec.name, bin),
				Fatal:  false,
			})
		}
	}
	return issues
}

func InspectRunnerHookHealth(host RunnerHost, home string, rec RunnerRecord) []string {
	issues := InspectRunnerHookIssues(host, home, rec)
	if len(issues) == 0 {
		return nil
	}
	out := make([]string, 0, len(issues))
	for _, item := range issues {
		out = append(out, item.Reason)
	}
	return out
}

func InspectWatchdogBinaryHealth(host RunnerHost, home string) []string {
	if host == nil || strings.TrimSpace(home) == "" {
		return nil
	}
	plistPath := WatchdogPlistPath(home)
	exists, isDir, err := host.PathExists(plistPath)
	if err != nil || !exists || isDir {
		return nil
	}
	raw, err := host.ReadFile(plistPath)
	if err != nil {
		return nil
	}
	parsed, err := parsePlistXML(raw)
	if err != nil {
		return nil
	}
	dict, ok := parsed.(map[string]any)
	if !ok {
		return nil
	}
	args, ok := dict["ProgramArguments"].([]any)
	if !ok || len(args) == 0 {
		return nil
	}
	bin, _ := args[0].(string)
	bin = strings.TrimSpace(bin)
	if bin == "" {
		return []string{"watchdog plist has empty binary path"}
	}
	ephemeral := isEphemeralWatchdogBinaryForHome(bin, home)
	var execOK bool
	if filepath.IsAbs(bin) {
		execOK = runnerBinaryExecutable(host, bin)
	} else {
		execOK = runnerCommandResolvable(host, bin)
	}
	if !execOK {
		if ephemeral {
			return []string{fmt.Sprintf("watchdog plist references missing ephemeral binary %s", bin)}
		}
		return []string{fmt.Sprintf("watchdog plist binary missing or not executable: %s", bin)}
	}
	if ephemeral {
		return []string{fmt.Sprintf("watchdog plist references ephemeral binary %s", bin)}
	}
	return nil
}

func EnsureRunnerHookScripts(host RunnerHost, binPath, runnerID, runnerDir, sessionType string, minFreeDiskGB int) error {
	if strings.TrimSpace(runnerDir) == "" {
		return fmt.Errorf("runner directory must not be empty")
	}
	if err := host.MkdirAll(RunnerHooksDir(runnerDir), 0o700); err != nil {
		return fmt.Errorf("create runner hooks directory: %w", err)
	}
	startBytes := RenderRunnerStartHookScript(binPath, runnerID, runnerDir, sessionType, minFreeDiskGB)
	if err := host.WriteFile(RunnerStartHookScriptPath(runnerDir), startBytes, 0o755); err != nil {
		return fmt.Errorf("write start hook script: %w", err)
	}
	completeBytes := RenderRunnerCompleteHookScript(binPath, runnerID, runnerDir)
	if err := host.WriteFile(RunnerCompleteHookScriptPath(runnerDir), completeBytes, 0o755); err != nil {
		return fmt.Errorf("write complete hook script: %w", err)
	}
	return nil
}

func RemoveRunnerHookScripts(host RunnerHost, runnerDir string) {
	if host == nil || strings.TrimSpace(runnerDir) == "" {
		return
	}
	_ = host.Remove(RunnerStartHookScriptPath(runnerDir))
	_ = host.Remove(RunnerCompleteHookScriptPath(runnerDir))
}

type HookStartOptions struct {
	ID            string
	RunnerDir     string
	SessionType   string
	MinFreeDiskGB int
	EventsPath    string
	GitHubEnvPath string
	Now           func() time.Time
	AquaCheckFn   func() (bool, string)
	DiskFreeFn    func(path string) (uint64, error)
}

func RunHookStart(opts HookStartOptions) (RunnerReceipt, int) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	id := strings.TrimSpace(opts.ID)
	runnerDir := strings.TrimSpace(opts.RunnerDir)
	sessionType := strings.TrimSpace(opts.SessionType)
	minGB := opts.MinFreeDiskGB

	if home, err := os.UserHomeDir(); err == nil && home != "" && id != "" {
		if rec, readErr := ReadRunnerRecord(NewLocalRunnerHost(), home, id); readErr == nil {
			if runnerDir == "" {
				runnerDir = rec.Dir
			}
			if sessionType == "" {
				sessionType = rec.SessionType
			}
			if minGB <= 0 && rec.MinFreeDiskGB > 0 {
				minGB = rec.MinFreeDiskGB
			}
		}
	}
	sessionType = normalizeRunnerSessionTypeValue(sessionType)
	minGB = NormalizeHookMinFreeDiskGB(minGB)
	eventsPath := strings.TrimSpace(opts.EventsPath)
	if eventsPath == "" {
		eventsPath = DefaultRunnerEventsPath()
	}

	rec := RunnerReceipt{
		Action:   "hook_start",
		Actor:    "hook",
		RunnerID: id,
		User:     CurrentUsername(),
		UID:      os.Getuid(),
	}

	if sessionType == RunnerSessionAqua {
		checkFn := opts.AquaCheckFn
		if checkFn == nil {
			checkFn = defaultLocalAquaCheck
		}
		ready, detail := checkFn()
		rec.AquaReady = ready
		rec.AquaDetail = detail
		if !ready {
			msg := fmt.Sprintf("Aqua session unavailable for runner %q: %s", id, firstLine(detail))
			rec.OK = false
			rec.Code = "screen_locked"
			rec.Status = "failed"
			rec.ExitCode = 1
			rec.Error = msg
			_ = AppendRunnerEvent(eventsPath, RunnerEvent{
				Time:     nowFn().UTC().Format(time.RFC3339),
				Actor:    "hook",
				Action:   "hook_start",
				RunnerID: id,
				User:     rec.User,
				Status:   "failed",
				Message:  msg,
			})
			return rec, 1
		}
	}

	diskCheckPath := runnerDir
	if diskCheckPath == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			diskCheckPath = home
		} else {
			diskCheckPath = string(os.PathSeparator)
		}
	}
	diskFn := opts.DiskFreeFn
	if diskFn == nil {
		diskFn = defaultDiskFreeBytes
	}
	freeBytes, diskErr := diskFn(diskCheckPath)
	if diskErr != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("disk free check failed for %s: %s", diskCheckPath, firstLine(diskErr.Error())))
	} else {
		thresholdBytes := uint64(minGB) << 30
		if freeBytes < thresholdBytes {
			freeGiB := float64(freeBytes) / float64(1<<30)
			rec.Warnings = append(rec.Warnings, fmt.Sprintf("low free disk space (%.1f GiB < %d GiB threshold); run 'aquarun runner clean --work --id %s'", freeGiB, minGB, FormatShellArg(id)))
		}
	}

	jobTag := fmt.Sprintf("%s-%d", id, nowFn().UnixNano())
	if runnerDir != "" {
		tagPath := RunnerActiveJobTagPath(runnerDir)
		if mkErr := os.MkdirAll(filepath.Dir(tagPath), 0o700); mkErr == nil {
			_ = os.WriteFile(tagPath, []byte(jobTag+"\n"), 0o600)
		}
	}
	ghEnvPath := strings.TrimSpace(opts.GitHubEnvPath)
	if ghEnvPath == "" {
		ghEnvPath = strings.TrimSpace(os.Getenv("GITHUB_ENV"))
	}
	if ghEnvPath != "" {
		if f, openErr := os.OpenFile(ghEnvPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); openErr == nil {
			_, _ = fmt.Fprintf(f, "%s=%s\n", EnvAquarunJobTag, jobTag)
			_ = f.Close()
		}
	}

	status := "ok"
	if len(rec.Warnings) > 0 {
		status = "warn"
	}
	rec.OK = true
	rec.ExitCode = 0
	rec.Status = status
	rec.Summary = fmt.Sprintf("Pre-job hook passed for runner %q (tag=%s)", id, jobTag)
	if len(rec.Warnings) > 0 {
		rec.Summary += " with warnings"
	}
	_ = AppendRunnerEvent(eventsPath, RunnerEvent{
		Time:     nowFn().UTC().Format(time.RFC3339),
		Actor:    "hook",
		Action:   "hook_start",
		RunnerID: id,
		User:     rec.User,
		Status:   status,
		Message:  strings.Join(append([]string{rec.Summary}, rec.Warnings...), "; "),
	})
	return rec, 0
}

func defaultLocalAquaCheck() (bool, string) {
	return NewLocalRunnerHost().AquaSessionReady()
}
