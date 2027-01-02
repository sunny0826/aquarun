package aquarun

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEnsureOffscreenUnlockedNoopWhenUnlocked(t *testing.T) {
	keychainCalled := false
	unlockCalled := false
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:        "offscreen",
		IsLocked:    func(string) (bool, error) { return false, nil },
		HasKeychain: func(string) bool { keychainCalled = true; return true },
		Unlock: func(context.Context, RFBClientOptions) (bool, error) {
			unlockCalled = true
			return false, nil
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if keychainCalled || unlockCalled {
		t.Fatalf("expected no keychain or unlock calls when unlocked")
	}
}

func TestEnsureOffscreenUnlockedFailsClosedWhenLockStateUnknown(t *testing.T) {
	keychainCalled := false
	unlockCalled := false
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:        "offscreen",
		IsLocked:    func(string) (bool, error) { return false, errors.New("ioreg failed") },
		HasKeychain: func(string) bool { keychainCalled = true; return true },
		Unlock: func(context.Context, RFBClientOptions) (bool, error) {
			unlockCalled = true
			return false, nil
		},
	})
	if !errors.Is(err, errOffscreenLockStateUnknown) {
		t.Fatalf("expected errOffscreenLockStateUnknown, got %v", err)
	}
	if !strings.Contains(err.Error(), "ioreg failed") {
		t.Fatalf("expected query error detail, got %v", err)
	}
	if keychainCalled || unlockCalled {
		t.Fatalf("expected no keychain or unlock calls when lock state is unknown")
	}
}

func TestEnsureOffscreenUnlockedFailsWithoutKeychain(t *testing.T) {
	unlockCalled := false
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:        "offscreen",
		IsLocked:    func(string) (bool, error) { return true, nil },
		HasKeychain: func(string) bool { return false },
		Unlock: func(context.Context, RFBClientOptions) (bool, error) {
			unlockCalled = true
			return false, nil
		},
	})
	if !errors.Is(err, errOffscreenScreenLocked) {
		t.Fatalf("expected errOffscreenScreenLocked, got %v", err)
	}
	if !strings.Contains(err.Error(), "aquarun connect --save-keychain") {
		t.Fatalf("expected remediation hint, got %v", err)
	}
	if unlockCalled {
		t.Fatalf("expected unlock not to be called without credentials")
	}
}

func TestEnsureOffscreenUnlockedFailsWhenKeychainUnreadable(t *testing.T) {
	unlockCalled := false
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:         "offscreen",
		IsLocked:     func(string) (bool, error) { return true, nil },
		HasKeychain:  func(string) bool { return true },
		ReadKeychain: func(string) (string, error) { return "", errors.New("keychain locked") },
		Unlock: func(context.Context, RFBClientOptions) (bool, error) {
			unlockCalled = true
			return false, nil
		},
	})
	if !errors.Is(err, errOffscreenScreenLocked) {
		t.Fatalf("expected errOffscreenScreenLocked, got %v", err)
	}
	if !strings.Contains(err.Error(), "keychain locked") {
		t.Fatalf("expected keychain error detail, got %v", err)
	}
	if unlockCalled {
		t.Fatalf("expected unlock not to be called when credentials cannot be read")
	}
}

func TestEnsureOffscreenUnlockedUnlocksWithKeychain(t *testing.T) {
	locked := true
	var got RFBClientOptions
	calls := 0
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:         "offscreen",
		IsLocked:     func(string) (bool, error) { return locked, nil },
		HasKeychain:  func(string) bool { return true },
		ReadKeychain: func(string) (string, error) { return "s3cret", nil },
		Unlock: func(_ context.Context, opts RFBClientOptions) (bool, error) {
			calls++
			got = opts
			locked = false
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected one unlock call, got %d", calls)
	}
	if got.Addr != DefaultHeadlessRFBAddr || got.User != "offscreen" || got.Password != "s3cret" {
		t.Fatalf("unexpected RFB options: %+v", got)
	}
}

func TestEnsureOffscreenUnlockedFailsWhenUnlockErrors(t *testing.T) {
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:         "offscreen",
		IsLocked:     func(string) (bool, error) { return true, nil },
		HasKeychain:  func(string) bool { return true },
		ReadKeychain: func(string) (string, error) { return "s3cret", nil },
		Unlock: func(context.Context, RFBClientOptions) (bool, error) {
			return false, errors.New("rfb auth failed")
		},
	})
	if !errors.Is(err, errOffscreenScreenLocked) {
		t.Fatalf("expected errOffscreenScreenLocked, got %v", err)
	}
	if !strings.Contains(err.Error(), "rfb auth failed") {
		t.Fatalf("expected unlock error detail, got %v", err)
	}
}

func TestEnsureOffscreenUnlockedFailsWhenStillLockedAfterUnlock(t *testing.T) {
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:         "offscreen",
		IsLocked:     func(string) (bool, error) { return true, nil },
		HasKeychain:  func(string) bool { return true },
		ReadKeychain: func(string) (string, error) { return "s3cret", nil },
		Unlock: func(context.Context, RFBClientOptions) (bool, error) {
			return false, nil
		},
	})
	if !errors.Is(err, errOffscreenScreenLocked) {
		t.Fatalf("expected errOffscreenScreenLocked, got %v", err)
	}
	if !strings.Contains(err.Error(), "after headless unlock") {
		t.Fatalf("expected post-unlock lock message, got %v", err)
	}
}

func TestEnsureOffscreenUnlockedFailsClosedWhenRecheckUnknown(t *testing.T) {
	calls := 0
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:        "offscreen",
		HasKeychain: func(string) bool { return true },
		IsLocked: func(string) (bool, error) {
			calls++
			if calls == 1 {
				return true, nil
			}
			return false, errors.New("ioreg disappeared")
		},
		ReadKeychain: func(string) (string, error) { return "s3cret", nil },
		Unlock: func(context.Context, RFBClientOptions) (bool, error) {
			return true, nil
		},
	})
	if !errors.Is(err, errOffscreenLockStateUnknown) {
		t.Fatalf("expected errOffscreenLockStateUnknown, got %v", err)
	}
	if !strings.Contains(err.Error(), "after headless unlock") {
		t.Fatalf("expected post-unlock context, got %v", err)
	}
}

func TestParseIoregUserLockState(t *testing.T) {
	unlocked := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>IOConsoleUsers</key><array>
<dict><key>kCGSSessionUserNameKey</key><string>e2e</string><key>kCGSSessionUserIDKey</key><integer>502</integer><key>kCGSessionLoginDoneKey</key><true/></dict>
</array></dict></plist>`)
	locked := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>IOConsoleUsers</key><array>
<dict><key>kCGSSessionUserNameKey</key><string>e2e</string><key>kCGSSessionUserIDKey</key><integer>502</integer><key>kCGSessionLoginDoneKey</key><true/><key>CGSSessionScreenIsLocked</key><true/></dict>
</array></dict></plist>`)

	unlockedExplicit := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>IOConsoleUsers</key><array>
<dict><key>kCGSSessionUserNameKey</key><string>e2e</string><key>kCGSSessionUserIDKey</key><integer>502</integer><key>kCGSessionLoginDoneKey</key><true/><key>CGSSessionScreenIsLocked</key><false/></dict>
</array></dict></plist>`)
	if got, err := parseIoregUserLockState(unlocked, "e2e"); err != nil || got {
		t.Fatalf("expected unlocked with omitted field, got locked=%t err=%v", got, err)
	}
	if got, err := parseIoregUserLockState(unlockedExplicit, "e2e"); err != nil || got {
		t.Fatalf("expected unlocked with locked=false and loginDone=true, got locked=%t err=%v", got, err)
	}
	if got, err := parseIoregUserLockState(locked, "e2e"); err != nil || !got {
		t.Fatalf("expected locked, got locked=%t err=%v", got, err)
	}
	if _, err := parseIoregUserLockState(unlocked, "other"); err == nil {
		t.Fatalf("expected error when user is absent from console sessions")
	}
	if locked, err := parseIoregUserLockState([]byte("not xml"), "e2e"); err == nil || locked {
		t.Fatalf("expected malformed ioreg output to return locked=false with error, got locked=%t err=%v", locked, err)
	}
}

func TestParseConsoleSessionWrapsLockedSentinel(t *testing.T) {
	locked := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>IOConsoleUsers</key><array>
<dict><key>kCGSSessionUserNameKey</key><string>e2e</string><key>kCGSSessionUserIDKey</key><integer>502</integer><key>kCGSessionLoginDoneKey</key><true/><key>CGSSessionScreenIsLocked</key><true/></dict>
</array></dict></plist>`)
	err := ParseConsoleSession(locked, 502, "e2e", "alice")
	if !errors.Is(err, ErrConsoleSessionLocked) {
		t.Fatalf("expected ErrConsoleSessionLocked, got %v", err)
	}
}

func TestPrepareOffscreenRunReleasesLockOnPreflightFailure(t *testing.T) {
	sharedRoot := t.TempDir()
	_, rc, err := prepareOffscreenRun(offscreenPrepOptions{
		User:       "offscreen",
		UID:        599,
		SharedRoot: sharedRoot,
		Timeout:    5,
		Preflight: func(string) error {
			return errOffscreenScreenLocked
		},
	})
	if !errors.Is(err, errOffscreenScreenLocked) || rc != 1 {
		t.Fatalf("expected lock error rc=1, got rc=%d err=%v", rc, err)
	}
	prep, rc, err := prepareOffscreenRun(offscreenPrepOptions{
		User:       "offscreen",
		UID:        599,
		SharedRoot: sharedRoot,
		Timeout:    5,
		Preflight:  func(string) error { return nil },
	})
	if err != nil || rc != 0 || prep == nil {
		t.Fatalf("expected lock to be released after failed preflight, got rc=%d err=%v", rc, err)
	}
	prep.Release()
}

func TestPrepareOffscreenRunSkipsLockAndPreflightWhenRequested(t *testing.T) {
	preflightCalled := false
	prep, rc, err := prepareOffscreenRun(offscreenPrepOptions{
		User:          "offscreen",
		UID:           599,
		SharedRoot:    t.TempDir(),
		Timeout:       5,
		SkipLock:      true,
		SkipPreflight: true,
		Preflight: func(string) error {
			preflightCalled = true
			return errors.New("should not run")
		},
	})
	if err != nil || rc != 0 || prep == nil {
		t.Fatalf("unexpected result rc=%d err=%v", rc, err)
	}
	if preflightCalled {
		t.Fatalf("expected preflight to be skipped")
	}
	prep.Release()
}

func TestIsOffscreenPreflightError(t *testing.T) {
	if !isOffscreenPreflightError(errOffscreenScreenLocked) {
		t.Fatalf("expected locked error to be classified as preflight error")
	}
	if !isOffscreenPreflightError(errOffscreenLockStateUnknown) {
		t.Fatalf("expected unknown-state error to be classified as preflight error")
	}
	if isOffscreenPreflightError(errors.New("other")) {
		t.Fatalf("expected unrelated error not to be classified as preflight error")
	}
}

func TestRunInAquaSessionAbortsBeforeStagingWhenPreflightFails(t *testing.T) {
	sharedRoot := t.TempDir()
	sshCalled := false
	opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
		return LaunchdStatus{Loaded: true, PID: 1, State: "running"}, nil
	})
	opts.sshRunFn = func(string, string, string, []byte) ([]byte, error) {
		sshCalled = true
		return nil, nil
	}
	opts.preflightFn = func(user string) error {
		if user != "offscreen" {
			t.Fatalf("unexpected preflight user %q", user)
		}
		return errOffscreenScreenLocked
	}

	rc, err := RunInAquaSession(opts)
	if !errors.Is(err, errOffscreenScreenLocked) {
		t.Fatalf("expected errOffscreenScreenLocked, got %v", err)
	}
	if rc != 1 {
		t.Fatalf("expected rc 1, got %d", rc)
	}
	if sshCalled {
		t.Fatalf("expected no SSH staging when preflight fails")
	}
}

func TestRunInAquaSessionSkipsPreflightWhenAlreadyDone(t *testing.T) {
	sharedRoot := t.TempDir()
	preflightCalls := 0
	opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
		return LaunchdStatus{Loaded: true, PID: 1, State: "running"}, nil
	})
	opts.sshRunFn = fakeWorkerSSHRun(t, func(runDir string, _ string) {
		_ = writeExitCode(runDir+"/exit_code", 0)
	})
	opts.preflightFn = func(string) error {
		preflightCalls++
		return errors.New("preflight should not run twice")
	}
	opts.GUILockHeld = true
	opts.PreflightDone = true
	opts.Timeout = int((5 * time.Second).Seconds())

	rc, err := RunInAquaSession(opts)
	if err != nil || rc != 0 {
		t.Fatalf("expected rc 0, got rc=%d err=%v", rc, err)
	}
	if preflightCalls != 0 {
		t.Fatalf("expected preflight to be skipped, got %d calls", preflightCalls)
	}
}

func TestRunInAquaSessionRunsPreflightBeforeWorker(t *testing.T) {
	sharedRoot := t.TempDir()
	preflightCalls := 0
	opts := baseFastFailRunOptions(sharedRoot, func(context.Context, string, string, int, string) (LaunchdStatus, error) {
		return LaunchdStatus{Loaded: true, PID: 1, State: "running"}, nil
	})
	opts.sshRunFn = fakeWorkerSSHRun(t, func(runDir string, _ string) {
		_ = writeExitCode(runDir+"/exit_code", 0)
	})
	opts.preflightFn = func(string) error {
		preflightCalls++
		return nil
	}

	rc, err := RunInAquaSession(opts)
	if err != nil || rc != 0 {
		t.Fatalf("expected rc 0, got rc=%d err=%v", rc, err)
	}
	if preflightCalls != 1 {
		t.Fatalf("expected preflight to run once, got %d", preflightCalls)
	}
}

func TestEnsureOffscreenUnlockedDelegatesToWatchdogWithoutDirectDial(t *testing.T) {
	readKeychainCalled := false
	directUnlockCalled := false
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:        "offscreen",
		IsLocked:    func(string) (bool, error) { return true, nil },
		HasKeychain: func(string) bool { return true },
		ReadKeychain: func(string) (string, error) {
			readKeychainCalled = true
			return "s3cret", nil
		},
		TryWatchdogUnlock: func(context.Context, string, func(string) (bool, error)) (bool, error) {
			return true, nil
		},
		Unlock: func(context.Context, RFBClientOptions) (bool, error) {
			directUnlockCalled = true
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("expected nil error when watchdog handles unlock, got %v", err)
	}
	if readKeychainCalled || directUnlockCalled {
		t.Fatalf("expected no direct keychain/dial when watchdog handled unlock (read=%t direct=%t)", readKeychainCalled, directUnlockCalled)
	}
}

func TestEnsureOffscreenUnlockedWatchdogDefinitiveAuthErrorFailsFast(t *testing.T) {
	directUnlockCalled := false
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:        "offscreen",
		IsLocked:    func(string) (bool, error) { return true, nil },
		HasKeychain: func(string) bool { return true },
		TryWatchdogUnlock: func(context.Context, string, func(string) (bool, error)) (bool, error) {
			return true, errOffscreenScreenLocked
		},
		Unlock: func(context.Context, RFBClientOptions) (bool, error) {
			directUnlockCalled = true
			return true, nil
		},
	})
	if !errors.Is(err, errOffscreenScreenLocked) {
		t.Fatalf("expected errOffscreenScreenLocked, got %v", err)
	}
	if directUnlockCalled {
		t.Fatal("expected no direct dial after definitive watchdog auth error")
	}
}

func TestEnsureOffscreenUnlockedWatchdogFallbackUsesDirectUnlock(t *testing.T) {
	locked := true
	directUnlockCalled := false
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:         "offscreen",
		IsLocked:     func(string) (bool, error) { return locked, nil },
		HasKeychain:  func(string) bool { return true },
		ReadKeychain: func(string) (string, error) { return "s3cret", nil },
		TryWatchdogUnlock: func(context.Context, string, func(string) (bool, error)) (bool, error) {
			return false, nil
		},
		Unlock: func(context.Context, RFBClientOptions) (bool, error) {
			directUnlockCalled = true
			locked = false
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("unexpected error on fallback direct unlock: %v", err)
	}
	if !directUnlockCalled {
		t.Fatal("expected direct unlock fallback when watchdog did not handle unlock")
	}
}

func TestWaitForWatchdogHeadlessUnlockBehavior(t *testing.T) {
	now := time.Now().UTC()

	t.Run("succeeds_when_session_unlocks", func(t *testing.T) {
		checks := 0
		handled, err := waitForWatchdogHeadlessUnlock(
			context.Background(),
			"e2e",
			now,
			func(string) (bool, error) {
				checks++
				return checks < 2, nil
			},
			func(string, time.Time) (HeadlessKeepaliveStatus, bool) {
				return HeadlessKeepaliveStatus{}, false
			},
			time.Millisecond,
		)
		if !handled || err != nil {
			t.Fatalf("expected handled=true err=nil, got handled=%t err=%v", handled, err)
		}
	})

	t.Run("fails_fast_on_definitive_auth_error", func(t *testing.T) {
		handled, err := waitForWatchdogHeadlessUnlock(
			context.Background(),
			"e2e",
			now,
			func(string) (bool, error) { return true, nil },
			func(string, time.Time) (HeadlessKeepaliveStatus, bool) {
				return HeadlessKeepaliveStatus{
					State:     HeadlessStateError,
					LastError: "RFB authentication or unlock failed: SecurityResult=1",
				}, true
			},
			time.Millisecond,
		)
		if !handled || !errors.Is(err, errOffscreenScreenLocked) {
			t.Fatalf("expected handled definitive auth failure, got handled=%t err=%v", handled, err)
		}
	})

	t.Run("falls_back_on_transient_watchdog_error", func(t *testing.T) {
		handled, err := waitForWatchdogHeadlessUnlock(
			context.Background(),
			"e2e",
			now,
			func(string) (bool, error) { return true, nil },
			func(string, time.Time) (HeadlessKeepaliveStatus, bool) {
				return HeadlessKeepaliveStatus{
					State:     HeadlessStateError,
					LastError: "dial loopback RFB 127.0.0.1:5900: i/o timeout",
				}, true
			},
			time.Millisecond,
		)
		if handled || err != nil {
			t.Fatalf("expected handled=false err=nil for transient fallback, got handled=%t err=%v", handled, err)
		}
	})

	t.Run("fails_closed_when_lock_state_unknown", func(t *testing.T) {
		handled, err := waitForWatchdogHeadlessUnlock(
			context.Background(),
			"e2e",
			now,
			func(string) (bool, error) { return false, errors.New("ioreg failed") },
			nil,
			time.Millisecond,
		)
		if !handled || !errors.Is(err, errOffscreenLockStateUnknown) {
			t.Fatalf("expected errOffscreenLockStateUnknown, got handled=%t err=%v", handled, err)
		}
	})

	t.Run("watchdog_user_matching", func(t *testing.T) {
		ws := &WatchdogStatus{
			HeadlessUsers: []string{"offscreen_a", "offscreen_b"},
			HeadlessKeepalive: map[string]HeadlessKeepaliveStatus{
				"offscreen_c": {Active: true, State: HeadlessStateActive},
			},
			Runners: map[string]WatchdogRunnerState{
				"offscreen:offscreen_d:demo": {Mode: RunnerModeOffscreen, User: "offscreen_d"},
			},
		}
		for _, u := range []string{"offscreen_a", "offscreen_b", "offscreen_c", "offscreen_d"} {
			if !watchdogManagesOffscreenUser(ws, u) {
				t.Fatalf("expected user %q to be managed by watchdog", u)
			}
		}
		if watchdogManagesOffscreenUser(ws, "other") {
			t.Fatal("expected unmanaged user to return false")
		}
		if watchdogManagesOffscreenUser(ws, "") {
			t.Fatal("expected empty user to return false")
		}
		if watchdogManagesOffscreenUser(nil, "offscreen_a") {
			t.Fatal("expected nil status to return false")
		}
	})
}
