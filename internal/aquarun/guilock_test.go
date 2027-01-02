package aquarun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAcquireGUILockWaitsThenAcquires(t *testing.T) {
	root := t.TempDir()
	first, err := AcquireGUILock(context.Background(), GUILockOptions{SharedRoot: root, User: "e2e", UID: 501})
	if err != nil {
		t.Fatal(err)
	}
	var status bytes.Buffer
	type result struct {
		lock *GUILock
		err  error
	}
	done := make(chan result, 1)
	go func() {
		lock, err := AcquireGUILock(context.Background(), GUILockOptions{
			SharedRoot: root, User: "e2e", UID: 501,
			Timeout: 2 * time.Second, PollInterval: 10 * time.Millisecond, StatusWriter: &status,
		})
		done <- result{lock: lock, err: err}
	}()
	time.Sleep(60 * time.Millisecond)
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	var got result
	select {
	case got = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for queued lock")
	}
	if got.err != nil || got.lock == nil {
		t.Fatalf("queued acquire failed: lock=%v err=%v", got.lock, got.err)
	}
	msg := status.String()
	if !strings.Contains(msg, "Waiting for GUI session lock") || !strings.Contains(msg, "Acquired GUI session lock") {
		t.Fatalf("unexpected status output: %q", msg)
	}
	if err := got.lock.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestEnvBool(t *testing.T) {
	cases := map[string]bool{"1": true, "true": true, "TRUE": true, "yes": true, "Yes": true, "0": false, "false": false, "no": false, "": false, "on": false}
	for raw, want := range cases {
		t.Setenv("AQUARUN_TEST_BOOL", raw)
		if got := envBool("AQUARUN_TEST_BOOL"); got != want {
			t.Fatalf("envBool(%q)=%t want %t", raw, got, want)
		}
	}
}

func TestGUILockHelperProcess(t *testing.T) {
	if os.Getenv("AQUARUN_GUILOCK_HELPER") != "1" {
		return
	}
	root := os.Getenv("AQUARUN_GUILOCK_ROOT")
	uid, err := strconv.Atoi(os.Getenv("AQUARUN_GUILOCK_UID"))
	if err != nil {
		os.Exit(2)
	}
	user := os.Getenv("AQUARUN_GUILOCK_USER")
	lock, err := AcquireGUILock(context.Background(), GUILockOptions{
		SharedRoot: root, User: user, UID: uid,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper acquire failed: %v\n", err)
		os.Exit(3)
	}
	defer lock.Release()
	fmt.Printf("LOCKED:%d\n", os.Getpid())
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	os.Exit(0)
}

func startGUILockHelper(t *testing.T, root, user string, uid int) (*exec.Cmd, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestGUILockHelperProcess$")
	cmd.Env = append(os.Environ(),
		"AQUARUN_GUILOCK_HELPER=1",
		"AQUARUN_GUILOCK_ROOT="+root,
		"AQUARUN_GUILOCK_USER="+user,
		"AQUARUN_GUILOCK_UID="+strconv.Itoa(uid),
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	lineCh := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		lineCh <- strings.TrimSpace(line)
	}()
	select {
	case line := <-lineCh:
		pidStr, ok := strings.CutPrefix(line, "LOCKED:")
		if !ok {
			t.Fatalf("unexpected helper output: %q", line)
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid <= 0 {
			t.Fatalf("invalid helper pid %q", pidStr)
		}
		return cmd, pid
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for helper to acquire GUI lock")
		return nil, 0
	}
}

func TestGUILockCrossProcessDifferentUIDConcurrent(t *testing.T) {
	root := t.TempDir()
	_, _ = startGUILockHelper(t, root, "e2e1", 502)

	start := time.Now()
	lock, err := AcquireGUILock(context.Background(), GUILockOptions{
		SharedRoot: root, User: "e2e2", UID: 503,
		Timeout: 2 * time.Second, PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("different UID must not block: %v", err)
	}
	defer lock.Release()
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("different UID lock unexpectedly slow: %v", elapsed)
	}
}

func TestGUILockCrossProcessSIGKILLAutoReleases(t *testing.T) {
	root := t.TempDir()
	cmd, helperPID := startGUILockHelper(t, root, "e2e1", 502)

	var status bytes.Buffer
	type res struct {
		lock *GUILock
		err  error
	}
	done := make(chan res, 1)
	go func() {
		lock, err := AcquireGUILock(context.Background(), GUILockOptions{
			SharedRoot: root, User: "e2e1", UID: 502,
			Timeout: 5 * time.Second, PollInterval: 15 * time.Millisecond, StatusWriter: &status,
		})
		done <- res{lock: lock, err: err}
	}()

	time.Sleep(80 * time.Millisecond)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL helper: %v", err)
	}
	_ = cmd.Wait()

	var got res
	select {
	case got = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for lock after SIGKILL")
	}
	if got.err != nil || got.lock == nil {
		t.Fatalf("acquire after SIGKILL failed: lock=%v err=%v", got.lock, got.err)
	}
	defer got.lock.Release()

	msg := status.String()
	wantHolder := fmt.Sprintf("held by pid=%d", helperPID)
	if !strings.Contains(msg, wantHolder) || !strings.Contains(msg, "Acquired GUI session lock") {
		t.Fatalf("expected queue status with %q, got %q", wantHolder, msg)
	}
	raw, err := os.ReadFile(got.lock.Path())
	if err != nil {
		t.Fatal(err)
	}
	var meta GUILockMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.PID != os.Getpid() || meta.UID != 502 {
		t.Fatalf("lock meta not updated after takeover: %+v", meta)
	}
}

func TestAcquireGUILockFallbackIgnoresTMPDIR(t *testing.T) {
	root := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(root, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(filepath.Join("/tmp", "aquarun-gui-12345.lock")) }()
	opts := GUILockOptions{UID: 12345, SharedRoot: root, Timeout: 80 * time.Millisecond, PollInterval: 10 * time.Millisecond, StatusWriter: io.Discard}
	t.Setenv("TMPDIR", t.TempDir())
	first, err := AcquireGUILock(context.Background(), opts)
	if err != nil {
		t.Fatalf("first fallback acquire: %v", err)
	}
	defer first.Release()
	if first.Path() != filepath.Join("/tmp", "aquarun-gui-12345.lock") {
		t.Fatalf("fallback lock path=%q", first.Path())
	}
	t.Setenv("TMPDIR", t.TempDir())
	second, err := AcquireGUILock(context.Background(), opts)
	if second != nil {
		defer second.Release()
	}
	if !errors.Is(err, ErrGUILockTimeout) {
		t.Fatalf("same UID with different TMPDIR must share the fallback lock: acquired=%t err=%v", second != nil, err)
	}
}
