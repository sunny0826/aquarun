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

func (m *RFBKeepaliveManager) isLocked(user string) bool {
	if m.IsLockedFn != nil {
		return m.IsLockedFn(user)
	}
	return isUserLockedInIoreg(user)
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

func isValidOffscreenKeepaliveUser(user string) bool {
	u := strings.TrimSpace(user)
	if u == "" {
		return false
	}
	if err := ValidateUsername(u); err != nil {
		return false
	}
	if caller := strings.TrimSpace(CurrentUsername()); caller != "" && strings.EqualFold(u, caller) {
		return false
	}
	if uid, err := LookupUserID(u); err == nil {
		if uid < 500 || uid == os.Getuid() {
			return false
		}
	}
	return true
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
	now := m.now()

	for _, user := range ordered {
		if !m.hasKeychain(user) {
			m.mu.Lock()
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
		entry, ok := m.entries[user]
		if !ok {
			entry = &rfbKeepaliveEntry{}
			m.entries[user] = entry
		}
		sess := entry.session
		authFailures := entry.authFailures
		nextAttemptAt := entry.nextAttemptAt
		consecFailures := entry.consecutiveFailures
		lastErr := entry.lastError
		lastErrAt := entry.lastErrorAt
		connAt := entry.connectedAt
		m.mu.Unlock()

		if sess != nil && sess.Alive() && !m.isLocked(user) {
			statuses[user] = HeadlessKeepaliveStatus{
				Active:      true,
				State:       HeadlessStateActive,
				ConnectedAt: connAt.UTC().Format(time.RFC3339),
			}
			continue
		}

		if sess != nil {
			_ = sess.Close()
			m.mu.Lock()
			if cur, exists := m.entries[user]; exists && cur.session == sess {
				cur.session = nil
			}
			m.mu.Unlock()
		}

		if authFailures >= maxRFBAuthFailures {
			errAtStr := ""
			if !lastErrAt.IsZero() {
				errAtStr = lastErrAt.UTC().Format(time.RFC3339Nano)
			}
			statuses[user] = HeadlessKeepaliveStatus{
				Active:              false,
				State:               HeadlessStateAuthErr,
				LastError:           lastErr,
				LastErrorAt:         errAtStr,
				ConsecutiveFailures: consecFailures,
			}
			continue
		}

		if !nextAttemptAt.IsZero() && now.Before(nextAttemptAt) {
			errAtStr := ""
			if !lastErrAt.IsZero() {
				errAtStr = lastErrAt.UTC().Format(time.RFC3339Nano)
			}
			statuses[user] = HeadlessKeepaliveStatus{
				Active:              false,
				State:               HeadlessStateBackoff,
				LastError:           lastErr,
				LastErrorAt:         errAtStr,
				ConsecutiveFailures: consecFailures,
			}
			continue
		}

		pass, readErr := m.readKeychain(user)
		if readErr != nil {
			m.mu.Lock()
			cur := m.entries[user]
			cur.consecutiveFailures++
			cur.lastError = firstLine(readErr.Error())
			cur.lastErrorAt = now
			cur.nextAttemptAt = now.Add(m.nextBackoff(cur.consecutiveFailures))
			statuses[user] = HeadlessKeepaliveStatus{
				Active:              false,
				State:               HeadlessStateError,
				LastError:           cur.lastError,
				LastErrorAt:         now.UTC().Format(time.RFC3339Nano),
				ConsecutiveFailures: cur.consecutiveFailures,
			}
			m.mu.Unlock()
			m.logf("headless RFB keychain read failed for %s: %v", user, readErr)
			continue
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
			cur := m.entries[user]
			cur.consecutiveFailures++
			cur.lastError = firstLine(err.Error())
			cur.lastErrorAt = doneNow
			state := HeadlessStateError
			if errors.Is(err, ErrRFBAuthFailed) {
				cur.authFailures++
				if cur.authFailures >= maxRFBAuthFailures {
					state = HeadlessStateAuthErr
				}
			}
			cur.nextAttemptAt = doneNow.Add(m.nextBackoff(cur.consecutiveFailures))
			statuses[user] = HeadlessKeepaliveStatus{
				Active:              false,
				State:               state,
				LastError:           cur.lastError,
				LastErrorAt:         doneNow.UTC().Format(time.RFC3339Nano),
				ConsecutiveFailures: cur.consecutiveFailures,
			}
			m.mu.Unlock()
			m.logf("headless RFB connect/unlock failed for %s (failures=%d): %v", user, cur.consecutiveFailures, err)
			continue
		}

		m.mu.Lock()
		cur := m.entries[user]
		cur.session = newSess
		cur.connectedAt = doneNow
		cur.consecutiveFailures = 0
		cur.authFailures = 0
		cur.nextAttemptAt = time.Time{}
		cur.lastError = ""
		cur.lastErrorAt = time.Time{}
		statuses[user] = HeadlessKeepaliveStatus{
			Active:      true,
			State:       HeadlessStateActive,
			ConnectedAt: doneNow.UTC().Format(time.RFC3339),
		}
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
