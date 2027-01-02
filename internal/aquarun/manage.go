package aquarun

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

const repoSlug = "sunny0826/aquarun"

var (
	releaseTagPattern     = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+(\.[0-9A-Za-z]+)*)?$`)
	upgradeHTTPGetBytesFn = httpGetBytes
)

func ValidateReleaseTag(tag string) error {
	trimmed := strings.TrimSpace(tag)
	if !releaseTagPattern.MatchString(trimmed) {
		return fmt.Errorf("invalid release tag %q (expected semantic version tag like v0.1.0)", tag)
	}
	return nil
}

func cleanForbiddenHomes(targetUser string) []string {
	var homes []string
	addHome := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || !filepath.IsAbs(trimmed) {
			return
		}
		clean := filepath.Clean(trimmed)
		homes = append(homes, clean)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" && resolved != clean {
			homes = append(homes, filepath.Clean(resolved))
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		addHome(home)
	}
	if target := strings.TrimSpace(targetUser); target != "" {
		if u, err := user.Lookup(target); err == nil {
			addHome(u.HomeDir)
		}
	}
	return homes
}

func validateSharedRootForClean(raw string, forbiddenHomes ...string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("shared root cannot be empty")
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return errors.New("shared root contains NUL byte")
	}
	if !filepath.IsAbs(trimmed) {
		return fmt.Errorf("shared root %q must be an absolute path", raw)
	}
	clean := filepath.Clean(trimmed)
	candidates := []string{clean}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		resolvedClean := filepath.Clean(resolved)
		if resolvedClean != clean {
			candidates = append(candidates, resolvedClean)
		}
	}
	forbidden := make([]string, 0, len(forbiddenHomes)+1)
	addForbidden := func(h string) {
		t := strings.TrimSpace(h)
		if t == "" || !filepath.IsAbs(t) {
			return
		}
		c := filepath.Clean(t)
		forbidden = append(forbidden, c)
		if r, err := filepath.EvalSymlinks(c); err == nil && r != "" {
			rc := filepath.Clean(r)
			if rc != c {
				forbidden = append(forbidden, rc)
			}
		}
	}
	if len(forbiddenHomes) == 0 {
		if home, err := os.UserHomeDir(); err == nil {
			addForbidden(home)
		}
	} else {
		for _, h := range forbiddenHomes {
			addForbidden(h)
		}
	}
	for _, cand := range candidates {
		if cand == "/" || filepath.Dir(cand) == "/" {
			return fmt.Errorf("shared root %q cannot target root or top-level system directory", raw)
		}
		switch cand {
		case "/Users/Shared", "/private/tmp", "/private/var", "/var/tmp", "/private/var/tmp", "/usr/local", "/opt/homebrew":
			return fmt.Errorf("shared root %q cannot target system shared directory", raw)
		}
		for _, home := range forbidden {
			if cand == home {
				return fmt.Errorf("shared root %q cannot target home directory directly", raw)
			}
		}
	}
	return nil
}

func buildRemoteCleanResolveCmd(sharedRoot string) string {
	script := fmt.Sprintf(
		`home_raw="$HOME"; [ -n "$home_raw" ] || exit 2; `+
			`home_real="$(cd -P -- "$home_raw" 2>/dev/null && pwd -P || printf '%%s' "$home_raw")"; `+
			`root_raw=%s; `+
			`if [ -e "$root_raw" ] || [ -L "$root_raw" ]; then `+
			`if [ -d "$root_raw" ]; then root_real="$(cd -P -- "$root_raw" 2>/dev/null && pwd -P)" || exit 3; `+
			`else echo NOTDIR=1; exit 0; fi; `+
			`else root_real="$root_raw"; fi; `+
			`printf 'HOME=%%s\nROOT=%%s\n' "$home_real" "$root_real"`,
		ShellQuote(sharedRoot),
	)
	return "/bin/sh -c " + ShellQuote(script)
}

func parseRemoteCleanResolveOutput(raw string) (string, string, error) {
	var home, root string
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "NOTDIR=1" {
			return "", "", errors.New("shared root is not a directory")
		}
		if v, ok := strings.CutPrefix(line, "HOME="); ok {
			home = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "ROOT="); ok {
			root = strings.TrimSpace(v)
		}
	}
	if home == "" || !filepath.IsAbs(home) {
		return "", "", errors.New("cannot determine target user home directory")
	}
	if root == "" || !filepath.IsAbs(root) {
		return "", "", errors.New("cannot resolve remote shared root")
	}
	return filepath.Clean(home), filepath.Clean(root), nil
}

func isTTY(f *os.File) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return isTerminal(f)
}

func colorBadge(status string, tty bool) string {
	if !tty {
		return "[" + status + "]"
	}
	switch status {
	case "PASS", "OK", "INSTALLED", "LINKED":
		return "\033[32m✓\033[0m"
	case "WARN":
		return "\033[33m!\033[0m"
	case "FAIL", "ERROR":
		return "\033[31m✗\033[0m"
	default:
		return "[" + status + "]"
	}
}

func RunClean(argv []string) int {
	if runtime.GOOS != "darwin" {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: aquarun clean requires macOS")
		return 2
	}
	cfgPath := preScanConfigFlag(argv)
	cfg := LoadConfig(cfgPath)

	fs := flag.NewFlagSet("aquarun clean", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		_              = fs.String("config", cfgPath, "Config file path")
		flagUser       = fs.String("user", envOr("AQUARUN_USER", cfg.User), "Secondary macOS username")
		flagSSHKey     = fs.String("ssh-key", envOr("AQUARUN_SSH_KEY", cfg.SSHKey), "SSH private key path")
		flagSharedRoot = fs.String("shared-root", envOr("AQUARUN_SHARED_ROOT", cfg.SharedRoot), "Shared APFS root directory")
		flagAll        = fs.Bool("all", false, "Also remove synced workspaces and build caches")
		flagDryRun     = fs.Bool("dry-run", false, "Show disk usage without deleting anything")
	)
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	user := strings.TrimSpace(*flagUser)
	if err := ValidateUsername(user); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid user %q: %v\n", user, err)
		return 2
	}
	sshKey := ExpandHome(*flagSSHKey)
	sharedRoot := ExpandHome(*flagSharedRoot)
	forbiddenHomes := cleanForbiddenHomes(user)
	if err := validateSharedRootForClean(sharedRoot, forbiddenHomes...); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --shared-root: %v\n", err)
		return 2
	}
	sharedRoot = filepath.Clean(sharedRoot)

	resolveOut, resolveErr := sshRun(user, sshKey, buildRemoteCleanResolveCmd(sharedRoot), nil)
	if resolveErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: resolve target paths for %s via SSH: %v (%s)\n", user, resolveErr, strings.TrimSpace(string(resolveOut)))
		return 1
	}
	remoteHome, resolvedRoot, parseErr := parseRemoteCleanResolveOutput(string(resolveOut))
	if parseErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --shared-root: %v\n", parseErr)
		return 2
	}
	if err := validateSharedRootForClean(resolvedRoot, append(forbiddenHomes, remoteHome)...); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid --shared-root: %v\n", err)
		return 2
	}
	sharedRoot = resolvedRoot

	duCmd := fmt.Sprintf("for d in runs assets bin workspaces; do p=%s/\"$d\"; if [ -e \"$p\" ]; then du -sh \"$p\"; fi; done", ShellQuote(sharedRoot))
	if out, err := sshRun(user, sshKey, duCmd, nil); err == nil {
		trimmed := strings.TrimSpace(string(out))
		if trimmed == "" {
			fmt.Printf("[aquarun] Nothing to clean under %s\n", sharedRoot)
			return 0
		}
		fmt.Printf("Shared cache usage (%s):\n%s\n", sharedRoot, trimmed)
	} else {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: inspect %s via SSH: %v (%s)\n", sharedRoot, err, strings.TrimSpace(string(out)))
		return 1
	}

	targets := []string{"runs", "assets", "bin"}
	if *flagAll {
		targets = append(targets, "workspaces")
	}
	if *flagDryRun {
		fmt.Printf("[aquarun] Dry run; would remove: %s\n", strings.Join(targets, ", "))
		return 0
	}

	var rmParts []string
	for _, t := range targets {
		rmParts = append(rmParts, ShellQuote(filepath.Join(sharedRoot, t)))
	}
	rmCmd := "rm -rf " + strings.Join(rmParts, " ")
	if out, err := sshRun(user, sshKey, rmCmd, nil); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: clean failed: %v (%s)\n", err, strings.TrimSpace(string(out)))
		return 1
	}
	fmt.Printf("[aquarun] Cleaned: %s\n", strings.Join(targets, ", "))
	return 0
}

func RunConfig(argv []string) int {
	cfgPath := preScanConfigFlag(argv)
	fs := flag.NewFlagSet("aquarun config", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	flagConfig := fs.String("config", cfgPath, "Config file path")
	flagSSHKey := fs.String("ssh-key", "", "SSH private key path for add-user")
	args, err := parseRunnerFlags(fs, argv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	action := "show"
	if len(args) > 0 {
		action = args[0]
	}

	cfg := LoadConfig(*flagConfig)
	switch action {
	case "show":
		raw, _ := json.MarshalIndent(cfg, "", "  ")
		fmt.Println(string(raw))
		return 0
	case "add-user":
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			fmt.Fprintln(os.Stderr, "Usage: aquarun config add-user <username> [--ssh-key <path>]")
			return 2
		}
		if err := ValidateUsername(args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid username %q: %v\n", args[1], err)
			return 2
		}
		cfg, _ = AddOffscreenUser(cfg, args[1], *flagSSHKey)
		if err := SaveConfig(*flagConfig, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: save config: %v\n", err)
			return 1
		}
		fmt.Printf("[aquarun] Updated %s\n", *flagConfig)
		return 0
	case "remove-user":
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			fmt.Fprintln(os.Stderr, "Usage: aquarun config remove-user <username>")
			return 2
		}
		cfg, _ = RemoveOffscreenUser(cfg, args[1])
		if err := SaveConfig(*flagConfig, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: save config: %v\n", err)
			return 1
		}
		fmt.Printf("[aquarun] Updated %s\n", *flagConfig)
		return 0
	case "add-preserve", "remove-preserve", "add-extra-path", "remove-extra-path":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "Usage: aquarun config %s <path> [path...]\n", action)
			return 2
		}
		if action == "add-preserve" {
			if _, err := sanitizeWorkspaceRelPaths(args[1:]); err != nil {
				fmt.Fprintf(os.Stderr, "[aquarun] ERROR: invalid preserve path: %v\n", err)
				return 2
			}
		}
		cfg = ApplyConfigMutation(cfg, action, args[1:])
		if err := SaveConfig(*flagConfig, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: save config: %v\n", err)
			return 1
		}
		fmt.Printf("[aquarun] Updated %s\n", *flagConfig)
		return 0
	default:
		fmt.Fprintln(os.Stderr, "Usage: aquarun config [show | add-user | remove-user | add-preserve | remove-preserve | add-extra-path | remove-extra-path] [values...]")
		return 2
	}
}

func ApplyConfigMutation(cfg Config, action string, values []string) Config {
	switch action {
	case "add-preserve":
		cfg.PreservePaths = cleanRelPaths(append(append([]string{}, cfg.PreservePaths...), values...))
	case "remove-preserve":
		drop := cleanRelPaths(values)
		cfg.PreservePaths = slices.DeleteFunc(append([]string{}, cfg.PreservePaths...), func(p string) bool {
			return slices.Contains(drop, p)
		})
	case "add-extra-path":
		cfg.ExtraPaths = cleanExtraPaths(append(append([]string{}, cfg.ExtraPaths...), values...))
	case "remove-extra-path":
		drop := cleanExtraPaths(values)
		cfg.ExtraPaths = slices.DeleteFunc(append([]string{}, cfg.ExtraPaths...), func(p string) bool {
			return slices.Contains(drop, p)
		})
	}
	return cfg
}

func ParseChecksumForFile(checksumsText, filename string) (string, error) {
	for _, line := range strings.Split(checksumsText, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == filename {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("checksum entry not found for %s", filename)
}

func httpGetBytes(url string) ([]byte, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "aquarun/"+Version)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func extractBinaryFromTarGz(archiveBytes []byte, targetName string) ([]byte, error) {
	gz, err := gzip.NewReader(strings.NewReader(string(archiveBytes)))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if filepath.Base(hdr.Name) == targetName && hdr.Typeflag == tar.TypeReg {
			return io.ReadAll(tr)
		}
	}
	return nil, fmt.Errorf("binary %q not found in release archive", targetName)
}

var (
	upgradeReloadWatchdogFn     = defaultUpgradeReloadWatchdog
	upgradeRefreshRunnerHooksFn = defaultUpgradeRefreshRunnerHooks
	upgradeRefreshAgentFn       = defaultUpgradeRefreshAgent
)

func defaultUpgradeReloadWatchdog(out io.Writer) {
	mgr := &RunnerManager{Actor: "upgrade"}
	ws := mgr.InspectWatchdogStatus()
	if ws == nil || !ws.Running {
		return
	}
	oldPID := ws.PID
	rec, err := mgr.WatchdogRestart(false)
	if err != nil || !rec.OK {
		if err == nil {
			err = errors.New(rec.Summary)
		}
		fmt.Fprintf(os.Stderr, "[aquarun] WARN: watchdog reload failed (%v); run 'aquarun runner watchdog restart'\n", err)
		return
	}
	newPID := 0
	if rec.Watchdog != nil {
		newPID = rec.Watchdog.PID
	}
	fmt.Fprintf(out, "[aquarun] Reloaded %s in place (pid %d -> %d)\n", WatchdogLabel, oldPID, newPID)
}

func defaultUpgradeRefreshAgent(exe string, out io.Writer) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return
	}
	skillPath := filepath.Join(home, ".agents", "skills", "aquarun", "SKILL.md")
	if !fileExists(skillPath) {
		return
	}
	cmd := exec.Command(exe, "install-agent")
	if raw, runErr := cmd.CombinedOutput(); runErr != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] WARN: refresh agent hooks failed (%v: %s)\n", runErr, strings.TrimSpace(string(raw)))
		return
	}
	fmt.Fprintln(out, "[aquarun] Refreshed installed AI agent skill & rules")
}

func defaultUpgradeRefreshRunnerHooks(exe string, out io.Writer) {
	cfgPath := DefaultConfigPath()
	mgr := &RunnerManager{
		ConfigPath: cfgPath,
		Config:     LoadConfig(cfgPath),
		Actor:      "upgrade",
		AquarunBin: exe,
	}
	if wdHost, ok := mgr.watchdogHost(); ok && wdHost != nil {
		if wdHome, hErr := wdHost.HomeDir(); hErr == nil {
			if raw, readErr := wdHost.ReadFile(WatchdogPlistPath(wdHome)); readErr == nil {
				needsRepair := len(InspectWatchdogBinaryHealth(wdHost, wdHome)) > 0
				if !needsRepair {
					if parsed, parseErr := parsePlistXML(raw); parseErr == nil {
						if dict, ok := parsed.(map[string]any); ok {
							if args, ok := dict["ProgramArguments"].([]any); ok && len(args) > 0 {
								if bin, ok := args[0].(string); ok && filepath.Clean(strings.TrimSpace(bin)) == filepath.Clean(WatchdogStagedBinaryPath(wdHome)) {
									needsRepair = true
								}
							}
						}
					}
				}
				if needsRepair {
					ws := mgr.InspectWatchdogStatus()
					if repaired, err := mgr.repairWatchdogPlistBinary(wdHost, wdHome, ws, false); err == nil && repaired {
						fmt.Fprintf(out, "[aquarun] Refreshed %s plist binary to %s\n", WatchdogLabel, exe)
					}
				}
			}
		}
	}
	refreshed := mgr.RefreshManagedRunnerHooks(out)
	for _, id := range refreshed {
		fmt.Fprintf(out, "[aquarun] Refreshed runner hooks for %s\n", id)
	}
}

func (m *RunnerManager) RefreshManagedRunnerHooks(errOut io.Writer) []string {
	views, _, err := m.scanRunners(false)
	if err != nil || len(views) == 0 {
		return nil
	}
	var refreshed []string
	for _, v := range views {
		if !v.DirExists {
			continue
		}
		loc, _, locErr := m.locateRunnerOn(v.ID, v.Mode, v.User)
		if locErr != nil || loc.record.NoJobHooks {
			continue
		}
		_, _, configured := resolveConfiguredHookPaths(loc.entry.host, loc.home, loc.record)
		if !configured {
			continue
		}
		if _, busy := loc.entry.host.DetectBusyWorker(loc.record.Dir); busy {
			if errOut != nil {
				fmt.Fprintf(errOut, "[aquarun] WARN: skipped refreshing hooks for busy runner %s; run 'aquarun runner doctor --fix' after job finishes\n", v.ID)
			}
			continue
		}
		hookChanges, hookErr := syncRunnerHookScripts(
			loc.entry.host,
			loc.record.Dir,
			m.AquarunBin,
			v.ID,
			normalizeRunnerSessionTypeValue(loc.record.SessionType),
			loc.record.MinFreeDiskGB,
		)
		if hookErr != nil {
			if errOut != nil {
				fmt.Fprintf(errOut, "[aquarun] WARN: refresh runner hooks for %s failed (%v); run 'aquarun runner doctor --fix'\n", v.ID, hookErr)
			}
			continue
		}
		if len(hookChanges) > 0 {
			rec := RunnerReceipt{Action: "hook_refresh", Actor: m.actor(), RunnerID: v.ID, Changes: hookChanges}
			m.appendEvent(&rec, RunnerEvent{
				Action:   "hook_refresh",
				RunnerID: v.ID,
				Mode:     loc.entry.mode,
				User:     loc.entry.host.User(),
				Status:   "ok",
				Message:  fmt.Sprintf("Refreshed runner hooks for %s", v.ID),
			})
			refreshed = append(refreshed, v.ID)
		}
	}
	return refreshed
}

func postUpgradeReload(exe string, noReload bool, out io.Writer) {
	if noReload {
		return
	}
	if out == nil {
		out = os.Stdout
	}
	upgradeReloadWatchdogFn(out)
	upgradeRefreshRunnerHooksFn(exe, out)
	upgradeRefreshAgentFn(exe, out)
}

func RunUpgrade(argv []string) int {
	if runtime.GOOS != "darwin" {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: aquarun upgrade is supported on macOS")
		return 2
	}
	fs := flag.NewFlagSet("aquarun upgrade", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		flagCheck    = fs.Bool("check", false, "Only check if a newer release is available")
		flagVersion  = fs.String("version", "", "Install a specific release tag (e.g. v0.2.0)")
		flagNoReload = fs.Bool("no-reload", false, "Skip automatic Watchdog reload and agent hook refresh after upgrade")
	)
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	tag := strings.TrimSpace(*flagVersion)
	if tag != "" {
		if err := ValidateReleaseTag(tag); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
			return 2
		}
	} else {
		raw, err := upgradeHTTPGetBytesFn(fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repoSlug))
		if err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: fetch latest release: %v\n", err)
			return 1
		}
		var rel struct {
			TagName string `json:"tag_name"`
		}
		if err := json.Unmarshal(raw, &rel); err != nil || rel.TagName == "" {
			fmt.Fprintln(os.Stderr, "[aquarun] ERROR: invalid release response from GitHub")
			return 1
		}
		tag = strings.TrimSpace(rel.TagName)
		if err := ValidateReleaseTag(tag); err != nil {
			fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
			return 1
		}
	}

	if *flagCheck {
		if Version == tag {
			fmt.Printf("aquarun is up to date (%s)\n", Version)
		} else {
			fmt.Printf("Update available: %s -> %s (run 'aquarun upgrade')\n", Version, tag)
		}
		return 0
	}
	if Version == tag && *flagVersion == "" {
		fmt.Printf("[aquarun] Already at latest version (%s)\n", Version)
		return 0
	}

	ver := strings.TrimPrefix(tag, "v")
	archiveName := fmt.Sprintf("aquarun_%s_darwin_%s.tar.gz", ver, runtime.GOARCH)
	baseURL := fmt.Sprintf("https://github.com/%s/releases/download/%s", repoSlug, tag)

	fmt.Printf("[aquarun] Downloading %s (%s)...\n", archiveName, tag)
	archiveBytes, err := upgradeHTTPGetBytesFn(baseURL + "/" + archiveName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 1
	}
	checksumsBytes, err := upgradeHTTPGetBytesFn(baseURL + "/checksums.txt")
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: fetch checksums.txt: %v\n", err)
		return 1
	}
	wantSHA, err := ParseChecksumForFile(string(checksumsBytes), archiveName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 1
	}
	sum := sha256.Sum256(archiveBytes)
	gotSHA := hex.EncodeToString(sum[:])
	if gotSHA != wantSHA {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: SHA-256 mismatch (expected %s, got %s)\n", wantSHA, gotSHA)
		return 1
	}

	binBytes, err := extractBinaryFromTarGz(archiveBytes, "aquarun")
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: resolve current binary: %v\n", err)
		return 1
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	tmpPath := fmt.Sprintf("%s.upgrade.%d", exe, time.Now().UnixNano())
	if err := os.WriteFile(tmpPath, binBytes, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: write upgraded binary: %v\n", err)
		return 1
	}
	if err := os.Rename(tmpPath, exe); err != nil {
		_ = os.Remove(tmpPath)
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: replace %s: %v\n", exe, err)
		return 1
	}
	fmt.Printf("[aquarun] Upgraded %s -> %s (%s)\n", Version, tag, exe)
	postUpgradeReload(exe, *flagNoReload, os.Stdout)
	return 0
}
