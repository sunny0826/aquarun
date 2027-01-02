package aquarun

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func printRunnerUsage() {
	fmt.Fprintln(os.Stderr, "Usage:")
	fmt.Fprintln(os.Stderr, "  aquarun runner up [flags] [url|owner/repo]")
	fmt.Fprintln(os.Stderr, "  aquarun runner plan [flags] [--url <github-url>]")
	fmt.Fprintln(os.Stderr, "  aquarun runner add [flags] --url <github-url> [--id <id>]")
	fmt.Fprintln(os.Stderr, "  aquarun runner adopt [flags] [--scan | --all-discovered | <dir>]")
	fmt.Fprintln(os.Stderr, "  aquarun runner detach [flags] <id>")
	fmt.Fprintln(os.Stderr, "  aquarun runner list [--discover] [--remote] [--watch] [--interval 3] [flags]")
	fmt.Fprintln(os.Stderr, "  aquarun runner status [--remote] [flags] <id>")
	fmt.Fprintln(os.Stderr, "  aquarun runner start [flags] <id> | --all")
	fmt.Fprintln(os.Stderr, "  aquarun runner stop [flags] <id> | --all")
	fmt.Fprintln(os.Stderr, "  aquarun runner restart [flags] <id> | --all")
	fmt.Fprintln(os.Stderr, "  aquarun runner update [flags] <id> | --all [--check] [--version <tag>]")
	fmt.Fprintln(os.Stderr, "  aquarun runner clean [flags] <id> | --all | --cache [--work]")
	fmt.Fprintln(os.Stderr, "  aquarun runner doctor [--json]")
	fmt.Fprintln(os.Stderr, "  aquarun runner logs [flags] <id>")
	fmt.Fprintln(os.Stderr, "  aquarun runner remove [flags] <id>")
	fmt.Fprintln(os.Stderr, "  aquarun runner history [flags]")
	fmt.Fprintln(os.Stderr, "  aquarun runner hook <start|complete> --id <id> [flags]")
	fmt.Fprintln(os.Stderr, "  aquarun runner watchdog <start|stop|restart|status|run> [flags]")
	fmt.Fprintln(os.Stderr, "  aquarun runner ui [--port 0] [--no-open] [--read-only] [--refresh 3]")
	fmt.Fprintln(os.Stderr, "\nCommon flags: --json, --config, --user, --ssh-key, --mode host|offscreen, --actor")
	fmt.Fprintln(os.Stderr, "Run 'aquarun runner <cmd> --help' for command-specific flags.")
}

func RunGHRunner(argv []string) int {
	if runtime.GOOS != "darwin" {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: aquarun runner requires macOS")
		return 2
	}
	if len(argv) == 0 {
		printRunnerUsage()
		return 2
	}
	sub := argv[0]
	rest := argv[1:]
	switch sub {
	case "up":
		return runRunnerUp(rest)
	case "plan":
		return runRunnerPlan(rest)
	case "add":
		return runRunnerAdd(rest)
	case "adopt":
		return runRunnerAdopt(rest)
	case "detach":
		return runRunnerDetach(rest)
	case "list", "ls":
		return runRunnerList(rest)
	case "status":
		return runRunnerStatus(rest)
	case "start":
		return runRunnerStart(rest)
	case "stop":
		return runRunnerStop(rest)
	case "restart":
		return runRunnerRestart(rest)
	case "update":
		return runRunnerUpdate(rest)
	case "clean":
		return runRunnerClean(rest)
	case "doctor":
		return runRunnerDoctor(rest)
	case "logs":
		return runRunnerLogs(rest)
	case "remove", "rm":
		return runRunnerRemove(rest)
	case "history":
		return runRunnerHistory(rest)
	case "hook":
		return runRunnerHook(rest)
	case "watchdog":
		return runRunnerWatchdog(rest)
	case "ui":
		return runRunnerUI(rest)
	case "help", "-h", "--help":
		printRunnerUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: unknown runner subcommand %q\n", sub)
		printRunnerUsage()
		return 2
	}
}

type runnerCLIFlags struct {
	config *string
	user   *string
	sshKey *string
	mode   *string
	actor  *string
	json   *bool
}

func addRunnerCommonFlags(fs *flag.FlagSet, cfgPath string) *runnerCLIFlags {
	return &runnerCLIFlags{
		config: fs.String("config", cfgPath, "Path to JSON config file"),
		user:   fs.String("user", "", "Secondary macOS username (offscreen mode)"),
		sshKey: fs.String("ssh-key", "", "SSH private key path"),
		mode:   fs.String("mode", "", "Runner host mode: host or offscreen (default: auto)"),
		actor:  fs.String("actor", envOr("AQUARUN_ACTOR", ""), "Audit actor name (default: current user)"),
		json:   fs.Bool("json", false, "Output JSON receipt"),
	}
}

func (f *runnerCLIFlags) manager() (*RunnerManager, string) {
	cfgPath := ExpandHome(*f.config)
	cfg := LoadConfig(cfgPath)
	sshKeyRaw := strings.TrimSpace(*f.sshKey)
	if sshKeyRaw == "" {
		sshKeyRaw = envOr("AQUARUN_SSH_KEY", "")
	}
	actor := strings.TrimSpace(*f.actor)
	if actor == "" {
		actor = CurrentUsername()
	}
	mgr := NewRunnerManager(
		cfgPath,
		cfg,
		strings.TrimSpace(os.Getenv("AQUARUN_USER")),
		strings.TrimSpace(*f.user),
		ExpandHome(sshKeyRaw),
		strings.TrimSpace(*f.mode),
		actor,
	)
	return mgr, cfgPath
}

func runnerParseError(fs *flag.FlagSet, argv []string, err error) (int, bool) {
	if errors.Is(err, flag.ErrHelp) {
		return 0, false
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: parse flags: %v\n", err)
		return 2, false
	}
	return 0, true
}

func parseRunnerFlags(fs *flag.FlagSet, argv []string) ([]string, error) {
	type boolFlag interface {
		IsBoolFlag() bool
	}
	var (
		flagsPart  []string
		positional []string
	)
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			positional = append(positional, argv[i+1:]...)
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			positional = append(positional, arg)
			continue
		}
		numMinuses := 1
		if arg[1] == '-' {
			numMinuses = 2
		}
		name := arg[numMinuses:]
		if name == "" || name[0] == '-' || name[0] == '=' {
			flagsPart = append(flagsPart, arg)
			continue
		}
		hasEq := false
		if idx := strings.IndexByte(name, '='); idx >= 0 {
			name = name[:idx]
			hasEq = true
		}
		flagsPart = append(flagsPart, arg)
		if hasEq || name == "h" || name == "help" {
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 < len(argv) {
			i++
			flagsPart = append(flagsPart, argv[i])
		}
	}
	if err := fs.Parse(flagsPart); err != nil {
		return nil, err
	}
	return append(fs.Args(), positional...), nil
}

func runnerPositionalID(positional []string, flagID string) (string, error) {
	id := strings.TrimSpace(flagID)
	if len(positional) > 1 {
		return "", fmt.Errorf("unexpected extra arguments: %s", strings.Join(positional, " "))
	}
	if len(positional) == 1 {
		arg := strings.TrimSpace(positional[0])
		if id != "" && id != arg {
			return "", fmt.Errorf("runner id specified twice: %q and %q", id, arg)
		}
		if id == "" {
			id = arg
		}
	}
	if id == "" {
		return "", errors.New("runner id is required")
	}
	return id, nil
}

func parseRunnerEnvFlags(items []string) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	env := map[string]string{}
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --env %q, expected KEY=VALUE", item)
		}
		env[k] = v
	}
	return env, nil
}

func resolveRunnerIDWithAll(positional []string, flagID string, all bool) (string, error) {
	if all {
		if len(positional) > 0 || strings.TrimSpace(flagID) != "" {
			return "", errors.New("--all cannot be combined with a runner id")
		}
		return "", nil
	}
	return runnerPositionalID(positional, flagID)
}

func runnerTokenOptions(token string, fromStdin bool) TokenOptions {
	return TokenOptions{
		Token:     strings.TrimSpace(token),
		FromStdin: fromStdin,
		Stdin:     os.Stdin,
	}
}

func runnerReceiptExit(rec RunnerReceipt, err error) int {
	rc := rec.ExitCode
	if rc == 0 && (err != nil || !rec.OK) {
		rc = 1
	}
	return rc
}

func runnerDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func printDiscoveredRunnerLine(indent string, d DiscoveredRunner, tty bool) {
	state := RunnerStateStopped
	if d.AlreadyManaged {
		state = "managed:" + d.ManagedID
	} else if d.Busy {
		state = RunnerStateRunningBusy
	} else if d.Running {
		state = RunnerStateRunningIdle
	}
	line := fmt.Sprintf("%s%s dir=%s mode=%s user=%s", indent, RecBadge(state, tty), d.Dir, d.Mode, runnerDash(d.User))
	if d.PID > 0 {
		line += fmt.Sprintf(" pid=%d", d.PID)
	}
	if d.WorkerPID > 0 {
		line += fmt.Sprintf(" worker_pid=%d", d.WorkerPID)
	}
	fmt.Println(line)
	if d.AgentName != "" || d.GitHubURL != "" || d.WorkFolder != "" {
		fmt.Printf("%s  agent=%s github=%s work=%s\n", indent, runnerDash(d.AgentName), runnerDash(d.GitHubURL), runnerDash(d.WorkFolder))
	}
	if d.LegacyLabel != "" || d.LegacyPlistPath != "" {
		fmt.Printf("%s  legacy_label=%s legacy_plist=%s\n", indent, runnerDash(d.LegacyLabel), runnerDash(d.LegacyPlistPath))
	}
	if d.AlreadyManaged {
		fmt.Printf("%s  already_managed_as=%s\n", indent, runnerDash(d.ManagedID))
	} else if d.SuggestedID != "" {
		fmt.Printf("%s  suggested_id=%s\n", indent, d.SuggestedID)
		if d.SuggestedAdoptCommand != "" {
			fmt.Printf("%s  adopt: %s\n", indent, d.SuggestedAdoptCommand)
		}
	}
	for _, warning := range d.Warnings {
		fmt.Printf("%s  WARN: %s\n", indent, warning)
	}
}

func printDiscoveredRunners(rec RunnerReceipt, tty bool) {
	if len(rec.Discovered) == 0 {
		return
	}
	fmt.Println("  discovered legacy runners:")
	for _, d := range rec.Discovered {
		printDiscoveredRunnerLine("    ", d, tty)
	}
}

func printRunnerViewLine(indent string, v RunnerView, tty bool, detailed bool) {
	txt := RecBadge(v.State, tty)
	line := fmt.Sprintf("%s%s %s mode=%s user=%s", indent, txt, v.ID, v.Mode, runnerDash(v.User))
	if v.PID > 0 {
		line += fmt.Sprintf(" pid=%d", v.PID)
	}
	if v.WorkerPID > 0 {
		line += fmt.Sprintf(" worker_pid=%d", v.WorkerPID)
	}
	if v.Dir != "" {
		line += " dir=" + v.Dir
	}
	fmt.Println(line)
	if detailed {
		fmt.Printf("%s  session_type=%s qos=%s job_hooks=%t label=%s dir_exists=%t plist_exists=%t managed=%t adopted=%t\n",
			indent, v.SessionType, normalizeRunnerQoSValue(v.QoS), v.JobHooks, runnerDash(v.Label), v.DirExists, v.PlistExists, v.Managed, v.Adopted)
		if v.WatchdogActive || v.KeepAwakeActive || v.LastTransitionReason != "" {
			fmt.Printf("%s  watchdog_active=%t keep_awake_active=%t last_transition=%s\n",
				indent, v.WatchdogActive, v.KeepAwakeActive, runnerDash(v.LastTransitionReason))
		}
		if v.AgentName != "" || v.GitHubURL != "" || v.WorkFolder != "" {
			fmt.Printf("%s  agent=%s github=%s work=%s\n", indent, runnerDash(v.AgentName), runnerDash(v.GitHubURL), runnerDash(v.WorkFolder))
		}
		if v.LastExitCode != 0 {
			fmt.Printf("%s  last_exit_code=%d\n", indent, v.LastExitCode)
		}
		if v.DiskBytes > 0 {
			fmt.Printf("%s  work_dir_bytes=%d\n", indent, v.DiskBytes)
		}
		if v.InstalledVersion != "" {
			fmt.Printf("%s  installed_version=%s\n", indent, v.InstalledVersion)
		}
		if len(v.EnvKeys) > 0 {
			fmt.Printf("%s  env_keys=%s\n", indent, strings.Join(v.EnvKeys, ","))
		}
		if len(v.ConfigDrift) > 0 {
			fmt.Printf("%s  config_drift=%s\n", indent, strings.Join(v.ConfigDrift, "; "))
		}
		if v.RemoteStatus != "" || v.RemoteBusy != nil || len(v.RemoteLabels) > 0 {
			busy := "-"
			if v.RemoteBusy != nil {
				busy = strconv.FormatBool(*v.RemoteBusy)
			}
			fmt.Printf("%s  remote_status=%s remote_busy=%s remote_labels=%s\n", indent, runnerDash(v.RemoteStatus), busy, runnerDash(strings.Join(v.RemoteLabels, ",")))
		}
		for _, w := range v.Warnings {
			fmt.Printf("%s  WARN: %s\n", indent, w)
		}
	}
}

func RecBadge(state string, tty bool) string {
	if !tty {
		return "[" + state + "]"
	}
	switch state {
	case RunnerStateRunningIdle, RunnerStateRunningBusy:
		return colorBadge("OK", tty) + " " + state
	case RunnerStatePendingAqua, RunnerStatePausedScreenLocked:
		return colorBadge("WARN", tty) + " " + state
	case RunnerStateDegraded, "failed", "busy":
		return colorBadge("FAIL", tty) + " " + state
	default:
		return "[" + state + "]"
	}
}

func printRunnerChanges(title string, changes []RunnerChange) {
	if len(changes) == 0 {
		return
	}
	fmt.Printf("  %s:\n", title)
	for _, c := range changes {
		line := fmt.Sprintf("    - [%s/%s]", c.Kind, c.Action)
		if c.Summary != "" {
			line += " " + c.Summary
		}
		if c.Target != "" {
			line += " (" + c.Target + ")"
		}
		fmt.Println(line)
	}
}

func printRunnerActions(actions []RunnerAction) {
	if len(actions) == 0 {
		return
	}
	fmt.Println("  next actions:")
	for i, a := range actions {
		fmt.Printf("    %d. [%s] %s\n", i+1, a.Kind, a.Summary)
		if a.Command != "" {
			fmt.Printf("       cmd: %s\n", a.Command)
		}
		if a.URL != "" {
			fmt.Printf("       url: %s\n", a.URL)
		}
	}
}

func printRunnerReceipt(rec RunnerReceipt, asJSON bool, err error, follow bool) int {
	rc := runnerReceiptExit(rec, err)
	if asJSON {
		raw, marshalErr := json.MarshalIndent(rec, "", "  ")
		if marshalErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: marshal receipt: %v\n", marshalErr)
			return 1
		}
		fmt.Println(string(raw))
		return rc
	}
	tty := isTTY(os.Stdout)
	if strings.TrimSpace(rec.Error) != "" {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %s\n", rec.Error)
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
	}
	for _, w := range rec.Warnings {
		fmt.Fprintf(os.Stderr, "[aquarun] WARN: %s\n", w)
	}

	switch rec.Action {
	case "list":
		for _, v := range rec.Runners {
			printRunnerViewLine("  ", v, tty, false)
		}
		if len(rec.Runners) == 0 {
			fmt.Printf("  no managed runners (%s)\n", rec.Summary)
		}
		printDiscoveredRunners(rec, tty)
	case "status":
		if rec.Runner != nil {
			printRunnerViewLine("  ", *rec.Runner, tty, true)
		}
		for _, a := range rec.NextActions {
			fmt.Printf("  next: [%s] %s\n", a.Kind, a.Summary)
			if a.Command != "" {
				fmt.Printf("        cmd: %s\n", a.Command)
			}
		}
	case "logs":
		if !follow {
			for _, line := range rec.LogLines {
				fmt.Println(line)
			}
		}
	case "history":
		for _, ev := range rec.Events {
			fmt.Printf("%s %s %s %s %s %s\n", ev.Time, runnerDash(ev.Actor), ev.Action, runnerDash(ev.RunnerID), runnerDash(ev.Status), ev.Message)
		}
		if len(rec.Events) == 0 {
			fmt.Println("  no runner events recorded")
		}
	default:
		if rec.Summary != "" {
			badge := "OK"
			if !rec.OK {
				badge = "ERROR"
			}
			fmt.Printf("%s %s\n", colorBadge(badge, tty), rec.Summary)
		}
		if rec.Action == "plan" {
			fmt.Printf("  mode=%s user=%s uid=%d aqua_ready=%t\n", rec.Mode, rec.User, rec.UID, rec.AquaReady)
			if rec.Watchdog != nil {
				fmt.Printf("  watchdog: installed=%t running=%t keep_awake_active=%t aqua_watchdog=%t\n",
					rec.Watchdog.Installed, rec.Watchdog.Running, rec.Watchdog.KeepAwakeActive, rec.Watchdog.AquaWatchdogEnabled)
				if rec.Watchdog.LastTransitionReason != "" {
					fmt.Printf("  watchdog_last_transition: %s\n", rec.Watchdog.LastTransitionReason)
				}
			}
			if rec.AquaDetail != "" {
				fmt.Printf("  aqua: %s\n", rec.AquaDetail)
			}
			if rec.Target != nil {
				fmt.Printf("  target: %s (%s)\n", rec.Target.URL, rec.Target.Kind)
			}
			if rec.Auth != nil {
				fmt.Printf("  auth: ready=%t source=%s detail=%s\n", rec.Auth.Ready, runnerDash(rec.Auth.Source), rec.Auth.Detail)
			}
			if len(rec.Runners) > 0 {
				fmt.Println("  existing runners:")
				for _, v := range rec.Runners {
					printRunnerViewLine("    ", v, tty, false)
				}
			}
			printDiscoveredRunners(rec, tty)
		} else if rec.Runner != nil {
			printRunnerViewLine("  ", *rec.Runner, tty, true)
			printDiscoveredRunners(rec, tty)
		} else {
			printDiscoveredRunners(rec, tty)
		}
		printRunnerChanges("changes", rec.Changes)
		printRunnerChanges("planned changes", rec.PlannedChanges)
		if rec.ReleasedBytes > 0 {
			fmt.Printf("  released_bytes=%d\n", rec.ReleasedBytes)
		}
		printRunnerActions(rec.NextActions)
		if rec.RollbackCommand != "" {
			fmt.Printf("  rollback: %s\n", rec.RollbackCommand)
		}
	}
	return rc
}

func parseRunnerUpArgs(argv []string, cfgPath string) (UpOptions, *runnerCLIFlags, error) {
	fs := flag.NewFlagSet("aquarun runner up", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagURL            = fs.String("url", "", "GitHub repository/org/enterprise URL (default: current git remote)")
		flagRemoteName     = fs.String("remote-name", "origin", "Git remote name used when --url is omitted")
		flagID             = fs.String("id", "", "Runner id (default derived from URL)")
		flagName           = fs.String("name", "", "Runner name shown in GitHub (default: id)")
		flagRunnerGroup    = fs.String("runner-group", "", "Runner group name")
		flagWork           = fs.String("work", "", "Runner work folder (default: _work)")
		flagDir            = fs.String("dir", "", "Runner install directory")
		flagSessionType    = fs.String("session-type", "", "LaunchAgent session type: Aqua or Background")
		flagQoS            = fs.String("qos", "", "LaunchAgent QoS priority: default, utility, or background")
		flagEphemeral      = fs.Bool("ephemeral", false, "Register an ephemeral runner")
		flagReplace        = fs.Bool("replace", false, "Replace an existing runner with the same name on GitHub")
		flagDisableUpdate  = fs.Bool("disable-update", false, "Disable actions/runner self-update (passes --disableupdate)")
		flagVersion        = fs.String("version", "", "actions/runner release version (default: latest)")
		flagToken          = fs.String("token", "", "Runner registration token (prefer --token-stdin or AQUARUN_RUNNER_TOKEN)")
		flagTokenStdin     = fs.Bool("token-stdin", false, "Read runner registration token from stdin")
		flagNoAdopt        = fs.Bool("no-adopt", false, "Do not adopt a discovered legacy runner; register a new one")
		flagNoConnect      = fs.Bool("no-connect", false, "Do not automatically connect an offscreen Aqua session")
		flagNoIsolateDirs  = fs.Bool("no-isolate-dirs", false, "Disable per-runner isolated TMPDIR/RUNNER_TEMP/XDG_CACHE_HOME directories")
		flagNoJobHooks     = fs.Bool("no-job-hooks", false, "Disable automatic Pre/Post-Job hygiene hooks in .env")
		flagMinFreeDiskGB  = fs.Int("min-free-disk-gb", 0, "Free disk GiB warning threshold for Pre-Job hook (default: 30)")
		flagKeepAwake      = fs.Bool("keep-awake", false, "Enable idle sleep prevention (caffeinate -i) via primary-user watchdog")
		flagNoKeepAwake    = fs.Bool("no-keep-awake", false, "Disable idle sleep prevention in watchdog")
		flagAquaWatchdog   = fs.Bool("aqua-watchdog", false, "Enable Aqua screen-lock auto-drain/resume watchdog")
		flagNoAquaWatchdog = fs.Bool("no-aqua-watchdog", false, "Disable Aqua screen-lock auto-drain/resume watchdog")
		flagNotifyCmd      = fs.String("notify-cmd", "", "Optional shell command invoked once when watchdog pauses an Aqua runner")
		flagWaitOnline     = fs.Int("wait-online", 15, "Seconds to wait for GitHub to report the runner online (0 to skip)")
		flagDryRun         = fs.Bool("dry-run", false, "Preview planned actions without changing host state")
		labels             stringList
		extraPaths         stringList
		unsetExtraPaths    stringList
		envFlags           stringList
		unsetEnvFlags      stringList
	)
	fs.Var(&labels, "labels", "Additional runner labels (comma-separated, repeatable)")
	fs.Var(&extraPaths, "extra-path", "Additional PATH entry for the LaunchAgent (repeatable)")
	fs.Var(&unsetExtraPaths, "unset-extra-path", "Remove PATH entry from an existing runner (repeatable)")
	fs.Var(&envFlags, "env", "Environment variable KEY=VALUE for the runner (repeatable)")
	fs.Var(&unsetEnvFlags, "unset-env", "Remove environment variable KEY from an existing runner (repeatable)")
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		return UpOptions{}, nil, err
	}
	if len(positional) > 1 {
		return UpOptions{}, nil, fmt.Errorf("unexpected extra arguments: %s", strings.Join(positional[1:], " "))
	}
	rawURL := strings.TrimSpace(*flagURL)
	if len(positional) == 1 {
		arg := strings.TrimSpace(positional[0])
		if arg == "" {
			return UpOptions{}, nil, errors.New("runner target must not be empty")
		}
		if rawURL != "" && rawURL != arg {
			nu, err1 := NormalizeRunnerTargetInput(rawURL)
			na, err2 := NormalizeRunnerTargetInput(arg)
			if err1 != nil || err2 != nil || !strings.EqualFold(nu, na) {
				return UpOptions{}, nil, fmt.Errorf("runner target specified twice: %q and %q", redactURLCredentials(rawURL), redactURLCredentials(arg))
			}
		} else if rawURL == "" {
			rawURL = arg
		}
	}
	if *flagWaitOnline < 0 {
		return UpOptions{}, nil, fmt.Errorf("invalid --wait-online %d (expected >= 0)", *flagWaitOnline)
	}
	if *flagMinFreeDiskGB < 0 {
		return UpOptions{}, nil, fmt.Errorf("invalid --min-free-disk-gb %d (expected >= 0)", *flagMinFreeDiskGB)
	}
	if *flagKeepAwake && *flagNoKeepAwake {
		return UpOptions{}, nil, errors.New("--keep-awake and --no-keep-awake cannot both be set")
	}
	if *flagAquaWatchdog && *flagNoAquaWatchdog {
		return UpOptions{}, nil, errors.New("--aqua-watchdog and --no-aqua-watchdog cannot both be set")
	}
	if strings.TrimSpace(*flagQoS) != "" {
		if _, qosErr := NormalizeRunnerQoS(*flagQoS); qosErr != nil {
			return UpOptions{}, nil, qosErr
		}
	}
	sessionTypeExplicit := false
	noIsolateDirsExplicit := false
	jobHooksExplicit := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "session-type":
			sessionTypeExplicit = true
		case "no-isolate-dirs":
			noIsolateDirsExplicit = true
		case "no-job-hooks":
			jobHooksExplicit = true
		}
	})
	env, err := parseRunnerEnvFlags(envFlags)
	if err != nil {
		return UpOptions{}, nil, err
	}
	if err := validateRunnerEnvMutation(env, unsetEnvFlags); err != nil {
		return UpOptions{}, nil, err
	}
	if err := validateRunnerExtraPathMutation(extraPaths, unsetExtraPaths); err != nil {
		return UpOptions{}, nil, err
	}
	return UpOptions{
		URL:                   rawURL,
		RemoteName:            *flagRemoteName,
		ID:                    *flagID,
		Name:                  *flagName,
		Labels:                labels,
		RunnerGroup:           *flagRunnerGroup,
		WorkFolder:            *flagWork,
		Dir:                   *flagDir,
		SessionType:           *flagSessionType,
		QoS:                   *flagQoS,
		Ephemeral:             *flagEphemeral,
		Replace:               *flagReplace,
		DisableUpdate:         *flagDisableUpdate,
		ExtraPaths:            extraPaths,
		UnsetExtraPaths:       unsetExtraPaths,
		UnsetEnv:              unsetEnvFlags,
		Env:                   env,
		TokenOptions:          runnerTokenOptions(*flagToken, *flagTokenStdin),
		Version:               *flagVersion,
		NoAdopt:               *flagNoAdopt,
		NoConnect:             *flagNoConnect,
		NoIsolateDirs:         *flagNoIsolateDirs,
		NoJobHooks:            *flagNoJobHooks,
		SessionTypeExplicit:   sessionTypeExplicit,
		NoIsolateDirsExplicit: noIsolateDirsExplicit,
		JobHooksExplicit:      jobHooksExplicit,
		MinFreeDiskGB:         *flagMinFreeDiskGB,
		KeepAwake:             resolveTriBoolFlag(*flagKeepAwake, *flagNoKeepAwake),
		AquaWatchdog:          resolveTriBoolFlag(*flagAquaWatchdog, *flagNoAquaWatchdog),
		NotifyCmd:             strings.TrimSpace(*flagNotifyCmd),
		WaitOnlineSec:         *flagWaitOnline,
		DryRun:                *flagDryRun,
	}, common, nil
}

func runRunnerUp(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	opts, common, err := parseRunnerUpArgs(argv, cfgPath)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.Up(opts)
	return printRunnerReceipt(rec, *common.json, err, false)
}

func runRunnerPlan(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner plan", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagURL            = fs.String("url", "", "GitHub repository/org/enterprise URL to plan for")
		flagID             = fs.String("id", "", "Runner id (default derived from URL)")
		flagName           = fs.String("name", "", "Runner name shown in GitHub (default: id)")
		flagRunnerGroup    = fs.String("runner-group", "", "Runner group name")
		flagWork           = fs.String("work", "", "Runner work folder (default: _work)")
		flagDir            = fs.String("dir", "", "Runner install directory")
		flagSessionType    = fs.String("session-type", "", "LaunchAgent session type: Aqua or Background")
		flagQoS            = fs.String("qos", "", "LaunchAgent QoS priority: default, utility, or background")
		flagEphemeral      = fs.Bool("ephemeral", false, "Register an ephemeral runner")
		flagNoJobHooks     = fs.Bool("no-job-hooks", false, "Disable automatic Pre/Post-Job hygiene hooks in .env")
		flagMinFreeDiskGB  = fs.Int("min-free-disk-gb", 0, "Free disk GiB warning threshold for Pre-Job hook (default: 30)")
		flagKeepAwake      = fs.Bool("keep-awake", false, "Plan idle sleep prevention (caffeinate -i) via primary-user watchdog")
		flagNoKeepAwake    = fs.Bool("no-keep-awake", false, "Plan disabling idle sleep prevention in watchdog")
		flagAquaWatchdog   = fs.Bool("aqua-watchdog", false, "Plan Aqua screen-lock auto-drain/resume watchdog")
		flagNoAquaWatchdog = fs.Bool("no-aqua-watchdog", false, "Plan disabling Aqua screen-lock watchdog")
		flagNotifyCmd      = fs.String("notify-cmd", "", "Optional shell command invoked once when watchdog pauses an Aqua runner")
		labels             stringList
	)
	fs.Var(&labels, "labels", "Additional runner labels (comma-separated, repeatable)")
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: unexpected positional arguments for plan")
		return 2
	}
	if *flagKeepAwake && *flagNoKeepAwake {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: --keep-awake and --no-keep-awake cannot both be set")
		return 2
	}
	if *flagAquaWatchdog && *flagNoAquaWatchdog {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: --aqua-watchdog and --no-aqua-watchdog cannot both be set")
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.Plan(PlanOptions{
		URL:           *flagURL,
		ID:            *flagID,
		Name:          *flagName,
		Labels:        labels,
		RunnerGroup:   *flagRunnerGroup,
		WorkFolder:    *flagWork,
		Dir:           *flagDir,
		SessionType:   *flagSessionType,
		QoS:           *flagQoS,
		Ephemeral:     *flagEphemeral,
		NoJobHooks:    *flagNoJobHooks,
		MinFreeDiskGB: *flagMinFreeDiskGB,
		KeepAwake:     resolveTriBoolFlag(*flagKeepAwake, *flagNoKeepAwake),
		AquaWatchdog:  resolveTriBoolFlag(*flagAquaWatchdog, *flagNoAquaWatchdog),
		NotifyCmd:     strings.TrimSpace(*flagNotifyCmd),
	})
	return printRunnerReceipt(rec, *common.json, err, false)
}

func parseRunnerAddArgs(argv []string, cfgPath string) (AddOptions, *runnerCLIFlags, error) {
	fs := flag.NewFlagSet("aquarun runner add", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagURL            = fs.String("url", "", "GitHub repository/org/enterprise URL")
		flagID             = fs.String("id", "", "Runner id (default derived from URL)")
		flagName           = fs.String("name", "", "Runner name shown in GitHub (default: id)")
		flagRunnerGroup    = fs.String("runner-group", "", "Runner group name")
		flagWork           = fs.String("work", "", "Runner work folder (default: _work)")
		flagDir            = fs.String("dir", "", "Runner install directory")
		flagSessionType    = fs.String("session-type", "", "LaunchAgent session type: Aqua or Background")
		flagQoS            = fs.String("qos", "", "LaunchAgent QoS priority: default, utility, or background")
		flagEphemeral      = fs.Bool("ephemeral", false, "Register an ephemeral runner")
		flagReplace        = fs.Bool("replace", false, "Replace an existing runner with the same name on GitHub")
		flagDisableUpdate  = fs.Bool("disable-update", false, "Disable actions/runner self-update (passes --disableupdate)")
		flagVersion        = fs.String("version", "", "actions/runner release version (default: latest)")
		flagNoIsolateDirs  = fs.Bool("no-isolate-dirs", false, "Disable per-runner isolated TMPDIR/RUNNER_TEMP/XDG_CACHE_HOME directories")
		flagNoJobHooks     = fs.Bool("no-job-hooks", false, "Disable automatic Pre/Post-Job hygiene hooks in .env")
		flagMinFreeDiskGB  = fs.Int("min-free-disk-gb", 0, "Free disk GiB warning threshold for Pre-Job hook (default: 30)")
		flagKeepAwake      = fs.Bool("keep-awake", false, "Enable idle sleep prevention (caffeinate -i) via primary-user watchdog")
		flagNoKeepAwake    = fs.Bool("no-keep-awake", false, "Disable idle sleep prevention in watchdog")
		flagAquaWatchdog   = fs.Bool("aqua-watchdog", false, "Enable Aqua screen-lock auto-drain/resume watchdog")
		flagNoAquaWatchdog = fs.Bool("no-aqua-watchdog", false, "Disable Aqua screen-lock auto-drain/resume watchdog")
		flagNotifyCmd      = fs.String("notify-cmd", "", "Optional shell command invoked once when watchdog pauses an Aqua runner")
		flagDryRun         = fs.Bool("dry-run", false, "Preview planned actions without changing host state")
		flagToken          = fs.String("token", "", "Runner registration token (prefer --token-stdin or AQUARUN_RUNNER_TOKEN)")
		flagTokenStdin     = fs.Bool("token-stdin", false, "Read runner registration token from stdin")
		labels             stringList
		extraPaths         stringList
		unsetExtraPaths    stringList
		envFlags           stringList
		unsetEnvFlags      stringList
	)
	fs.Var(&labels, "labels", "Additional runner labels (comma-separated, repeatable)")
	fs.Var(&extraPaths, "extra-path", "Additional PATH entry for the LaunchAgent (repeatable)")
	fs.Var(&unsetExtraPaths, "unset-extra-path", "Remove PATH entry from an existing runner (repeatable)")
	fs.Var(&envFlags, "env", "Environment variable KEY=VALUE for the runner (repeatable)")
	fs.Var(&unsetEnvFlags, "unset-env", "Suppress ambient environment variable KEY (repeatable)")
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		return AddOptions{}, nil, err
	}
	if len(positional) > 0 {
		return AddOptions{}, nil, errors.New("unexpected positional arguments for add")
	}
	if *flagKeepAwake && *flagNoKeepAwake {
		return AddOptions{}, nil, errors.New("--keep-awake and --no-keep-awake cannot both be set")
	}
	if *flagAquaWatchdog && *flagNoAquaWatchdog {
		return AddOptions{}, nil, errors.New("--aqua-watchdog and --no-aqua-watchdog cannot both be set")
	}
	env, envErr := parseRunnerEnvFlags(envFlags)
	if envErr != nil {
		return AddOptions{}, nil, envErr
	}
	if err := validateRunnerEnvMutation(env, unsetEnvFlags); err != nil {
		return AddOptions{}, nil, err
	}
	if err := validateRunnerExtraPathMutation(extraPaths, unsetExtraPaths); err != nil {
		return AddOptions{}, nil, err
	}
	return AddOptions{
		ID:            *flagID,
		URL:           *flagURL,
		Name:          *flagName,
		Labels:        labels,
		RunnerGroup:   *flagRunnerGroup,
		WorkFolder:    *flagWork,
		Dir:           *flagDir,
		SessionType:   *flagSessionType,
		QoS:           *flagQoS,
		Ephemeral:     *flagEphemeral,
		NoIsolateDirs: *flagNoIsolateDirs,
		NoJobHooks:    *flagNoJobHooks,
		MinFreeDiskGB: *flagMinFreeDiskGB,
		KeepAwake:     resolveTriBoolFlag(*flagKeepAwake, *flagNoKeepAwake),
		AquaWatchdog:  resolveTriBoolFlag(*flagAquaWatchdog, *flagNoAquaWatchdog),
		NotifyCmd:     strings.TrimSpace(*flagNotifyCmd),
		Replace:       *flagReplace,
		DisableUpdate: *flagDisableUpdate,
		ExtraPaths:    extraPaths,
		Env:           env,
		UnsetEnv:      unsetEnvFlags,
		TokenOptions:  runnerTokenOptions(*flagToken, *flagTokenStdin),
		DryRun:        *flagDryRun,
		Version:       *flagVersion,
	}, common, nil
}

func runRunnerAdd(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	opts, common, err := parseRunnerAddArgs(argv, cfgPath)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.Add(opts)
	return printRunnerReceipt(rec, *common.json, err, false)
}

func parseRunnerAdoptArgs(argv []string, cfgPath string) (AdoptOptions, bool, *runnerCLIFlags, error) {
	fs := flag.NewFlagSet("aquarun runner adopt", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagScan          = fs.Bool("scan", false, "Scan for unmanaged legacy actions.runner LaunchAgents and print adoption commands")
		flagAll           = fs.Bool("all-discovered", false, "Adopt every discovered unmanaged legacy runner")
		flagID            = fs.String("id", "", "Runner id for the adopted runner")
		flagSession       = fs.String("session-type", "", "LaunchAgent session type: Aqua or Background")
		flagQoS           = fs.String("qos", "", "LaunchAgent QoS priority: default, utility, or background")
		flagWait          = fs.Int("wait", 0, "Seconds to wait for an active Runner.Worker to drain before adopting")
		flagForce         = fs.Bool("force", false, "Adopt even if a job is running")
		flagNoStart       = fs.Bool("no-start", false, "Write configuration but do not bootstrap the LaunchAgent")
		flagNoIsolateDirs = fs.Bool("no-isolate-dirs", false, "Disable per-runner isolated TMPDIR/RUNNER_TEMP/XDG_CACHE_HOME directories")
		flagNoJobHooks    = fs.Bool("no-job-hooks", false, "Disable automatic Pre/Post-Job hygiene hooks in .env")
		flagMinFreeDiskGB = fs.Int("min-free-disk-gb", 0, "Free disk GiB warning threshold for Pre-Job hook (default: 30)")
		flagDryRun        = fs.Bool("dry-run", false, "Preview planned actions without changing host state")
		extraPaths        stringList
		unsetExtraPaths   stringList
		envFlags          stringList
		unsetEnvFlags     stringList
	)
	fs.Var(&extraPaths, "extra-path", "Additional PATH entry for the LaunchAgent (repeatable)")
	fs.Var(&unsetExtraPaths, "unset-extra-path", "Remove PATH entry from the adopted runner (repeatable)")
	fs.Var(&envFlags, "env", "Environment variable KEY=VALUE to merge into .env (repeatable)")
	fs.Var(&unsetEnvFlags, "unset-env", "Remove environment variable KEY from the adopted runner (repeatable)")
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		return AdoptOptions{}, false, nil, err
	}
	if len(positional) > 1 {
		return AdoptOptions{}, false, nil, fmt.Errorf("unexpected extra arguments: %s", strings.Join(positional[1:], " "))
	}
	if *flagScan && (*flagAll || len(positional) > 0) {
		return AdoptOptions{}, false, nil, errors.New("--scan cannot be combined with a directory or --all-discovered")
	}
	if *flagAll && len(positional) > 0 {
		return AdoptOptions{}, false, nil, errors.New("--all-discovered does not take a runner directory")
	}
	if !*flagScan && !*flagAll && len(positional) == 0 {
		return AdoptOptions{}, false, nil, errors.New("provide --scan, --all-discovered, or a runner directory")
	}
	env, envErr := parseRunnerEnvFlags(envFlags)
	if envErr != nil {
		return AdoptOptions{}, false, nil, envErr
	}
	if err := validateRunnerEnvMutation(env, unsetEnvFlags); err != nil {
		return AdoptOptions{}, false, nil, err
	}
	if err := validateRunnerExtraPathMutation(extraPaths, unsetExtraPaths); err != nil {
		return AdoptOptions{}, false, nil, err
	}
	dir := ""
	if len(positional) == 1 {
		dir = positional[0]
	}
	return AdoptOptions{
		Dir:             dir,
		AllDiscovered:   *flagAll,
		ID:              *flagID,
		SessionType:     *flagSession,
		QoS:             *flagQoS,
		ExtraPaths:      extraPaths,
		UnsetExtraPaths: unsetExtraPaths,
		Env:             env,
		UnsetEnv:        unsetEnvFlags,
		WaitSec:         *flagWait,
		Force:           *flagForce,
		NoStart:         *flagNoStart,
		NoIsolateDirs:   *flagNoIsolateDirs,
		NoJobHooks:      *flagNoJobHooks,
		MinFreeDiskGB:   *flagMinFreeDiskGB,
		DryRun:          *flagDryRun,
	}, *flagScan, common, nil
}

func runRunnerAdopt(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	opts, scan, common, err := parseRunnerAdoptArgs(argv, cfgPath)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 2
	}
	mgr, _ := common.manager()
	if scan {
		rec, err := mgr.ScanLegacyRunners()
		return printRunnerReceipt(rec, *common.json, err, false)
	}
	rec, err := mgr.Adopt(opts)
	return printRunnerReceipt(rec, *common.json, err, false)
}

func runRunnerDetach(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner detach", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagID      = fs.String("id", "", "Runner id")
		flagRestore = fs.Bool("restore-legacy", false, "Restore the backed-up legacy LaunchAgent plist after detaching")
		flagWait    = fs.Int("wait", 0, "Seconds to wait for an active Runner.Worker to drain before detaching")
		flagForce   = fs.Bool("force", false, "Detach even if a job is running")
		flagDryRun  = fs.Bool("dry-run", false, "Preview planned actions without changing host state")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	id, idErr := runnerPositionalID(positional, *flagID)
	if idErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", idErr)
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.Detach(id, DetachOptions{
		RestoreLegacy: *flagRestore,
		WaitSec:       *flagWait,
		Force:         *flagForce,
		DryRun:        *flagDryRun,
	})
	return printRunnerReceipt(rec, *common.json, err, false)
}

func runRunnerList(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner list", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagDiscover = fs.Bool("discover", false, "Discover unmanaged legacy actions.runner LaunchAgents")
		flagRemote   = fs.Bool("remote", false, "Reconcile remote GitHub runner status (read-only)")
		flagWatch    = fs.Bool("watch", false, "Refresh the runner list periodically until interrupted")
		flagInterval = fs.Int("interval", 3, "Watch refresh interval in seconds")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: unexpected positional arguments for list")
		return 2
	}
	if *flagWatch && *flagInterval < 1 {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --interval %d (expected >= 1 second)\n", *flagInterval)
		return 2
	}
	mgr, _ := common.manager()
	opts := ListOptions{Discover: *flagDiscover, Remote: *flagRemote}
	render := func() int {
		rec, err := mgr.List(opts)
		if *flagWatch && !*common.json {
			fmt.Print("\x1b[2J\x1b[H")
		}
		return printRunnerReceipt(rec, *common.json, err, false)
	}
	if !*flagWatch {
		return render()
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	for {
		_ = render()
		select {
		case <-sigCh:
			return 0
		case <-time.After(time.Duration(*flagInterval) * time.Second):
		}
	}
}

func runRunnerStatus(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner status", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	flagID := fs.String("id", "", "Runner id")
	flagRemote := fs.Bool("remote", false, "Reconcile remote GitHub runner status (read-only)")
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	id, idErr := runnerPositionalID(positional, *flagID)
	if idErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", idErr)
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.Status(id, StatusOptions{Remote: *flagRemote})
	return printRunnerReceipt(rec, *common.json, err, false)
}

func runRunnerStart(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner start", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagID     = fs.String("id", "", "Runner id")
		flagAll    = fs.Bool("all", false, "Start all managed runners")
		flagDryRun = fs.Bool("dry-run", false, "Preview planned actions")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	id, idErr := resolveRunnerIDWithAll(positional, *flagID, *flagAll)
	if idErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", idErr)
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.Start(id, *flagAll, *flagDryRun)
	return printRunnerReceipt(rec, *common.json, err, false)
}

func runRunnerStop(argv []string) int {
	return runRunnerStopOrRestart(argv, false)
}

func runRunnerRestart(argv []string) int {
	return runRunnerStopOrRestart(argv, true)
}

func runRunnerStopOrRestart(argv []string, restart bool) int {
	name := "stop"
	if restart {
		name = "restart"
	}
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner "+name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagID     = fs.String("id", "", "Runner id")
		flagAll    = fs.Bool("all", false, "Apply to all managed runners")
		flagWait   = fs.Int("wait", 0, "Seconds to wait for an active Runner.Worker to finish before stopping")
		flagForce  = fs.Bool("force", false, "Stop even if a job is running")
		flagDryRun = fs.Bool("dry-run", false, "Preview planned actions")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	id, idErr := resolveRunnerIDWithAll(positional, *flagID, *flagAll)
	if idErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", idErr)
		return 2
	}
	mgr, _ := common.manager()
	var rec RunnerReceipt
	if restart {
		rec, err = mgr.Restart(id, *flagAll, *flagWait, *flagForce, *flagDryRun)
	} else {
		rec, err = mgr.Stop(id, *flagAll, *flagWait, *flagForce, *flagDryRun)
	}
	return printRunnerReceipt(rec, *common.json, err, false)
}

func runRunnerLogs(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner logs", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagID     = fs.String("id", "", "Runner id")
		flagLines  = fs.Int("lines", 200, "Number of trailing lines to show")
		flagFollow = fs.Bool("follow", false, "Follow the log file")
		flagDiag   = fs.Bool("diag", false, "Read the launchd stdout/stderr log instead of Runner_*.log")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	id, idErr := runnerPositionalID(positional, *flagID)
	if idErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", idErr)
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.Logs(id, *flagLines, *flagFollow, *flagDiag)
	return printRunnerReceipt(rec, *common.json, err, *flagFollow)
}

func runRunnerRemove(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner remove", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagID         = fs.String("id", "", "Runner id")
		flagForce      = fs.Bool("force", false, "Force removal (skip deregistration if no token; stop even if busy)")
		flagKeepDir    = fs.Bool("keep-dir", false, "Keep the runner install directory")
		flagWait       = fs.Int("wait", 0, "Seconds to wait for an active Runner.Worker to finish")
		flagDryRun     = fs.Bool("dry-run", false, "Preview planned actions")
		flagToken      = fs.String("token", "", "Runner remove token (prefer --token-stdin or AQUARUN_RUNNER_TOKEN)")
		flagTokenStdin = fs.Bool("token-stdin", false, "Read runner remove token from stdin")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	id, idErr := runnerPositionalID(positional, *flagID)
	if idErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", idErr)
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.Remove(id, RemoveOptions{
		Force:        *flagForce,
		KeepDir:      *flagKeepDir,
		WaitSec:      *flagWait,
		DryRun:       *flagDryRun,
		TokenOptions: runnerTokenOptions(*flagToken, *flagTokenStdin),
	})
	return printRunnerReceipt(rec, *common.json, err, false)
}

func runRunnerHistory(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner history", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	flagLimit := fs.Int("limit", 20, "Maximum number of recent events to show")
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: unexpected positional arguments for history")
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.History(*flagLimit)
	return printRunnerReceipt(rec, *common.json, err, false)
}

func runRunnerUpdate(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner update", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagID      = fs.String("id", "", "Runner id")
		flagAll     = fs.Bool("all", false, "Update all managed runners")
		flagCheck   = fs.Bool("check", false, "Only check whether a newer actions/runner version is available (read-only)")
		flagVersion = fs.String("version", "", "Target actions/runner version tag (default: latest)")
		flagWait    = fs.Int("wait", 0, "Seconds to wait for an active Runner.Worker to finish")
		flagForce   = fs.Bool("force", false, "Update even if a job is running")
		flagDryRun  = fs.Bool("dry-run", false, "Preview planned actions without changing host state")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	id, idErr := resolveRunnerIDWithAll(positional, *flagID, *flagAll)
	if idErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", idErr)
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.Update(UpdateOptions{
		ID:      id,
		All:     *flagAll,
		Check:   *flagCheck,
		Version: *flagVersion,
		WaitSec: *flagWait,
		Force:   *flagForce,
		DryRun:  *flagDryRun,
	})
	return printRunnerReceipt(rec, *common.json, err, false)
}

func runRunnerClean(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner clean", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagID     = fs.String("id", "", "Runner id")
		flagAll    = fs.Bool("all", false, "Clean all managed runners")
		flagWork   = fs.Bool("work", false, "Also clean the runner _work directory (requires idle runner)")
		flagCache  = fs.Bool("cache", false, "Clean cached actions/runner archives under ~/.cache/aquarun/actions-runner")
		flagDryRun = fs.Bool("dry-run", false, "Report reclaimable bytes without deleting anything")
		flagWait   = fs.Int("wait", 0, "Seconds to wait for an active Runner.Worker to finish before cleaning _work")
		flagForce  = fs.Bool("force", false, "Clean even if a job is running")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 1 {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: unexpected extra arguments: %s\n", strings.Join(positional[1:], " "))
		return 2
	}
	id := strings.TrimSpace(*flagID)
	if len(positional) == 1 {
		arg := strings.TrimSpace(positional[0])
		if id != "" && id != arg {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: runner id specified twice: %q and %q\n", id, arg)
			return 2
		}
		id = arg
	}
	if *flagAll && id != "" {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: --all cannot be combined with a runner id")
		return 2
	}
	if !*flagAll && id == "" && !*flagCache {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: runner id is required (or use --all or --cache)")
		return 2
	}
	mgr, _ := common.manager()
	rec, err := mgr.Clean(CleanOptions{
		ID:      id,
		All:     *flagAll,
		Work:    *flagWork,
		Cache:   *flagCache,
		DryRun:  *flagDryRun,
		WaitSec: *flagWait,
		Force:   *flagForce,
	})
	return printRunnerReceipt(rec, *common.json, err, false)
}

func runRunnerDoctor(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner doctor", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	flagFix := fs.Bool("fix", false, "Automatically apply safe non-sudo fixes before re-checking")
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: unexpected positional arguments for doctor")
		return 2
	}
	mgr, _ := common.manager()
	var report RunnerDoctorReport
	if *flagFix {
		report, err = mgr.DoctorFix()
	} else {
		report, err = mgr.Doctor()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 1
	}
	if *common.json {
		raw, marshalErr := json.MarshalIndent(report, "", "  ")
		if marshalErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: marshal doctor report: %v\n", marshalErr)
			return 1
		}
		fmt.Println(string(raw))
		return report.ExitCode()
	}
	if len(report.Fixed) > 0 {
		fmt.Println("Applied fixes:")
		for _, item := range report.Fixed {
			fmt.Printf("  + %s\n", item)
		}
		fmt.Println()
	}
	_, out := formatDoctorWithTTY(report.Checks, isTTY(os.Stdout))
	fmt.Println(out)
	return report.ExitCode()
}

func runRunnerUI(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner ui", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagPort     = fs.Int("port", 0, "Loopback port to listen on (0 picks a free port)")
		flagNoOpen   = fs.Bool("no-open", false, "Print the URL without opening the browser")
		flagReadOnly = fs.Bool("read-only", false, "Serve the panel in read-only mode (disable write actions)")
		flagRefresh  = fs.Int("refresh", runnerUIDefaultRefresh, "Auto-refresh interval in seconds")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: unexpected positional arguments for ui")
		return 2
	}
	if *flagPort < 0 || *flagPort > 65535 {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --port %d (expected 0-65535)\n", *flagPort)
		return 2
	}
	if *flagRefresh < 1 || *flagRefresh > 3600 {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --refresh %d (expected 1-3600 seconds)\n", *flagRefresh)
		return 2
	}
	mgr, _ := common.manager()
	srv, err := StartRunnerUIServer(RunnerUIOptions{
		Manager:        mgr,
		Port:           *flagPort,
		ReadOnly:       *flagReadOnly,
		RefreshSeconds: *flagRefresh,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: start runner ui: %v\n", err)
		return 1
	}
	suffix := ""
	if *flagReadOnly {
		suffix = " (read-only)"
	}
	fmt.Printf("aquarun runner ui: %s%s\n", srv.TokenURL, suffix)
	if !*flagNoOpen {
		if openErr := exec.Command("open", srv.TokenURL).Start(); openErr != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] WARN: open browser: %v\n", openErr)
		}
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	<-sigCh
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Close(ctx)
	return 0
}
