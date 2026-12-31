package aquarun

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestAcquireRFBUnlockLockExclusivePermsAndInodeRetention(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "ignored-tmp"))

	if _, err := AcquireRFBUnlockLock(context.Background(), "../bad"); err == nil {
		t.Fatal("expected invalid username to be rejected")
	}

	first, err := AcquireRFBUnlockLock(context.Background(), "e2e")
	if err != nil {
		t.Fatalf("AcquireRFBUnlockLock first: %v", err)
	}
	wantPath := filepath.Join(home, ".local", "share", "aquarun", "locks", "rfb-unlock-e2e.lock")
	if first.Path() != wantPath {
		t.Fatalf("expected lock path %q, got %q", wantPath, first.Path())
	}
	dirInfo, err := os.Stat(filepath.Dir(wantPath))
	if err != nil {
		t.Fatalf("stat lock dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("expected lock dir perm 0700, got %04o", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(wantPath)
	if err != nil {
		t.Fatalf("stat lock file: %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected lock file perm 0600, got %04o", fileInfo.Mode().Perm())
	}
	raw, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read lock metadata: %v", err)
	}
	var meta RFBUnlockLockMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("unmarshal lock metadata: %v", err)
	}
	if meta.PID != os.Getpid() || meta.User != "e2e" {
		t.Fatalf("unexpected lock metadata: %+v", meta)
	}

	otherUserLock, err := AcquireRFBUnlockLock(context.Background(), "e2e2")
	if err != nil {
		t.Fatalf("different user must not be blocked: %v", err)
	}
	_ = otherUserLock.Release()

	timeoutCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if _, err := AcquireRFBUnlockLock(timeoutCtx, "e2e"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded while locked, got %v", err)
	}

	firstStat := fileInfo.Sys().(*syscall.Stat_t)
	if err := first.Release(); err != nil {
		t.Fatalf("Release first: %v", err)
	}
	afterReleaseInfo, err := os.Stat(wantPath)
	if err != nil {
		t.Fatalf("lock file must remain on disk after release: %v", err)
	}
	afterReleaseStat := afterReleaseInfo.Sys().(*syscall.Stat_t)
	if firstStat.Ino != afterReleaseStat.Ino {
		t.Fatalf("lock inode changed across release: %d -> %d", firstStat.Ino, afterReleaseStat.Ino)
	}

	second, err := AcquireRFBUnlockLock(context.Background(), "e2e")
	if err != nil {
		t.Fatalf("AcquireRFBUnlockLock after release: %v", err)
	}
	_ = second.Release()
}

func TestRFBUnlockSerializesConcurrentKeepaliveAndPreflight(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	srv := startMockAppleRFBServer(t, "offscreen_sync", "Pass!99", true, true)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	firstLocked := make(chan struct{})
	releaseGate := make(chan struct{})
	var firstOnce sync.Once

	keepalive := NewRFBKeepaliveManager(nil)
	keepalive.Addr = srv.addr()
	keepalive.HasKeychainFn = func(string) bool { return true }
	keepalive.ReadKeychainFn = func(string) (string, error) { return "Pass!99", nil }
	keepalive.IsLockedFn = func(string) bool { return srv.locked.Load() }
	keepalive.UnlockLockFn = func(lctx context.Context, user string) (*RFBUnlockLock, error) {
		l, err := AcquireRFBUnlockLock(lctx, user)
		if err != nil {
			return nil, err
		}
		firstOnce.Do(func() { close(firstLocked) })
		<-releaseGate
		return l, nil
	}

	var keepaliveStatuses map[string]HeadlessKeepaliveStatus
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		keepaliveStatuses = keepalive.EnsureUsers(ctx, []string{"offscreen_sync"})
	}()

	<-firstLocked

	preflightDone := make(chan error, 1)
	go func() {
		_, err := unlockOffscreenHeadless(ctx, RFBClientOptions{
			Addr:           srv.addr(),
			User:           "offscreen_sync",
			Password:       "Pass!99",
			ClickHoldoff:   10 * time.Millisecond,
			PostClickDelay: 10 * time.Millisecond,
			KeyDelay:       1 * time.Millisecond,
			UnlockWait:     2 * time.Second,
			IsLockedFn:     func(string) bool { return srv.locked.Load() },
		})
		preflightDone <- err
	}()

	select {
	case err := <-preflightDone:
		t.Fatalf("preflight returned before keepalive released unlock lock: %v", err)
	case <-time.After(120 * time.Millisecond):
	}

	close(releaseGate)
	wg.Wait()
	defer keepalive.CloseAll()

	if err := <-preflightDone; err != nil {
		t.Fatalf("preflight failed after keepalive unlock: %v", err)
	}
	if !keepaliveStatuses["offscreen_sync"].Active {
		t.Fatalf("expected active keepalive after serialized unlock, got %+v", keepaliveStatuses)
	}
	if srv.locked.Load() {
		t.Fatal("expected offscreen session to be unlocked")
	}
	if dials := srv.dialCount.Load(); dials != 1 {
		t.Fatalf("expected exactly 1 RFB dial (preflight skips redial after lock recheck), got %d", dials)
	}
}

func TestHeadlessRFBUnlockClearsStalePasswordInput(t *testing.T) {
	srv := startMockAppleRFBServer(t, "e2e", "Fresh#42", true, true)
	srv.mu.Lock()
	srv.typedRunes = []rune("stale-garbled-text")
	srv.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := DialHeadlessRFB(ctx, RFBClientOptions{
		Addr:     srv.addr(),
		User:     "e2e",
		Password: "Fresh#42",
	})
	if err != nil {
		t.Fatalf("DialHeadlessRFB: %v", err)
	}
	defer client.Close()

	unlocked, err := client.UnlockIfLocked(ctx, RFBClientOptions{
		User:           "e2e",
		Password:       "Fresh#42",
		ClickHoldoff:   10 * time.Millisecond,
		PostClickDelay: 10 * time.Millisecond,
		KeyDelay:       1 * time.Millisecond,
		UnlockWait:     2 * time.Second,
		IsLockedFn:     func(string) bool { return srv.locked.Load() },
	})
	if err != nil || !unlocked {
		t.Fatalf("expected stale input to be cleared and unlock to succeed, got unlocked=%t err=%v", unlocked, err)
	}
	if !srv.gotClearField.Load() {
		t.Fatal("expected Cmd+A + BackSpace field clear before typing password")
	}
	srv.mu.Lock()
	typed := string(srv.typedRunes)
	srv.mu.Unlock()
	if typed != "Fresh#42" {
		t.Fatalf("expected clean password %q after clear, got %q", "Fresh#42", typed)
	}
}

func TestWatchdogPublishesStartupStateAndHandlesEarlySIGUSR1(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "watchdog-state.json")

	connectEntered := make(chan struct{})
	releaseConnect := make(chan struct{})
	var enterOnce sync.Once
	ticks := make(chan struct{}, 4)

	k := NewRFBKeepaliveManager(nil)
	k.HasKeychainFn = func(string) bool { return true }
	k.ReadKeychainFn = func(string) (string, error) { return "secret", nil }
	k.IsLockedFn = func(string) bool { return false }
	k.ConnectFn = func(context.Context, RFBClientOptions) (RFBKeepaliveSession, bool, error) {
		enterOnce.Do(func() {
			close(connectEntered)
			<-releaseConnect
		})
		return newFakeRFBSession(), false, nil
	}

	e := &WatchdogEngine{
		Manager:      &RunnerManager{Config: Config{User: "offscreen_probe"}},
		AquaWatchdog: true,
		StatePath:    statePath,
		EventsPath:   filepath.Join(dir, "events.jsonl"),
		LogWriter:    io.Discard,
		RFBKeepalive: k,
		Interval:     time.Hour,
		ScanRunnersFn: func() ([]RunnerView, []string, error) {
			ticks <- struct{}{}
			return nil, nil, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx, false) }()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case <-connectEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial Step connect")
	}

	st, err := ReadWatchdogState(statePath)
	if err != nil {
		t.Fatalf("expected startup state before initial Step completes: %v", err)
	}
	if st.PID != os.Getpid() || st.BinaryVersion != Version || !st.AquaWatchdogEnabled {
		t.Fatalf("unexpected startup watchdog state: %+v", st)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGUSR1); err != nil {
		t.Fatalf("early SIGUSR1 during startup failed: %v", err)
	}
	close(releaseConnect)

	for i := range 2 {
		select {
		case <-ticks:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for tick %d after early SIGUSR1", i+1)
		}
	}
}
