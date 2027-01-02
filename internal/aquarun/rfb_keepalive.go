package aquarun

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxRFBAuthFailures   = 3
	rfbInitialBackoff    = 30 * time.Second
	rfbMaxBackoff        = 5 * time.Minute
	rfbBackoffJitterPct  = 20
	HeadlessStateActive  = "connected"
	HeadlessStateBackoff = "backoff"
	HeadlessStateAuthErr = "auth_failed"
	HeadlessStateError   = "error"
)

type HeadlessKeepaliveStatus struct {
	Active              bool   `json:"active"`
	State               string `json:"state"`
	ConnectedAt         string `json:"connected_at,omitempty"`
	LastError           string `json:"last_error,omitempty"`
	LastErrorAt         string `json:"last_error_at,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures,omitempty"`
}

type RFBKeepaliveSession interface {
	Alive() bool
	Close() error
}

type rfbKeepaliveEntry struct {
	session             RFBKeepaliveSession
	connectedAt         time.Time
	consecutiveFailures int
	authFailures        int
	nextAttemptAt       time.Time
	lastError           string
	lastErrorAt         time.Time
}

type RFBKeepaliveManager struct {
	mu             sync.Mutex
	entries        map[string]*rfbKeepaliveEntry
	generation     uint64
	Addr           string
	HasKeychainFn  func(user string) bool
	ReadKeychainFn func(user string) (string, error)
	IsLockedFn     func(user string) bool
	ConnectFn      func(ctx context.Context, opts RFBClientOptions) (RFBKeepaliveSession, bool, error)
	UnlockLockFn   func(ctx context.Context, user string) (*RFBUnlockLock, error)
	JitterFn       func() float64
	NowFn          func() time.Time
	Logf           func(format string, args ...any)
}

func NewRFBKeepaliveManager(logf func(format string, args ...any)) *RFBKeepaliveManager {
	return &RFBKeepaliveManager{
		entries: map[string]*rfbKeepaliveEntry{},
		Addr:    DefaultHeadlessRFBAddr,
		Logf:    logf,
	}
}

func (m *RFBKeepaliveManager) now() time.Time {
	if m.NowFn != nil {
		return m.NowFn()
	}
	return time.Now()
}

func (m *RFBKeepaliveManager) hasKeychain(user string) bool {
	if m.HasKeychainFn != nil {
		return m.HasKeychainFn(user)
	}
	return HasOffscreenKeychainPassword(user)
}

func (m *RFBKeepaliveManager) readKeychain(user string) (string, error) {
	if m.ReadKeychainFn != nil {
		return m.ReadKeychainFn(user)
	}
	return ReadOffscreenKeychainPassword(user)
}

func (m *RFBKeepaliveManager) isSessionUnlocked(user string) bool {
	if m.IsLockedFn != nil {
		return !m.IsLockedFn(user)
	}
	locked, err := offscreenLockState(user)
	return err == nil && !locked
}

func (m *RFBKeepaliveManager) acquireUnlockLock(ctx context.Context, user string) (*RFBUnlockLock, error) {
	if m.UnlockLockFn != nil {
		return m.UnlockLockFn(ctx, user)
	}
	return AcquireRFBUnlockLock(ctx, user)
}

func (m *RFBKeepaliveManager) connect(ctx context.Context, opts RFBClientOptions) (RFBKeepaliveSession, bool, error) {
	if m.ConnectFn != nil {
		return m.ConnectFn(ctx, opts)
	}
	unlockLock, err := m.acquireUnlockLock(ctx, opts.User)
	if err != nil {
		return nil, false, err
	}
	defer unlockLock.Release()
	client, err := DialHeadlessRFB(ctx, opts)
	if err != nil {
		return nil, false, err
	}
	unlocked, err := client.UnlockIfLocked(ctx, opts)
	if err != nil {
		_ = client.Close()
		return nil, false, err
	}
	return client, unlocked, nil
}

func (m *RFBKeepaliveManager) logf(format string, args ...any) {
	if m.Logf != nil {
		m.Logf(format, args...)
	}
}

func validateOffscreenTargetUser(user string) error {
	u := strings.TrimSpace(user)
	if err := ValidateUsername(u); err != nil {
		return err
	}
	if caller := strings.TrimSpace(CurrentUsername()); caller != "" && strings.EqualFold(u, caller) {
		return fmt.Errorf("offscreen user %q cannot be the same as the current user", u)
	}
	if uid, err := LookupUserID(u); err == nil {
		if uid < 500 || uid == os.Getuid() {
			return fmt.Errorf("offscreen user %q (uid=%d) is not a secondary desktop user", u, uid)
		}
	}
	return nil
}

func isValidOffscreenKeepaliveUser(user string) bool {
	return validateOffscreenTargetUser(user) == nil
}

func (e *rfbKeepaliveEntry) activeStatus() HeadlessKeepaliveStatus {
	return HeadlessKeepaliveStatus{
		Active:      true,
		State:       HeadlessStateActive,
		ConnectedAt: e.connectedAt.UTC().Format(time.RFC3339),
	}
}

func (e *rfbKeepaliveEntry) errorStatus(state string) HeadlessKeepaliveStatus {
	errAtStr := ""
	if !e.lastErrorAt.IsZero() {
		errAtStr = e.lastErrorAt.UTC().Format(time.RFC3339Nano)
	}
	return HeadlessKeepaliveStatus{
		Active:              false,
		State:               state,
		LastError:           e.lastError,
		LastErrorAt:         errAtStr,
		ConsecutiveFailures: e.consecutiveFailures,
	}
}

func (e *rfbKeepaliveEntry) recordFailure(at time.Time, err error, authErr bool, backoff time.Duration) HeadlessKeepaliveStatus {
	e.consecutiveFailures++
	e.lastError = firstLine(err.Error())
	e.lastErrorAt = at
	state := HeadlessStateError
	if authErr {
		e.authFailures++
		if e.authFailures >= maxRFBAuthFailures {
			state = HeadlessStateAuthErr
		}
	}
	e.nextAttemptAt = at.Add(backoff)
	return e.errorStatus(state)
}

func (m *RFBKeepaliveManager) IsAuthBlocked(user string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[strings.TrimSpace(user)]
	return ok && entry.authFailures >= maxRFBAuthFailures
}

func (m *RFBKeepaliveManager) ResetBackoff() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.entries {
		entry.nextAttemptAt = time.Time{}
		entry.authFailures = 0
		entry.consecutiveFailures = 0
		entry.lastError = ""
		entry.lastErrorAt = time.Time{}
	}
}

func (m *RFBKeepaliveManager) ResetTransientBackoff() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.entries {
		if entry.authFailures >= maxRFBAuthFailures {
			continue
		}
		entry.nextAttemptAt = time.Time{}
	}
}

func rfbBackoffDuration(failures int) time.Duration {
	if failures <= 1 {
		return rfbInitialBackoff
	}
	d := rfbInitialBackoff
	for i := 1; i < failures; i++ {
		d *= 2
		if d >= rfbMaxBackoff {
			return rfbMaxBackoff
		}
	}
	return d
}

func cryptoRandUnitFloat() float64 {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0.5
	}
	v := binary.BigEndian.Uint64(buf[:]) >> 11
	return float64(v) / float64(uint64(1)<<53)
}

func rfbJitteredBackoff(base time.Duration, unit float64) time.Duration {
	if base <= 0 {
		return time.Second
	}
	if math.IsNaN(unit) || math.IsInf(unit, 0) {
		unit = 0.5
	}
	if unit < 0 {
		unit = 0
	}
	if unit > 1 {
		unit = 1
	}
	delta := (int64(base) * rfbBackoffJitterPct) / 100
	if delta <= 0 {
		return base
	}
	offset := int64(math.Round(unit*float64(2*delta))) - delta
	jittered := base + time.Duration(offset)
	if jittered < time.Second {
		return time.Second
	}
	return jittered
}

func (m *RFBKeepaliveManager) nextBackoff(failures int) time.Duration {
	base := rfbBackoffDuration(failures)
	unit := 0.5
	if m.JitterFn != nil {
		unit = m.JitterFn()
	} else {
		unit = cryptoRandUnitFloat()
	}
	return rfbJitteredBackoff(base, unit)
}

func (m *RFBKeepaliveManager) EnsureUsers(ctx context.Context, users []string) map[string]HeadlessKeepaliveStatus {
	want := map[string]bool{}
	ordered := make([]string, 0, len(users))
	for _, raw := range users {
		u := strings.TrimSpace(raw)
		if u == "" || want[u] || !isValidOffscreenKeepaliveUser(u) {
			continue
		}
		want[u] = true
		ordered = append(ordered, u)
	}

	m.mu.Lock()
	gen := m.generation
	if m.entries == nil {
		m.entries = map[string]*rfbKeepaliveEntry{}
	}
	for u, entry := range m.entries {
		if !want[u] {
			if entry.session != nil {
				_ = entry.session.Close()
			}
			delete(m.entries, u)
		}
	}
	m.mu.Unlock()

	statuses := map[string]HeadlessKeepaliveStatus{}

	for _, user := range ordered {
		if !m.hasKeychain(user) {
			m.mu.Lock()
			if m.generation != gen {
				m.mu.Unlock()
				return nil
			}
			if entry, ok := m.entries[user]; ok {
				if entry.session != nil {
					_ = entry.session.Close()
				}
				delete(m.entries, user)
			}
			m.mu.Unlock()
			continue
		}

		m.mu.Lock()
		if m.generation != gen {
			m.mu.Unlock()
			return nil
		}
		entry, ok := m.entries[user]
		if !ok {
			entry = &rfbKeepaliveEntry{}
			m.entries[user] = entry
		}
		sess := entry.session
		authFailures := entry.authFailures
		nextAttemptAt := entry.nextAttemptAt
		activeSt := entry.activeStatus()
		authSt := entry.errorStatus(HeadlessStateAuthErr)
		backoffSt := entry.errorStatus(HeadlessStateBackoff)
		m.mu.Unlock()

		if sess != nil && sess.Alive() && m.isSessionUnlocked(user) {
			m.mu.Lock()
			stale := m.generation != gen
			m.mu.Unlock()
			if stale {
				return nil
			}
			statuses[user] = activeSt
			continue
		}

		if sess != nil {
			_ = sess.Close()
			m.mu.Lock()
			if m.generation != gen {
				m.mu.Unlock()
				return nil
			}
			if cur, exists := m.entries[user]; exists && cur.session == sess {
				cur.session = nil
			}
			m.mu.Unlock()
		}

		if authFailures >= maxRFBAuthFailures {
			statuses[user] = authSt
			continue
		}

		if !nextAttemptAt.IsZero() && m.now().Before(nextAttemptAt) {
			statuses[user] = backoffSt
			continue
		}

		pass, readErr := m.readKeychain(user)
		if readErr != nil {
			doneNow := m.now()
			m.mu.Lock()
			if m.generation != gen {
				m.mu.Unlock()
				return nil
			}
			cur, exists := m.entries[user]
			if !exists {
				m.mu.Unlock()
				continue
			}
			statuses[user] = cur.recordFailure(doneNow, readErr, false, m.nextBackoff(cur.consecutiveFailures+1))
			m.mu.Unlock()
			m.logf("headless RFB keychain read failed for %s: %v", user, readErr)
			continue
		}

		m.mu.Lock()
		stale := m.generation != gen
		m.mu.Unlock()
		if stale {
			return nil
		}

		addr := strings.TrimSpace(m.Addr)
		if addr == "" {
			addr = DefaultHeadlessRFBAddr
		}
		newSess, unlockedNow, err := m.connect(ctx, RFBClientOptions{
			Addr:       addr,
			User:       user,
			Password:   pass,
			IsLockedFn: m.IsLockedFn,
		})
		doneNow := m.now()
		if err != nil {
			m.mu.Lock()
			if m.generation != gen {
				m.mu.Unlock()
				return nil
			}
			cur, exists := m.entries[user]
			if !exists {
				m.mu.Unlock()
				continue
			}
			statuses[user] = cur.recordFailure(doneNow, err, errors.Is(err, ErrRFBAuthFailed), m.nextBackoff(cur.consecutiveFailures+1))
			failures := cur.consecutiveFailures
			m.mu.Unlock()
			m.logf("headless RFB connect/unlock failed for %s (failures=%d): %v", user, failures, err)
			continue
		}

		m.mu.Lock()
		stale = m.generation != gen
		cur, exists := m.entries[user]
		if stale || !exists {
			m.mu.Unlock()
			_ = newSess.Close()
			if stale {
				return nil
			}
			continue
		}
		cur.session = newSess
		cur.connectedAt = doneNow
		cur.consecutiveFailures = 0
		cur.authFailures = 0
		cur.nextAttemptAt = time.Time{}
		cur.lastError = ""
		cur.lastErrorAt = time.Time{}
		statuses[user] = cur.activeStatus()
		m.mu.Unlock()
		if unlockedNow {
			m.logf("headless RFB connected and unlocked offscreen Aqua session for %s", user)
		} else {
			m.logf("headless RFB keepalive attached for %s (session already unlocked)", user)
		}
	}

	if len(statuses) == 0 {
		return nil
	}
	return statuses
}

func (m *RFBKeepaliveManager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.generation++
	for u, entry := range m.entries {
		if entry.session != nil {
			_ = entry.session.Close()
			entry.session = nil
		}
		delete(m.entries, u)
	}
}

func FormatHeadlessKeepaliveSummary(m map[string]HeadlessKeepaliveStatus) string {
	if len(m) == 0 {
		return ""
	}
	users := make([]string, 0, len(m))
	for user := range m {
		users = append(users, user)
	}
	sort.Strings(users)
	parts := make([]string, 0, len(users))
	for _, user := range users {
		st := m[user]
		if st.Active {
			parts = append(parts, fmt.Sprintf("%s=connected", user))
		} else {
			parts = append(parts, fmt.Sprintf("%s=%s", user, st.State))
		}
	}
	return strings.Join(parts, ", ")
}
