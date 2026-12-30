package aquarun

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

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

func resolveHookBinary(host RunnerHost, runnerDir, configuredBin string) (string, error) {
	if bin := strings.TrimSpace(configuredBin); bin != "" {
		return bin, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "aquarun", nil
	}
	if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil && resolved != "" {
		exe = resolved
	}
	if host == nil || host.Mode() != RunnerModeOffscreen {
		return exe, nil
	}
	if _, isSSH := host.(*sshRunnerHost); !isSSH {
		return exe, nil
	}
	if _, checkErr := host.Run("test -x "+ShellQuote(exe), nil); checkErr == nil {
		return exe, nil
	}
	data, readErr := os.ReadFile(exe)
	if readErr != nil {
		return "", fmt.Errorf("read aquarun binary %s for offscreen hook: %w", exe, readErr)
	}
	staged := RunnerStagedBinaryPath(runnerDir)
	if err := host.MkdirAll(filepath.Dir(staged), 0o700); err != nil {
		return "", fmt.Errorf("create hook bin directory: %w", err)
	}
	if err := host.WriteFile(staged, data, 0o755); err != nil {
		return "", fmt.Errorf("stage aquarun binary for offscreen hook: %w", err)
	}
	return staged, nil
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
