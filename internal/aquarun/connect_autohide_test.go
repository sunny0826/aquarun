package aquarun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestOsascriptBoundedTimeout(t *testing.T) {
	start := time.Now()
	err := runCommandWithTimeout(150*time.Millisecond, "/bin/sleep", "30")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error for long-running command")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded error, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("bounded command did not return promptly: elapsed=%s", elapsed)
	}

	if runtime.GOOS != "darwin" {
		t.Skip("osascript requires macOS")
	}
	if _, statErr := os.Stat("/usr/bin/osascript"); statErr != nil {
		t.Skip("osascript unavailable")
	}
	start = time.Now()
	err = runOsascriptWithTimeout(300*time.Millisecond, "-e", "delay 30")
	elapsed = time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error for hanging osascript")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded from osascript, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("osascript was not bounded: elapsed=%s", elapsed)
	}
}

func TestDefaultHideScreenSharingAppUsesBoundedTimeout(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("osascript hide requires macOS")
	}
	if osascriptTimeout < 3*time.Second || osascriptTimeout > 5*time.Second {
		t.Fatalf("osascriptTimeout out of bounded range: %s", osascriptTimeout)
	}
	prevRun := osascriptRunFn
	defer func() { osascriptRunFn = prevRun }()

	var gotTimeout time.Duration
	var gotArgs []string
	osascriptRunFn = func(timeout time.Duration, args ...string) error {
		gotTimeout = timeout
		gotArgs = append([]string{}, args...)
		return fmt.Errorf("osascript timed out after %s: %w", timeout, context.DeadlineExceeded)
	}
	err := defaultHideScreenSharingApp()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout error propagation, got %v", err)
	}
	if gotTimeout != osascriptTimeout {
		t.Fatalf("hide timeout=%s want %s", gotTimeout, osascriptTimeout)
	}
	if len(gotArgs) != 2 || gotArgs[0] != "-e" {
		t.Fatalf("unexpected osascript args: %v", gotArgs)
	}
	if !strings.Contains(gotArgs[1], "System Events") || !strings.Contains(gotArgs[1], "Screen Sharing") {
		t.Fatalf("unexpected hide script: %q", gotArgs[1])
	}

	osascriptRunFn = func(timeout time.Duration, args ...string) error { return nil }
	if err := defaultHideScreenSharingApp(); err != nil {
		t.Fatalf("expected nil hide error on success, got %v", err)
	}
}

func TestWatchdogNotificationOsascriptUsesBoundedTimeout(t *testing.T) {
	prevRun := osascriptRunFn
	defer func() { osascriptRunFn = prevRun }()

	calls := 0
	var gotTimeout time.Duration
	var gotArgs []string
	osascriptRunFn = func(timeout time.Duration, args ...string) error {
		calls++
		gotTimeout = timeout
		gotArgs = append([]string{}, args...)
		return nil
	}
	engine := &WatchdogEngine{}
	engine.sendNotification(RunnerView{ID: "demo", Mode: RunnerModeHost}, "locked detail")
	if calls != 1 {
		t.Fatalf("expected one osascript notification call, got %d", calls)
	}
	if gotTimeout != osascriptTimeout {
		t.Fatalf("notification timeout=%s want %s", gotTimeout, osascriptTimeout)
	}
	if !strings.Contains(strings.Join(gotArgs, " "), "display notification") {
		t.Fatalf("unexpected notification args: %v", gotArgs)
	}
}

func setupConnectStubEnv(t *testing.T, uid int) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	ioreg := fmt.Sprintf(`#!/bin/sh
echo '<plist version="1.0"><dict><key>IOConsoleUsers</key><array><dict><key>kCGSSessionUserIDKey</key><integer>%d</integer><key>kCGSessionLoginDoneKey</key><true/><key>CGSSessionScreenIsLocked</key><false/></dict></array></dict></plist>'
`, uid)
	scripts := map[string]string{
		"ioreg": ioreg,
		"ssh":   "#!/bin/sh\nexit 0\n",
		"open":  "#!/bin/sh\nexit 0\n",
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func connectWithCapturedStderr(t *testing.T, opts connectOptions, out io.Writer) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldErr := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = oldErr }()
	rc := connectVirtualDesktopWithOptions(opts, out)
	_ = w.Close()
	raw, _ := io.ReadAll(r)
	_ = r.Close()
	return rc, string(raw)
}

func TestConnectAutoHideDegradationAndSuccessPaths(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("aquarun connect requires macOS")
	}
	uid, err := LookupUserID("daemon")
	if err != nil || uid == os.Getuid() {
		t.Skip("daemon user fixture unavailable")
	}
	setupConnectStubEnv(t, uid)

	prevTCP := tcpListeningFn
	prevHide := hideScreenSharingFn
	prevKeychain := keychainHasFn
	defer func() {
		tcpListeningFn = prevTCP
		hideScreenSharingFn = prevHide
		keychainHasFn = prevKeychain
	}()
	tcpListeningFn = func(int) bool { return true }
	keychainHasFn = func(string) bool { return false }

	t.Run("normal_hide", func(t *testing.T) {
		hideCalls := 0
		hideScreenSharingFn = func() error {
			hideCalls++
			return nil
		}
		var out bytes.Buffer
		rc, errText := connectWithCapturedStderr(t, connectOptions{User: "daemon", Port: defaultVNCTunnelPort, WaitSeconds: 5, Window: true}, &out)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, errText)
		}
		if hideCalls != 1 {
			t.Fatalf("expected one hide call, got %d", hideCalls)
		}
		if !strings.Contains(out.String(), "Connected and hid Screen Sharing!") {
			t.Fatalf("missing hide success message: %s", out.String())
		}

		hideCalls = 0
		hideScreenSharingFn = func() error {
			hideCalls++
			return errors.New("must not hide when keep-window is set")
		}
		out.Reset()
		rc, errText = connectWithCapturedStderr(t, connectOptions{User: "daemon", Port: defaultVNCTunnelPort, WaitSeconds: 5, Window: true, KeepWindow: true}, &out)
		if rc != 0 {
			t.Fatalf("expected rc=0 with --keep-window, got %d (stderr=%s)", rc, errText)
		}
		if hideCalls != 0 {
			t.Fatalf("expected zero hide calls with --keep-window, got %d", hideCalls)
		}
		if !strings.Contains(out.String(), "Connected! user=daemon") {
			t.Fatalf("missing connected message: %s", out.String())
		}
	})

	for _, tc := range []struct {
		name    string
		hideErr error
	}{
		{name: "timeout", hideErr: fmt.Errorf("osascript timed out after %s: %w", osascriptTimeout, context.DeadlineExceeded)},
		{name: "failure", hideErr: errors.New("osascript exited 1")},
	} {
		t.Run("degraded_"+tc.name, func(t *testing.T) {
			hideCalls := 0
			hideScreenSharingFn = func() error {
				hideCalls++
				return tc.hideErr
			}
			var out bytes.Buffer
			rc, errText := connectWithCapturedStderr(t, connectOptions{User: "daemon", Port: defaultVNCTunnelPort, WaitSeconds: 5, Window: true}, &out)
			if rc != 0 {
				t.Fatalf("expected rc=0 after auto-hide %s, got %d (stderr=%s)", tc.name, rc, errText)
			}
			if hideCalls != 1 {
				t.Fatalf("expected one hide call, got %d", hideCalls)
			}
			if !strings.Contains(out.String(), "Connected! user=daemon") {
				t.Fatalf("missing degraded connected message: %s", out.String())
			}
			for _, needle := range []string{"auto-hide did not take effect", "Cmd+H", "--save-keychain", tc.hideErr.Error()} {
				if !strings.Contains(errText, needle) {
					t.Fatalf("degradation hint missing %q: %s", needle, errText)
				}
			}
		})
	}
}
