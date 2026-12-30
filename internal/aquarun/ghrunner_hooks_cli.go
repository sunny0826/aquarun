package aquarun

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
)

func printRunnerHookUsage() {
	fmt.Fprintln(os.Stderr, "Usage:")
	fmt.Fprintln(os.Stderr, "  aquarun runner hook start --id <id> [--runner-dir <dir>] [--session-type Aqua|Background] [--min-free-disk-gb 30] [--json]")
	fmt.Fprintln(os.Stderr, "  aquarun runner hook complete --id <id> [--runner-dir <dir>] [--json]")
}

func runRunnerHook(argv []string) int {
	if len(argv) == 0 {
		printRunnerHookUsage()
		return 2
	}
	sub := argv[0]
	rest := argv[1:]
	switch sub {
	case "start":
		return runRunnerHookStart(rest)
	case "complete":
		return runRunnerHookComplete(rest)
	case "help", "-h", "--help":
		printRunnerHookUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: unknown runner hook subcommand %q\n", sub)
		printRunnerHookUsage()
		return 2
	}
}

func runRunnerHookStart(argv []string) int {
	fs := flag.NewFlagSet("aquarun runner hook start", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		flagID          = fs.String("id", "", "Runner id")
		flagRunnerDir   = fs.String("runner-dir", "", "Runner install directory")
		flagSessionType = fs.String("session-type", "", "LaunchAgent session type: Aqua or Background")
		flagMinFreeGB   = fs.Int("min-free-disk-gb", DefaultHookMinFreeDiskGB, "Minimum free disk GiB before warning")
		flagJSON        = fs.Bool("json", false, "Output JSON receipt")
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
	rec, rc := RunHookStart(HookStartOptions{
		ID:            id,
		RunnerDir:     strings.TrimSpace(*flagRunnerDir),
		SessionType:   strings.TrimSpace(*flagSessionType),
		MinFreeDiskGB: *flagMinFreeGB,
	})
	var runErr error
	if !rec.OK && rec.Error != "" {
		runErr = errors.New(rec.Error)
	}
	_ = printRunnerReceipt(rec, *flagJSON, runErr, false)
	return rc
}

func runRunnerHookComplete(argv []string) int {
	fs := flag.NewFlagSet("aquarun runner hook complete", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		flagID        = fs.String("id", "", "Runner id")
		flagRunnerDir = fs.String("runner-dir", "", "Runner install directory")
		flagJSON      = fs.Bool("json", false, "Output JSON receipt")
	)
	positional, err := parseRunnerFlags(fs, argv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "[aquarun] WARN: parse hook complete flags: %v\n", err)
		return 0
	}
	id := strings.TrimSpace(*flagID)
	if id == "" && len(positional) > 0 {
		id = strings.TrimSpace(positional[0])
	}
	if id == "" {
		id = strings.TrimSpace(os.Getenv(EnvAquarunRunnerID))
	}
	rec, _ := RunHookComplete(HookCompleteOptions{
		ID:        id,
		RunnerDir: strings.TrimSpace(*flagRunnerDir),
	})
	_ = printRunnerReceipt(rec, *flagJSON, nil, false)
	return 0
}
