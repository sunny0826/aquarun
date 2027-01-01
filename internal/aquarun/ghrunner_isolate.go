package aquarun

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const MaxRunnerIsolatedTmpDirLen = 48

func RunnerIsolatedRootDir(runnerDir string) string {
	return filepath.Join(runnerDir, "_aquarun")
}

func RunnerIsolatedTmpDir(runnerDir string) string {
	return filepath.Join(RunnerIsolatedRootDir(runnerDir), "tmp")
}

func RunnerIsolatedCacheDir(runnerDir string) string {
	return filepath.Join(RunnerIsolatedRootDir(runnerDir), "cache")
}

func inferUserHomeFromRunnerDir(runnerDir string) string {
	clean := filepath.Clean(strings.TrimSpace(runnerDir))
	if !strings.HasPrefix(clean, "/Users/") {
		return ""
	}
	rest := strings.TrimPrefix(clean, "/Users/")
	user, _, _ := strings.Cut(rest, "/")
	if user == "" || user == "Shared" {
		return ""
	}
	return filepath.Join("/Users", user)
}

func shortRunnerDirTag(runnerDir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(strings.TrimSpace(runnerDir))))
	return hex.EncodeToString(sum[:4])
}

func RunnerSocketSafeTmpDir(home, runnerDir string) string {
	trimmed := strings.TrimSpace(runnerDir)
	if trimmed == "" {
		return ""
	}
	cleanDir := filepath.Clean(trimmed)
	legacy := RunnerIsolatedTmpDir(cleanDir)
	if len(legacy) <= MaxRunnerIsolatedTmpDirLen {
		return legacy
	}
	tag := shortRunnerDirTag(cleanDir)
	baseHome := strings.TrimSpace(home)
	if baseHome == "" {
		baseHome = inferUserHomeFromRunnerDir(cleanDir)
	}
	if baseHome != "" {
		candidate := filepath.Join(filepath.Clean(baseHome), ".aq", "t", tag)
		if len(candidate) <= MaxRunnerIsolatedTmpDirLen {
			return candidate
		}
	}
	return filepath.Join("/tmp", "aq-t-"+tag)
}

func RunnerIsolatedTmpDirsForHome(home, runnerDir string) []string {
	trimmed := strings.TrimSpace(runnerDir)
	if trimmed == "" {
		return nil
	}
	legacy := RunnerIsolatedTmpDir(filepath.Clean(trimmed))
	safe := RunnerSocketSafeTmpDir(home, trimmed)
	if safe == "" || filepath.Clean(safe) == filepath.Clean(legacy) {
		return []string{legacy}
	}
	return []string{legacy, safe}
}

func isAllowedRunnerTmpCleanupDir(dir, home, runnerDir string) bool {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "/" || clean == "." || clean == "/tmp" || clean == "/private/tmp" {
		return false
	}
	for _, allowed := range RunnerIsolatedTmpDirsForHome(home, runnerDir) {
		if filepath.Clean(allowed) == clean {
			return true
		}
	}
	return false
}

func BuildRunnerIsolatedEnv(runnerDir string, userEnv map[string]string, disabled bool) map[string]string {
	return BuildRunnerIsolatedEnvForHome("", runnerDir, userEnv, disabled)
}

func BuildRunnerIsolatedEnvForHome(home, runnerDir string, userEnv map[string]string, disabled bool) map[string]string {
	out := make(map[string]string, len(userEnv)+3)
	for k, v := range userEnv {
		out[k] = v
	}
	if disabled || strings.TrimSpace(runnerDir) == "" {
		return out
	}
	sockTmp := RunnerSocketSafeTmpDir(home, runnerDir)
	runnerTmp := RunnerIsolatedTmpDir(runnerDir)
	cacheDir := RunnerIsolatedCacheDir(runnerDir)
	for _, item := range []struct{ key, value string }{
		{"TMPDIR", sockTmp},
		{"RUNNER_TEMP", runnerTmp},
		{"XDG_CACHE_HOME", cacheDir},
	} {
		if strings.TrimSpace(out[item.key]) == "" {
			out[item.key] = item.value
		}
	}
	return out
}

func AdoptIsolatedEnvAdditions(existingEnv string, userEnv map[string]string, runnerDir string, disabled bool) map[string]string {
	return AdoptIsolatedEnvAdditionsForHome("", existingEnv, userEnv, runnerDir, disabled)
}

func AdoptIsolatedEnvAdditionsForHome(home, existingEnv string, userEnv map[string]string, runnerDir string, disabled bool) map[string]string {
	out := make(map[string]string, len(userEnv)+3)
	existingKeys := map[string]bool{}
	for k, v := range ParseDotEnv(existingEnv) {
		if strings.TrimSpace(v) != "" {
			existingKeys[k] = true
		}
	}
	for k, v := range userEnv {
		out[k] = v
	}
	if disabled || strings.TrimSpace(runnerDir) == "" {
		return out
	}
	for k, v := range BuildRunnerIsolatedEnvForHome(home, runnerDir, nil, false) {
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

func RunnerIsolatedEnvKeys() []string {
	return []string{"TMPDIR", "RUNNER_TEMP", "XDG_CACHE_HOME"}
}

func EnsureRunnerIsolatedDirs(host RunnerHost, runnerDir string) error {
	return EnsureRunnerIsolatedDirsForHome(host, "", runnerDir)
}

func EnsureRunnerIsolatedDirsForHome(host RunnerHost, home, runnerDir string) error {
	if strings.TrimSpace(runnerDir) == "" {
		return fmt.Errorf("runner directory must not be empty")
	}
	dirs := []string{RunnerIsolatedTmpDir(runnerDir), RunnerIsolatedCacheDir(runnerDir)}
	if sockTmp := RunnerSocketSafeTmpDir(home, runnerDir); sockTmp != "" && filepath.Clean(sockTmp) != filepath.Clean(dirs[0]) {
		dirs = append(dirs, sockTmp)
	}
	for _, dir := range dirs {
		if strings.HasPrefix(filepath.Clean(dir), "/tmp/") {
			if _, isLocal := host.(*localRunnerHost); isLocal {
				if info, err := os.Lstat(dir); err == nil {
					if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
						return fmt.Errorf("refusing unsafe isolated tmp path %s", dir)
					}
				}
			}
		}
		if err := host.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create isolated directory %s: %w", dir, err)
		}
	}
	return nil
}
