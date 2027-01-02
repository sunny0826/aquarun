package aquarun

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var Version = "dev"

var passthroughEnvKeys = []string{
	"GOPROXY", "GOTOOLCHAIN",
	"ALL_PROXY", "all_proxy",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "no_proxy",
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envIntOr(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

func preScanConfigFlag(argv []string) string {
	cfgPath := DefaultConfigPath()
	for i := 0; i < len(argv); i++ {
		if argv[i] == "--" {
			break
		}
		if argv[i] == "--config" && i+1 < len(argv) {
			cfgPath = ExpandHome(argv[i+1])
			i++
		} else if after, ok := strings.CutPrefix(argv[i], "--config="); ok {
			cfgPath = ExpandHome(after)
		}
	}
	return cfgPath
}

func Main(argv []string) int {
	if len(argv) >= 2 && argv[0] == "_exec" {
		fallbackExit := filepath.Join(filepath.Dir(argv[1]), "exit_code")
		if len(argv) >= 3 && strings.TrimSpace(argv[2]) != "" {
			fallbackExit = argv[2]
		}
		return ExecJobFile(argv[1], fallbackExit)
	}
	if len(argv) >= 1 {
		switch argv[0] {
		case "init":
			return RunInit(argv[1:])
		case "connect":
			return RunConnect(argv[1:])
		case "runner":
			return RunGHRunner(argv[1:])
		case "peek":
			return RunConnect(append([]string{"--force", "--window", "--keep-window", "--wait", "0"}, argv[1:]...))
		case "screenshot":
			return RunScreenshot(argv[1:])
		case "auto":
			return RunAuto(argv[1:])
		case "status":
			return RunStatus(argv[1:])
		case "clean":
			return RunClean(argv[1:])
		case "config":
			return RunConfig(argv[1:])
		case "upgrade":
			return RunUpgrade(argv[1:])
		case "install-agent":
			return RunInstallAgent(argv[1:])
		case "version", "--version", "-version":
			fmt.Printf("aquarun %s\n", Version)
			return 0
		case "doctor":
			return Main(append([]string{"--doctor"}, argv[1:]...))
		case "check":
			return Main(append([]string{"--check"}, argv[1:]...))
		}
	}

	return runCommand(argv)
}

type stageAssetSpec struct {
	EnvName   string
	LocalPath string
}

func parseStageAssetFlags(items []string) ([]stageAssetSpec, error) {
	if len(items) == 0 {
		return nil, nil
	}
	specs := make([]stageAssetSpec, 0, len(items))
	for _, item := range items {
		k, rawPath, ok := strings.Cut(item, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" || strings.TrimSpace(rawPath) == "" {
			return nil, fmt.Errorf("invalid --stage-asset %q, expected ENV_NAME=/path", item)
		}
		specs = append(specs, stageAssetSpec{
			EnvName:   k,
			LocalPath: rawPath,
		})
	}
	return specs, nil
}

type offscreenCommandSpec struct {
	User            string
	UID             int
	SSHKey          string
	SharedRoot      string
	Timeout         int
	MemoryAdmission string
	NoSync          bool
	NoMise          bool
	NoGUILock       bool
	PreservePaths   []string
	SyncBackPaths   []string
	Excludes        []string
	ExtraPaths      []string
	EnvFlags        []string
	Assets          []stageAssetSpec
	Command         []string
}

var executeOffscreenCommandFn = executeOffscreenCommand

func runCommand(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	cfg := LoadConfig(cfgPath)

	fs := flag.NewFlagSet("aquarun", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage:")
		fmt.Fprintln(os.Stderr, "  aquarun init [flags]           One-time setup (non-TTY / --non-interactive --json runs no-sudo setup, installs agent hooks, and returns next_actions)")
		fmt.Fprintln(os.Stderr, "  aquarun connect [flags]        Connect secondary virtual desktop (headless via --save-keychain or native Screen Sharing)")
		fmt.Fprintln(os.Stderr, "  aquarun peek [flags]           Open Screen Sharing window immediately to watch/debug tests live")
		fmt.Fprintln(os.Stderr, "  aquarun screenshot [flags] [out.png] Capture zero-TCC PNG screenshot of offscreen desktop via loopback RFB")
		fmt.Fprintln(os.Stderr, "  aquarun status [--json]        Instant overview of session, watchdog, runners, and health")
		fmt.Fprintln(os.Stderr, "  aquarun doctor [--fix] [--json] Diagnose prerequisites and optionally auto-fix safe issues")
		fmt.Fprintln(os.Stderr, "  aquarun check [flags]          Fast preflight check (Aqua session + Metal GPU)")
		fmt.Fprintln(os.Stderr, "  aquarun auto [flags] -- <cmd>  CI-friendly auto mode (offscreen if online, foreground on unconfigured runners, exit 75 if offline)")
		fmt.Fprintln(os.Stderr, "  aquarun config [action]        View or edit preserve_paths / extra_paths without touching JSON")
		fmt.Fprintln(os.Stderr, "  aquarun clean [--all]          Inspect or reclaim disk space under shared root")
		fmt.Fprintln(os.Stderr, "  aquarun install-agent [flags]  Install embedded skill & rules for Antigravity, Codex, and Claude Code")
		fmt.Fprintln(os.Stderr, "  aquarun upgrade [--check]      Self-update to the latest verified GitHub Release")
		fmt.Fprintln(os.Stderr, "  aquarun runner <cmd> [flags]   Manage macOS GitHub Actions runners (up/plan/add/adopt/detach/list/status/start/stop/restart/update/clean/doctor/logs/remove/history/hook/watchdog/ui)")
		fmt.Fprintln(os.Stderr, "  aquarun version                Print aquarun version")
		fmt.Fprintln(os.Stderr, "  aquarun [flags] [--] <cmd...>  Run command in secondary user's offscreen Aqua session")
		fmt.Fprintln(os.Stderr, "\nFlags:")
		fs.PrintDefaults()
	}

	var (
		flagConfig          = fs.String("config", cfgPath, "Path to JSON config file")
		flagDoctor          = fs.Bool("doctor", false, "Diagnose prerequisites step-by-step with exact fix commands")
		flagFix             = fs.Bool("fix", false, "Automatically apply safe non-sudo fixes when running --doctor")
		flagJSON            = fs.Bool("json", false, "Output JSON (supported by doctor)")
		flagCheck           = fs.Bool("check", false, "Fast preflight check (Aqua session, SSH, and Metal GPU)")
		flagUser            = fs.String("user", envOr("AQUARUN_USER", cfg.User), "Secondary macOS username")
		flagSSHKey          = fs.String("ssh-key", envOr("AQUARUN_SSH_KEY", cfg.SSHKey), "SSH private key path")
		flagSharedRoot      = fs.String("shared-root", envOr("AQUARUN_SHARED_ROOT", cfg.SharedRoot), "Shared APFS root directory")
		flagTimeout         = fs.Int("timeout", envIntOr("AQUARUN_TIMEOUT", cfg.Timeout), "Execution timeout in seconds")
		flagMemoryAdmission = fs.String("memory-admission", envOr("AQUARUN_MEMORY_ADMISSION", cfg.MemoryAdmission), "Host memory pressure admission policy (critical, warn, off)")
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
	fs.Var(&syncBackFlags, "sync-back", "Relative directory synced back from offscreen workspace after run, even on failure (repeatable)")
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
	_ = flagConfig
	cmdArgs := fs.Args()
	if len(cmdArgs) > 0 && cmdArgs[0] == "--" {
		cmdArgs = cmdArgs[1:]
	}

	user := strings.TrimSpace(*flagUser)
	sshKey := ExpandHome(*flagSSHKey)
	sharedRoot := ExpandHome(*flagSharedRoot)

	if *flagDoctor {
		if *flagFix {
			return RunDoctorFixWithConfig(*flagConfig, user, sshKey, sharedRoot, *flagJSON)
		}
		return RunDoctorWithOptions(user, sshKey, sharedRoot, *flagJSON)
	}

	var (
		memoryAdmission string
		preservePaths   []string
		syncBackPaths   []string
		stageAssets     []stageAssetSpec
	)
	if !*flagCheck {
		if len(cmdArgs) == 0 {
			fmt.Fprintln(os.Stderr, "[aquarun] ERROR: specify a command, --check, or --doctor")
			return 2
		}
		var memErr error
		memoryAdmission, memErr = NormalizeMemoryAdmission(*flagMemoryAdmission)
		if memErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", memErr)
			return 2
		}
		var preserveErr error
		preservePaths, preserveErr = sanitizeWorkspaceRelPaths(append(append([]string{}, cfg.PreservePaths...), preserveFlags...))
		if preserveErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --preserve-path: %v\n", preserveErr)
			return 2
		}
		var syncBackErr error
		syncBackPaths, syncBackErr = sanitizeWorkspaceRelPaths(syncBackFlags)
		if syncBackErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --sync-back: %v\n", syncBackErr)
			return 2
		}
		var assetErr error
		stageAssets, assetErr = parseStageAssetFlags(assetFlags)
		if assetErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", assetErr)
			return 2
		}
	}

	uid, warnings, err := checkOffscreenSessionFn(user, sshKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 2
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "[aquarun] WARN: %s\n", w)
	}

	if *flagCheck {
		rc, out, probeErr := ProbeMetal(user, uid, sshKey, sharedRoot)
		if probeErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", probeErr)
			return 1
		}
		if out != "" {
			fmt.Println(out)
		}
		if rc == 0 {
			fmt.Printf("[aquarun] OK: user=%s uid=%d Aqua session + Metal ready\n", user, uid)
		}
		return rc
	}

	prep, prepRC, prepErr := prepareOffscreenRunFn(offscreenPrepOptions{
		User:            user,
		UID:             uid,
		SharedRoot:      sharedRoot,
		Timeout:         *flagTimeout,
		MemoryAdmission: memoryAdmission,
		SkipLock:        *flagNoGUILock,
	})
	if prepErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", prepErr)
		if errors.Is(prepErr, ErrMemoryPressureAdmission) {
			return DefaultUnavailableExitCode
		}
		if isOffscreenPreflightError(prepErr) {
			return 2
		}
		return prepRC
	}
	if prepRC != 0 {
		return prepRC
	}
	defer prep.Release()

	return executeOffscreenCommandFn(offscreenCommandSpec{
		User:            user,
		UID:             uid,
		SSHKey:          sshKey,
		SharedRoot:      sharedRoot,
		Timeout:         *flagTimeout,
		MemoryAdmission: memoryAdmission,
		NoSync:          *flagNoSync,
		NoMise:          *flagNoMise,
		NoGUILock:       *flagNoGUILock,
		PreservePaths:   preservePaths,
		SyncBackPaths:   syncBackPaths,
		Excludes:        append(append([]string{}, cfg.Excludes...), excludeFlags...),
		ExtraPaths:      cleanExtraPaths(append(append([]string{}, cfg.ExtraPaths...), extraPathFlags...)),
		EnvFlags:        envFlags,
		Assets:          stageAssets,
		Command:         cmdArgs,
	})
}

func executeOffscreenCommand(spec offscreenCommandSpec) int {
	envVars := map[string]string{}
	for _, key := range passthroughEnvKeys {
		if val := os.Getenv(key); val != "" {
			envVars[key] = val
		}
	}
	for _, item := range spec.EnvFlags {
		if k, v, ok := strings.Cut(item, "="); ok {
			envVars[k] = v
		} else if val, exists := os.LookupEnv(item); exists {
			envVars[item] = val
		}
	}
	for _, asset := range spec.Assets {
		staged, stageErr := StageAsset(asset.EnvName, asset.LocalPath, spec.User, spec.SSHKey, spec.SharedRoot)
		if stageErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", stageErr)
			return 2
		}
		envVars[asset.EnvName] = staged
	}

	localRoot := ""
	workspaceRoot := ""
	workdir := "/tmp"
	if !spec.NoSync {
		cwd, cwdErr := os.Getwd()
		if cwdErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", cwdErr)
			return 1
		}
		root, rel := DetectSyncRoot(cwd)
		localRoot = root
		fmt.Printf("[aquarun] Syncing %s -> %s (%s)...\n", filepath.Base(root), spec.User, filepath.Join(spec.SharedRoot, "workspaces"))
		ws, syncErr := SyncWorkspace(root, spec.User, spec.SSHKey, spec.SharedRoot, spec.PreservePaths, spec.Excludes)
		if syncErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", syncErr)
			return 1
		}
		workspaceRoot = ws
		workdir = filepath.Join(ws, rel)
	}

	quoted := make([]string, len(spec.Command))
	for i, c := range spec.Command {
		quoted[i] = ShellQuote(c)
	}
	fmt.Printf("[aquarun] Running in %s gui/%d: %s\n", spec.User, spec.UID, strings.Join(quoted, " "))

	rc, runErr := RunInAquaSession(RunOptions{
		User:            spec.User,
		UID:             spec.UID,
		SSHKey:          spec.SSHKey,
		SharedRoot:      spec.SharedRoot,
		Workdir:         workdir,
		WorkspaceRoot:   workspaceRoot,
		Command:         spec.Command,
		EnvVars:         envVars,
		Timeout:         spec.Timeout,
		MemoryAdmission: spec.MemoryAdmission,
		UseMise:         !spec.NoMise,
		PreservePaths:   spec.PreservePaths,
		SyncBackPaths:   spec.SyncBackPaths,
		ExtraPaths:      spec.ExtraPaths,
		NoGUILock:       spec.NoGUILock,
		GUILockHeld:     true,
		PreflightDone:   true,
	})
	if workspaceRoot != "" && localRoot != "" && len(spec.SyncBackPaths) > 0 {
		SyncBackWorkspacePaths(workspaceRoot, localRoot, spec.User, spec.SSHKey, spec.SyncBackPaths)
	}
	if runErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", runErr)
		return 1
	}
	return rc
}
