package aquarun

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

const (
	OffscreenVNCKeychainService = "aquarun.offscreen.vnc"
	securityBinaryPath          = "/usr/bin/security"
)

var (
	keychainHasFn    = defaultHasOffscreenKeychainPassword
	keychainReadFn   = defaultReadOffscreenKeychainPassword
	keychainSaveFn   = defaultSaveOffscreenKeychainPasswordInteractive
	keychainDeleteFn = defaultDeleteOffscreenKeychainPassword
)

func HasOffscreenKeychainPassword(user string) bool {
	u := strings.TrimSpace(user)
	if u == "" {
		return false
	}
	return keychainHasFn(u)
}

func ReadOffscreenKeychainPassword(user string) (string, error) {
	u := strings.TrimSpace(user)
	if u == "" {
		return "", errors.New("offscreen user must not be empty")
	}
	return keychainReadFn(u)
}

func SaveOffscreenKeychainPasswordInteractive(user string, stdin io.Reader, stdout, stderr io.Writer) error {
	u := strings.TrimSpace(user)
	if err := ValidateUsername(u); err != nil {
		return err
	}
	return keychainSaveFn(u, stdin, stdout, stderr)
}

func DeleteOffscreenKeychainPassword(user string) error {
	u := strings.TrimSpace(user)
	if u == "" {
		return errors.New("offscreen user must not be empty")
	}
	return keychainDeleteFn(u)
}

func defaultHasOffscreenKeychainPassword(user string) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	cmd := exec.Command(securityBinaryPath, "find-generic-password", "-s", OffscreenVNCKeychainService, "-a", user)
	return cmd.Run() == nil
}

func defaultReadOffscreenKeychainPassword(user string) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", errors.New("macOS Keychain requires darwin")
	}
	out, err := exec.Command(securityBinaryPath, "find-generic-password", "-s", OffscreenVNCKeychainService, "-a", user, "-w").Output()
	if err != nil {
		return "", fmt.Errorf("read macOS Keychain item for %q (service=%s): %w", user, OffscreenVNCKeychainService, err)
	}
	pass := strings.TrimRight(string(out), "\r\n")
	for i := range out {
		out[i] = 0
	}
	if pass == "" {
		return "", fmt.Errorf("empty macOS Keychain password for %q", user)
	}
	return pass, nil
}

func defaultSaveOffscreenKeychainPasswordInteractive(user string, stdin io.Reader, stdout, stderr io.Writer) error {
	if runtime.GOOS != "darwin" {
		return errors.New("macOS Keychain requires darwin")
	}
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	if f, ok := stdin.(*os.File); ok && !isTerminal(f) {
		return errors.New("saving a Keychain password requires an interactive terminal")
	}
	cmd := exec.Command(securityBinaryPath, "add-generic-password", "-U", "-s", OffscreenVNCKeychainService, "-a", user, "-T", securityBinaryPath, "-w")
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("store password in macOS Keychain for %q: %w", user, err)
	}
	return nil
}

func defaultDeleteOffscreenKeychainPassword(user string) error {
	if runtime.GOOS != "darwin" {
		return errors.New("macOS Keychain requires darwin")
	}
	out, err := exec.Command(securityBinaryPath, "delete-generic-password", "-s", OffscreenVNCKeychainService, "-a", user).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(msg), "could not be found") {
			return nil
		}
		return fmt.Errorf("delete macOS Keychain item for %q: %w (%s)", user, err, msg)
	}
	return nil
}
