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

const (
	offscreenUnlockTimeout              = 30 * time.Second
	offscreenWatchdogUnlockPollInterval = 250 * time.Millisecond
)

var (
	errOffscreenScreenLocked     = errors.New("offscreen desktop is locked")
	errOffscreenLockStateUnknown = errors.New("cannot determine offscreen screen lock state")
	readMemoryPressureFn         = ReadHostMemoryPressure
)

type offscreenUnlockOptions struct {
	User              string
	IsLocked          func(user string) (bool, error)
	HasKeychain       func(user string) bool
	ReadKeychain      func(user string) (string, error)
	TryWatchdogUnlock func(ctx context.Context, user string, isLocked func(string) (bool, error)) (bool, error)
	Unlock            func(ctx context.Context, opts RFBClientOptions) (bool, error)
	Timeout           time.Duration
}

func watchdogManagesOffscreenUser(ws *WatchdogStatus, user string) bool {
	target := strings.TrimSpace(user)
	if ws == nil || target == "" {
		return false
	}
	for _, u := range ws.HeadlessUsers {
		if strings.TrimSpace(u) == target {
			return true
		}
	}
	if _, ok := ws.HeadlessKeepalive[target]; ok {
		return true
	}
	for _, rs := range ws.Runners {
		if rs.Mode == RunnerModeOffscreen && strings.TrimSpace(rs.User) == target {
			return true
		}
	}
	return false
}

func watchdogSupportsSIGUSR2(ws *WatchdogStatus) bool {
	return watchdogSupportsSIGUSR1(ws) && len(ws.HeadlessUsers) > 0
}

func tryWatchdogHeadlessUnlockWithStatus(
	ctx context.Context,
	ws *WatchdogStatus,
	user string,
	isLocked func(string) (bool, error),
	sendSoftWake func(int) error,
	readFailure func(string, time.Time) (HeadlessKeepaliveStatus, bool),
	pollInterval time.Duration,
) (bool, error) {
	target := strings.TrimSpace(user)
	if !watchdogSupportsSIGUSR2(ws) || !watchdogManagesOffscreenUser(ws, target) {
		return false, nil
	}
	if hs, ok := ws.HeadlessKeepalive[target]; ok && hs.State == HeadlessStateAuthErr {
		return true, fmt.Errorf("%w for user %q and headless unlock failed: %s; re-run 'aquarun connect --save-keychain' or unlock with 'aquarun connect'", errOffscreenScreenLocked, target, hs.LastError)
	}
	attemptStartedAt := time.Now().UTC()
	if err := sendSoftWake(ws.PID); err != nil {
		return false, nil
	}
	return waitForWatchdogHeadlessUnlock(ctx, target, attemptStartedAt, isLocked, readFailure, pollInterval)
}

func tryWatchdogHeadlessUnlock(ctx context.Context, user string, isLocked func(string) (bool, error)) (bool, error) {
	mgr := &RunnerManager{}
	ws := mgr.InspectWatchdogStatus()
	return tryWatchdogHeadlessUnlockWithStatus(ctx, ws, user, isLocked, signalRunningWatchdogSoftWake, readHeadlessFailureSince, offscreenWatchdogUnlockPollInterval)
}

func waitForWatchdogHeadlessUnlock(
	ctx context.Context,
	user string,
	attemptStartedAt time.Time,
	isLocked func(string) (bool, error),
	readFailure func(user string, since time.Time) (HeadlessKeepaliveStatus, bool),
	pollInterval time.Duration,
) (bool, error) {
	if pollInterval <= 0 {
		pollInterval = offscreenWatchdogUnlockPollInterval
	}
	for {
		locked, err := isLocked(user)
		if err != nil {
			return true, fmt.Errorf("%w for user %q while waiting for watchdog headless unlock: %v", errOffscreenLockStateUnknown, user, err)
		}
		if !locked {
			return true, nil
		}
		if readFailure != nil {
			if hs, failed := readFailure(user, attemptStartedAt); failed {
				if hs.State == HeadlessStateAuthErr || isDefinitiveHeadlessAuthError(hs.LastError) {
					return true, fmt.Errorf("%w for user %q and headless unlock failed: %s; re-run 'aquarun connect --save-keychain' or unlock with 'aquarun connect'", errOffscreenScreenLocked, user, hs.LastError)
				}
				return false, nil
			}
		}
		t := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return true, fmt.Errorf("%w for user %q and headless unlock timed out waiting for watchdog; check 'aquarun status' or unlock with 'aquarun connect'", errOffscreenScreenLocked, user)
		case <-t.C:
		}
	}
}

func unlockOffscreenHeadless(ctx context.Context, opts RFBClientOptions) (bool, error) {
	unlockLock, err := AcquireRFBUnlockLock(ctx, opts.User)
	if err != nil {
		return false, err
	}
	defer unlockLock.Release()
	if opts.IsLockedFn != nil {
		if !opts.IsLockedFn(opts.User) {
			return false, nil
		}
	} else if locked, lockErr := offscreenLockState(opts.User); lockErr == nil && !locked {
		return false, nil
	}
	client, err := DialHeadlessRFB(ctx, opts)
	if err != nil {
		return false, err
	}
	defer client.Close()
	return client.UnlockIfLocked(ctx, opts)
}

func defaultOffscreenPreflight(user string) error {
	return defaultOffscreenPreflightWithAdmission(user, MemoryAdmissionCritical)
}

func defaultOffscreenPreflightWithAdmission(user, memoryAdmission string) error {
	if err := CheckMemoryAdmission(memoryAdmission, readMemoryPressureFn); err != nil {
		return err
	}
	return ensureOffscreenUnlocked(offscreenUnlockOptions{
		User:              user,
		IsLocked:          offscreenLockState,
		HasKeychain:       HasOffscreenKeychainPassword,
		ReadKeychain:      ReadOffscreenKeychainPassword,
		TryWatchdogUnlock: tryWatchdogHeadlessUnlock,
		Unlock:            unlockOffscreenHeadless,
		Timeout:           offscreenUnlockTimeout,
	})
}

func isOffscreenPreflightError(err error) bool {
	return errors.Is(err, errOffscreenScreenLocked) ||
		errors.Is(err, errOffscreenLockStateUnknown) ||
		errors.Is(err, ErrMemoryPressureAdmission)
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
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = offscreenUnlockTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if opts.TryWatchdogUnlock != nil {
		handled, wErr := opts.TryWatchdogUnlock(ctx, user, opts.IsLocked)
		if handled {
			return wErr
		}
	}
	password, err := opts.ReadKeychain(user)
	if err != nil {
		return fmt.Errorf("%w for user %q and stored headless credentials could not be read: %v; re-run 'aquarun connect --save-keychain'", errOffscreenScreenLocked, user, err)
	}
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
	return prepareOffscreenRunWithAdmission(user, uid, sharedRoot, timeout, MemoryAdmissionCritical, skipLock, skipPreflight, preflight)
}

func prepareOffscreenRunWithAdmission(user string, uid int, sharedRoot string, timeout int, memoryAdmission string, skipLock, skipPreflight bool, preflight func(string) error) (*offscreenPrep, int, error) {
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
			preflight = func(u string) error {
				return defaultOffscreenPreflightWithAdmission(u, memoryAdmission)
			}
		}
		if err := preflight(user); err != nil {
			prep.Release()
			return nil, 1, err
		}
	}
	return prep, 0, nil
}
