package aquarun

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

const loopbackAuthorizedKeyOption = `from="127.0.0.1,::1"`

type privilegedInitOptions struct {
	User         string
	SSHPubKey    string
	SkipXCUITest bool
	SkipPower    bool
}

var (
	privilegedPMSetReadFn   = defaultPrivilegedPMSetRead
	privilegedPMSetWriteFn  = defaultPrivilegedPMSetWrite
	privilegedScreensaverFn = defaultPrivilegedDisableScreensaver
)

func defaultPrivilegedPMSetRead() (string, error) {
	out, err := exec.Command("/usr/bin/pmset", "-g", "custom").CombinedOutput()
	return string(out), err
}

func defaultPrivilegedPMSetWrite() error {
	out, err := exec.Command("/usr/bin/pmset", "-c", "sleep", "0").CombinedOutput()
	if err != nil {
		return fmt.Errorf("pmset -c sleep 0: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func defaultPrivilegedDisableScreensaver(uid, gid int, homeDir string) error {
	cmd := exec.Command("/usr/bin/defaults", "-currentHost", "write", "com.apple.screensaver", "idleTime", "-int", "0")
	cmd.Env = []string{"HOME=" + homeDir, "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid: uint32(uid),
			Gid: uint32(gid),
		},
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("disable screensaver for uid=%d: %w (%s)", uid, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func applyPrivilegedPowerSetting(skipPower bool, out, errOut io.Writer) {
	if skipPower {
		fmt.Fprintln(out, "[4/4] Skipped AC power sleep setting (--skip-power)")
		return
	}
	raw, err := privilegedPMSetReadFn()
	if err == nil {
		if sleepSec, ok := ParsePMSetACSleep(raw); ok && sleepSec == 0 {
			fmt.Fprintln(out, "[4/4] AC power sleep already disabled (sleep=0)")
			return
		}
	}
	if err := privilegedPMSetWriteFn(); err != nil {
		fmt.Fprintf(errOut, "[4/4] WARN: %v\n", err)
		return
	}
	fmt.Fprintln(out, "[4/4] Disabled AC power sleep (pmset -c sleep 0)")
}

func isDevToolsSecurityEnabled() bool {
	out, _ := exec.Command("/usr/sbin/DevToolsSecurity", "-status").CombinedOutput()
	return strings.Contains(strings.ToLower(string(out)), "enabled")
}

func isAutomationModeEnabled() bool {
	out, _ := exec.Command("/usr/bin/automationmodetool").CombinedOutput()
	lower := strings.ToLower(string(out))
	return strings.Contains(lower, "does not require user authentication") || strings.Contains(lower, "automation mode is enabled")
}

func ValidateUsername(user string) error {
	if user == "" {
		return errors.New("username must not be empty")
	}
	if user == "root" || user == "daemon" || user == "nobody" {
		return fmt.Errorf("offscreen user cannot be system account %q", user)
	}
	if len(user) > 31 {
		return fmt.Errorf("username %q is too long (max 31 chars)", user)
	}
	for i := 0; i < len(user); i++ {
		c := user[i]
		isFirst := i == 0
		valid := (c >= 'a' && c <= 'z') || (!isFirst && ((c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-'))
		if !valid {
			return fmt.Errorf("invalid macOS local username %q (must start with lowercase letter; allowed: a-z, 0-9, _, -, .)", user)
		}
	}
	return nil
}

func ValidatePrivilegedTargetUID(user string, uid int, sudoUser string) error {
	if sudoUser != "" && sudoUser == user {
		return fmt.Errorf("offscreen user %q cannot be the same as SUDO_USER", user)
	}
	if uid < 500 {
		return fmt.Errorf("refusing system account %q (uid=%d < 500)", user, uid)
	}
	return nil
}

func ValidateOpenSSHPublicKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("public key is empty")
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return "", errors.New("public key must be a single line")
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return "", errors.New("incomplete OpenSSH public key")
	}
	keyType := fields[0]
	if !strings.HasPrefix(keyType, "ssh-") && !strings.HasPrefix(keyType, "ecdsa-sha2-") && !strings.HasPrefix(keyType, "sk-") {
		return "", fmt.Errorf("unsupported OpenSSH public key type %q (options prefix not allowed)", keyType)
	}
	decoded, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil || len(decoded) < 16 {
		return "", errors.New("invalid base64 key material in OpenSSH public key")
	}
	return trimmed, nil
}

func ParseDSCLHomeDir(output string) (string, error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(trimmed, "NFSHomeDirectory:"); ok {
			val := strings.TrimSpace(after)
			if val == "" && i+1 < len(lines) {
				val = strings.TrimSpace(lines[i+1])
			}
			if !filepath.IsAbs(val) || val == "/" {
				return "", fmt.Errorf("invalid home directory from dscl: %q", val)
			}
			return val, nil
		}
	}
	return "", errors.New("NFSHomeDirectory not found in dscl output")
}

func lookupUserHomeAndGID(user string) (int, int, string, error) {
	uid, err := LookupUserID(user)
	if err != nil {
		return 0, 0, "", err
	}
	gidOut, err := exec.Command("/usr/bin/id", "-g", user).Output()
	if err != nil {
		return 0, 0, "", fmt.Errorf("lookup gid for %q: %w", user, err)
	}
	gid, err := strconv.Atoi(strings.TrimSpace(string(gidOut)))
	if err != nil {
		return 0, 0, "", fmt.Errorf("invalid gid for %q: %w", user, err)
	}
	dsclOut, err := exec.Command("/usr/bin/dscl", ".", "-read", "/Users/"+user, "NFSHomeDirectory").Output()
	if err != nil {
		return 0, 0, "", fmt.Errorf("lookup home directory for %q: %w", user, err)
	}
	homeDir, err := ParseDSCLHomeDir(string(dsclOut))
	if err != nil {
		return 0, 0, "", err
	}
	return uid, gid, homeDir, nil
}

func readRegularFileNoFollow(path string) (string, bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return "", false, fmt.Errorf("refusing symlink %s", path)
		}
		return "", false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("refusing non-regular file %s", path)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return "", false, err
	}
	return string(raw), true, nil
}

func isOpenSSHKeyType(token string) bool {
	return strings.HasPrefix(token, "ssh-") || strings.HasPrefix(token, "ecdsa-sha2-") || strings.HasPrefix(token, "sk-")
}

func parseAuthorizedKeyLine(line string) (options, keyType, keyBlob string, ok bool) {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "#") {
		return "", "", "", false
	}
	fields := strings.Fields(s)
	if len(fields) >= 2 && isOpenSSHKeyType(fields[0]) {
		return "", fields[0], fields[1], true
	}
	inQuotes := false
	escaped := false
	splitIdx := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inQuotes {
			escaped = true
			continue
		}
		if c == '"' {
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && (c == ' ' || c == '\t') {
			splitIdx = i
			break
		}
	}
	if splitIdx <= 0 {
		return "", "", "", false
	}
	restFields := strings.Fields(s[splitIdx:])
	if len(restFields) < 2 || !isOpenSSHKeyType(restFields[0]) {
		return "", "", "", false
	}
	return s[:splitIdx], restFields[0], restFields[1], true
}

func InstallAuthorizedKeyFile(homeDir, rawPubKey string, uid, gid int, chownFn func(string, int, int) error) (string, error) {
	pubKey, err := ValidateOpenSSHPublicKey(rawPubKey)
	if err != nil {
		return "", err
	}
	pubFields := strings.Fields(pubKey)
	wantType, wantBlob := pubFields[0], pubFields[1]

	homeInfo, err := os.Lstat(homeDir)
	if err != nil || homeInfo.Mode()&os.ModeSymlink != 0 || !homeInfo.IsDir() {
		return "", fmt.Errorf("target home directory not ready: %s", homeDir)
	}

	sshDir := filepath.Join(homeDir, ".ssh")
	if info, err := os.Lstat(sshDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("refusing non-directory or symlink %s", sshDir)
		}
	} else if os.IsNotExist(err) {
		if err := os.Mkdir(sshDir, 0o700); err != nil {
			return "", fmt.Errorf("create %s: %w", sshDir, err)
		}
	} else {
		return "", err
	}
	if err := os.Chmod(sshDir, 0o700); err != nil {
		return "", err
	}
	if chownFn != nil {
		if err := chownFn(sshDir, uid, gid); err != nil {
			return "", err
		}
	}

	authPath := filepath.Join(sshDir, "authorized_keys")
	existing, exists, err := readRegularFileNoFollow(authPath)
	if err != nil {
		return "", err
	}

	entry := loopbackAuthorizedKeyOption + " " + pubKey
	var outLines []string
	hasRestricted := false
	upgradedBare := false
	changed := false

	if exists && strings.TrimSpace(existing) != "" {
		rawLines := strings.Split(strings.TrimRight(existing, "\r\n"), "\n")
		for _, line := range rawLines {
			opts, kt, kb, parsed := parseAuthorizedKeyLine(line)
			if parsed && kt == wantType && kb == wantBlob && strings.Contains(opts, loopbackAuthorizedKeyOption) {
				hasRestricted = true
				break
			}
		}
		for _, line := range rawLines {
			opts, kt, kb, parsed := parseAuthorizedKeyLine(line)
			if !parsed || kt != wantType || kb != wantBlob {
				outLines = append(outLines, line)
				continue
			}
			if opts == "" {
				upgradedBare = true
				changed = true
				if !hasRestricted {
					outLines = append(outLines, loopbackAuthorizedKeyOption+" "+strings.TrimSpace(line))
					hasRestricted = true
				}
				continue
			}
			outLines = append(outLines, line)
		}
	}

	if !hasRestricted {
		outLines = append(outLines, entry)
		changed = true
	}

	if !changed {
		if err := os.Chmod(authPath, 0o600); err != nil {
			return "", err
		}
		if chownFn != nil {
			if err := chownFn(authPath, uid, gid); err != nil {
				return "", err
			}
		}
		return "ok", nil
	}

	status := "added"
	if upgradedBare {
		status = "restricted"
	}

	next := strings.Join(outLines, "\n") + "\n"
	tmp, err := os.CreateTemp(sshDir, ".authorized_keys.tmp.*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.WriteString(next); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if chownFn != nil {
		if err := chownFn(tmpPath, uid, gid); err != nil {
			return "", err
		}
	}
	if err := os.Rename(tmpPath, authPath); err != nil {
		return "", err
	}
	cleanup = false
	return status, nil
}

func addUserToExistingAccessGroup(group, user string) (bool, error) {
	if err := exec.Command("/usr/bin/dscl", ".", "-read", "/Groups/"+group).Run(); err != nil {
		return false, nil
	}
	out, err := exec.Command("/usr/sbin/dseditgroup", "-o", "edit", "-a", user, "-t", "user", group).CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("add %s to %s: %w (%s)", user, group, err, strings.TrimSpace(string(out)))
	}
	return true, nil
}

func RunPrivilegedInit(opts privilegedInitOptions) int {
	if runtime.GOOS != "darwin" {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: aquarun init --privileged requires macOS")
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "[aquarun] ERROR: --privileged must be run with sudo")
		return 2
	}
	if opts.User == "" {
		fmt.Fprintln(os.Stderr, "Usage: sudo aquarun init --privileged --user <name> [--ssh-pubkey <path>] [--skip-xcuitest] [--skip-power]")
		return 2
	}
	if err := ValidateUsername(opts.User); err != nil {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: %v\n", err)
		return 2
	}
	sudoUser := strings.TrimSpace(os.Getenv("SUDO_USER"))
	if sudoUser != "" && sudoUser == opts.User {
		fmt.Fprintf(os.Stderr, "[aquarun] ERROR: offscreen user %q cannot be the same as SUDO_USER\n", opts.User)
		return 2
	}

	fmt.Printf("== aquarun init --privileged (target user: %s) ==\n", opts.User)

	uid, err := LookupUserID(opts.User)
	if err != nil {
		if !isTerminal(os.Stdin) {
			fmt.Fprintf(os.Stderr, "[1/4] ERROR: user %q does not exist and stdin is not a TTY; run in an interactive terminal or create %q in System Settings -> Users & Groups.\n", opts.User, opts.User)
			return 1
		}
		fmt.Printf("[1/4] Creating local administrator user %q (you will be prompted securely for credentials)...\n", opts.User)
		cmd := exec.Command("/usr/sbin/sysadminctl", "interactive", "-addUser", opts.User, "-fullName", opts.User, "-password", "-", "-admin")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		_ = cmd.Run()
		uid, err = LookupUserID(opts.User)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[1/4] ERROR: user %q still not found after sysadminctl; create it in System Settings -> Users & Groups and re-run.\n", opts.User)
			return 1
		}
		fmt.Printf("[1/4] Created macOS user %s (uid=%d)\n", opts.User, uid)
	} else {
		fmt.Printf("[1/4] Found macOS user %s (uid=%d)\n", opts.User, uid)
	}

	if err := ValidatePrivilegedTargetUID(opts.User, uid, sudoUser); err != nil {
		fmt.Fprintf(os.Stderr, "[1/4] ERROR: %v\n", err)
		return 2
	}

	u, g, homeDir, hErr := lookupUserHomeAndGID(opts.User)
	if strings.TrimSpace(opts.SSHPubKey) != "" {
		rawPub, rErr := os.ReadFile(opts.SSHPubKey)
		if rErr != nil {
			fmt.Fprintf(os.Stderr, "[2/4] ERROR: read public key %s: %v\n", opts.SSHPubKey, rErr)
			return 1
		}
		if hErr != nil {
			fmt.Fprintf(os.Stderr, "[2/4] ERROR: %v\n", hErr)
			return 1
		}
		st, kErr := InstallAuthorizedKeyFile(homeDir, string(rawPub), u, g, os.Chown)
		if kErr != nil {
			fmt.Fprintf(os.Stderr, "[2/4] ERROR: install authorized_keys: %v\n", kErr)
			return 1
		}
		fmt.Printf("[2/4] Authorized loopback-only SSH key in %s/.ssh/authorized_keys (%s)\n", homeDir, st)
	} else {
		fmt.Println("[2/4] Skipped SSH key authorization (no --ssh-pubkey provided)")
	}
	for _, grp := range []string{"com.apple.access_ssh", "com.apple.access_screensharing"} {
		if added, gErr := addUserToExistingAccessGroup(grp, opts.User); gErr != nil {
			fmt.Fprintf(os.Stderr, "      WARN: %v\n", gErr)
		} else if added {
			fmt.Printf("      Added %s to %s\n", opts.User, grp)
		}
	}
	if hErr == nil {
		if ssErr := privilegedScreensaverFn(u, g, homeDir); ssErr != nil {
			fmt.Fprintf(os.Stderr, "      WARN: %v\n", ssErr)
		} else {
			fmt.Printf("      Disabled screensaver auto-lock for %s (idleTime=0)\n", opts.User)
		}
	}

	if opts.SkipXCUITest {
		fmt.Println("[3/4] Skipped XCUITest switches (--skip-xcuitest)")
	} else {
		if !isDevToolsSecurityEnabled() {
			if out, dErr := exec.Command("/usr/sbin/DevToolsSecurity", "-enable").CombinedOutput(); dErr != nil {
				fmt.Fprintf(os.Stderr, "[3/4] WARN: DevToolsSecurity -enable failed: %v (%s)\n", dErr, strings.TrimSpace(string(out)))
			} else {
				fmt.Println("[3/4] Enabled DevToolsSecurity")
			}
		} else {
			fmt.Println("[3/4] DevToolsSecurity already enabled")
		}
		if !isAutomationModeEnabled() {
			if out, aErr := exec.Command("/usr/bin/automationmodetool", "enable-automationmode-without-authentication").CombinedOutput(); aErr != nil {
				fmt.Fprintf(os.Stderr, "      WARN: automationmodetool failed: %v (%s)\n", aErr, strings.TrimSpace(string(out)))
			} else {
				fmt.Println("      Enabled non-interactive Automation Mode")
			}
		} else {
			fmt.Println("      Automation Mode already enabled")
		}
		applyPrivilegedXcodeFirstLaunch(os.Stdout, os.Stderr)
	}

	applyPrivilegedPowerSetting(opts.SkipPower, os.Stdout, os.Stderr)

	fmt.Println("\nPrivileged setup complete. Re-run 'aquarun init --non-interactive' (or 'aquarun connect --save-keychain') as your normal user.")
	return 0
}
