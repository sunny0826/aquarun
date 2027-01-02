package aquarun

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const DefaultUnavailableExitCode = 75

var (
	checkOffscreenSessionFn = CheckOffscreenSession
	prepareOffscreenRunFn   = prepareOffscreenRunWithAdmission
)

type AutoDecision struct {
	Mode   string
	UID    int
	Reason string
}

func HasExplicitConfig(cfgPath, envUser, flagUser string) bool {
	if strings.TrimSpace(flagUser) != "" || strings.TrimSpace(envUser) != "" {
		return true
	}
	info, err := os.Stat(cfgPath)
	return err == nil && !info.IsDir()
}

func ResolveAutoMode(
	goos string,
	configured bool,
	checkFn func() (int, []string, error),
	fallbackForeground bool,
) (AutoDecision, []string) {
	if goos != "darwin" {
		return AutoDecision{Mode: "foreground", Reason: "non-macOS host (" + goos + ")"}, nil
	}
	if !configured {
		return AutoDecision{Mode: "foreground", Reason: "aquarun not configured on this runner"}, nil
	}
	uid, warnings, err := checkFn()
	if err == nil {
		return AutoDecision{Mode: "offscreen", UID: uid, Reason: fmt.Sprintf("gui/%d active", uid)}, warnings
	}
	if fallbackForeground {
		return AutoDecision{Mode: "foreground", Reason: "offscreen unavailable, foreground fallback enabled: " + firstLine(err.Error())}, warnings
	}
	return AutoDecision{Mode: "unavailable", Reason: firstLine(err.Error())}, warnings
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

func BuildForegroundPath(basePath string, extraPaths []string) string {
	var dirs []string
	seen := map[string]struct{}{}
	add := func(dir string) {
		if dir == "" {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		dirs = append(dirs, dir)
	}
	for _, raw := range cleanExtraPaths(extraPaths) {
		add(ExpandHome(raw))
	}
	for _, dir := range filepath.SplitList(basePath) {
		add(dir)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

func runForeground(cmdArgs []string, extraEnv map[string]string) int {
	if len(cmdArgs) == 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: specify a command to run")
		return 2
	}
	bin := cmdArgs[0]
	if !strings.Contains(bin, "/") {
		if customPath := extraEnv["PATH"]; customPath != "" {
			if resolved, err := lookPathIn(bin, customPath); err == nil {
				bin = resolved
			}
		}
	}
	cmd := exec.Command(bin, cmdArgs[1:]...)
	if len(extraEnv) > 0 {
		env := os.Environ()
		for k, v := range extraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	fmt.Fprintf(os.Stderr, "[aquarun] ERROR: exec %s: %v\n", cmdArgs[0], err)
	return 1
}

func writeGitHubOutputMode(mode string) {
	outPath := strings.TrimSpace(os.Getenv("GITHUB_OUTPUT"))
	if outPath == "" {
		return
	}
	f, err := os.OpenFile(outPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "mode=%s\n", mode)
}

func autoPrepFailureOutcome(prepErr error, prepRC int, fallbackFG bool, unavailableExit int) (string, int, string) {
	if prepErr != nil && errors.Is(prepErr, ErrMemoryPressureAdmission) {
		return "unavailable", unavailableExit, firstLine(prepErr.Error())
	}
	if prepErr != nil && isOffscreenPreflightError(prepErr) {
		detail := firstLine(prepErr.Error())
		if fallbackFG {
			return "foreground", 0, "offscreen preflight failed, foreground fallback enabled: " + detail
		}
		return "unavailable", unavailableExit, detail
	}
	if prepRC != 0 {
		return "", prepRC, ""
	}
	return "", 1, ""
}

func RunAuto(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	cfg := LoadConfig(cfgPath)

	fs := flag.NewFlagSet("aquarun auto", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		_                   = fs.String("config", cfgPath, "Config file path")
		flagUser            = fs.String("user", "", "Secondary macOS username override")
		flagSSHKey          = fs.String("ssh-key", envOr("AQUARUN_SSH_KEY", cfg.SSHKey), "SSH private key path")
		flagSharedRoot      = fs.String("shared-root", envOr("AQUARUN_SHARED_ROOT", cfg.SharedRoot), "Shared APFS root directory")
		flagTimeout         = fs.Int("timeout", envIntOr("AQUARUN_TIMEOUT", cfg.Timeout), "Execution timeout in seconds")
		flagMemoryAdmission = fs.String("memory-admission", envOr("AQUARUN_MEMORY_ADMISSION", cfg.MemoryAdmission), "Host memory pressure admission policy (critical, warn, off)")
		flagUnavailableExit = fs.Int("unavailable-exit", DefaultUnavailableExitCode, "Exit code when offscreen session is configured but offline")
		flagFallbackFG      = fs.Bool("fallback-foreground", false, "Allow running in foreground when offscreen session is offline")
		flagNoSync          = fs.Bool("no-sync", false, "Skip workspace rsync and run inside /tmp")
		flagNoMise          = fs.Bool("no-mise", false, "Skip automatic mise trust/install")
		flagNoGUILock       = fs.Bool("no-gui-lock", envBool("AQUARUN_NO_GUI_LOCK"), "Skip the per-user GUI session lock")
		preserveFlags       stringList
		syncBackFlags       stringList
		excludeFlags        stringList
		extraPathFlags      stringList
		envFlags            stringList
		assetFlags          stringList
	)
	fs.Var(&preserveFlags, "preserve-path", "Relative path kept across syncs & granted caller ACL (repeatable)")
	fs.Var(&syncBackFlags, "sync-back", "Relative directory synced back after offscreen run (repeatable)")
	fs.Var(&excludeFlags, "exclude", "Additional rsync exclude pattern (repeatable)")
	fs.Var(&extraPathFlags, "extra-path", "Additional PATH entry inside the offscreen session (repeatable)")
	fs.Var(&envFlags, "env", "Forward env var (KEY=VAL or KEY, repeatable)")
	fs.Var(&envFlags, "e", "Shorthand for --env")
	fs.Var(&assetFlags, "stage-asset", "APFS CoW stage local asset (ENV_NAME=/local/path, repeatable)")

	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	cmdArgs := fs.Args()
	if len(cmdArgs) > 0 && cmdArgs[0] == "--" {
		cmdArgs = cmdArgs[1:]
	}
	if len(cmdArgs) == 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: specify a command after 'aquarun auto [flags] -- <cmd...>'")
		return 2
	}

	memoryAdmission, memErr := NormalizeMemoryAdmission(*flagMemoryAdmission)
	if memErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", memErr)
		return 2
	}
	if _, err := sanitizeWorkspaceRelPaths(preserveFlags); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --preserve-path: %v\n", err)
		return 2
	}
	if _, err := sanitizeWorkspaceRelPaths(syncBackFlags); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --sync-back: %v\n", err)
		return 2
	}

	envUser := strings.TrimSpace(os.Getenv("AQUARUN_USER"))
	configured := HasExplicitConfig(cfgPath, envUser, *flagUser)
	effectiveUser := strings.TrimSpace(*flagUser)
	if effectiveUser == "" {
		effectiveUser = envOr("AQUARUN_USER", cfg.User)
	}
	sshKey := ExpandHome(*flagSSHKey)

	decision, warnings := ResolveAutoMode(
		runtime.GOOS,
		configured,
		func() (int, []string, error) { return checkOffscreenSessionFn(effectiveUser, sshKey) },
		*flagFallbackFG,
	)
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "[aquarun] WARN: %s\n", w)
	}
	if decision.Mode == "foreground" && runtime.GOOS == "darwin" && configured {
		if err := CheckMemoryAdmission(memoryAdmission, readMemoryPressureFn); err != nil {
			decision = AutoDecision{Mode: "unavailable", Reason: firstLine(err.Error())}
		}
	}

	runFG := func(reason string) int {
		writeGitHubOutputMode("foreground")
		fgEnv := map[string]string{}
		for _, item := range envFlags {
			if k, v, ok := strings.Cut(item, "="); ok {
				fgEnv[k] = v
			}
		}
		for _, item := range assetFlags {
			if k, rawPath, ok := strings.Cut(item, "="); ok && strings.TrimSpace(k) != "" {
				fgEnv[k] = ExpandHome(rawPath)
			}
		}
		if _, explicitPath := fgEnv["PATH"]; !explicitPath {
			extraPaths := cleanExtraPaths(append(append([]string{}, cfg.ExtraPaths...), extraPathFlags...))
			if len(extraPaths) > 0 {
				fgEnv["PATH"] = BuildForegroundPath(os.Getenv("PATH"), extraPaths)
			}
		}
		fmt.Printf("[aquarun] mode=foreground (%s)\n", reason)
		return runForeground(cmdArgs, fgEnv)
	}

	switch decision.Mode {
	case "foreground":
		return runFG(decision.Reason)
	case "unavailable":
		writeGitHubOutputMode("unavailable")
		fmt.Fprintf(os.Stderr, "[aquarun] mode=unavailable (%s); refusing to hijack primary desktop (exit %d)\n", decision.Reason, *flagUnavailableExit)
		return *flagUnavailableExit
	default:
		prep, prepRC, prepErr := prepareOffscreenRunFn(effectiveUser, decision.UID, ExpandHome(*flagSharedRoot), *flagTimeout, memoryAdmission, *flagNoGUILock, false, nil)
		if prepErr != nil || prepRC != 0 {
			mode, rc, reason := autoPrepFailureOutcome(prepErr, prepRC, *flagFallbackFG, *flagUnavailableExit)
			switch mode {
			case "foreground":
				return runFG(reason)
			case "unavailable":
				writeGitHubOutputMode("unavailable")
				fmt.Fprintf(os.Stderr, "[aquarun] mode=unavailable (%s); refusing to hijack primary desktop (exit %d)\n", reason, rc)
				return rc
			default:
				if prepErr != nil {
					fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", prepErr)
				}
				return rc
			}
		}
		defer prep.Release()
		writeGitHubOutputMode("offscreen")
		forward := []string{
			"--config", cfgPath,
			"--user", effectiveUser,
			"--shared-root", ExpandHome(*flagSharedRoot),
			"--timeout", fmt.Sprintf("%d", *flagTimeout),
			"--memory-admission", memoryAdmission,
		}
		if sshKey != "" {
			forward = append(forward, "--ssh-key", sshKey)
		}
		if *flagNoSync {
			forward = append(forward, "--no-sync")
		}
		if *flagNoMise {
			forward = append(forward, "--no-mise")
		}
		forward = append(forward, fmt.Sprintf("--no-gui-lock=%t", *flagNoGUILock))
		for _, p := range preserveFlags {
			forward = append(forward, "--preserve-path", p)
		}
		for _, sb := range syncBackFlags {
			forward = append(forward, "--sync-back", sb)
		}
		for _, ex := range excludeFlags {
			forward = append(forward, "--exclude", ex)
		}
		for _, ep := range extraPathFlags {
			forward = append(forward, "--extra-path", ep)
		}
		for _, ev := range envFlags {
			forward = append(forward, "--env", ev)
		}
		for _, as := range assetFlags {
			forward = append(forward, "--stage-asset", as)
		}
		forward = append(forward, "--")
		forward = append(forward, cmdArgs...)
		return runCommand(forward, prep)
	}
}
