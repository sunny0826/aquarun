package aquarun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const offscreenUnlockTimeout = 30 * time.Second

var (
	errOffscreenScreenLocked     = errors.New("offscreen desktop is locked")
	errOffscreenLockStateUnknown = errors.New("cannot determine offscreen screen lock state")
)

type offscreenUnlockOptions struct {
	User         string
	IsLocked     func(user string) (bool, error)
	HasKeychain  func(user string) bool
	ReadKeychain func(user string) (string, error)
	Unlock       func(ctx context.Context, opts RFBClientOptions) (bool, error)
	Timeout      time.Duration
}

func unlockOffscreenHeadless(ctx context.Context, opts RFBClientOptions) (bool, error) {
	client, err := DialHeadlessRFB(ctx, opts)
	if err != nil {
		return false, err
	}
	defer client.Close()
	return client.UnlockIfLocked(ctx, opts)
}

func defaultOffscreenPreflight(user string) error {
	return ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:         user,
		IsLocked:     offscreenLockState,
		HasKeychain:  HasOffscreenKeychainPassword,
		ReadKeychain: ReadOffscreenKeychainPassword,
		Unlock:       unlockOffscreenHeadless,
		Timeout:      offscreenUnlockTimeout,
	})
}

func isOffscreenPreflightError(err error) bool {
	return errors.Is(err, errOffscreenScreenLocked) || errors.Is(err, errOffscreenLockStateUnknown)
}

func ensureOffscreenUnlocked(opts offscreenUnlockOptions) error {
	user := strings.TrimSpace(opts.User)
	if user == "" {
		return fmt.Errorf("%w: offscreen user is empty", errOffscreenLockStateUnknown)
	}
	locked, err := opts.IsLocked(user)
	if err != nil {
		return fmt.Errorf("%w for user %q: %v", errOffscreenLockStateUnknown, user, err)
	}
	if !locked {
		return nil
	}
	if opts.HasKeychain == nil || !opts.HasKeychain(user) {
		return fmt.Errorf("%w for user %q and no headless credentials are stored; run 'aquarun connect --save-keychain' or unlock with 'aquarun connect'", errOffscreenScreenLocked, user)
	}
	password, err := opts.ReadKeychain(user)
	if err != nil {
		return fmt.Errorf("%w for user %q and stored headless credentials could not be read: %v; re-run 'aquarun connect --save-keychain'", errOffscreenScreenLocked, user, err)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = offscreenUnlockTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if _, err := opts.Unlock(ctx, RFBClientOptions{
		Addr:     DefaultHeadlessRFBAddr,
		User:     user,
		Password: password,
	}); err != nil {
		return fmt.Errorf("%w for user %q and headless unlock failed: %v; re-run 'aquarun connect --save-keychain' or unlock with 'aquarun connect'", errOffscreenScreenLocked, user, err)
	}
	locked, err = opts.IsLocked(user)
	if err != nil {
		return fmt.Errorf("%w for user %q after headless unlock: %v", errOffscreenLockStateUnknown, user, err)
	}
	if locked {
		return fmt.Errorf("%w for user %q after headless unlock; unlock with 'aquarun connect'", errOffscreenScreenLocked, user)
	}
	return nil
}

type offscreenPrep struct {
	release func()
}

func (p *offscreenPrep) Release() {
	if p != nil && p.release != nil {
		p.release()
	}
}

func prepareOffscreenRun(user string, uid int, sharedRoot string, timeout int, skipLock, skipPreflight bool, preflight func(string) error) (*offscreenPrep, int, error) {
	prep := &offscreenPrep{}
	if !skipLock {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		lock, lockErr := AcquireGUILock(ctx, GUILockOptions{
			SharedRoot: sharedRoot,
			User:       user,
			UID:        uid,
			Timeout:    time.Duration(timeout) * time.Second,
		})
		stop()
		if lockErr != nil {
			switch {
			case errors.Is(lockErr, ErrGUILockTimeout):
				fmt.Fprintln(os.Stderr, "\n[aquarun] Timed out waiting for GUI session lock")
				return nil, 124, nil
			case errors.Is(lockErr, ErrGUILockCanceled):
				fmt.Fprintln(os.Stderr, "\n[aquarun] Interrupted while waiting for GUI session lock")
				return nil, 130, nil
			default:
				return nil, 1, lockErr
			}
		}
		prep.release = func() { _ = lock.Release() }
	}
	if !skipPreflight {
		if preflight == nil {
			preflight = defaultOffscreenPreflight
		}
		if err := preflight(user); err != nil {
			prep.Release()
			return nil, 1, err
		}
	}
	return prep, 0, nil
}
