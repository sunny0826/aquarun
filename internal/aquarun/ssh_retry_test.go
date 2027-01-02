package aquarun

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func shortTempHome(t *testing.T) string {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "aq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	return home
}

func createUnixSocketFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPruneStaleSSHControlSocketRemovesStaleSocket(t *testing.T) {
	home := shortTempHome(t)
	t.Setenv("HOME", home)
	sock := sshControlSocketPath(home, "e2e", "/keys/id_e2e")
	createUnixSocketFile(t, sock)

	called := 0
	removed := pruneStaleSSHControlSocket(context.Background(), "e2e", "/keys/id_e2e", func(context.Context, string, string, string) (bool, bool) {
		called++
		return false, true
	})
	if !removed {
		t.Fatalf("expected stale socket to be removed")
	}
	if called != 1 {
		t.Fatalf("expected one health check, got %d", called)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("expected socket to be gone, stat err=%v", err)
	}
}

func TestPruneStaleSSHControlSocketKeepsHealthySocket(t *testing.T) {
	home := shortTempHome(t)
	t.Setenv("HOME", home)
	sock := sshControlSocketPath(home, "e2e", "/keys/id_e2e")
	createUnixSocketFile(t, sock)

	removed := pruneStaleSSHControlSocket(context.Background(), "e2e", "/keys/id_e2e", func(context.Context, string, string, string) (bool, bool) {
		return true, true
	})
	if removed {
		t.Fatalf("expected healthy socket to be kept")
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("expected socket to remain: %v", err)
	}
}

func TestPruneStaleSSHControlSocketKeepsSocketWhenCheckIndecisive(t *testing.T) {
	home := shortTempHome(t)
	t.Setenv("HOME", home)
	sock := sshControlSocketPath(home, "e2e", "/keys/id_e2e")
	createUnixSocketFile(t, sock)

	removed := pruneStaleSSHControlSocket(context.Background(), "e2e", "/keys/id_e2e", func(context.Context, string, string, string) (bool, bool) {
		return false, false
	})
	if removed {
		t.Fatalf("expected socket to be kept when health check is indecisive")
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("expected socket to remain: %v", err)
	}
}

func TestPruneStaleSSHControlSocketIgnoresRegularFileAndMissing(t *testing.T) {
	home := shortTempHome(t)
	t.Setenv("HOME", home)
	sock := sshControlSocketPath(home, "e2e", "/keys/id_e2e")

	called := 0
	check := func(context.Context, string, string, string) (bool, bool) {
		called++
		return false, true
	}
	if pruneStaleSSHControlSocket(context.Background(), "e2e", "/keys/id_e2e", check) {
		t.Fatalf("expected false when socket is absent")
	}

	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	if pruneStaleSSHControlSocket(context.Background(), "e2e", "/keys/id_e2e", check) {
		t.Fatalf("expected regular file not to be removed")
	}
	if called != 0 {
		t.Fatalf("expected no health check for missing or non-socket paths, got %d", called)
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("expected regular file to remain: %v", err)
	}
}

func writeSSHShim(t *testing.T, checkExit int, sock, runLog string) string {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "check" ]; then
    exit %d
  fi
done
if [ -S %s ]; then
  echo "socket=present" >> %s
else
  echo "socket=absent" >> %s
fi
echo "Control socket connect(/fake/cm.sock): Connection refused"
exit 5
`, checkExit, ShellQuote(sock), ShellQuote(runLog), ShellQuote(runLog))
	path := filepath.Join(dir, "ssh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSSHRunContextPrunesStaleSocketBeforeCommandAndNeverReplays(t *testing.T) {
	home := shortTempHome(t)
	t.Setenv("HOME", home)
	sock := sshControlSocketPath(home, "e2e", "/keys/id_e2e")
	createUnixSocketFile(t, sock)
	runLog := filepath.Join(home, "runs.log")
	shimDir := writeSSHShim(t, 255, sock, runLog)
	t.Setenv("PATH", shimDir+":"+os.Getenv("PATH"))

	out, err := sshRun("e2e", "/keys/id_e2e", "append-data", nil)
	if err == nil {
		t.Fatalf("expected remote failure to propagate")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 5 {
		t.Fatalf("expected exit status 5, got %v", err)
	}
	if !strings.Contains(string(out), "Control socket connect(/fake/cm.sock): Connection refused") {
		t.Fatalf("expected remote output to be preserved, got %q", string(out))
	}
	raw, readErr := os.ReadFile(runLog)
	if readErr != nil {
		t.Fatalf("expected command to run once: %v", readErr)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected exactly one command execution, got %d: %q", len(lines), string(raw))
	}
	if lines[0] != "socket=absent" {
		t.Fatalf("expected stale socket to be pruned before dispatch, got %q", lines[0])
	}
}

func TestSSHRunContextKeepsHealthySocketAndRunsCommandOnce(t *testing.T) {
	home := shortTempHome(t)
	t.Setenv("HOME", home)
	sock := sshControlSocketPath(home, "e2e", "/keys/id_e2e")
	createUnixSocketFile(t, sock)
	runLog := filepath.Join(home, "runs.log")
	shimDir := writeSSHShim(t, 0, sock, runLog)
	t.Setenv("PATH", shimDir+":"+os.Getenv("PATH"))

	_, err := sshRun("e2e", "/keys/id_e2e", "append-data", nil)
	if err == nil {
		t.Fatalf("expected remote failure to propagate")
	}
	raw, readErr := os.ReadFile(runLog)
	if readErr != nil {
		t.Fatalf("expected command to run once: %v", readErr)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 || lines[0] != "socket=present" {
		t.Fatalf("expected one run with healthy socket present, got %q", string(raw))
	}
	if _, statErr := os.Lstat(sock); statErr != nil {
		t.Fatalf("expected healthy socket to remain: %v", statErr)
	}
}

func sshControlOptionValue(args []string, key string) (string, bool) {
	prefix := key + "="
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-o" && strings.HasPrefix(args[i+1], prefix) {
			return strings.TrimPrefix(args[i+1], prefix), true
		}
	}
	return "", false
}

func TestSSHControlArgsSecurityAndBounds(t *testing.T) {
	shortHome := shortTempHome(t)
	args := sshControlArgsForHome(shortHome, "e2e", "/keys/id_e2e_local")
	if master, ok := sshControlOptionValue(args, "ControlMaster"); !ok || master != "auto" {
		t.Fatalf("expected ControlMaster=auto in %v", args)
	}
	if persist, ok := sshControlOptionValue(args, "ControlPersist"); !ok || persist != "60" {
		t.Fatalf("expected ControlPersist=60 in %v", args)
	}
	sock, ok := sshControlOptionValue(args, "ControlPath")
	if !ok || len(sock) >= 96 || !strings.HasPrefix(sock, filepath.Join(shortHome, ".cache", "aquarun", "ssh")+string(os.PathSeparator)) {
		t.Fatalf("unexpected control socket path %q (len=%d)", sock, len(sock))
	}
	info, err := os.Stat(filepath.Dir(sock))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("control socket dir must be 0700: err=%v perm=%o", err, info.Mode().Perm())
	}
	otherKeyArgs := sshControlArgsForHome(shortHome, "e2e", "/keys/other_key")
	otherKeySock, _ := sshControlOptionValue(otherKeyArgs, "ControlPath")
	if otherKeySock == "" || otherKeySock == sock {
		t.Fatalf("distinct SSH keys must not share ControlPath: %q vs %q", sock, otherKeySock)
	}
	otherUserArgs := sshControlArgsForHome(shortHome, "e2e2", "/keys/id_e2e_local")
	otherUserSock, _ := sshControlOptionValue(otherUserArgs, "ControlPath")
	if otherUserSock == "" || otherUserSock == sock {
		t.Fatalf("distinct users must not share ControlPath: %q vs %q", sock, otherUserSock)
	}
	longHome := "/" + strings.Repeat("a", 90)
	if got := sshControlArgsForHome(longHome, "e2e", "/keys/id_e2e_local"); got != nil {
		t.Fatalf("expected nil control args when socket path exceeds limit, got %v", got)
	}
}
