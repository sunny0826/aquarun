package aquarun

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestEnsureOffscreenUnlockedNoopWhenUnlocked(t *testing.T) {
	keychainCalled := false
	unlockCalled := false
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:        "offscreen",
		IsLocked:    func(string) bool { return false },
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

func TestEnsureOffscreenUnlockedFailsWithoutKeychain(t *testing.T) {
	unlockCalled := false
	err := ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:        "offscreen",
		IsLocked:    func(string) bool { return true },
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
		IsLocked:     func(string) bool { return true },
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
		IsLocked:     func(string) bool { return locked },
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
		IsLocked:     func(string) bool { return true },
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
		IsLocked:     func(string) bool { return true },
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
