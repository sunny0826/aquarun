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

var (
	// ErrGUILockTimeout is returned when waiting for the GUI lock exceeds Timeout.
	ErrGUILockTimeout = errors.New("timed out waiting for GUI session lock")
	// ErrGUILockCanceled is returned when the wait context is canceled.
	ErrGUILockCanceled = errors.New("canceled while waiting for GUI session lock")
)

// GUILockMeta is the JSON payload written into the per-user GUI lock file.
type GUILockMeta struct {
	PID        int    `json:"pid"`
	User       string `json:"user,omitempty"`
	UID        int    `json:"uid,omitempty"`
	AcquiredAt string `json:"acquired_at,omitempty"`
}

// GUILockOptions configures AcquireGUILock.
type GUILockOptions struct {
	SharedRoot   string
	User         string
	UID          int
	Timeout      time.Duration
	PollInterval time.Duration
	StatusWriter io.Writer
}

// GUILock is an exclusive cross-process lock guarding a user's Aqua GUI session.
type GUILock struct {
	file     *os.File
	path     string
	released bool
}

// GUILockPath returns the lock path under sharedRoot/locks, falling back to a
// fixed /tmp path when the shared lock directory cannot be created or written.
// It never uses os.TempDir()/TMPDIR because each runner may isolate TMPDIR.
// It returns "" when neither location is writable.
func GUILockPath(sharedRoot string, uid int) string {
	name := fmt.Sprintf("gui-%d.lock", uid)
	if root := strings.TrimSpace(sharedRoot); root != "" {
		dir := filepath.Join(root, "locks")
		if err := os.MkdirAll(dir, 0o755); err == nil && dirWritable(dir) {
			return filepath.Join(dir, name)
		}
	}
	if dirWritable("/tmp") {
		return filepath.Join("/tmp", fmt.Sprintf("aquarun-gui-%d.lock", uid))
	}
	return ""
}

func dirWritable(dir string) bool {
	probe, err := os.CreateTemp(dir, ".aquarun-lock-probe-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return true
}

func readGUILockMeta(f *os.File) GUILockMeta {
	var meta GUILockMeta
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return meta
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil || len(raw) == 0 {
		return meta
	}
	_ = json.Unmarshal(raw, &meta)
	return meta
}

func isFlockWouldBlock(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

func releaseGUILockFile(f *os.File) error {
	if f == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	closeErr := f.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

// AcquireGUILock takes an exclusive kernel-managed flock for one user's GUI
// session, waiting up to opts.Timeout while reporting queue status.
func AcquireGUILock(ctx context.Context, opts GUILockOptions) (*GUILock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 200 * time.Millisecond
	}
	writer := opts.StatusWriter
	if writer == nil {
		writer = os.Stderr
	}
	path := GUILockPath(opts.SharedRoot, opts.UID)
	if path == "" {
		return nil, errors.New("no writable GUI lock directory: sharedRoot/locks and /tmp are unavailable")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open GUI lock %s: %w", path, err)
	}

	acquired := false
	lockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if lockErr == nil {
		acquired = true
	} else if !isFlockWouldBlock(lockErr) {
		_ = f.Close()
		return nil, fmt.Errorf("flock GUI lock %s: %w", path, lockErr)
	}

	var deadline time.Time
	if opts.Timeout > 0 {
		deadline = time.Now().Add(opts.Timeout)
	}
	waited := false
	for !acquired {
		if !waited {
			meta := readGUILockMeta(f)
			holder := "unknown"
			if meta.PID > 0 {
				holder = fmt.Sprintf("%d", meta.PID)
			}
			fmt.Fprintf(writer, "[aquarun] Waiting for GUI session lock (user=%s, gui/%d, held by pid=%s)...\n", opts.User, opts.UID, holder)
			waited = true
		}
		wait := poll
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				_ = f.Close()
				return nil, ErrGUILockTimeout
			}
			if remaining < wait {
				wait = remaining
			}
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ErrGUILockCanceled
		case <-time.After(wait):
		}
		lockErr = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if lockErr == nil {
			acquired = true
			break
		}
		if !isFlockWouldBlock(lockErr) {
			_ = f.Close()
			return nil, fmt.Errorf("flock GUI lock %s: %w", path, lockErr)
		}
	}

	meta := GUILockMeta{
		PID:        os.Getpid(),
		User:       opts.User,
		UID:        opts.UID,
		AcquiredAt: time.Now().UTC().Format(time.RFC3339),
	}
	raw, _ := json.Marshal(meta)
	if err := f.Truncate(0); err != nil {
		_ = releaseGUILockFile(f)
		return nil, fmt.Errorf("truncate GUI lock %s: %w", path, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = releaseGUILockFile(f)
		return nil, fmt.Errorf("seek GUI lock %s: %w", path, err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = releaseGUILockFile(f)
		return nil, fmt.Errorf("write GUI lock %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = releaseGUILockFile(f)
		return nil, fmt.Errorf("sync GUI lock %s: %w", path, err)
	}
	if waited {
		fmt.Fprintf(writer, "[aquarun] Acquired GUI session lock for user=%s (gui/%d)\n", opts.User, opts.UID)
	}
	return &GUILock{file: f, path: path}, nil
}

// Path returns the lock file path.
func (l *GUILock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Release unlocks and closes the lock file. It is safe to call more than once.
// The lock file itself is intentionally retained to avoid inode races.
func (l *GUILock) Release() error {
	if l == nil || l.released || l.file == nil {
		return nil
	}
	l.released = true
	return releaseGUILockFile(l.file)
}

func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}
