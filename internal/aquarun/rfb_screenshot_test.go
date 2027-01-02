package aquarun

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRFBScreenshotDecodersRawCopyZlibZRLE(t *testing.T) {
	fb := image.NewRGBA(image.Rect(0, 0, 8, 4))

	rawPx := []byte{
		10, 20, 30, 0,
		40, 50, 60, 0,
		70, 80, 90, 0,
		100, 110, 120, 0,
	}
	if err := rfbDecodeRawRect(fb, 0, 0, 2, 2, bytes.NewReader(rawPx)); err != nil {
		t.Fatalf("raw decode: %v", err)
	}
	if got := fb.RGBAAt(0, 0); got != (color.RGBA{R: 30, G: 20, B: 10, A: 255}) {
		t.Fatalf("raw (0,0) mismatch: %+v", got)
	}

	if err := rfbDecodeCopyRect(fb, 2, 0, 2, 2, 0, 0); err != nil {
		t.Fatalf("copyrect: %v", err)
	}
	if got := fb.RGBAAt(3, 1); got != (color.RGBA{R: 120, G: 110, B: 100, A: 255}) {
		t.Fatalf("copyrect (3,1) mismatch: %+v", got)
	}
	if err := rfbDecodeCopyRect(fb, 0, 0, 65535, 65535, 0, 0); err == nil {
		t.Fatal("oversized CopyRect must be rejected")
	}

	var zBuf bytes.Buffer
	zw := zlib.NewWriter(&zBuf)
	zRect1 := []byte{1, 2, 3, 0, 4, 5, 6, 0}
	_, _ = zw.Write(zRect1)
	_ = zw.Flush()
	chunk1 := append([]byte(nil), zBuf.Bytes()...)
	zBuf.Reset()
	zRect2 := []byte{7, 8, 9, 0, 11, 12, 13, 0}
	_, _ = zw.Write(zRect2)
	_ = zw.Flush()
	chunk2 := append([]byte(nil), zBuf.Bytes()...)

	var pZlib rfbPersistentZlib
	defer pZlib.Close()
	r1, err := pZlib.feed(chunk1)
	if err != nil {
		t.Fatalf("zlib feed 1: %v", err)
	}
	if err := rfbDecodeRawRect(fb, 4, 0, 2, 1, r1); err != nil {
		t.Fatalf("zlib rect 1: %v", err)
	}
	r2, err := pZlib.feed(chunk2)
	if err != nil {
		t.Fatalf("zlib feed 2: %v", err)
	}
	if err := rfbDecodeRawRect(fb, 4, 1, 2, 1, r2); err != nil {
		t.Fatalf("zlib rect 2: %v", err)
	}
	if got := fb.RGBAAt(5, 1); got != (color.RGBA{R: 13, G: 12, B: 11, A: 255}) {
		t.Fatalf("persistent zlib (5,1) mismatch: %+v", got)
	}

	zrleSolid := []byte{1, 255, 128, 64}
	if err := rfbDecodeZRLERect(fb, 0, 2, 2, 2, bytes.NewReader(zrleSolid)); err != nil {
		t.Fatalf("zrle solid: %v", err)
	}
	if got := fb.RGBAAt(1, 3); got != (color.RGBA{R: 64, G: 128, B: 255, A: 255}) {
		t.Fatalf("zrle solid mismatch: %+v", got)
	}

	zrlePacked2 := []byte{
		2,
		0, 0, 200,
		0, 200, 0,
		0x40,
		0x80,
	}
	if err := rfbDecodeZRLERect(fb, 2, 2, 2, 2, bytes.NewReader(zrlePacked2)); err != nil {
		t.Fatalf("zrle packed2: %v", err)
	}
	if got := fb.RGBAAt(2, 2); got != (color.RGBA{R: 200, G: 0, B: 0, A: 255}) {
		t.Fatalf("zrle packed2 (2,2) mismatch: %+v", got)
	}
	if got := fb.RGBAAt(3, 2); got != (color.RGBA{R: 0, G: 200, B: 0, A: 255}) {
		t.Fatalf("zrle packed2 (3,2) mismatch: %+v", got)
	}

	zrlePlainRLE := []byte{
		128,
		5, 10, 15, 2,
		20, 25, 30, 0,
	}
	if err := rfbDecodeZRLERect(fb, 4, 2, 2, 2, bytes.NewReader(zrlePlainRLE)); err != nil {
		t.Fatalf("zrle plain rle: %v", err)
	}
	if got := fb.RGBAAt(5, 3); got != (color.RGBA{R: 30, G: 25, B: 20, A: 255}) {
		t.Fatalf("zrle plain rle (5,3) mismatch: %+v", got)
	}

	zrlePalRLE := []byte{
		130,
		1, 2, 250,
		250, 2, 1,
		0x80, 1,
		0x01,
		0x00,
	}
	if err := rfbDecodeZRLERect(fb, 6, 2, 2, 2, bytes.NewReader(zrlePalRLE)); err != nil {
		t.Fatalf("zrle pal rle: %v", err)
	}
	if got := fb.RGBAAt(6, 3); got != (color.RGBA{R: 1, G: 2, B: 250, A: 255}) {
		t.Fatalf("zrle pal rle (6,3) mismatch: %+v", got)
	}
}

func writeTestEncryptedRFBStream(conn net.Conn, encMode cipher.BlockMode, payload []byte, maxChunk int) error {
	for off := 0; off < len(payload); off += maxChunk {
		end := off + maxChunk
		if end > len(payload) {
			end = len(payload)
		}
		chunk := payload[off:end]
		baseLen := 2 + len(chunk)
		rem := (baseLen + 20) % 16
		fillLen := 0
		if rem != 0 {
			fillLen = 16 - rem
		}
		plain := make([]byte, baseLen+fillLen+20)
		binary.BigEndian.PutUint16(plain[0:2], uint16(len(chunk)))
		copy(plain[2:], chunk)
		mac := sha1.New()
		var zeroSeq [4]byte
		mac.Write(zeroSeq[:])
		mac.Write(plain[:baseLen+fillLen])
		copy(plain[baseLen+fillLen:], mac.Sum(nil))
		ct := make([]byte, len(plain))
		encMode.CryptBlocks(ct, plain)
		frame := make([]byte, 2+len(ct))
		binary.BigEndian.PutUint16(frame[0:2], uint16(len(ct)))
		copy(frame[2:], ct)
		if _, err := conn.Write(frame); err != nil {
			return err
		}
	}
	return nil
}

func buildTestZlibRectFBU(x, y, w, h uint16, b, g, r byte, zw *zlib.Writer, zBuf *bytes.Buffer) []byte {
	raw := make([]byte, int(w)*int(h)*4)
	for i := 0; i < len(raw); i += 4 {
		raw[i] = b
		raw[i+1] = g
		raw[i+2] = r
	}
	_, _ = zw.Write(raw)
	_ = zw.Flush()
	comp := append([]byte(nil), zBuf.Bytes()...)
	zBuf.Reset()

	out := make([]byte, 4+12+4+len(comp))
	out[0] = 0x00
	binary.BigEndian.PutUint16(out[2:4], 1)
	binary.BigEndian.PutUint16(out[4:6], x)
	binary.BigEndian.PutUint16(out[6:8], y)
	binary.BigEndian.PutUint16(out[8:10], w)
	binary.BigEndian.PutUint16(out[10:12], h)
	binary.BigEndian.PutUint32(out[12:16], rfbEncodingZlib)
	binary.BigEndian.PutUint32(out[16:20], uint32(len(comp)))
	copy(out[20:], comp)
	return out
}

func contractCaptureHeadlessRFBScreenshotEndToEndEncrypted(t *testing.T) {
	if _, err := CaptureHeadlessRFBScreenshot(context.Background(), RFBScreenshotOptions{
		Addr:     "192.0.2.10:5900",
		User:     "e2e",
		Password: "secret",
	}); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected non-loopback rejection, got %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	displayInfo := buildTestRFBDisplayInfoFBU(12, 8, 12, 8, 0xffffffff, []testRFBDisplayEntry{
		{ID: 1, Scale: 1.0, Logical: [4]uint16{0, 0, 4, 8}, Pixel: [4]uint16{0, 0, 4, 8}, Flags: rfbDisplayFlagMain},
		{ID: 2, Scale: 1.0, Logical: [4]uint16{4, 4, 8, 12}, Pixel: [4]uint16{4, 4, 8, 12}, Flags: 0},
	})
	srv := &mockRFBServer{
		ln:           ln,
		wantUser:     "e2e",
		wantPass:     "Pass!99",
		sessionOffer: true,
		serverWidth:  12,
		serverHeight: 8,
		onEncryptedReady: func(conn net.Conn, encMode cipher.BlockMode) error {
			var zBuf bytes.Buffer
			zw := zlib.NewWriter(&zBuf)
			disp1 := buildTestZlibRectFBU(0, 0, 8, 4, 10, 20, 240, zw, &zBuf)
			disp2 := buildTestZlibRectFBU(4, 4, 8, 4, 230, 180, 15, zw, &zBuf)
			stream := make([]byte, 0, len(displayInfo)+len(disp1)+len(disp2))
			stream = append(stream, displayInfo...)
			stream = append(stream, disp1...)
			stream = append(stream, disp2...)
			return writeTestEncryptedRFBStream(conn, encMode, stream, 24)
		},
	}
	srv.wg.Add(1)
	go srv.acceptLoop()
	t.Cleanup(func() {
		_ = ln.Close()
		srv.wg.Wait()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	mainRes, err := CaptureHeadlessRFBScreenshot(ctx, RFBScreenshotOptions{
		Addr:     srv.addr(),
		User:     "e2e",
		Password: "Pass!99",
		Display:  "main",
	})
	if err != nil {
		t.Fatalf("main screenshot failed: %v", err)
	}
	if mainRes.Width != 8 || mainRes.Height != 4 || mainRes.Display != "main" || mainRes.DisplayCount != 2 {
		t.Fatalf("unexpected main metadata: %+v", mainRes)
	}
	mainImg, err := png.Decode(bytes.NewReader(mainRes.PNG))
	if err != nil {
		t.Fatalf("decode main png: %v", err)
	}
	if c := color.RGBAModel.Convert(mainImg.At(3, 2)).(color.RGBA); c != (color.RGBA{R: 240, G: 20, B: 10, A: 255}) {
		t.Fatalf("unexpected main pixel: %+v", c)
	}

	d2Res, err := CaptureHeadlessRFBScreenshot(ctx, RFBScreenshotOptions{
		Addr:     srv.addr(),
		User:     "e2e",
		Password: "Pass!99",
		Display:  "2",
	})
	if err != nil {
		t.Fatalf("display 2 screenshot failed: %v", err)
	}
	if d2Res.Width != 8 || d2Res.Height != 4 || d2Res.Display != "2" {
		t.Fatalf("unexpected display 2 metadata: %+v", d2Res)
	}
	d2Img, err := png.Decode(bytes.NewReader(d2Res.PNG))
	if err != nil {
		t.Fatalf("decode display 2 png: %v", err)
	}
	if c := color.RGBAModel.Convert(d2Img.At(1, 1)).(color.RGBA); c != (color.RGBA{R: 15, G: 180, B: 230, A: 255}) {
		t.Fatalf("unexpected display 2 pixel: %+v", c)
	}

	allRes, err := CaptureHeadlessRFBScreenshot(ctx, RFBScreenshotOptions{
		Addr:     srv.addr(),
		User:     "e2e",
		Password: "Pass!99",
		Display:  "all",
	})
	if err != nil {
		t.Fatalf("all screenshot failed: %v", err)
	}
	if allRes.Width != 12 || allRes.Height != 8 || allRes.Display != "all" {
		t.Fatalf("unexpected all metadata: %+v", allRes)
	}
	allImg, err := png.Decode(bytes.NewReader(allRes.PNG))
	if err != nil {
		t.Fatalf("decode all png: %v", err)
	}
	if c := color.RGBAModel.Convert(allImg.At(10, 1)).(color.RGBA); c != (color.RGBA{R: 0, G: 0, B: 0, A: 255}) {
		t.Fatalf("expected opaque black dead corner in L-shaped all capture, got %+v", c)
	}
	if srv.gotClick.Load() || srv.gotReturn.Load() || srv.gotClearField.Load() {
		t.Fatal("RFB screenshot must never inject mouse clicks or keystrokes")
	}
}

func captureStdoutStderr(t *testing.T, fn func() int) (int, string, string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = wOut, wErr
	rc := fn()
	_ = wOut.Close()
	_ = wErr.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	outBytes, _ := io.ReadAll(rOut)
	errBytes, _ := io.ReadAll(rErr)
	_ = rOut.Close()
	_ = rErr.Close()
	return rc, string(outBytes), string(errBytes)
}

func contractRunScreenshotCLIContracts(t *testing.T) {
	origGOOS := screenshotGOOS
	origHas := screenshotHasKeychainFn
	origRead := screenshotReadKeychainFn
	origCap := screenshotCaptureFn
	t.Cleanup(func() {
		screenshotGOOS = origGOOS
		screenshotHasKeychainFn = origHas
		screenshotReadKeychainFn = origRead
		screenshotCaptureFn = origCap
	})

	screenshotGOOS = func() string { return "linux" }
	rc, out, _ := captureStdoutStderr(t, func() int { return RunScreenshot([]string{"--json"}) })
	if rc != 2 || !strings.Contains(out, "requires macOS") {
		t.Fatalf("expected exit 2 on non-darwin, got rc=%d out=%q", rc, out)
	}

	screenshotGOOS = func() string { return "darwin" }
	selfKeychainTouched := false
	screenshotHasKeychainFn = func(string) bool {
		selfKeychainTouched = true
		return false
	}
	if selfUser := strings.TrimSpace(CurrentUsername()); selfUser != "" {
		rc, out, _ = captureStdoutStderr(t, func() int { return RunScreenshot([]string{"--user", selfUser, "--json"}) })
		if rc != 2 || selfKeychainTouched {
			t.Fatalf("expected primary user %q rejected with exit 2 before keychain lookup, got rc=%d touched=%t out=%q", selfUser, rc, selfKeychainTouched, out)
		}
	}
	screenshotHasKeychainFn = func(string) bool { return false }
	rc, out, _ = captureStdoutStderr(t, func() int { return RunScreenshot([]string{"--user", "offscreen_shot", "--display", "bad", "--json"}) })
	if rc != 2 || !strings.Contains(out, "invalid display selector") {
		t.Fatalf("expected exit 2 on invalid display selector, got rc=%d out=%q", rc, out)
	}

	rc, out, _ = captureStdoutStderr(t, func() int { return RunScreenshot([]string{"--user", "offscreen_shot", "--json"}) })
	if rc != 2 || !strings.Contains(out, "aquarun connect --save-keychain") {
		t.Fatalf("expected exit 2 with save-keychain guidance, got rc=%d out=%q", rc, out)
	}

	screenshotHasKeychainFn = func(string) bool { return true }
	screenshotReadKeychainFn = func(string) (string, error) { return "secret", nil }
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 4, 3)))
	screenshotCaptureFn = func(_ context.Context, opts RFBScreenshotOptions) (RFBScreenshotResult, error) {
		if opts.Addr != DefaultHeadlessRFBAddr {
			return RFBScreenshotResult{}, errors.New("non-loopback addr")
		}
		return RFBScreenshotResult{
			PNG:          pngBuf.Bytes(),
			Width:        4,
			Height:       3,
			Display:      opts.Display,
			DisplayCount: 2,
		}, nil
	}

	outFile := filepath.Join(t.TempDir(), "nested", "shot.png")
	if err := os.MkdirAll(filepath.Dir(outFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outFile, []byte("old-private"), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, out, _ = captureStdoutStderr(t, func() int {
		return RunScreenshot([]string{"--user", "offscreen_shot", "--display", "main", "--json", outFile})
	})
	if rc != 0 {
		t.Fatalf("expected exit 0, got rc=%d out=%q", rc, out)
	}
	var rec ScreenshotReceipt
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatalf("decode JSON receipt: %v (%q)", err, out)
	}
	if !rec.OK || rec.Width != 4 || rec.Height != 3 || rec.DisplayCount != 2 || rec.Bytes != len(pngBuf.Bytes()) {
		t.Fatalf("unexpected receipt: %+v", rec)
	}
	info, err := os.Stat(outFile)
	if err != nil {
		t.Fatalf("stat screenshot: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected private 0600 screenshot permission, got %04o", info.Mode().Perm())
	}
	diskBytes, err := os.ReadFile(outFile)
	if err != nil || !bytes.Equal(diskBytes, pngBuf.Bytes()) {
		t.Fatalf("written PNG mismatch: err=%v len=%d", err, len(diskBytes))
	}
}

func contractCaptureHeadlessRFBScreenshotLateLayoutAndPartialFrame(t *testing.T) {
	origGrace := rfbScreenshotLayoutGraceWait
	rfbScreenshotLayoutGraceWait = 120 * time.Millisecond
	t.Cleanup(func() { rfbScreenshotLayoutGraceWait = origGrace })

	t.Run("late_display_info_crops_main_and_allows_display_2", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		displayInfo := buildTestRFBDisplayInfoFBU(12, 8, 12, 8, 0xffffffff, []testRFBDisplayEntry{
			{ID: 1, Scale: 1.0, Logical: [4]uint16{0, 0, 8, 6}, Pixel: [4]uint16{0, 0, 8, 6}, Flags: rfbDisplayFlagMain},
			{ID: 2, Scale: 1.0, Logical: [4]uint16{0, 6, 8, 12}, Pixel: [4]uint16{0, 6, 8, 12}, Flags: 0},
		})
		srv := &mockRFBServer{
			ln:           ln,
			wantUser:     "e2e",
			wantPass:     "Pass!99",
			sessionOffer: true,
			serverWidth:  12,
			serverHeight: 8,
			onEncryptedReady: func(conn net.Conn, encMode cipher.BlockMode) error {
				var zBuf bytes.Buffer
				zw := zlib.NewWriter(&zBuf)
				left := buildTestZlibRectFBU(0, 0, 6, 8, 10, 20, 200, zw, &zBuf)
				right := buildTestZlibRectFBU(6, 0, 6, 8, 200, 20, 10, zw, &zBuf)
				if err := writeTestEncryptedRFBStream(conn, encMode, append(left, right...), 48); err != nil {
					return err
				}
				time.Sleep(25 * time.Millisecond)
				return writeTestEncryptedRFBStream(conn, encMode, displayInfo, 48)
			},
		}
		srv.wg.Add(1)
		go srv.acceptLoop()
		t.Cleanup(func() { _ = ln.Close(); srv.wg.Wait() })

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mainRes, err := CaptureHeadlessRFBScreenshot(ctx, RFBScreenshotOptions{Addr: srv.addr(), User: "e2e", Password: "Pass!99", Display: "main"})
		if err != nil {
			t.Fatalf("late-layout main failed: %v", err)
		}
		if mainRes.Width != 6 || mainRes.Height != 8 || mainRes.DisplayCount != 2 {
			t.Fatalf("expected 6x8 display_count=2 after late 0x451, got %+v", mainRes)
		}
		d2Res, err := CaptureHeadlessRFBScreenshot(ctx, RFBScreenshotOptions{Addr: srv.addr(), User: "e2e", Password: "Pass!99", Display: "2"})
		if err != nil {
			t.Fatalf("late-layout display 2 failed: %v", err)
		}
		if d2Res.Width != 6 || d2Res.Height != 8 || d2Res.Display != "2" {
			t.Fatalf("expected display 2 6x8 after late 0x451, got %+v", d2Res)
		}
	})

	t.Run("partial_frame_without_layout_fails_instead_of_returning_half_black", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &mockRFBServer{
			ln:           ln,
			wantUser:     "e2e",
			wantPass:     "Pass!99",
			sessionOffer: true,
			serverWidth:  12,
			serverHeight: 8,
			onEncryptedReady: func(conn net.Conn, encMode cipher.BlockMode) error {
				var zBuf bytes.Buffer
				zw := zlib.NewWriter(&zBuf)
				half := buildTestZlibRectFBU(0, 0, 6, 8, 10, 20, 200, zw, &zBuf)
				return writeTestEncryptedRFBStream(conn, encMode, half, 48)
			},
		}
		srv.wg.Add(1)
		go srv.acceptLoop()
		t.Cleanup(func() { _ = ln.Close(); srv.wg.Wait() })

		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		if res, err := CaptureHeadlessRFBScreenshot(ctx, RFBScreenshotOptions{Addr: srv.addr(), User: "e2e", Password: "Pass!99", Display: "main"}); err == nil {
			t.Fatalf("expected partial frame without layout to fail, got success %+v", res)
		}
	})
}

func contractDialHeadlessRFBReadOnlyTransportIsolation(t *testing.T) {
	srv := startMockAppleRFBServer(t, "e2e", "Pass!99", true, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	transport, err := dialHeadlessRFBReadOnly(ctx, RFBScreenshotOptions{
		Addr:     srv.addr(),
		User:     "e2e",
		Password: "Pass!99",
	})
	if err != nil {
		t.Fatalf("dialHeadlessRFBReadOnly: %v", err)
	}
	w, h := transport.framebufferSize()
	if w != 1920 || h != 1080 {
		t.Fatalf("unexpected framebufferSize: %dx%d", w, h)
	}
	if !transport.encrypted {
		t.Fatal("read-only transport must enable encrypted record layer")
	}
	var zeroKey [16]byte
	if transport.wrapKey != zeroKey {
		t.Fatal("read-only transport must zero wrapKey after rekey")
	}
	if err := transport.DisarmUpdates(); err != nil {
		t.Fatalf("DisarmUpdates failed: %v", err)
	}
	if err := transport.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := transport.Close(); err != nil {
		t.Fatalf("second Close must be idempotent: %v", err)
	}
	if err := transport.DisarmUpdates(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("expected net.ErrClosed after Close, got %v", err)
	}
	if srv.gotClick.Load() || srv.gotReturn.Load() || srv.gotClearField.Load() {
		t.Fatal("read-only transport must never inject input events")
	}
}

func TestContractXcodeDoctorPruneAndRFBScreenshot(t *testing.T) {
	t.Run("evaluate_xcode_first_launch_check", contractEvaluateXcodeFirstLaunchCheck)
	t.Run("apply_privileged_xcode_first_launch", contractApplyPrivilegedXcodeFirstLaunch)
	t.Run("evaluate_init_plan_xcode_first_launch_pending", contractEvaluateInitPlanXcodeFirstLaunchPending)
	t.Run("default_check_xcode_first_launch_ignores_caller_path", contractDefaultCheckXcodeFirstLaunchIgnoresCallerPATH)
	t.Run("prune_stale_remote_binaries_shell_safety", contractPruneStaleRemoteBinariesShellSafety)
	t.Run("prune_stale_remote_binaries_fail_closed_on_unreadable_plist", contractPruneStaleRemoteBinariesFailClosedOnUnreadablePlist)
	t.Run("dial_headless_rfb_read_only_transport_isolation", contractDialHeadlessRFBReadOnlyTransportIsolation)
	t.Run("capture_headless_rfb_screenshot_end_to_end_encrypted", contractCaptureHeadlessRFBScreenshotEndToEndEncrypted)
	t.Run("capture_headless_rfb_screenshot_late_layout_and_partial_frame", contractCaptureHeadlessRFBScreenshotLateLayoutAndPartialFrame)
	t.Run("run_screenshot_cli_contracts", contractRunScreenshotCLIContracts)
}
