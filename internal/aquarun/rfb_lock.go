package aquarun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const rfbUnlockLockPollInterval = 50 * time.Millisecond

type RFBUnlockLockMeta struct {
	PID        int    `json:"pid"`
	User       string `json:"user"`
	AcquiredAt string `json:"acquired_at"`
}

type RFBUnlockLock struct {
	file     *os.File
	path     string
	released bool
}

func RFBUnlockLockPath(homeDir, user string) (string, error) {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		return "", errors.New("home directory is empty for RFB unlock lock")
	}
	u := strings.TrimSpace(user)
	if err := ValidateUsername(u); err != nil {
		return "", fmt.Errorf("invalid RFB unlock lock user %q: %w", user, err)
	}
	dir := filepath.Join(home, ".local", "share", "aquarun", "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create RFB unlock lock dir %s: %w", dir, err)
	}
	_ = os.Chmod(dir, 0o700)
	return filepath.Join(dir, fmt.Sprintf("rfb-unlock-%s.lock", u)), nil
}

func AcquireRFBUnlockLock(ctx context.Context, user string) (*RFBUnlockLock, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return nil, fmt.Errorf("resolve home directory for RFB unlock lock: %w", err)
	}
	return acquireRFBUnlockLockAt(ctx, home, user)
}

func acquireRFBUnlockLockAt(ctx context.Context, homeDir, user string) (*RFBUnlockLock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	path, err := RFBUnlockLockPath(homeDir, user)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open RFB unlock lock %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)

	for {
		lockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if lockErr == nil {
			break
		}
		if !isFlockWouldBlock(lockErr) {
			_ = f.Close()
			return nil, fmt.Errorf("flock RFB unlock lock %s: %w", path, lockErr)
		}
		t := time.NewTimer(rfbUnlockLockPollInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-t.C:
		}
	}

	meta := RFBUnlockLockMeta{
		PID:        os.Getpid(),
		User:       strings.TrimSpace(user),
		AcquiredAt: time.Now().UTC().Format(time.RFC3339),
	}
	if raw, mErr := json.Marshal(meta); mErr == nil {
		if err := f.Truncate(0); err == nil {
			if _, err := f.Seek(0, io.SeekStart); err == nil {
				_, _ = f.Write(raw)
				_ = f.Sync()
			}
		}
	}
	return &RFBUnlockLock{file: f, path: path}, nil
}

func (l *RFBUnlockLock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

func (l *RFBUnlockLock) Release() error {
	if l == nil || l.released || l.file == nil {
		return nil
	}
	l.released = true
	return releaseGUILockFile(l.file)
}
