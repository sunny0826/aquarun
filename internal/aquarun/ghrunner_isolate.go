package aquarun

import (
	"fmt"
	"path/filepath"
	"strings"
)

// RunnerIsolatedRootDir returns the per-runner isolation root under runnerDir.
func RunnerIsolatedRootDir(runnerDir string) string {
	return filepath.Join(runnerDir, "_aquarun")
}

// RunnerIsolatedTmpDir returns the isolated TMPDIR/RUNNER_TEMP for a runner.
func RunnerIsolatedTmpDir(runnerDir string) string {
	return filepath.Join(RunnerIsolatedRootDir(runnerDir), "tmp")
}

// RunnerIsolatedCacheDir returns the isolated XDG_CACHE_HOME for a runner.
func RunnerIsolatedCacheDir(runnerDir string) string {
	return filepath.Join(RunnerIsolatedRootDir(runnerDir), "cache")
}

// BuildRunnerIsolatedEnv copies userEnv and fills missing isolation variables.
// User-provided non-empty values are never overwritten.
func BuildRunnerIsolatedEnv(runnerDir string, userEnv map[string]string, disabled bool) map[string]string {
	out := make(map[string]string, len(userEnv)+3)
	for k, v := range userEnv {
		out[k] = v
	}
	if disabled || strings.TrimSpace(runnerDir) == "" {
		return out
	}
	tmpDir := RunnerIsolatedTmpDir(runnerDir)
	cacheDir := RunnerIsolatedCacheDir(runnerDir)
	for _, item := range []struct{ key, value string }{
		{"TMPDIR", tmpDir},
		{"RUNNER_TEMP", tmpDir},
		{"XDG_CACHE_HOME", cacheDir},
	} {
		if strings.TrimSpace(out[item.key]) == "" {
			out[item.key] = item.value
		}
	}
	return out
}

// AdoptIsolatedEnvAdditions merges userEnv with isolation defaults while only
// filling isolation keys that are absent (or empty) in the existing .env file.
func AdoptIsolatedEnvAdditions(existingEnv string, userEnv map[string]string, runnerDir string, disabled bool) map[string]string {
	out := make(map[string]string, len(userEnv)+3)
	existingKeys := map[string]bool{}
	normalized := strings.ReplaceAll(strings.TrimPrefix(existingEnv, "\ufeff"), "\r\n", "\n")
	for _, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key != "" && strings.TrimSpace(value) != "" {
			existingKeys[key] = true
		}
	}
	for k, v := range userEnv {
		out[k] = v
	}
	if disabled || strings.TrimSpace(runnerDir) == "" {
		return out
	}
	for k, v := range BuildRunnerIsolatedEnv(runnerDir, nil, false) {
		if existingKeys[k] {
			continue
		}
		if _, set := out[k]; set {
			continue
		}
		out[k] = v
	}
	return out
}

// EnsureRunnerIsolatedDirs creates the isolated tmp and cache directories on host.
func EnsureRunnerIsolatedDirs(host RunnerHost, runnerDir string) error {
	if strings.TrimSpace(runnerDir) == "" {
		return fmt.Errorf("runner directory must not be empty")
	}
	for _, dir := range []string{RunnerIsolatedTmpDir(runnerDir), RunnerIsolatedCacheDir(runnerDir)} {
		if err := host.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create isolated directory %s: %w", dir, err)
		}
	}
	return nil
}
