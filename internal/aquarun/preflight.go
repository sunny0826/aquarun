package aquarun

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const offscreenUnlockTimeout = 30 * time.Second

var errOffscreenScreenLocked = errors.New("offscreen desktop is locked")

type offscreenUnlockOptions struct {
	User         string
	IsLocked     func(user string) bool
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
		IsLocked:     isUserLockedInIoreg,
		HasKeychain:  HasOffscreenKeychainPassword,
		ReadKeychain: ReadOffscreenKeychainPassword,
		Unlock:       unlockOffscreenHeadless,
		Timeout:      offscreenUnlockTimeout,
	})
}

func ensureOffscreenUnlocked(opts offscreenUnlockOptions) error {
	user := strings.TrimSpace(opts.User)
	if user == "" || opts.IsLocked == nil || !opts.IsLocked(user) {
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
	if opts.IsLocked(user) {
		return fmt.Errorf("%w for user %q after headless unlock; unlock with 'aquarun connect'", errOffscreenScreenLocked, user)
	}
	return nil
}
