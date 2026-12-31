package aquarun

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"testing"
	"time"
)

type testRFBDisplayEntry struct {
	ID      uint32
	Scale   float64
	Logical [4]uint16
	Pixel   [4]uint16
	Flags   uint32
}

func buildTestRFBDisplayInfoFBU(logicalW, logicalH, pixelW, pixelH uint16, activeID uint32, entries []testRFBDisplayEntry) []byte {
	payload := make([]byte, rfbDisplayInfoHeaderLen+len(entries)*rfbDisplayInfoEntryLen)
	binary.BigEndian.PutUint16(payload[0:2], 5)
	binary.BigEndian.PutUint16(payload[2:4], logicalW)
	binary.BigEndian.PutUint16(payload[4:6], logicalH)
	binary.BigEndian.PutUint16(payload[6:8], pixelW)
	binary.BigEndian.PutUint16(payload[8:10], pixelH)
	binary.BigEndian.PutUint32(payload[10:14], activeID)
	binary.BigEndian.PutUint32(payload[14:18], 1)
	binary.BigEndian.PutUint16(payload[18:20], uint16(len(entries)))
	for i, e := range entries {
		off := rfbDisplayInfoHeaderLen + i*rfbDisplayInfoEntryLen
		binary.BigEndian.PutUint64(payload[off:off+8], math.Float64bits(e.Scale))
		binary.BigEndian.PutUint64(payload[off+8:off+16], math.Float64bits(1.0))
		binary.BigEndian.PutUint32(payload[off+16:off+20], e.ID)
		for k := 0; k < 4; k++ {
			binary.BigEndian.PutUint16(payload[off+20+2*k:off+22+2*k], e.Logical[k])
			binary.BigEndian.PutUint16(payload[off+28+2*k:off+30+2*k], e.Pixel[k])
		}
		binary.BigEndian.PutUint32(payload[off+36:off+40], e.Flags)
	}
	fbu := make([]byte, 18+len(payload))
	fbu[0] = 0x00
	binary.BigEndian.PutUint16(fbu[2:4], 1)
	binary.BigEndian.PutUint32(fbu[12:16], rfbEncodingDisplayInfo)
	binary.BigEndian.PutUint16(fbu[16:18], uint16(len(payload)))
	copy(fbu[18:], payload)
	return fbu
}

func TestParseRFBDisplayInfoClickPoint(t *testing.T) {
	t.Run("dual_display_mixed_dpi_selects_main_pixel_center", func(t *testing.T) {
		fbu := buildTestRFBDisplayInfoFBU(3440, 2340, 4131, 3240, 0xffffffff, []testRFBDisplayEntry{
			{ID: 53, Scale: 1.0, Logical: [4]uint16{0, 0, 1440, 3440}, Pixel: [4]uint16{0, 0, 1440, 3440}, Flags: rfbDisplayFlagMain},
			{ID: 52, Scale: 2.0, Logical: [4]uint16{1440, 931, 2340, 2531}, Pixel: [4]uint16{1440, 931, 3240, 4131}, Flags: 0},
		})
		pt, ok := parseRFBDisplayInfoClickPoint(fbu, 4131, 3240)
		if !ok || pt.X != 1720 || pt.Y != 720 {
			t.Fatalf("expected (1720, 720), got (%d, %d) ok=%t", pt.X, pt.Y, ok)
		}
	})

	t.Run("secondary_on_left_selects_right_main_display", func(t *testing.T) {
		fbu := buildTestRFBDisplayInfoFBU(4480, 1440, 4480, 1440, 0xffffffff, []testRFBDisplayEntry{
			{ID: 2, Scale: 1.0, Logical: [4]uint16{0, 0, 1080, 1920}, Pixel: [4]uint16{0, 0, 1080, 1920}, Flags: 0},
			{ID: 1, Scale: 1.0, Logical: [4]uint16{0, 1920, 1440, 4480}, Pixel: [4]uint16{0, 1920, 1440, 4480}, Flags: rfbDisplayFlagMain},
		})
		pt, ok := parseRFBDisplayInfoClickPoint(fbu, 4480, 1440)
		if !ok || pt.X != 3200 || pt.Y != 720 {
			t.Fatalf("expected (3200, 720), got (%d, %d) ok=%t", pt.X, pt.Y, ok)
		}
	})

	t.Run("logical_server_init_uses_logical_bounds", func(t *testing.T) {
		fbu := buildTestRFBDisplayInfoFBU(1600, 900, 3200, 1800, 0xffffffff, []testRFBDisplayEntry{
			{ID: 1, Scale: 2.0, Logical: [4]uint16{0, 0, 900, 1600}, Pixel: [4]uint16{0, 0, 1800, 3200}, Flags: rfbDisplayFlagMain},
		})
		pt, ok := parseRFBDisplayInfoClickPoint(fbu, 1600, 900)
		if !ok || pt.X != 800 || pt.Y != 450 {
			t.Fatalf("expected logical center (800, 450), got (%d, %d) ok=%t", pt.X, pt.Y, ok)
		}
	})

	t.Run("active_id_fallback_when_main_flag_unset", func(t *testing.T) {
		fbu := buildTestRFBDisplayInfoFBU(3840, 1080, 3840, 1080, 42, []testRFBDisplayEntry{
			{ID: 10, Scale: 1.0, Logical: [4]uint16{0, 0, 1080, 1920}, Pixel: [4]uint16{0, 0, 1080, 1920}, Flags: 0},
			{ID: 42, Scale: 1.0, Logical: [4]uint16{0, 1920, 1080, 3840}, Pixel: [4]uint16{0, 1920, 1080, 3840}, Flags: 0},
		})
		pt, ok := parseRFBDisplayInfoClickPoint(fbu, 3840, 1080)
		if !ok || pt.X != 2880 || pt.Y != 540 {
			t.Fatalf("expected active display center (2880, 540), got (%d, %d) ok=%t", pt.X, pt.Y, ok)
		}
	})

	t.Run("rejects_malformed_and_non_display_frames", func(t *testing.T) {
		if _, ok := parseRFBDisplayInfoClickPoint(nil, 1920, 1080); ok {
			t.Fatal("nil frame must fail")
		}
		badEnc := make([]byte, 40)
		binary.BigEndian.PutUint16(badEnc[2:4], 1)
		binary.BigEndian.PutUint32(badEnc[12:16], 0x10)
		if _, ok := parseRFBDisplayInfoClickPoint(badEnc, 1920, 1080); ok {
			t.Fatal("non-0x451 frame must fail")
		}
		trunc := buildTestRFBDisplayInfoFBU(1600, 900, 1600, 900, 0xffffffff, []testRFBDisplayEntry{
			{ID: 1, Scale: 1.0, Logical: [4]uint16{0, 0, 900, 1600}, Pixel: [4]uint16{0, 0, 900, 1600}, Flags: rfbDisplayFlagMain},
		})
		if _, ok := parseRFBDisplayInfoClickPoint(trunc[:len(trunc)-5], 1600, 900); ok {
			t.Fatal("truncated 0x451 frame must fail")
		}
	})

	t.Run("rejects_mismatched_dimensions_and_out_of_bounds_rect", func(t *testing.T) {
		mismatched := buildTestRFBDisplayInfoFBU(3840, 1080, 3840, 1080, 0xffffffff, []testRFBDisplayEntry{
			{ID: 1, Scale: 1.0, Logical: [4]uint16{0, 0, 1080, 1920}, Pixel: [4]uint16{0, 0, 1080, 1920}, Flags: 0},
			{ID: 2, Scale: 1.0, Logical: [4]uint16{0, 1920, 1080, 3840}, Pixel: [4]uint16{0, 1920, 1080, 3840}, Flags: rfbDisplayFlagMain},
		})
		if _, ok := parseRFBDisplayInfoClickPoint(mismatched, 1920, 1080); ok {
			t.Fatal("mismatched 0x451 dimensions must fall back instead of clicking out of bounds")
		}
		oob := buildTestRFBDisplayInfoFBU(1920, 1080, 1920, 1080, 0xffffffff, []testRFBDisplayEntry{
			{ID: 1, Scale: 1.0, Logical: [4]uint16{0, 1000, 1080, 2500}, Pixel: [4]uint16{0, 1000, 1080, 2500}, Flags: rfbDisplayFlagMain},
		})
		if _, ok := parseRFBDisplayInfoClickPoint(oob, 1920, 1080); ok {
			t.Fatal("out-of-bounds main display rect must be rejected")
		}
	})
}

func TestHeadlessRFBDualDisplayUnlockClicksMainDisplay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock RFB: %v", err)
	}
	srv := &mockRFBServer{
		ln:           ln,
		wantUser:     "e2e",
		wantPass:     "Pass!42",
		sessionOffer: true,
		serverWidth:  4131,
		serverHeight: 3240,
		displayInfoFBU: buildTestRFBDisplayInfoFBU(3440, 2340, 4131, 3240, 0xffffffff, []testRFBDisplayEntry{
			{ID: 53, Scale: 1.0, Logical: [4]uint16{0, 0, 1440, 3440}, Pixel: [4]uint16{0, 0, 1440, 3440}, Flags: rfbDisplayFlagMain},
			{ID: 52, Scale: 2.0, Logical: [4]uint16{1440, 931, 2340, 2531}, Pixel: [4]uint16{1440, 931, 3240, 4131}, Flags: 0},
		}),
	}
	srv.locked.Store(true)
	srv.wg.Add(1)
	go srv.acceptLoop()
	t.Cleanup(func() {
		_ = ln.Close()
		srv.wg.Wait()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := DialHeadlessRFB(ctx, RFBClientOptions{
		Addr:     srv.addr(),
		User:     "e2e",
		Password: "Pass!42",
	})
	if err != nil {
		t.Fatalf("DialHeadlessRFB: %v", err)
	}
	defer client.Close()

	unlocked, err := client.UnlockIfLocked(ctx, RFBClientOptions{
		User:           "e2e",
		Password:       "Pass!42",
		ClickHoldoff:   60 * time.Millisecond,
		PostClickDelay: 10 * time.Millisecond,
		KeyDelay:       1 * time.Millisecond,
		UnlockWait:     2 * time.Second,
		IsLockedFn:     func(string) bool { return srv.locked.Load() },
	})
	if err != nil || !unlocked {
		t.Fatalf("UnlockIfLocked failed: unlocked=%t err=%v", unlocked, err)
	}
	srv.mu.Lock()
	cx, cy := srv.clickX, srv.clickY
	sErr := srv.serverErr
	srv.mu.Unlock()
	if sErr != nil {
		t.Fatalf("mock RFB server error: %v", sErr)
	}
	if cx != 1720 || cy != 720 {
		t.Fatalf("expected main display click (1720, 720), got (%d, %d)", cx, cy)
	}
}

func TestHeadlessRFBMismatchedDisplayInfoFallsBackToServerInitCenter(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock RFB: %v", err)
	}
	srv := &mockRFBServer{
		ln:           ln,
		wantUser:     "e2e",
		wantPass:     "Pass!42",
		sessionOffer: true,
		serverWidth:  1920,
		serverHeight: 1080,
		displayInfoFBU: buildTestRFBDisplayInfoFBU(3840, 1080, 3840, 1080, 0xffffffff, []testRFBDisplayEntry{
			{ID: 1, Scale: 1.0, Logical: [4]uint16{0, 0, 1080, 1920}, Pixel: [4]uint16{0, 0, 1080, 1920}, Flags: 0},
			{ID: 2, Scale: 1.0, Logical: [4]uint16{0, 1920, 1080, 3840}, Pixel: [4]uint16{0, 1920, 1080, 3840}, Flags: rfbDisplayFlagMain},
		}),
	}
	srv.locked.Store(true)
	srv.wg.Add(1)
	go srv.acceptLoop()
	t.Cleanup(func() {
		_ = ln.Close()
		srv.wg.Wait()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := DialHeadlessRFB(ctx, RFBClientOptions{
		Addr:     srv.addr(),
		User:     "e2e",
		Password: "Pass!42",
	})
	if err != nil {
		t.Fatalf("DialHeadlessRFB: %v", err)
	}
	defer client.Close()

	unlocked, err := client.UnlockIfLocked(ctx, RFBClientOptions{
		User:           "e2e",
		Password:       "Pass!42",
		ClickHoldoff:   60 * time.Millisecond,
		PostClickDelay: 10 * time.Millisecond,
		KeyDelay:       1 * time.Millisecond,
		UnlockWait:     2 * time.Second,
		IsLockedFn:     func(string) bool { return srv.locked.Load() },
	})
	if err != nil || !unlocked {
		t.Fatalf("UnlockIfLocked failed: unlocked=%t err=%v", unlocked, err)
	}
	srv.mu.Lock()
	cx, cy := srv.clickX, srv.clickY
	sErr := srv.serverErr
	srv.mu.Unlock()
	if sErr != nil {
		t.Fatalf("mock RFB server error: %v", sErr)
	}
	if cx != 960 || cy != 540 {
		t.Fatalf("expected fallback ServerInit center (960, 540), got (%d, %d)", cx, cy)
	}
}

func TestHeadlessFailureDiagnosticsAndCompletionTimestamp(t *testing.T) {
	if !isDefinitiveHeadlessAuthError("RFB authentication or unlock failed: SecurityResult=1") {
		t.Fatal("SecurityResult failure must be classified as definitive auth error")
	}
	if !isDefinitiveHeadlessAuthError("RFB authentication or unlock failed: SessionSelect Command 2 status=1") {
		t.Fatal("SessionSelect status failure must be classified as definitive auth error")
	}
	if isDefinitiveHeadlessAuthError("RFB authentication or unlock failed: session for \"e2e\" remained locked after unlock keystrokes") {
		t.Fatal("unlock keystroke miss must not be classified as definitive credential rejection")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	baseTime := time.Date(2026, 12, 31, 7, 0, 0, 0, time.UTC)
	curTime := baseTime

	k := NewRFBKeepaliveManager(nil)
	k.NowFn = func() time.Time { return curTime }
	k.HasKeychainFn = func(string) bool { return true }
	k.ReadKeychainFn = func(string) (string, error) { return "secret", nil }
	k.ConnectFn = func(context.Context, RFBClientOptions) (RFBKeepaliveSession, bool, error) {
		curTime = curTime.Add(14 * time.Second)
		return nil, false, ErrRFBAuthFailed
	}

	st := k.EnsureUsers(context.Background(), []string{"offscreen_probe"})
	hs := st["offscreen_probe"]
	gotTS, err := time.Parse(time.RFC3339Nano, hs.LastErrorAt)
	if err != nil {
		t.Fatalf("parse LastErrorAt %q: %v", hs.LastErrorAt, err)
	}
	wantTS := baseTime.Add(14 * time.Second)
	if !gotTS.Equal(wantTS) {
		t.Fatalf("expected LastErrorAt=%s (completion time), got %s", wantTS, gotTS)
	}

	if err := WriteWatchdogState(WatchdogStatePath(home), WatchdogState{
		PID:               100,
		UpdatedAt:         wantTS.Format(time.RFC3339),
		HeadlessKeepalive: st,
	}); err != nil {
		t.Fatalf("WriteWatchdogState: %v", err)
	}

	if got, ok := readHeadlessFailureSince("offscreen_probe", baseTime.Add(5*time.Second)); !ok || got.ConsecutiveFailures != 1 {
		t.Fatalf("expected failure reported after connect completion, got ok=%t hs=%+v", ok, got)
	}
	if _, ok := readHeadlessFailureSince("offscreen_probe", wantTS.Add(time.Second)); ok {
		t.Fatal("stale failure older than attempt start must be ignored")
	}
}
