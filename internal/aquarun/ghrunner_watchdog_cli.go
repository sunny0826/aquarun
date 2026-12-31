package aquarun

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func jsonMarshalIndentNewline(v any) ([]byte, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func printRunnerWatchdogUsage() {
	fmt.Fprintln(os.Stderr, "Usage:")
	fmt.Fprintln(os.Stderr, "  aquarun runner watchdog start [--interval 30] [--keep-awake|--no-keep-awake] [--aqua-watchdog|--no-aqua-watchdog] [--notify-cmd <cmd>] [--dry-run] [--json]")
	fmt.Fprintln(os.Stderr, "  aquarun runner watchdog stop [--dry-run] [--json]")
	fmt.Fprintln(os.Stderr, "  aquarun runner watchdog restart [--dry-run] [--json]")
	fmt.Fprintln(os.Stderr, "  aquarun runner watchdog status [--json]")
	fmt.Fprintln(os.Stderr, "  aquarun runner watchdog run [--interval 30] [--keep-awake|--no-keep-awake] [--aqua-watchdog|--no-aqua-watchdog] [--notify-cmd <cmd>] [--once]")
}

func runRunnerWatchdog(argv []string) int {
	if len(argv) == 0 {
		printRunnerWatchdogUsage()
		return 2
	}
	sub := argv[0]
	rest := argv[1:]
	switch sub {
	case "start":
		return runRunnerWatchdogStart(rest)
	case "stop":
		return runRunnerWatchdogStop(rest)
	case "restart":
		return runRunnerWatchdogRestart(rest)
	case "status":
		return runRunnerWatchdogStatus(rest)
	case "run":
		return runRunnerWatchdogRun(rest)
	case "help", "-h", "--help":
		printRunnerWatchdogUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: unknown runner watchdog subcommand %q\n", sub)
		printRunnerWatchdogUsage()
		return 2
	}
}

func resolveTriBoolFlag(enable, disable bool) *bool {
	if enable {
		v := true
		return &v
	}
	if disable {
		v := false
		return &v
	}
	return nil
}

func runRunnerWatchdogStart(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner watchdog start", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagInterval       = fs.Int("interval", DefaultWatchdogIntervalSec, "Probe interval in seconds")
		flagKeepAwake      = fs.Bool("keep-awake", false, "Enable idle sleep prevention (caffeinate -i)")
		flagNoKeepAwake    = fs.Bool("no-keep-awake", false, "Disable idle sleep prevention")
		flagAquaWatchdog   = fs.Bool("aqua-watchdog", false, "Enable Aqua screen-lock auto-drain/resume")
		flagNoAquaWatchdog = fs.Bool("no-aqua-watchdog", false, "Disable Aqua screen-lock auto-drain/resume")
		flagNotifyCmd      = fs.String("notify-cmd", "", "Optional shell command invoked once when an Aqua runner is paused")
		flagDryRun         = fs.Bool("dry-run", false, "Preview planned actions without changing host state")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: unexpected positional arguments for watchdog start")
		return 2
	}
	if *flagInterval < 5 {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --interval %d (expected >= 5 seconds)\n", *flagInterval)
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
	rec, runErr := mgr.WatchdogStart(WatchdogOptions{
		IntervalSec:  *flagInterval,
		KeepAwake:    resolveTriBoolFlag(*flagKeepAwake, *flagNoKeepAwake),
		AquaWatchdog: resolveTriBoolFlag(*flagAquaWatchdog, *flagNoAquaWatchdog),
		NotifyCmd:    strings.TrimSpace(*flagNotifyCmd),
		DryRun:       *flagDryRun,
	})
	return printRunnerReceipt(rec, *common.json, runErr, false)
}

func runRunnerWatchdogStop(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner watchdog stop", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	flagDryRun := fs.Bool("dry-run", false, "Preview planned actions without changing host state")
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: unexpected positional arguments for watchdog stop")
		return 2
	}
	mgr, _ := common.manager()
	rec, runErr := mgr.WatchdogStop(*flagDryRun)
	return printRunnerReceipt(rec, *common.json, runErr, false)
}

func runRunnerWatchdogRestart(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner watchdog restart", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	flagDryRun := fs.Bool("dry-run", false, "Preview planned actions without changing host state")
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: unexpected positional arguments for watchdog restart")
		return 2
	}
	mgr, _ := common.manager()
	rec, runErr := mgr.WatchdogRestart(*flagDryRun)
	return printRunnerReceipt(rec, *common.json, runErr, false)
}

func runRunnerWatchdogStatus(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner watchdog status", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: unexpected positional arguments for watchdog status")
		return 2
	}
	mgr, _ := common.manager()
	rec, runErr := mgr.WatchdogStatusReceipt()
	return printRunnerReceipt(rec, *common.json, runErr, false)
}

func runRunnerWatchdogRun(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun runner watchdog run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	common := addRunnerCommonFlags(fs, cfgPath)
	var (
		flagInterval       = fs.Int("interval", DefaultWatchdogIntervalSec, "Probe interval in seconds")
		flagKeepAwake      = fs.Bool("keep-awake", false, "Enable idle sleep prevention (caffeinate -i)")
		flagNoKeepAwake    = fs.Bool("no-keep-awake", false, "Disable idle sleep prevention")
		flagAquaWatchdog   = fs.Bool("aqua-watchdog", false, "Enable Aqua screen-lock auto-drain/resume")
		flagNoAquaWatchdog = fs.Bool("no-aqua-watchdog", false, "Disable Aqua screen-lock auto-drain/resume")
		flagNotifyCmd      = fs.String("notify-cmd", "", "Optional shell command invoked once when an Aqua runner is paused")
		flagOnce           = fs.Bool("once", false, "Run a single reconciliation tick and exit")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		rc, ok := runnerParseError(fs, argv, err)
		if !ok {
			return rc
		}
	}
	if len(positional) > 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: unexpected positional arguments for watchdog run")
		return 2
	}
	if *flagInterval < 5 {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --interval %d (expected >= 5 seconds)\n", *flagInterval)
		return 2
	}
	mgr, _ := common.manager()
	keepAwake, aquaWatchdog := mgr.resolveWatchdogBooleans(WatchdogOptions{
		KeepAwake:    resolveTriBoolFlag(*flagKeepAwake, *flagNoKeepAwake),
		AquaWatchdog: resolveTriBoolFlag(*flagAquaWatchdog, *flagNoAquaWatchdog),
	})
	engine := &WatchdogEngine{
		Manager:          mgr,
		Interval:         time.Duration(*flagInterval) * time.Second,
		KeepAwakeEnabled: keepAwake,
		AquaWatchdog:     aquaWatchdog,
		NotifyCmd:        strings.TrimSpace(*flagNotifyCmd),
	}
	if !*flagOnce && aquaWatchdog {
		engine.RFBKeepalive = NewRFBKeepaliveManager(engine.logf)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if runErr := engine.Run(ctx, *flagOnce); runErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: watchdog: %v\n", runErr)
		return 1
	}
	return 0
}
