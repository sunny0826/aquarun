package aquarun

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

const (
	defaultVNCTunnelPort = 5901
	osascriptTimeout     = 4 * time.Second
)

func SaveConfig(path string, cfg Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	cfg.PreservePaths = cleanRelPaths(cfg.PreservePaths)
	cfg.Excludes = cleanRelPaths(cfg.Excludes)
	cfg.ExtraPaths = cleanExtraPaths(cfg.ExtraPaths)
	cfg.OffscreenUsers = cleanOffscreenUsers(cfg.OffscreenUsers)
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func promptYesNo(in io.Reader, out io.Writer, question string, defaultYes bool) bool {
	hint := "[y/N]"
	if defaultYes {
		hint = "[Y/n]"
	}
	fmt.Fprintf(out, "%s %s: ", question, hint)
	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		return defaultYes
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "" {
		return defaultYes
	}
	return ans == "y" || ans == "yes"
}

func openSystemSettingsPane(paneURL string) {
	if runtime.GOOS == "darwin" {
		_ = exec.Command("open", paneURL).Run()
	}
}

type parsedInitArgs struct {
	configPath     string
	user           string
	sshKey         string
	sshPubKey      string
	sharedRoot     string
	skipXCUITest   bool
	skipPower      bool
	skipAgent      bool
	noConnect      bool
	nonInteractive bool
	asJSON         bool
	privileged     bool
	preservePaths  []string
}

func (a parsedInitArgs) privilegedOptions() privilegedInitOptions {
	return privilegedInitOptions{
		User:         strings.TrimSpace(a.user),
		SSHPubKey:    ExpandHome(a.sshPubKey),
		SkipXCUITest: a.skipXCUITest,
		SkipPower:    a.skipPower,
	}
}

func parseInitArgs(argv []string, errOut io.Writer) (parsedInitArgs, int, bool) {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun init", flag.ContinueOnError)
	if errOut != nil {
		fs.SetOutput(errOut)
	}
	var out parsedInitArgs
	var preserveFlags stringList
	fs.StringVar(&out.configPath, "config", cfgPath, "Config file path")
	fs.StringVar(&out.user, "user", "", "Secondary macOS username (default from config/env or 'e2e')")
	fs.StringVar(&out.sshKey, "ssh-key", "", "Dedicated loopback SSH key path")
	fs.StringVar(&out.sshPubKey, "ssh-pubkey", "", "SSH public key path for --privileged")
	fs.StringVar(&out.sharedRoot, "shared-root", "", "Shared APFS root directory")
	fs.BoolVar(&out.skipXCUITest, "skip-xcuitest", false, "Skip DevToolsSecurity / automationmodetool prompts")
	fs.BoolVar(&out.skipPower, "skip-power", false, "Skip AC power sleep configuration (pmset -c sleep 0) during --privileged")
	fs.BoolVar(&out.skipAgent, "skip-agent", false, "Skip AI coding agent skill/rule installation")
	fs.BoolVar(&out.noConnect, "no-connect", false, "Do not open Screen Sharing automatically at the end")
	fs.BoolVar(&out.nonInteractive, "non-interactive", false, "Run all non-privileged setup automatically without prompts and print next actions")
	fs.BoolVar(&out.asJSON, "json", false, "Output machine-readable JSON init report (implies --non-interactive)")
	fs.BoolVar(&out.privileged, "privileged", false, "Apply privileged setup in one shot (run via sudo; uses explicit flags only)")
	fs.Var(&preserveFlags, "preserve-path", "Relative path kept across syncs (repeatable)")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return out, 0, false
		}
		return out, 2, false
	}
	out.preservePaths = preserveFlags
	return out, 0, true
}

var (
	initGOOS            = func() string { return runtime.GOOS }
	runPrivilegedInitFn = RunPrivilegedInit
)

func RunInit(argv []string) int {
	if initGOOS() != "darwin" {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: aquarun init requires macOS")
		return 2
	}

	parsed, rc, ok := parseInitArgs(argv, os.Stderr)
	if !ok {
		return rc
	}

	if parsed.privileged {
		return runPrivilegedInitFn(parsed.privilegedOptions())
	}

	existing := LoadConfig(parsed.configPath)
	user := strings.TrimSpace(parsed.user)
	if user == "" {
		user = envOr("AQUARUN_USER", existing.User)
	}
	if user == "" {
		user = "e2e"
	}
	home, _ := os.UserHomeDir()
	rawSSHKey := strings.TrimSpace(parsed.sshKey)
	if rawSSHKey == "" {
		rawSSHKey = envOr("AQUARUN_SSH_KEY", existing.SSHKey)
	}
	sshKey := ExpandHome(rawSSHKey)
	if sshKey == "" {
		sshKey = filepath.Join(home, ".ssh", fmt.Sprintf("id_%s_local", user))
	}
	rawSharedRoot := strings.TrimSpace(parsed.sharedRoot)
	if rawSharedRoot == "" {
		rawSharedRoot = envOr("AQUARUN_SHARED_ROOT", existing.SharedRoot)
	}
	sharedRoot := ExpandHome(rawSharedRoot)

	if parsed.asJSON || parsed.nonInteractive || !isTerminal(os.Stdin) {
		return RunNonInteractiveInit(nonInteractiveInitOptions{
			ConfigPath:    parsed.configPath,
			Existing:      existing,
			User:          user,
			SSHKey:        sshKey,
			SharedRoot:    sharedRoot,
			PreservePaths: parsed.preservePaths,
			SkipXCUITest:  parsed.skipXCUITest,
			SkipAgent:     parsed.skipAgent,
			AsJSON:        parsed.asJSON,
		})
	}

	if err := ValidateUsername(user); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid target user %q: %v\n", user, err)
		return 2
	}

	fmt.Printf("== aquarun init (target user: %s) ==\n", user)

	uid, err := ResolveTargetUID(user, LookupUserID, os.Getuid())
	if err != nil {
		fmt.Fprintf(os.Stderr, "\n[1/6] Missing macOS user %q: %v\n", user, err)
		fmt.Fprintf(os.Stderr, "      In System Settings -> Users & Groups -> Add User... -> Administrator -> Account Name: %s\n", user)
		fmt.Fprintln(os.Stderr, "      Then re-run 'aquarun init'.")
		openSystemSettingsPane(paneUsersGroups)
		return 1
	}
	fmt.Printf("[1/6] Found macOS user %s (uid=%d)\n", user, uid)

	missingSharing := []string{}
	if !tcpListening(22) {
		missingSharing = append(missingSharing, "Remote Login (SSH)")
	}
	if !tcpListening(5900) {
		missingSharing = append(missingSharing, "Screen Sharing (VNC)")
	}
	if len(missingSharing) > 0 {
		fmt.Fprintf(os.Stderr, "\n[2/6] Please enable in System Settings -> General -> Sharing: %s\n", strings.Join(missingSharing, " + "))
		fmt.Fprintf(os.Stderr, "      Allow user %q access, then re-run 'aquarun init'.\n", user)
		openSystemSettingsPane(paneSharing)
		return 1
	}
	fmt.Println("[2/6] Remote Login (:22) and Screen Sharing (:5900) are active")

	if _, err := os.Stat(sshKey); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(sshKey), 0o700); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: create ssh dir: %v\n", err)
			return 1
		}
		fmt.Printf("[3/6] Generating dedicated loopback SSH key: %s\n", sshKey)
		kg := exec.Command("ssh-keygen", "-t", "ed25519", "-N", "", "-f", sshKey)
		kg.Stdout = os.Stdout
		kg.Stderr = os.Stderr
		if err := kg.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: ssh-keygen failed: %v\n", err)
			return 1
		}
	}

	if _, err := sshRun(user, sshKey, "true", nil); err != nil {
		fmt.Printf("[3/6] Authorizing %s for %s@127.0.0.1 (enter %s's password once)...\n", sshKey+".pub", user, user)
		copyCmd := exec.Command("ssh-copy-id", "-i", sshKey+".pub", fmt.Sprintf("%s@127.0.0.1", user))
		copyCmd.Stdin = os.Stdin
		copyCmd.Stdout = os.Stdout
		copyCmd.Stderr = os.Stderr
		if err := copyCmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: ssh-copy-id failed: %v\n", err)
			return 1
		}
	}
	fmt.Printf("[3/6] Passwordless loopback SSH ready (%s@127.0.0.1)\n", user)
	_ = EnsureOffscreenScreensaverDisabled(user, sshKey)

	cfg := existing
	cfg.User = user
	cfg.SSHKey = sshKey
	cfg.SharedRoot = sharedRoot
	cfg.PreservePaths = cleanRelPaths(append(append([]string{}, existing.PreservePaths...), parsed.preservePaths...))
	if err := SaveConfig(parsed.configPath, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: write config %s: %v\n", parsed.configPath, err)
		return 1
	}
	fmt.Printf("[4/6] Saved config (0600): %s\n", parsed.configPath)

	if !parsed.skipXCUITest {
		needDev := !isDevToolsSecurityEnabled()
		needAuto := !isAutomationModeEnabled()
		xcodeState := inspectXcodeFirstLaunch()
		needXcode := xcodeState == xcodeFirstLaunchComponentsPending
		if needDev || needAuto || needXcode {
			fmt.Println("[5/6] XCUITest requires enabling DevToolsSecurity, non-interactive Automation Mode, and Xcode first-launch setup (uses sudo once).")
			if promptYesNo(os.Stdin, os.Stdout, "      Enable them now?", true) {
				if needDev {
					c := exec.Command("sudo", "/usr/sbin/DevToolsSecurity", "-enable")
					c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
					_ = c.Run()
				}
				if needAuto {
					c := exec.Command("sudo", "/usr/bin/automationmodetool", "enable-automationmode-without-authentication")
					c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
					_ = c.Run()
				}
				if needXcode {
					c := exec.Command("sudo", xcodebuildPath, "-runFirstLaunch")
					c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
					_ = c.Run()
				}
			}
		} else if xcodeState != xcodeFirstLaunchLicensePending {
			fmt.Println("[5/6] XCUITest switches already enabled")
		}
		if xcodeState == xcodeFirstLaunchLicensePending {
			fmt.Fprintln(os.Stderr, "[5/6] WARN: Xcode license not accepted; run 'sudo xcodebuild -license' then 'sudo xcodebuild -runFirstLaunch'")
		}
	} else {
		fmt.Println("[5/6] Skipped XCUITest switches (--skip-xcuitest)")
	}

	if !parsed.skipAgent {
		if actions, aErr := InstallAgentIntegrations(home, false, false); aErr == nil {
			installedAny := false
			for _, a := range actions {
				if a.Status != "OK" {
					installedAny = true
				}
			}
			if installedAny {
				fmt.Println("[6/6] Installed AI coding agent skill & rules:")
				for _, a := range actions {
					fmt.Printf("      [%-9s] %-17s %s\n", a.Status, a.Target, a.Path)
				}
			} else {
				fmt.Println("[6/6] AI coding agent skill & rules already up to date")
			}
		}
	} else {
		fmt.Println("[6/6] Skipped AI coding agent integration (--skip-agent)")
	}

	raw, ioregErr := readIoregConsoleXML()
	if ioregErr != nil || ParseConsoleSession(raw, uid, user, CurrentUsername()) != nil {
		if parsed.noConnect {
			fmt.Println("\nNext step: run 'aquarun connect' to open the secondary virtual desktop.")
			return 0
		}
		fmt.Println("\nOpening secondary virtual desktop...")
		if rc := ConnectVirtualDesktop(user, sshKey, defaultVNCTunnelPort, 120, false); rc != 0 {
			return rc
		}
	}

	fmt.Println("\nRunning diagnostics:")
	return RunDoctor(user, sshKey, sharedRoot)
}

type connectOptions struct {
	ConfigPath     string
	User           string
	SSHKey         string
	Port           int
	WaitSeconds    int
	Force          bool
	Window         bool
	KeepWindow     bool
	SaveKeychain   bool
	DeleteKeychain bool
}

var (
	hideScreenSharingFn = defaultHideScreenSharingApp
	wakeWatchdogRFBFn   = defaultEnsureHeadlessWatchdog
	tcpListeningFn      = tcpListening
	osascriptRunFn      = runOsascriptWithTimeout
)

func runCommandWithTimeout(timeout time.Duration, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%s timed out after %s: %w", filepath.Base(name), timeout, context.DeadlineExceeded)
	}
	return err
}

func runOsascriptWithTimeout(timeout time.Duration, args ...string) error {
	return runCommandWithTimeout(timeout, "/usr/bin/osascript", args...)
}

func defaultHideScreenSharingApp() error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	script := `tell application "System Events" to if exists process "Screen Sharing" then set visible of process "Screen Sharing" to false`
	return osascriptRunFn(osascriptTimeout, "-e", script)
}

func signalRunningWatchdogWake(pid int) error {
	if pid <= 0 {
		return errors.New("invalid watchdog pid")
	}
	return syscall.Kill(pid, syscall.SIGUSR1)
}

func signalRunningWatchdogSoftWake(pid int) error {
	if pid <= 0 {
		return errors.New("invalid watchdog pid")
	}
	return syscall.Kill(pid, syscall.SIGUSR2)
}

func watchdogSupportsSIGUSR1(ws *WatchdogStatus) bool {
	if ws == nil || !ws.Running || ws.PID <= 0 || !ws.AquaWatchdogEnabled {
		return false
	}
	if strings.TrimSpace(ws.BinaryVersion) == "" {
		return false
	}
	if Version != "dev" && ws.BinaryVersion != Version {
		return false
	}
	return true
}

func defaultEnsureHeadlessWatchdog(cfgPath, user, sshKey string, out io.Writer) (int, error) {
	cfg := LoadConfig(cfgPath)
	mgr := &RunnerManager{
		ConfigPath: cfgPath,
		Config:     cfg,
		FlagUser:   user,
		SSHKey:     sshKey,
		Actor:      "connect",
	}
	ws := mgr.InspectWatchdogStatus()
	if watchdogSupportsSIGUSR1(ws) {
		if err := signalRunningWatchdogWake(ws.PID); err != nil {
			return 0, fmt.Errorf("signal running watchdog (pid=%d): %w", ws.PID, err)
		}
		return ws.PID, nil
	}
	if ws != nil && ws.Running && ws.AquaWatchdogEnabled {
		if rec, err := mgr.WatchdogRestart(false); err == nil && rec.OK {
			if rec.Watchdog != nil && rec.Watchdog.PID > 0 {
				return rec.Watchdog.PID, nil
			}
			return 0, nil
		}
	}
	keepAwake := true
	aquaWatchdog := true
	if ws != nil && ws.Installed {
		keepAwake = ws.KeepAwakeEnabled
	}
	rec, err := mgr.WatchdogStart(WatchdogOptions{
		KeepAwake:    &keepAwake,
		AquaWatchdog: &aquaWatchdog,
	})
	if err != nil || !rec.OK {
		if err == nil {
			err = errors.New(rec.Summary)
		}
		return 0, err
	}
	if rec.Watchdog != nil && rec.Watchdog.PID > 0 {
		return rec.Watchdog.PID, nil
	}
	return 0, nil
}

func readHeadlessFailureSince(user string, since time.Time) (HeadlessKeepaliveStatus, bool) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return HeadlessKeepaliveStatus{}, false
	}
	st, err := ReadWatchdogState(WatchdogStatePath(home))
	if err != nil || len(st.HeadlessKeepalive) == 0 {
		return HeadlessKeepaliveStatus{}, false
	}
	hs, ok := st.HeadlessKeepalive[strings.TrimSpace(user)]
	if !ok || hs.Active {
		return HeadlessKeepaliveStatus{}, false
	}
	if hs.State != HeadlessStateAuthErr && strings.TrimSpace(hs.LastError) == "" {
		return HeadlessKeepaliveStatus{}, false
	}
	if !since.IsZero() {
		tsRaw := strings.TrimSpace(hs.LastErrorAt)
		if tsRaw == "" {
			tsRaw = strings.TrimSpace(st.UpdatedAt)
		}
		ts, parseErr := time.Parse(time.RFC3339Nano, tsRaw)
		if parseErr != nil {
			ts, parseErr = time.Parse(time.RFC3339, tsRaw)
		}
		if parseErr != nil || ts.Before(since) {
			return HeadlessKeepaliveStatus{}, false
		}
	}
	return hs, true
}

func isDefinitiveHeadlessAuthError(msg string) bool {
	return strings.Contains(msg, "SecurityResult=") || strings.Contains(msg, "SessionSelect Command 2 status=")
}

func isDefinitiveHeadlessFailure(hs HeadlessKeepaliveStatus) bool {
	return hs.State == HeadlessStateAuthErr || isDefinitiveHeadlessAuthError(hs.LastError)
}

type headlessUnlockWaitOptions struct {
	User               string
	AttemptStartedAt   time.Time
	Timeout            time.Duration
	PollInterval       time.Duration
	IsReady            func() bool
	ReadFailure        func(user string, since time.Time) (HeadlessKeepaliveStatus, bool)
	OnTransientFailure func(hs HeadlessKeepaliveStatus)
	Sleep              func(time.Duration)
	Now                func() time.Time
}

func waitForHeadlessWatchdogUnlock(opts headlessUnlockWaitOptions) (bool, string, bool) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = time.Sleep
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	readFail := opts.ReadFailure
	if readFail == nil {
		readFail = readHeadlessFailureSince
	}
	deadline := nowFn().Add(opts.Timeout)
	lastReportedKey := ""
	lastErrMsg := ""
	for nowFn().Before(deadline) {
		if opts.IsReady != nil && opts.IsReady() {
			return true, "", false
		}
		if hs, failed := readFail(opts.User, opts.AttemptStartedAt); failed {
			if isDefinitiveHeadlessFailure(hs) {
				return false, hs.LastError, true
			}
			lastErrMsg = hs.LastError
			key := hs.LastErrorAt + "|" + hs.LastError
			if key != lastReportedKey {
				lastReportedKey = key
				if opts.OnTransientFailure != nil {
					opts.OnTransientFailure(hs)
				}
			}
		}
		remaining := deadline.Sub(nowFn())
		if remaining <= 0 {
			break
		}
		wait := poll
		if remaining < wait {
			wait = remaining
		}
		sleepFn(wait)
	}
	return false, lastErrMsg, false
}

func RunConnect(argv []string) int {
	return runConnectWithOutput(argv, os.Stdout)
}

func runConnectWithOutput(argv []string, out io.Writer) int {
	if out == nil {
		out = os.Stdout
	}
	if runtime.GOOS != "darwin" {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: aquarun connect requires macOS")
		return 2
	}
	cfgPath := preScanConfigFlag(argv)
	cfg := LoadConfig(cfgPath)

	fs := flag.NewFlagSet("aquarun connect", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		_                  = fs.String("config", cfgPath, "Config file path")
		flagUser           = fs.String("user", envOr("AQUARUN_USER", cfg.User), "Secondary macOS username")
		flagSSHKey         = fs.String("ssh-key", envOr("AQUARUN_SSH_KEY", cfg.SSHKey), "SSH private key path")
		flagPort           = fs.Int("port", defaultVNCTunnelPort, "Local loopback port forwarded to 127.0.0.1:5900")
		flagWait           = fs.Int("wait", 120, "Seconds to wait for GUI session unlock (0 = do not wait)")
		flagForce          = fs.Bool("force", false, "Reconnect even if session is already active")
		flagWindow         = fs.Bool("window", false, "Open native Screen Sharing.app window instead of headless RFB keepalive")
		flagKeepWindow     = fs.Bool("keep-window", false, "Do not auto-hide Screen Sharing.app window after unlock")
		flagSaveKeychain   = fs.Bool("save-keychain", false, "Store offscreen user password in macOS Keychain for zero-window headless connect")
		flagDeleteKeychain = fs.Bool("delete-keychain", false, "Delete stored offscreen user password from macOS Keychain")
	)
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	return connectVirtualDesktopWithOptions(connectOptions{
		ConfigPath:     cfgPath,
		User:           strings.TrimSpace(*flagUser),
		SSHKey:         ExpandHome(*flagSSHKey),
		Port:           *flagPort,
		WaitSeconds:    *flagWait,
		Force:          *flagForce,
		Window:         *flagWindow,
		KeepWindow:     *flagKeepWindow,
		SaveKeychain:   *flagSaveKeychain,
		DeleteKeychain: *flagDeleteKeychain,
	}, out)
}

func ConnectVirtualDesktop(user, sshKey string, port, waitSeconds int, force bool) int {
	return connectVirtualDesktopTo(user, sshKey, port, waitSeconds, force, os.Stdout)
}

func connectVirtualDesktopTo(user, sshKey string, port, waitSeconds int, force bool, out io.Writer) int {
	return connectVirtualDesktopWithOptions(connectOptions{
		ConfigPath:  DefaultConfigPath(),
		User:        user,
		SSHKey:      sshKey,
		Port:        port,
		WaitSeconds: waitSeconds,
		Force:       force,
	}, out)
}

func connectVirtualDesktopWithOptions(opts connectOptions, out io.Writer) int {
	if out == nil {
		out = os.Stdout
	}
	user := strings.TrimSpace(opts.User)
	sshKey := opts.SSHKey
	port := opts.Port
	if port <= 0 {
		port = defaultVNCTunnelPort
	}
	if opts.SaveKeychain && opts.DeleteKeychain {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: --save-keychain and --delete-keychain cannot both be set")
		return 2
	}
	if opts.DeleteKeychain {
		if err := DeleteOffscreenKeychainPassword(user); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
			return 1
		}
		fmt.Fprintf(out, "[aquarun] Removed macOS Keychain credential for %q (service=%s).\n", user, OffscreenVNCKeychainService)
		return 0
	}

	uid, err := ResolveTargetUID(user, LookupUserID, os.Getuid())
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 2
	}

	if opts.SaveKeychain {
		fmt.Fprintf(out, "[aquarun] Saving login password for %q into macOS Keychain (service=%s)...\n", user, OffscreenVNCKeychainService)
		if err := SaveOffscreenKeychainPasswordInteractive(user, os.Stdin, out, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
			return 1
		}
		fmt.Fprintf(out, "[aquarun] Saved macOS Keychain credential for %q; headless zero-window connect is now enabled.\n", user)
	}

	caller := CurrentUsername()
	hasKeychain := HasOffscreenKeychainPassword(user)

	if !opts.Force && !opts.Window {
		if raw, err := readIoregConsoleXML(); err == nil {
			if ParseConsoleSession(raw, uid, user, caller) == nil {
				_ = EnsureOffscreenScreensaverDisabled(user, sshKey)
				if hasKeychain && opts.SaveKeychain {
					if pid, wErr := wakeWatchdogRFBFn(opts.ConfigPath, user, sshKey, out); wErr == nil {
						fmt.Fprintf(out, "[aquarun] Activated headless keepalive in %s (pid=%d); you may safely close Screen Sharing.\n", WatchdogLabel, pid)
					}
				}
				fmt.Fprintf(out, "[aquarun] Already connected: user=%s uid=%d Aqua session is active and unlocked.\n", user, uid)
				return 0
			}
		}
	}

	if !tcpListeningFn(5900) {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: Screen Sharing (port 5900) is not listening. Enable it in System Settings -> General -> Sharing.")
		return 1
	}

	if !opts.Window && hasKeychain {
		_ = EnsureOffscreenScreensaverDisabled(user, sshKey)
		attemptStartedAt := time.Now().UTC()
		pid, wErr := wakeWatchdogRFBFn(opts.ConfigPath, user, sshKey, out)
		if wErr == nil {
			fmt.Fprintf(out, "[aquarun] Connecting headlessly to %s (uid=%d) via %s (pid=%d, zero windows)...\n", user, uid, WatchdogLabel, pid)
			if opts.WaitSeconds <= 0 {
				return 0
			}
			unlocked, lastErrMsg, authFailed := waitForHeadlessWatchdogUnlock(headlessUnlockWaitOptions{
				User:             user,
				AttemptStartedAt: attemptStartedAt,
				Timeout:          time.Duration(opts.WaitSeconds) * time.Second,
				PollInterval:     500 * time.Millisecond,
				IsReady: func() bool {
					raw, iErr := readIoregConsoleXML()
					if iErr != nil || ParseConsoleSession(raw, uid, user, caller) != nil {
						return false
					}
					_, gErr := sshRun(user, sshKey, fmt.Sprintf("launchctl print gui/%d >/dev/null 2>&1", uid), nil)
					return gErr == nil
				},
				OnTransientFailure: func(hs HeadlessKeepaliveStatus) {
					fmt.Fprintf(out, "[aquarun] WARN: headless connect attempt %d for %q failed (%s); waiting for watchdog retry (or press Ctrl+C and run 'aquarun connect --window')\n", hs.ConsecutiveFailures, user, hs.LastError)
				},
			})
			if unlocked {
				fmt.Fprintf(out, "[aquarun] Connected headlessly (zero windows)! user=%s uid=%d Aqua session is ready.\n", user, uid)
				return 0
			}
			if authFailed {
				fmt.Fprintf(os.Stderr, "[aquarun] ERROR: headless RFB auth failed for %q (%s). Re-run 'aquarun connect --save-keychain' or use 'aquarun connect --window'.\n", user, lastErrMsg)
				return 1
			}
			if lastErrMsg != "" {
				fmt.Fprintf(os.Stderr, "[aquarun] Timed out waiting for headless unlock of %s (last error: %s); check 'aquarun status' or fall back to 'aquarun connect --window'.\n", user, lastErrMsg)
				return 1
			}
			fmt.Fprintf(os.Stderr, "[aquarun] Timed out waiting for headless unlock of %s; check 'aquarun status' or fall back to 'aquarun connect --window'.\n", user)
			return 1
		}
		fmt.Fprintf(os.Stderr, "[aquarun] WARN: headless keepalive unavailable (%v); falling back to Screen Sharing window.\n", wErr)
	}

	if !tcpListeningFn(port) {
		tunnelArgs := []string{
			"-o", "BatchMode=yes",
			"-o", "ExitOnForwardFailure=yes",
			"-o", "ServerAliveInterval=30",
			"-o", "StrictHostKeyChecking=accept-new",
		}
		if sshKey != "" {
			tunnelArgs = append(tunnelArgs, "-i", sshKey)
		}
		tunnelArgs = append(tunnelArgs, "-fNL", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:5900", port), fmt.Sprintf("%s@127.0.0.1", user))
		if tOut, err := exec.Command("ssh", tunnelArgs...).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: start loopback SSH tunnel on :%d: %v (%s)\n", port, err, strings.TrimSpace(string(tOut)))
			fmt.Fprintf(os.Stderr, "         Run 'aquarun init' first if passwordless SSH is not configured.\n")
			return 1
		}
	}

	_ = EnsureOffscreenScreensaverDisabled(user, sshKey)

	vncURL := fmt.Sprintf("vnc://127.0.0.1:%d", port)
	fmt.Fprintf(out, "[aquarun] Opening %s ...\n", vncURL)
	fmt.Fprintf(out, "          1. Log in as %q\n", user)
	fmt.Fprintln(out, "          2. Choose 'Log in as yourself' (independent virtual display)")
	fmt.Fprintln(out, "          3. Press Cmd+H to hide Screen Sharing (do not close or log out); or run 'aquarun connect --save-keychain' for zero-window mode")
	if err := exec.Command("open", vncURL).Run(); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] WARN: failed to open %s automatically: %v\n", vncURL, err)
	}

	if opts.WaitSeconds <= 0 {
		return 0
	}
	fmt.Fprintf(out, "[aquarun] Waiting up to %ds for %s (uid=%d) Aqua session...\n", opts.WaitSeconds, user, uid)
	deadline := time.Now().Add(time.Duration(opts.WaitSeconds) * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := readIoregConsoleXML(); err == nil {
			if ParseConsoleSession(raw, uid, user, caller) == nil {
				if _, gErr := sshRun(user, sshKey, fmt.Sprintf("launchctl print gui/%d >/dev/null 2>&1", uid), nil); gErr == nil {
					if !opts.KeepWindow && !opts.Force {
						hideErr := hideScreenSharingFn()
						if hideErr == nil {
							fmt.Fprintf(out, "[aquarun] Connected and hid Screen Sharing! user=%s uid=%d Aqua session is ready.\n", user, uid)
							return 0
						}
						fmt.Fprintf(os.Stderr, "[aquarun] WARN: Screen Sharing window auto-hide did not take effect (%v); press Cmd+H to hide it or use 'aquarun connect --save-keychain' for zero-window mode.\n", hideErr)
					}
					fmt.Fprintf(out, "[aquarun] Connected! user=%s uid=%d Aqua session is ready.\n", user, uid)
					return 0
				}
			}
		}
		time.Sleep(1 * time.Second)
	}
	fmt.Fprintf(os.Stderr, "[aquarun] Timed out waiting for %s Aqua session; finish logging in and run 'aquarun check'.\n", user)
	return 1
}
