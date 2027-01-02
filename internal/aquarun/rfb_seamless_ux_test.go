package aquarun

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type mockRFBServer struct {
	ln               net.Listener
	wantUser         string
	wantPass         string
	sessionOffer     bool
	serverWidth      uint16
	serverHeight     uint16
	displayInfoFBU   []byte
	onEncryptedReady func(conn net.Conn, encMode cipher.BlockMode) error
	locked           atomic.Bool
	gotDisarm        atomic.Bool
	gotClick         atomic.Bool
	gotReturn        atomic.Bool
	gotClearField    atomic.Bool
	shiftDown        atomic.Bool
	shiftDownSeen    atomic.Bool
	shiftUpSeen      atomic.Bool
	dialCount        atomic.Int32
	mu               sync.Mutex
	clickX           uint16
	clickY           uint16
	typedRunes       []rune
	selectedAll      bool
	serverErr        error
	wg               sync.WaitGroup
}

func startMockAppleRFBServer(t *testing.T, wantUser, wantPass string, startLocked, sessionOffer bool) *mockRFBServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock RFB: %v", err)
	}
	s := &mockRFBServer{
		ln:           ln,
		wantUser:     wantUser,
		wantPass:     wantPass,
		sessionOffer: sessionOffer,
	}
	s.locked.Store(startLocked)
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

func (s *mockRFBServer) addr() string {
	return s.ln.Addr().String()
}

func (s *mockRFBServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer c.Close()
			if hErr := s.handleConn(c); hErr != nil && !errors.Is(hErr, io.EOF) && !errors.Is(hErr, net.ErrClosed) {
				s.mu.Lock()
				s.serverErr = hErr
				s.mu.Unlock()
			}
		}(conn)
	}
}

func decryptARDBlock(wrapKey [16]byte, enc []byte) (string, string, error) {
	if len(enc) != 128 {
		return "", "", errors.New("bad cred len")
	}
	blk, err := aes.NewCipher(wrapKey[:])
	if err != nil {
		return "", "", err
	}
	plain := make([]byte, 128)
	for off := 0; off < 128; off += 16 {
		blk.Decrypt(plain[off:off+16], enc[off:off+16])
	}
	readC := func(b []byte) string {
		for i, c := range b {
			if c == 0 {
				return string(b[:i])
			}
		}
		return string(b)
	}
	return readC(plain[:64]), readC(plain[64:128]), nil
}

func (s *mockRFBServer) handleConn(conn net.Conn) error {
	s.dialCount.Add(1)
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte("RFB 003.889\n")); err != nil {
		return err
	}
	var ver [12]byte
	if _, err := io.ReadFull(conn, ver[:]); err != nil {
		return err
	}
	if string(ver[:]) != "RFB 003.889\n" {
		return errors.New("unexpected client version")
	}
	if _, err := conn.Write([]byte{2, 30, 33}); err != nil {
		return err
	}
	var chosen [1]byte
	if _, err := io.ReadFull(conn, chosen[:]); err != nil {
		return err
	}
	if chosen[0] != 30 {
		return errors.New("client did not select type 30")
	}

	prime, err := rand.Prime(rand.Reader, 512)
	if err != nil {
		return err
	}
	keyLen := 64
	g := big.NewInt(5)
	sPriv := big.NewInt(1337)
	sPub := new(big.Int).Exp(g, sPriv, prime)

	primeBytes := make([]byte, keyLen)
	prime.FillBytes(primeBytes)
	sPubBytes := make([]byte, keyLen)
	sPub.FillBytes(sPubBytes)

	var dhHdr [4]byte
	binary.BigEndian.PutUint16(dhHdr[0:2], 5)
	binary.BigEndian.PutUint16(dhHdr[2:4], uint16(keyLen))
	pkt := append(dhHdr[:], primeBytes...)
	pkt = append(pkt, sPubBytes...)
	if _, err := conn.Write(pkt); err != nil {
		return err
	}

	encCreds := make([]byte, 128)
	if _, err := io.ReadFull(conn, encCreds); err != nil {
		return err
	}
	cPubBytes := make([]byte, keyLen)
	if _, err := io.ReadFull(conn, cPubBytes); err != nil {
		return err
	}
	cPub := new(big.Int).SetBytes(cPubBytes)
	shared := new(big.Int).Exp(cPub, sPriv, prime)
	sharedBytes := make([]byte, keyLen)
	shared.FillBytes(sharedBytes)
	wrapKey := md5.Sum(sharedBytes)

	user, pass, err := decryptARDBlock(wrapKey, encCreds)
	if err != nil {
		return err
	}
	if user != s.wantUser || pass != s.wantPass {
		var failRes [4]byte
		binary.BigEndian.PutUint32(failRes[:], 1)
		_, _ = conn.Write(failRes[:])
		return nil
	}
	var okRes [4]byte
	if _, err := conn.Write(okRes[:]); err != nil {
		return err
	}

	var clientInit [1]byte
	if _, err := io.ReadFull(conn, clientInit[:]); err != nil {
		return err
	}
	if clientInit[0] != 0xc1 {
		return errors.New("expected ClientInit 0xc1")
	}

	flags := uint32(0x52)
	if s.sessionOffer {
		flags |= 0x04
	}
	nameBytes := []byte("MockMac")
	extName := make([]byte, 22+len(nameBytes))
	binary.BigEndian.PutUint32(extName[2:6], flags)
	copy(extName[22:], nameBytes)

	serverInit := make([]byte, 24+len(extName))
	sw := s.serverWidth
	if sw == 0 {
		sw = 1920
	}
	sh := s.serverHeight
	if sh == 0 {
		sh = 1080
	}
	binary.BigEndian.PutUint16(serverInit[0:2], sw)
	binary.BigEndian.PutUint16(serverInit[2:4], sh)
	binary.BigEndian.PutUint32(serverInit[20:24], uint32(len(extName)))
	copy(serverInit[24:], extName)
	if _, err := conn.Write(serverInit); err != nil {
		return err
	}

	if s.sessionOffer {
		offer := make([]byte, 2+74)
		binary.BigEndian.PutUint16(offer[0:2], 74)
		binary.BigEndian.PutUint16(offer[2:4], 1)
		binary.BigEndian.PutUint32(offer[4:8], 0x5)
		copy(offer[12:], "ConsoleUser")
		if _, err := conn.Write(offer); err != nil {
			return err
		}
		ansLen, err := rfbReadU16(conn)
		if err != nil {
			return err
		}
		ansBody := make([]byte, ansLen)
		if _, err := io.ReadFull(conn, ansBody); err != nil {
			return err
		}
		if len(ansBody) != 200 || ansBody[6] != 2 {
			return errors.New("expected SessionSelect Command 2")
		}
		u2, p2, err := decryptARDBlock(wrapKey, ansBody[72:200])
		if err != nil {
			return err
		}
		verdict := make([]byte, 2+80)
		binary.BigEndian.PutUint16(verdict[0:2], 80)
		binary.BigEndian.PutUint16(verdict[2:4], 1)
		if u2 != s.wantUser || p2 != s.wantPass {
			verdict[4] = 1
		}
		if _, err := conn.Write(verdict); err != nil {
			return err
		}
		if verdict[4] != 0 {
			return nil
		}
	}

	var viewerInfo [66]byte
	if _, err := io.ReadFull(conn, viewerInfo[:]); err != nil {
		return err
	}
	var setMode [4]byte
	if _, err := io.ReadFull(conn, setMode[:]); err != nil {
		return err
	}
	var setEnc1 [12]byte
	if _, err := io.ReadFull(conn, setEnc1[:]); err != nil {
		return err
	}
	var setEnc2 [8]byte
	if _, err := io.ReadFull(conn, setEnc2[:]); err != nil {
		return err
	}

	var recKey [16]byte
	var recIV [16]byte
	_, _ = io.ReadFull(rand.Reader, recKey[:])
	_, _ = io.ReadFull(rand.Reader, recIV[:])

	wrapBlk, err := aes.NewCipher(wrapKey[:])
	if err != nil {
		return err
	}
	var wrappedKey [16]byte
	var wrappedIV [16]byte
	wrapBlk.Encrypt(wrappedKey[:], recKey[:])
	wrapBlk.Encrypt(wrappedIV[:], recIV[:])

	rekey := make([]byte, 4+12+36)
	rekey[0] = 0x00
	binary.BigEndian.PutUint16(rekey[2:4], 1)
	binary.BigEndian.PutUint32(rekey[12:16], 0x44f)
	binary.BigEndian.PutUint32(rekey[16:20], 1)
	copy(rekey[20:36], wrappedKey[:])
	copy(rekey[36:52], wrappedIV[:])
	if _, err := conn.Write(rekey); err != nil {
		return err
	}

	_ = conn.SetDeadline(time.Time{})
	recBlk, err := aes.NewCipher(recKey[:])
	if err != nil {
		return err
	}
	if s.onEncryptedReady != nil {
		encBlk, err := aes.NewCipher(recKey[:])
		if err != nil {
			return err
		}
		encMode := cipher.NewCBCEncrypter(encBlk, recIV[:])
		if err := s.onEncryptedReady(conn, encMode); err != nil {
			return err
		}
	}
	if len(s.displayInfoFBU) > 0 {
		encBlk, err := aes.NewCipher(recKey[:])
		if err != nil {
			return err
		}
		encMode := cipher.NewCBCEncrypter(encBlk, recIV[:])
		if err := writeTestEncryptedRFBStream(conn, encMode, s.displayInfoFBU, len(s.displayInfoFBU)); err != nil {
			return err
		}
	}
	decMode := cipher.NewCBCDecrypter(recBlk, recIV[:])
	var seq uint32
	cmdDown := false

	for {
		ctLen, err := rfbReadU16(conn)
		if err != nil {
			return err
		}
		if ctLen == 0 || ctLen%16 != 0 {
			return errors.New("invalid encrypted record length")
		}
		ct := make([]byte, ctLen)
		if _, err := io.ReadFull(conn, ct); err != nil {
			return err
		}
		plain := make([]byte, ctLen)
		decMode.CryptBlocks(plain, ct)
		if len(plain) < 22 {
			return errors.New("record too short")
		}
		payloadPart := plain[:len(plain)-20]
		macPart := plain[len(plain)-20:]
		h := sha1.New()
		var seqBuf [4]byte
		binary.BigEndian.PutUint32(seqBuf[:], seq)
		h.Write(seqBuf[:])
		h.Write(payloadPart)
		if !bytes.Equal(h.Sum(nil), macPart) {
			return errors.New("record SHA-1 mismatch")
		}
		seq++

		bodyLen := int(binary.BigEndian.Uint16(payloadPart[0:2]))
		if 2+bodyLen > len(payloadPart) {
			return errors.New("invalid record body length")
		}
		body := payloadPart[2 : 2+bodyLen]
		if len(body) == 0 {
			continue
		}
		switch body[0] {
		case 0x09:
			if len(body) >= 8 {
				interval := binary.BigEndian.Uint32(body[4:8])
				if interval == rfbDisarmIntervalUS {
					s.gotDisarm.Store(true)
				}
			}
		case 0x10:
			if len(body) != 18 {
				return errors.New("invalid 0x10 message length")
			}
			var dec [16]byte
			recBlk.Decrypt(dec[:], body[2:18])
			if dec[10] == 0xff {
				if dec[11] == 0x01 {
					s.mu.Lock()
					s.clickX = binary.BigEndian.Uint16(dec[12:14])
					s.clickY = binary.BigEndian.Uint16(dec[14:16])
					s.mu.Unlock()
					s.gotClick.Store(true)
				}
			} else if dec[0] == 0xff {
				down := dec[1] == 1
				keysym := binary.BigEndian.Uint32(dec[2:6])
				if keysym == rfbKeysymCommandL {
					cmdDown = down
				} else if keysym == rfbKeysymShiftL {
					s.shiftDown.Store(down)
					if down {
						s.shiftDownSeen.Store(true)
					} else {
						s.shiftUpSeen.Store(true)
					}
				} else if down {
					if keysym == rfbKeysymReturn {
						s.gotReturn.Store(true)
						s.mu.Lock()
						typed := string(s.typedRunes)
						s.selectedAll = false
						s.mu.Unlock()
						if typed == s.wantPass {
							s.locked.Store(false)
						}
					} else if cmdDown && (keysym == 'a' || keysym == 'A') {
						s.mu.Lock()
						s.selectedAll = true
						s.mu.Unlock()
					} else if keysym == rfbKeysymBackSpace {
						s.mu.Lock()
						if s.selectedAll {
							s.typedRunes = nil
							s.selectedAll = false
							s.gotClearField.Store(true)
						} else if len(s.typedRunes) > 0 {
							s.typedRunes = s.typedRunes[:len(s.typedRunes)-1]
						}
						s.mu.Unlock()
					} else if keysym != rfbKeysymShiftL {
						r := rune(keysym)
						if keysym >= 0x01000000 {
							r = rune(keysym & 0x00ffffff)
						}
						s.mu.Lock()
						if s.selectedAll {
							s.typedRunes = []rune{r}
							s.selectedAll = false
						} else {
							s.typedRunes = append(s.typedRunes, r)
						}
						s.mu.Unlock()
					}
				}
			}
		}
	}
}

func TestContractHeadlessRFBAndSeamlessUX(t *testing.T) {
	for _, bad := range []string{"192.168.1.10:5900", "example.com:5900", "0.0.0.0:5900", "127.0.0.1", ""} {
		if err := ValidateLoopbackRFBAddr(bad); err == nil {
			t.Fatalf("ValidateLoopbackRFBAddr(%q) unexpectedly succeeded", bad)
		}
	}
	for _, okAddr := range []string{"127.0.0.1:5900", "[::1]:5900", "localhost:5900"} {
		if err := ValidateLoopbackRFBAddr(okAddr); err != nil {
			t.Fatalf("ValidateLoopbackRFBAddr(%q) failed: %v", okAddr, err)
		}
	}

	srv := startMockAppleRFBServer(t, "e2e", "Ab!9z", true, true)
	ctx := context.Background()

	_, wrongErr := DialHeadlessRFB(ctx, RFBClientOptions{
		Addr:     srv.addr(),
		User:     "e2e",
		Password: "wrong",
	})
	if !errors.Is(wrongErr, ErrRFBAuthFailed) {
		t.Fatalf("expected ErrRFBAuthFailed for wrong password, got %v", wrongErr)
	}

	client, err := DialHeadlessRFB(ctx, RFBClientOptions{
		Addr:     srv.addr(),
		User:     "e2e",
		Password: "Ab!9z",
	})
	if err != nil {
		t.Fatalf("DialHeadlessRFB failed: %v", err)
	}
	defer client.Close()

	unlocked, err := client.UnlockIfLocked(ctx, RFBClientOptions{
		User:           "e2e",
		Password:       "Ab!9z",
		ClickHoldoff:   5 * time.Millisecond,
		PostClickDelay: 5 * time.Millisecond,
		KeyDelay:       1 * time.Millisecond,
		UnlockWait:     2 * time.Second,
		IsLockedFn: func(string) bool {
			return srv.locked.Load()
		},
	})
	if err != nil {
		t.Fatalf("UnlockIfLocked failed: %v", err)
	}
	if !unlocked {
		t.Fatal("expected unlocked=true for initially locked session")
	}
	if !srv.gotClick.Load() || !srv.gotReturn.Load() {
		t.Fatalf("expected click and Return keystroke, got click=%t return=%t", srv.gotClick.Load(), srv.gotReturn.Load())
	}
	deadline := time.Now().Add(time.Second)
	for !srv.gotDisarm.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !srv.gotDisarm.Load() {
		t.Fatal("expected AutoFrameBufferUpdate disarm (0xffffffff) after unlock")
	}
	if !client.Alive() {
		t.Fatal("expected headless RFB client to remain alive after unlock")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client Close failed: %v", err)
	}
	select {
	case <-client.Done():
	case <-time.After(time.Second):
		t.Fatal("expected Done channel to close after client.Close()")
	}
	srv.mu.Lock()
	sErr := srv.serverErr
	srv.mu.Unlock()
	if sErr != nil {
		t.Fatalf("mock RFB server error: %v", sErr)
	}

	t.Run("keepalive_lifecycle_and_circuit_breaker", contractRFBKeepaliveManagerLifecycleAndCircuitBreaker)
	t.Run("watchdog_headless_keepalive_and_binary_version", contractWatchdogEngineHeadlessKeepaliveAndBinaryVersion)
	t.Run("watchdog_restart_and_upgrade_reload", contractWatchdogRestartAndUpgradeReload)
	t.Run("doctor_outdated_watchdog_and_fix_safe_remediations", contractRunnerDoctorOutdatedWatchdogAndFixSafeRemediations)
	t.Run("privileged_power_helper_and_connect_keychain_flags", contractPrivilegedPowerHelperAndConnectKeychainFlags)
	t.Run("headless_review_regressions", contractHeadlessReviewRegressions)
}

type fakeRFBSession struct {
	alive  atomic.Bool
	closed atomic.Int32
}

func newFakeRFBSession() *fakeRFBSession {
	s := &fakeRFBSession{}
	s.alive.Store(true)
	return s
}

func (s *fakeRFBSession) Alive() bool { return s.alive.Load() }
func (s *fakeRFBSession) Close() error {
	s.alive.Store(false)
	s.closed.Add(1)
	return nil
}

func contractRFBKeepaliveManagerLifecycleAndCircuitBreaker(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	hasKey := true
	locked := false
	dialCalls := 0
	var currentSess *fakeRFBSession
	var dialErr error

	mgr := NewRFBKeepaliveManager(nil)
	mgr.NowFn = func() time.Time { return now }
	mgr.HasKeychainFn = func(string) bool { return hasKey }
	mgr.ReadKeychainFn = func(string) (string, error) { return "secret", nil }
	mgr.IsLockedFn = func(string) bool { return locked }
	mgr.ConnectFn = func(_ context.Context, _ RFBClientOptions) (RFBKeepaliveSession, bool, error) {
		dialCalls++
		if dialErr != nil {
			return nil, false, dialErr
		}
		currentSess = newFakeRFBSession()
		wasLocked := locked
		locked = false
		return currentSess, wasLocked, nil
	}

	st := mgr.EnsureUsers(context.Background(), []string{"offscreen_probe"})
	if dialCalls != 1 || !st["offscreen_probe"].Active || st["offscreen_probe"].State != HeadlessStateActive {
		t.Fatalf("expected initial connect, dialCalls=%d status=%+v", dialCalls, st["offscreen_probe"])
	}

	st = mgr.EnsureUsers(context.Background(), []string{"offscreen_probe"})
	if dialCalls != 1 || !st["offscreen_probe"].Active {
		t.Fatalf("expected existing alive session reuse, dialCalls=%d", dialCalls)
	}

	firstSess := currentSess
	locked = true
	st = mgr.EnsureUsers(context.Background(), []string{"offscreen_probe"})
	if dialCalls != 2 || firstSess.closed.Load() != 1 || !st["offscreen_probe"].Active {
		t.Fatalf("expected reconnect when screen locked, dialCalls=%d closed=%d status=%+v", dialCalls, firstSess.closed.Load(), st["offscreen_probe"])
	}

	currentSess.alive.Store(false)
	dialErr = ErrRFBAuthFailed
	for i := 1; i <= maxRFBAuthFailures; i++ {
		now = now.Add(10 * time.Minute)
		st = mgr.EnsureUsers(context.Background(), []string{"offscreen_probe"})
	}
	if st["offscreen_probe"].State != HeadlessStateAuthErr || dialCalls != 2+maxRFBAuthFailures {
		t.Fatalf("expected auth circuit breaker after %d failures, dialCalls=%d status=%+v", maxRFBAuthFailures, dialCalls, st["offscreen_probe"])
	}
	now = now.Add(1 * time.Hour)
	st = mgr.EnsureUsers(context.Background(), []string{"offscreen_probe"})
	if dialCalls != 2+maxRFBAuthFailures || st["offscreen_probe"].State != HeadlessStateAuthErr {
		t.Fatalf("circuit breaker must block further auth retries, dialCalls=%d status=%+v", dialCalls, st["offscreen_probe"])
	}

	mgr.ResetBackoff()
	dialErr = nil
	st = mgr.EnsureUsers(context.Background(), []string{"offscreen_probe"})
	if !st["offscreen_probe"].Active {
		t.Fatalf("expected recovery after ResetBackoff, status=%+v", st["offscreen_probe"])
	}

	hasKey = false
	lastSess := currentSess
	st = mgr.EnsureUsers(context.Background(), []string{"offscreen_probe"})
	if len(st) != 0 || lastSess.closed.Load() != 1 {
		t.Fatalf("expected session closed when keychain deleted, len=%d closed=%d", len(st), lastSess.closed.Load())
	}
	mgr.CloseAll()
}

func contractWatchdogEngineHeadlessKeepaliveAndBinaryVersion(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "watchdog-state.json")
	eventsPath := filepath.Join(dir, "events.jsonl")

	prevVer := Version
	Version = "v0.4.2-test"
	defer func() { Version = prevVer }()

	locked := true
	started := 0
	var fakeSess *fakeRFBSession

	rfbMgr := NewRFBKeepaliveManager(nil)
	rfbMgr.HasKeychainFn = func(u string) bool { return u == "offscreen_probe" }
	rfbMgr.ReadKeychainFn = func(string) (string, error) { return "secret", nil }
	rfbMgr.IsLockedFn = func(string) bool { return locked }
	rfbMgr.ConnectFn = func(_ context.Context, _ RFBClientOptions) (RFBKeepaliveSession, bool, error) {
		fakeSess = newFakeRFBSession()
		locked = false
		return fakeSess, true, nil
	}

	mgr := &RunnerManager{
		Config: Config{User: "offscreen_probe"},
	}
	eng := &WatchdogEngine{
		Manager:          mgr,
		Interval:         30 * time.Second,
		KeepAwakeEnabled: false,
		AquaWatchdog:     true,
		StatePath:        statePath,
		EventsPath:       eventsPath,
		RFBKeepalive:     rfbMgr,
		ScanRunnersFn: func() ([]RunnerView, []string, error) {
			return []RunnerView{{
				ID:          "demo",
				Mode:        RunnerModeOffscreen,
				User:        "offscreen_probe",
				SessionType: RunnerSessionAqua,
				State:       RunnerStatePendingAqua,
				DirExists:   true,
				PlistExists: true,
			}}, nil, nil
		},
		AquaProbeFn: func(_, _ string) (bool, string) {
			return !locked, "probed"
		},
		StartRunnerFn: func(id, mode, user string) (RunnerReceipt, error) {
			started++
			return RunnerReceipt{OK: true}, nil
		},
	}

	if err := eng.Step(); err != nil {
		t.Fatalf("Step failed: %v", err)
	}
	st := eng.State()
	if st.BinaryVersion != "v0.4.2-test" {
		t.Fatalf("expected BinaryVersion=v0.4.2-test, got %q", st.BinaryVersion)
	}
	if !st.HeadlessKeepalive["offscreen_probe"].Active {
		t.Fatalf("expected active headless keepalive, got %+v", st.HeadlessKeepalive)
	}
	if started != 1 {
		t.Fatalf("expected pending_aqua runner resumed on same tick after headless unlock, got starts=%d", started)
	}

	eng.Shutdown()
	if fakeSess == nil || fakeSess.closed.Load() != 1 {
		t.Fatal("expected Shutdown to close headless RFB session")
	}
	if len(eng.State().HeadlessKeepalive) != 0 {
		t.Fatalf("expected HeadlessKeepalive cleared on Shutdown, got %+v", eng.State().HeadlessKeepalive)
	}
}

func contractWatchdogRestartAndUpgradeReload(t *testing.T) {
	home := "/Users/dev"
	host := newFakeHost(RunnerModeHost, "dev", 501, home)
	plistPath := WatchdogPlistPath(home)
	host.files[plistPath] = []byte("<plist/>")
	host.launchd[WatchdogLabel] = LaunchdStatus{Loaded: true, State: "running", PID: 1234}

	mgr := &RunnerManager{
		GOOS:         "darwin",
		GOARCH:       "arm64",
		WatchdogHost: host,
		EventsPath:   filepath.Join(t.TempDir(), "events.jsonl"),
		Sleep:        func(time.Duration) {},
	}

	dryRec, err := mgr.WatchdogRestart(true)
	if err != nil || !dryRec.OK || len(dryRec.PlannedChanges) != 1 || len(host.kickstarts) != 0 {
		t.Fatalf("unexpected dry-run restart: rec=%+v err=%v kickstarts=%v", dryRec, err, host.kickstarts)
	}

	rec, err := mgr.WatchdogRestart(false)
	if err != nil || !rec.OK {
		t.Fatalf("WatchdogRestart failed: rec=%+v err=%v", rec, err)
	}
	if len(host.kickstarts) != 1 || host.kickstarts[0] != WatchdogLabel {
		t.Fatalf("expected in-place kickstart of %s, got %v", WatchdogLabel, host.kickstarts)
	}

	prevReload := upgradeReloadWatchdogFn
	prevHooks := upgradeRefreshRunnerHooksFn
	prevAgent := upgradeRefreshAgentFn
	defer func() {
		upgradeReloadWatchdogFn = prevReload
		upgradeRefreshRunnerHooksFn = prevHooks
		upgradeRefreshAgentFn = prevAgent
	}()
	var order []string
	reloaded := 0
	refreshedHooks := 0
	refreshed := 0
	upgradeReloadWatchdogFn = func(io.Writer) {
		reloaded++
		order = append(order, "reload_watchdog")
	}
	upgradeRefreshRunnerHooksFn = func(string, io.Writer) {
		refreshedHooks++
		order = append(order, "refresh_hooks")
	}
	upgradeRefreshAgentFn = func(string, io.Writer) {
		refreshed++
		order = append(order, "refresh_agent")
	}

	var buf bytes.Buffer
	postUpgradeReload("/usr/local/bin/aquarun", true, &buf)
	if reloaded != 0 || refreshedHooks != 0 || refreshed != 0 {
		t.Fatalf("expected --no-reload to skip hooks, got reloaded=%d hooks=%d refreshed=%d", reloaded, refreshedHooks, refreshed)
	}
	postUpgradeReload("/usr/local/bin/aquarun", false, &buf)
	if reloaded != 1 || refreshedHooks != 1 || refreshed != 1 {
		t.Fatalf("expected postUpgradeReload to reload watchdog, refresh runner hooks, and refresh agent, got reloaded=%d hooks=%d refreshed=%d", reloaded, refreshedHooks, refreshed)
	}
	if len(order) != 3 || order[0] != "refresh_hooks" || order[1] != "reload_watchdog" || order[2] != "refresh_agent" {
		t.Fatalf("postUpgradeReload must repair watchdog/hook binaries before reloading watchdog, got order=%v", order)
	}
}

func contractRunnerDoctorOutdatedWatchdogAndFixSafeRemediations(t *testing.T) {
	prevVer := Version
	Version = "v0.5.0"
	defer func() { Version = prevVer }()

	hostHome := "/Users/dev"
	offHome := "/Users/e2e"
	hostH := newFakeHost(RunnerModeHost, "dev", 501, hostHome)
	offH := newFakeHost(RunnerModeOffscreen, "e2e", 502, offHome)

	screensaverIdle := "300"
	offH.runFn = func(cmd string, _ []byte) ([]byte, error) {
		switch {
		case strings.Contains(cmd, screensaverReadCmd):
			return []byte(screensaverIdle + "\n"), nil
		case strings.Contains(cmd, screensaverWriteCmd):
			screensaverIdle = "0"
			return nil, nil
		default:
			return nil, nil
		}
	}

	setupRunner := func(id string, manualStop, healthy bool) {
		dir := filepath.Join(offHome, ".local", "share", "aquarun", "runners", id)
		label := RunnerLabelPrefix + id
		plistPath := filepath.Join(offHome, "Library", "LaunchAgents", label+".plist")
		rec := RunnerRecord{
			ID:            id,
			Mode:          RunnerModeOffscreen,
			User:          "e2e",
			SessionType:   RunnerSessionAqua,
			Dir:           dir,
			Label:         label,
			ManualStopped: manualStop,
		}
		_ = WriteRunnerRecord(offH, offHome, rec)
		if healthy {
			offH.dirs[dir] = true
			offH.files[filepath.Join(dir, ".runner")] = []byte(`{"agentName":"mac","gitHubUrl":"https://github.com/acme/repo"}`)
			offH.files[filepath.Join(dir, "runsvc.sh")] = []byte("#!/bin/sh\n")
			offH.perms[filepath.Join(dir, "runsvc.sh")] = 0o755
			offH.files[plistPath] = []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>` + label + `</string></dict></plist>`)
		}
	}
	setupRunner("auto-start", false, true)
	setupRunner("manual-stop", true, true)
	setupRunner("broken-runner", false, false)

	wdPlist := WatchdogPlistPath(hostHome)
	wdStatePath := WatchdogStatePath(hostHome)
	hostH.files[wdPlist] = []byte("<plist/>")
	hostH.launchd[WatchdogLabel] = LaunchdStatus{Loaded: true, State: "running", PID: 9001}
	oldStateRaw, _ := jsonMarshalIndentNewline(WatchdogState{
		PID:                 9001,
		BinaryVersion:       "v0.4.1",
		UpdatedAt:           time.Now().UTC().Format(time.RFC3339),
		KeepAwakeEnabled:    true,
		KeepAwakeActive:     true,
		AquaWatchdogEnabled: true,
		HeadlessKeepalive: map[string]HeadlessKeepaliveStatus{
			"e2e": {Active: false, State: HeadlessStateAuthErr, LastError: "SecurityResult=1"},
		},
	})
	hostH.files[wdStatePath] = oldStateRaw

	mgr := &RunnerManager{
		GOOS:         "darwin",
		GOARCH:       "arm64",
		Config:       Config{User: "e2e"},
		FlagUser:     "e2e",
		EventsPath:   filepath.Join(t.TempDir(), "events.jsonl"),
		WatchdogHost: hostH,
		HostFactoryForUser: func(mode, _ string) (RunnerHost, error) {
			if mode == RunnerModeHost {
				return hostH, nil
			}
			return offH, nil
		},
		PMSetFn:    func() (string, error) { return "AC Power:\n sleep 0\n", nil },
		DiskFreeFn: func(string) (uint64, error) { return 50 << 30, nil },
		Sleep:      func(time.Duration) {},
	}

	before, err := mgr.Doctor()
	if err != nil {
		t.Fatalf("Doctor failed: %v", err)
	}
	foundVersionWarn := false
	foundAuthWarn := false
	for _, chk := range before.Checks {
		if chk.Name == "Aqua watchdog" && chk.Status == "WARN" && strings.Contains(chk.Fix, "watchdog restart") {
			foundVersionWarn = true
		}
		if chk.Name == "Headless keepalive" && chk.Status == "WARN" && strings.Contains(chk.Fix, "--save-keychain") {
			foundAuthWarn = true
		}
	}
	if !foundVersionWarn || !foundAuthWarn {
		t.Fatalf("expected watchdog version WARN and headless auth WARN, got %+v", before.Checks)
	}

	after, err := mgr.DoctorFix()
	if err != nil {
		t.Fatalf("DoctorFix failed: %v", err)
	}
	if screensaverIdle != "0" {
		t.Fatalf("expected DoctorFix to set screensaver idleTime=0, got %q", screensaverIdle)
	}
	if len(hostH.kickstarts) != 1 || hostH.kickstarts[0] != WatchdogLabel {
		t.Fatalf("expected DoctorFix to reload outdated watchdog, got kickstarts=%v", hostH.kickstarts)
	}
	startedAuto := false
	startedManual := false
	startedBroken := false
	for _, p := range offH.bootstrapped {
		switch {
		case strings.Contains(p, RunnerLabelPrefix+"auto-start"):
			startedAuto = true
		case strings.Contains(p, RunnerLabelPrefix+"manual-stop"):
			startedManual = true
		case strings.Contains(p, RunnerLabelPrefix+"broken-runner"):
			startedBroken = true
		}
	}
	if !startedAuto || startedManual || startedBroken {
		t.Fatalf("DoctorFix start boundaries violated: auto=%t manual=%t broken=%t", startedAuto, startedManual, startedBroken)
	}
	if len(after.Fixed) < 3 {
		t.Fatalf("expected at least 3 recorded fixes, got %+v", after.Fixed)
	}
}

func contractPrivilegedPowerHelperAndConnectKeychainFlags(t *testing.T) {
	prevRead := privilegedPMSetReadFn
	prevWrite := privilegedPMSetWriteFn
	defer func() {
		privilegedPMSetReadFn = prevRead
		privilegedPMSetWriteFn = prevWrite
	}()

	writeCalls := 0
	privilegedPMSetWriteFn = func() error {
		writeCalls++
		return nil
	}
	privilegedPMSetReadFn = func() (string, error) { return "AC Power:\n sleep 10\n", nil }

	var out, errOut bytes.Buffer
	applyPrivilegedPowerSetting(true, &out, &errOut)
	if writeCalls != 0 {
		t.Fatalf("expected --skip-power to skip pmset write, got %d", writeCalls)
	}

	privilegedPMSetReadFn = func() (string, error) { return "AC Power:\n sleep 0\n", nil }
	applyPrivilegedPowerSetting(false, &out, &errOut)
	if writeCalls != 0 {
		t.Fatalf("expected sleep=0 to be idempotent, got %d writes", writeCalls)
	}

	privilegedPMSetReadFn = func() (string, error) { return "AC Power:\n sleep 1\n", nil }
	applyPrivilegedPowerSetting(false, &out, &errOut)
	if writeCalls != 1 {
		t.Fatalf("expected sleep=1 to invoke pmset write once, got %d", writeCalls)
	}

	prevDel := keychainDeleteFn
	defer func() { keychainDeleteFn = prevDel }()
	deletedUser := ""
	keychainDeleteFn = func(u string) error {
		deletedUser = u
		return nil
	}
	var cOut bytes.Buffer
	if rc := connectVirtualDesktopWithOptions(connectOptions{User: "e2e", SaveKeychain: true, DeleteKeychain: true}, &cOut); rc != 2 {
		t.Fatalf("expected rc=2 for conflicting keychain flags, got %d", rc)
	}
	if rc := connectVirtualDesktopWithOptions(connectOptions{User: "e2e", DeleteKeychain: true}, &cOut); rc != 0 || deletedUser != "e2e" {
		t.Fatalf("expected rc=0 and deletedUser=e2e, got rc=%d user=%q", rc, deletedUser)
	}

	prevVer := Version
	Version = "v0.5.0"
	defer func() { Version = prevVer }()
	if watchdogSupportsSIGUSR1(&WatchdogStatus{Running: true, PID: 100, AquaWatchdogEnabled: true, BinaryVersion: ""}) {
		t.Fatal("must not send SIGUSR1 to legacy watchdog without BinaryVersion")
	}
	if watchdogSupportsSIGUSR1(&WatchdogStatus{Running: true, PID: 100, AquaWatchdogEnabled: true, BinaryVersion: "v0.4.1"}) {
		t.Fatal("must not send SIGUSR1 to outdated watchdog version")
	}
	if !watchdogSupportsSIGUSR1(&WatchdogStatus{Running: true, PID: 100, AquaWatchdogEnabled: true, BinaryVersion: "v0.5.0"}) {
		t.Fatal("expected matching watchdog version to support SIGUSR1")
	}
}

func contractHeadlessReviewRegressions(t *testing.T) {
	t.Run("structured_plist_lock_parsing", func(t *testing.T) {
		unlockedXML := []byte(`<plist version="1.0"><dict><key>IOConsoleUsers</key><array><dict><key>kCGSSessionUserIDKey</key><integer>502</integer><key>kCGSSessionUserNameKey</key><string>e2e</string><key>kCGSessionLoginDoneKey</key><true/><key>CGSSessionScreenIsLocked</key><false/></dict></array></dict></plist>`)
		if locked, err := parseIoregUserLockState(unlockedXML, "e2e"); err != nil || locked {
			t.Fatalf("locked=false with loginDone=true must not be classified as locked: locked=%t err=%v", locked, err)
		}
		lockedXML := []byte(`<plist version="1.0"><dict><key>IOConsoleUsers</key><array><dict><key>kCGSSessionUserIDKey</key><integer>502</integer><key>kCGSSessionUserNameKey</key><string>e2e</string><key>kCGSessionLoginDoneKey</key><true/><key>CGSSessionScreenIsLocked</key><true/></dict></array></dict></plist>`)
		if locked, err := parseIoregUserLockState(lockedXML, "e2e"); err != nil || !locked {
			t.Fatalf("locked=true must be classified as locked: locked=%t err=%v", locked, err)
		}
	})

	t.Run("skip_typing_if_unlocked_after_click", func(t *testing.T) {
		srv := startMockAppleRFBServer(t, "e2e", "Secret123!", true, true)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		opts := RFBClientOptions{
			User:           "e2e",
			Password:       "Secret123!",
			Addr:           srv.addr(),
			ClickHoldoff:   time.Millisecond,
			PostClickDelay: 80 * time.Millisecond,
			KeyDelay:       time.Millisecond,
			IsLockedFn:     func(string) bool { return srv.locked.Load() },
		}
		client, err := DialHeadlessRFB(ctx, opts)
		if err != nil {
			t.Fatalf("DialHeadlessRFB: %v", err)
		}
		defer client.Close()

		done := make(chan struct{})
		go func() {
			defer close(done)
			for !srv.gotClick.Load() {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Millisecond):
				}
			}
			srv.locked.Store(false)
		}()
		unlocked, err := client.UnlockIfLocked(ctx, opts)
		<-done
		if err != nil || unlocked {
			t.Fatalf("expected unlocked=false err=nil after mid-click unlock, got unlocked=%t err=%v", unlocked, err)
		}
		srv.mu.Lock()
		typed := len(srv.typedRunes)
		srv.mu.Unlock()
		if typed > 0 || srv.gotReturn.Load() {
			t.Fatalf("must not type password into unlocked session: keys=%d return=%t", typed, srv.gotReturn.Load())
		}
	})

	t.Run("reject_self_target_before_keychain_and_keepalive", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		selfUser := CurrentUsername()
		saved := false
		dialed := false
		prevSave := keychainSaveFn
		defer func() { keychainSaveFn = prevSave }()
		keychainSaveFn = func(string, io.Reader, io.Writer, io.Writer) error {
			saved = true
			return nil
		}
		var out bytes.Buffer
		if rc := connectVirtualDesktopWithOptions(connectOptions{User: selfUser, SaveKeychain: true}, &out); rc != 2 {
			t.Fatalf("expected rc=2 for self user, got %d", rc)
		}
		if saved {
			t.Fatal("self user must be rejected before saving keychain")
		}
		k := NewRFBKeepaliveManager(nil)
		k.HasKeychainFn = func(string) bool { return true }
		k.ReadKeychainFn = func(string) (string, error) { return "secret", nil }
		k.ConnectFn = func(context.Context, RFBClientOptions) (RFBKeepaliveSession, bool, error) {
			dialed = true
			return newFakeRFBSession(), false, nil
		}
		e := &WatchdogEngine{
			Manager:       &RunnerManager{Config: Config{User: selfUser}},
			AquaWatchdog:  true,
			StatePath:     filepath.Join(t.TempDir(), "state.json"),
			EventsPath:    filepath.Join(t.TempDir(), "events.jsonl"),
			LogWriter:     io.Discard,
			RFBKeepalive:  k,
			ScanRunnersFn: func() ([]RunnerView, []string, error) { return nil, nil, nil },
		}
		defer e.Shutdown()
		if err := e.Step(); err != nil {
			t.Fatalf("Step failed: %v", err)
		}
		if dialed {
			t.Fatal("keepalive must never dial current primary user")
		}
	})

	t.Run("sigusr1_requires_live_pid_match", func(t *testing.T) {
		home := t.TempDir()
		h := newFakeHost(RunnerModeHost, "owner", 501, home)
		h.files[WatchdogPlistPath(home)] = []byte("<plist/>")
		h.launchd[WatchdogLabel] = LaunchdStatus{Loaded: true, PID: 1234, State: "running"}
		h.files[WatchdogStatePath(home)], _ = jsonMarshalIndentNewline(WatchdogState{
			PID:                 1234,
			BinaryVersion:       Version,
			AquaWatchdogEnabled: true,
		})
		m := &RunnerManager{WatchdogHost: h, EventsPath: filepath.Join(home, "events.jsonl"), Sleep: func(time.Duration) {}}
		rec, err := m.WatchdogRestart(false)
		if err != nil || !rec.OK {
			t.Fatalf("WatchdogRestart failed: rec=%+v err=%v", rec, err)
		}
		if watchdogSupportsSIGUSR1(rec.Watchdog) {
			t.Fatalf("stale state PID must not authorize SIGUSR1 for new PID=%d", rec.Watchdog.PID)
		}
	})

	t.Run("local_pid_fallback_never_authorizes_sigusr1", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		e := WatchdogEngine{
			AquaWatchdog: true,
			StatePath:    WatchdogStatePath(home),
			EventsPath:   filepath.Join(home, "events.jsonl"),
			LogWriter:    io.Discard,
		}
		defer e.Shutdown()
		if err := e.Step(); err != nil {
			t.Fatalf("Step failed: %v", err)
		}
		m := &RunnerManager{}
		ws := m.InspectWatchdogStatus()
		if ws == nil {
			t.Fatal("expected non-nil watchdog status")
		}
		if watchdogSupportsSIGUSR1(ws) {
			t.Fatalf("unverified local PID fallback must not authorize SIGUSR1: %+v", ws)
		}
		if ws.BinaryVersion != "" {
			t.Fatalf("expected empty BinaryVersion without launchd PID verification, got %q", ws.BinaryVersion)
		}
	})

	t.Run("clear_stale_auth_failed_before_retry_dial", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		now := time.Now().UTC()
		k := NewRFBKeepaliveManager(nil)
		k.NowFn = func() time.Time { return now }
		k.HasKeychainFn = func(string) bool { return true }
		k.ReadKeychainFn = func(string) (string, error) { return "secret", nil }
		k.ConnectFn = func(context.Context, RFBClientOptions) (RFBKeepaliveSession, bool, error) {
			return nil, false, ErrRFBAuthFailed
		}
		e := &WatchdogEngine{
			Manager:       &RunnerManager{Config: Config{User: "probe"}},
			AquaWatchdog:  true,
			StatePath:     WatchdogStatePath(home),
			EventsPath:    filepath.Join(home, "events.jsonl"),
			LogWriter:     io.Discard,
			RFBKeepalive:  k,
			ScanRunnersFn: func() ([]RunnerView, []string, error) { return nil, nil, nil },
		}
		defer e.Shutdown()
		for range maxRFBAuthFailures {
			if err := e.Step(); err != nil {
				t.Fatalf("Step failed: %v", err)
			}
			now = now.Add(2 * time.Minute)
		}
		if hs, failed := readHeadlessFailureSince("probe", time.Time{}); !failed || hs.State != HeadlessStateAuthErr {
			t.Fatalf("expected circuit breaker auth_failed state, got failed=%t hs=%+v", failed, hs)
		}
		if _, failed := readHeadlessFailureSince("probe", now.Add(time.Second)); failed {
			t.Fatal("readHeadlessFailureSince must ignore errors older than attempt start")
		}
		k.ResetBackoff()
		k.ConnectFn = func(context.Context, RFBClientOptions) (RFBKeepaliveSession, bool, error) {
			if hs, failed := readHeadlessFailureSince("probe", time.Time{}); failed && hs.State == HeadlessStateAuthErr {
				t.Error("stale auth_failed persisted during retry dial")
			}
			return newFakeRFBSession(), true, nil
		}
		if err := e.Step(); err != nil {
			t.Fatalf("retry Step failed: %v", err)
		}
		if !e.State().HeadlessKeepalive["probe"].Active {
			t.Fatalf("expected recovered active keepalive, got %+v", e.State().HeadlessKeepalive)
		}
	})

	t.Run("reload_config_users_on_sigusr1_wake", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.json")
		if err := SaveConfig(cfgPath, Config{User: "first"}); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		m := &RunnerManager{ConfigPath: cfgPath, Config: LoadConfig(cfgPath)}
		k := NewRFBKeepaliveManager(nil)
		k.HasKeychainFn = func(u string) bool { return u == "second" }
		k.ReadKeychainFn = func(string) (string, error) { return "secret", nil }
		k.IsLockedFn = func(string) bool { return false }
		k.ConnectFn = func(context.Context, RFBClientOptions) (RFBKeepaliveSession, bool, error) {
			return newFakeRFBSession(), false, nil
		}
		ticks := make(chan struct{}, 4)
		e := &WatchdogEngine{
			Manager:      m,
			AquaWatchdog: true,
			StatePath:    filepath.Join(dir, "state.json"),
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
		waitTick := func() {
			select {
			case <-ticks:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for watchdog tick")
			}
		}
		waitState := func(cond func(WatchdogState) bool) WatchdogState {
			deadline := time.Now().Add(3 * time.Second)
			for {
				if st, err := ReadWatchdogState(e.StatePath); err == nil && cond(st) {
					return st
				}
				if time.Now().After(deadline) {
					st, err := ReadWatchdogState(e.StatePath)
					t.Fatalf("timed out waiting for watchdog state convergence: err=%v state=%+v", err, st)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		waitTick()
		_ = waitState(func(st WatchdogState) bool {
			return len(st.HeadlessUsers) == 1 && st.HeadlessUsers[0] == "first"
		})
		if rc := Main([]string{"config", "add-user", "second", "--config", cfgPath}); rc != 0 {
			t.Fatalf("config add-user returned %d", rc)
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGUSR1); err != nil {
			t.Fatalf("SIGUSR1 failed: %v", err)
		}
		waitTick()
		st := waitState(func(st WatchdogState) bool { return st.HeadlessKeepalive["second"].Active })
		if !st.HeadlessKeepalive["second"].Active {
			t.Fatalf("expected newly added user second to be active after SIGUSR1, got %+v", st.HeadlessKeepalive)
		}
	})

	t.Run("watchdog_restart_fails_if_not_running", func(t *testing.T) {
		home := t.TempDir()
		h := newFakeHost(RunnerModeHost, "owner", 501, home)
		h.kickstartFn = func(label string) error {
			h.kickstarts = append(h.kickstarts, label)
			h.launchd[label] = LaunchdStatus{Loaded: true, State: "waiting", HasLastExit: true, LastExitCode: 1}
			return nil
		}
		h.files[WatchdogPlistPath(home)] = []byte("<plist/>")
		h.launchd[WatchdogLabel] = LaunchdStatus{Loaded: true, PID: 1234, State: "running"}
		m := &RunnerManager{
			WatchdogHost: h,
			EventsPath:   filepath.Join(home, "events.jsonl"),
			Sleep:        func(time.Duration) {},
		}
		rec, err := m.WatchdogRestart(false)
		if err == nil || rec.OK {
			t.Fatalf("expected WatchdogRestart failure when process exited, got rec=%+v err=%v", rec, err)
		}
		if len(rec.Changes) == 0 {
			t.Fatalf("expected recorded kickstart change on failed restart, got %+v", rec)
		}
	})
}

func TestHeadlessRFBRejectsInvalidBannerAndDHBeforeCredentials(t *testing.T) {
	validPrime := new(big.Int).Lsh(big.NewInt(1), 511)
	validPrime.Add(validPrime, big.NewInt(1))
	validPrimeBytes := make([]byte, 64)
	validPrime.FillBytes(validPrimeBytes)

	primeMinusOne := new(big.Int).Sub(validPrime, big.NewInt(1))
	primeMinusOneBytes := make([]byte, 64)
	primeMinusOne.FillBytes(primeMinusOneBytes)

	oneBytes := make([]byte, 64)
	oneBytes[len(oneBytes)-1] = 1

	sendType30DHHeader := func(c net.Conn, gen, keyLen uint16) bool {
		if _, err := c.Write([]byte("RFB 003.889\n")); err != nil {
			return false
		}
		var ver [12]byte
		if _, err := io.ReadFull(c, ver[:]); err != nil {
			return false
		}
		if _, err := c.Write([]byte{1, 30}); err != nil {
			return false
		}
		var chosen [1]byte
		if _, err := io.ReadFull(c, chosen[:]); err != nil {
			return false
		}
		var hdr [4]byte
		binary.BigEndian.PutUint16(hdr[0:2], gen)
		binary.BigEndian.PutUint16(hdr[2:4], keyLen)
		_, err := c.Write(hdr[:])
		return err == nil
	}

	cases := []struct {
		name      string
		wantSub   string
		handshake func(c net.Conn)
	}{
		{
			name:    "non_apple_banner",
			wantSub: "RFB 003.889",
			handshake: func(c net.Conn) {
				_, _ = c.Write([]byte("RFB 003.008\n"))
			},
		},
		{
			name:    "generator_lt_2",
			wantSub: "generator",
			handshake: func(c net.Conn) {
				_ = sendType30DHHeader(c, 1, 64)
			},
		},
		{
			name:    "zero_prime",
			wantSub: "prime",
			handshake: func(c net.Conn) {
				if sendType30DHHeader(c, 5, 64) {
					_, _ = c.Write(make([]byte, 128))
				}
			},
		},
		{
			name:    "server_pub_zero",
			wantSub: "server public key",
			handshake: func(c net.Conn) {
				if sendType30DHHeader(c, 5, 64) {
					_, _ = c.Write(validPrimeBytes)
					_, _ = c.Write(make([]byte, 64))
				}
			},
		},
		{
			name:    "server_pub_one",
			wantSub: "server public key",
			handshake: func(c net.Conn) {
				if sendType30DHHeader(c, 5, 64) {
					_, _ = c.Write(validPrimeBytes)
					_, _ = c.Write(oneBytes)
				}
			},
		},
		{
			name:    "server_pub_prime_minus_one",
			wantSub: "server public key",
			handshake: func(c net.Conn) {
				if sendType30DHHeader(c, 5, 64) {
					_, _ = c.Write(validPrimeBytes)
					_, _ = c.Write(primeMinusOneBytes)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var extraBytes atomic.Int32
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			t.Cleanup(func() {
				_ = ln.Close()
				wg.Wait()
			})
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					conn, aErr := ln.Accept()
					if aErr != nil {
						return
					}
					wg.Add(1)
					go func(c net.Conn) {
						defer wg.Done()
						defer c.Close()
						_ = c.SetDeadline(time.Now().Add(2 * time.Second))
						tc.handshake(c)
						var trailing [1]byte
						if n, _ := c.Read(trailing[:]); n > 0 {
							extraBytes.Add(int32(n))
						}
					}(conn)
				}
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := DialHeadlessRFB(ctx, RFBClientOptions{
				Addr:     ln.Addr().String(),
				User:     "e2e",
				Password: "TopSecretPassword!42",
			}); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("DialHeadlessRFB expected %q error, got %v", tc.wantSub, err)
			}
			if _, err := CaptureHeadlessRFBScreenshot(ctx, RFBScreenshotOptions{
				Addr:     ln.Addr().String(),
				User:     "e2e",
				Password: "TopSecretPassword!42",
			}); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("CaptureHeadlessRFBScreenshot expected %q error, got %v", tc.wantSub, err)
			}
			_ = ln.Close()
			wg.Wait()
			if got := extraBytes.Load(); got != 0 {
				t.Fatalf("client transmitted %d byte(s) after invalid DH/banner challenge", got)
			}
		})
	}
}

func TestHeadlessRFBUnlockReleasesShiftOnCancel(t *testing.T) {
	srv := startMockAppleRFBServer(t, "e2e", "A!", true, true)
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	client, err := DialHeadlessRFB(dialCtx, RFBClientOptions{
		Addr:     srv.addr(),
		User:     "e2e",
		Password: "A!",
	})
	if err != nil {
		t.Fatalf("DialHeadlessRFB: %v", err)
	}
	defer client.Close()

	unlockCtx, cancelUnlock := context.WithCancel(context.Background())
	defer cancelUnlock()
	go func() {
		deadline := time.Now().Add(3 * time.Second)
		for !srv.shiftDownSeen.Load() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		cancelUnlock()
	}()

	_, err = client.UnlockIfLocked(unlockCtx, RFBClientOptions{
		User:           "e2e",
		Password:       "A!",
		ClickHoldoff:   time.Millisecond,
		PostClickDelay: time.Millisecond,
		KeyDelay:       40 * time.Millisecond,
		UnlockWait:     time.Second,
		IsLockedFn:     func(string) bool { return true },
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	waitDeadline := time.Now().Add(2 * time.Second)
	for !srv.shiftUpSeen.Load() && time.Now().Before(waitDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !srv.shiftDownSeen.Load() || !srv.shiftUpSeen.Load() || srv.shiftDown.Load() {
		t.Fatalf("expected ShiftL to be released on cancel: downSeen=%t upSeen=%t down=%t", srv.shiftDownSeen.Load(), srv.shiftUpSeen.Load(), srv.shiftDown.Load())
	}
}

func TestRFBKeepaliveKeychainFailureTimestampAndConcurrentCloseAll(t *testing.T) {
	t.Run("multi_user_keychain_failure_records_completion_timestamp", func(t *testing.T) {
		var mu sync.Mutex
		curTime := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
		base := curTime

		mgr := NewRFBKeepaliveManager(nil)
		mgr.NowFn = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curTime
		}
		mgr.HasKeychainFn = func(string) bool { return true }
		mgr.IsLockedFn = func(string) bool { return true }
		mgr.ReadKeychainFn = func(user string) (string, error) {
			mu.Lock()
			curTime = curTime.Add(time.Second)
			mu.Unlock()
			if user == "offscreen_badkc" {
				return "", errors.New("keychain locked")
			}
			return "secret", nil
		}
		mgr.ConnectFn = func(_ context.Context, _ RFBClientOptions) (RFBKeepaliveSession, bool, error) {
			mu.Lock()
			curTime = curTime.Add(12 * time.Second)
			mu.Unlock()
			return newFakeRFBSession(), true, nil
		}
		defer mgr.CloseAll()

		st := mgr.EnsureUsers(context.Background(), []string{"offscreen_slow", "offscreen_badkc"})
		bad := st["offscreen_badkc"]
		gotTS, err := time.Parse(time.RFC3339Nano, bad.LastErrorAt)
		if err != nil {
			t.Fatalf("parse LastErrorAt %q: %v", bad.LastErrorAt, err)
		}
		wantTS := base.Add(14 * time.Second)
		if !gotTS.Equal(wantTS) {
			t.Fatalf("expected keychain failure LastErrorAt=%s, got %s", wantTS, gotTS)
		}
	})

	t.Run("concurrent_close_all_during_connect_closes_orphan_and_skips_later_users", func(t *testing.T) {
		inConnect := make(chan struct{})
		releaseConnect := make(chan struct{})
		orphanSess := newFakeRFBSession()
		var secondDialed atomic.Bool

		mgr := NewRFBKeepaliveManager(nil)
		mgr.HasKeychainFn = func(string) bool { return true }
		mgr.ReadKeychainFn = func(string) (string, error) { return "secret", nil }
		mgr.IsLockedFn = func(string) bool { return true }
		mgr.ConnectFn = func(_ context.Context, opts RFBClientOptions) (RFBKeepaliveSession, bool, error) {
			if opts.User == "offscreen_race_2" {
				secondDialed.Store(true)
				return newFakeRFBSession(), true, nil
			}
			close(inConnect)
			<-releaseConnect
			return orphanSess, true, nil
		}

		done := make(chan map[string]HeadlessKeepaliveStatus, 1)
		go func() {
			done <- mgr.EnsureUsers(context.Background(), []string{"offscreen_race_1", "offscreen_race_2"})
		}()

		<-inConnect
		mgr.CloseAll()
		close(releaseConnect)

		st := <-done
		if len(st) != 0 {
			t.Fatalf("stale EnsureUsers after CloseAll must return empty status, got %+v", st)
		}
		if orphanSess.closed.Load() != 1 {
			t.Fatalf("expected orphaned session to be closed once, got %d", orphanSess.closed.Load())
		}
		if secondDialed.Load() {
			t.Fatal("stale EnsureUsers must not connect subsequent users after CloseAll")
		}
	})

	t.Run("concurrent_close_all_during_has_keychain_aborts_stale_round_but_allows_next", func(t *testing.T) {
		srv := startMockAppleRFBServer(t, "offscreen_close_kc", "Pass!99", true, true)
		inHasKeychain := make(chan struct{})
		releaseHasKeychain := make(chan struct{})
		var firstPass atomic.Bool
		firstPass.Store(true)

		mgr := NewRFBKeepaliveManager(nil)
		mgr.Addr = srv.addr()
		mgr.HasKeychainFn = func(string) bool {
			if firstPass.CompareAndSwap(true, false) {
				close(inHasKeychain)
				<-releaseHasKeychain
			}
			return true
		}
		mgr.ReadKeychainFn = func(string) (string, error) { return "Pass!99", nil }
		mgr.IsLockedFn = func(string) bool { return srv.locked.Load() }

		done := make(chan map[string]HeadlessKeepaliveStatus, 1)
		go func() {
			done <- mgr.EnsureUsers(context.Background(), []string{"offscreen_close_kc"})
		}()

		<-inHasKeychain
		mgr.CloseAll()
		close(releaseHasKeychain)

		if st := <-done; len(st) != 0 {
			t.Fatalf("aborted EnsureUsers after CloseAll must return empty status, got %+v", st)
		}
		if srv.dialCount.Load() != 0 || srv.gotReturn.Load() {
			t.Fatalf("stale EnsureUsers must not dial or unlock after CloseAll: dials=%d return=%t", srv.dialCount.Load(), srv.gotReturn.Load())
		}

		mgr.ConnectFn = func(_ context.Context, _ RFBClientOptions) (RFBKeepaliveSession, bool, error) {
			return newFakeRFBSession(), false, nil
		}
		defer mgr.CloseAll()
		nextSt := mgr.EnsureUsers(context.Background(), []string{"offscreen_close_kc"})
		if !nextSt["offscreen_close_kc"].Active {
			t.Fatalf("new EnsureUsers round after CloseAll must succeed, got %+v", nextSt)
		}
	})
}

func TestHeadlessWatchdogUnlockWaitAndDoctorFixFailFast(t *testing.T) {
	t.Run("fails_fast_on_definitive_auth_error_without_sleeping", func(t *testing.T) {
		now := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)
		sleeps := 0
		unlocked, errMsg, authFailed := waitForHeadlessWatchdogUnlock(headlessUnlockWaitOptions{
			User:             "e2e",
			AttemptStartedAt: now,
			Timeout:          10 * time.Second,
			PollInterval:     500 * time.Millisecond,
			IsReady:          func() bool { return false },
			ReadFailure: func(string, time.Time) (HeadlessKeepaliveStatus, bool) {
				return HeadlessKeepaliveStatus{
					State:     HeadlessStateError,
					LastError: "RFB authentication or unlock failed: SecurityResult=1",
				}, true
			},
			Sleep: func(d time.Duration) {
				sleeps++
				now = now.Add(d)
			},
			Now: func() time.Time { return now },
		})
		if unlocked || !authFailed || !strings.Contains(errMsg, "SecurityResult=1") || sleeps != 0 {
			t.Fatalf("expected immediate auth fail-fast, got unlocked=%t authFailed=%t sleeps=%d err=%q", unlocked, authFailed, sleeps, errMsg)
		}
	})

	t.Run("runner_doctor_skips_unmanaged_user_and_fails_fast_on_auth_error", func(t *testing.T) {
		ws := &WatchdogStatus{
			Running:             true,
			PID:                 4242,
			BinaryVersion:       Version,
			AquaWatchdogEnabled: true,
			HeadlessUsers:       []string{"managed_offscreen"},
		}
		wakes := 0
		if tryRunnerDoctorHeadlessUnlock(
			"unmanaged_user",
			ws,
			func() bool { return false },
			func(int) error { wakes++; return nil },
			nil,
			func(time.Duration) {},
			time.Now,
		) || wakes != 0 {
			t.Fatalf("unmanaged user must not signal watchdog, wakes=%d", wakes)
		}

		sleeps := 0
		now := time.Date(2026, 12, 31, 11, 5, 0, 0, time.UTC)
		ok := tryRunnerDoctorHeadlessUnlock(
			"managed_offscreen",
			ws,
			func() bool { return false },
			func(int) error { wakes++; return nil },
			func(string, time.Time) (HeadlessKeepaliveStatus, bool) {
				return HeadlessKeepaliveStatus{
					State:     HeadlessStateAuthErr,
					LastError: "RFB authentication or unlock failed: SessionSelect Command 2 status=1",
				}, true
			},
			func(d time.Duration) {
				sleeps++
				now = now.Add(d)
			},
			func() time.Time { return now },
		)
		if ok || wakes != 1 || sleeps != 0 {
			t.Fatalf("expected single wake and immediate auth fail-fast, got ok=%t wakes=%d sleeps=%d", ok, wakes, sleeps)
		}
	})

	t.Run("stops_at_deadline_without_post_deadline_probe_and_clamps_final_sleep", func(t *testing.T) {
		start := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
		now := start
		checks := 0
		unlocked, errMsg, authFailed := waitForHeadlessWatchdogUnlock(headlessUnlockWaitOptions{
			User:             "e2e",
			AttemptStartedAt: start,
			Timeout:          time.Second,
			PollInterval:     500 * time.Millisecond,
			IsReady: func() bool {
				checks++
				now = now.Add(100 * time.Millisecond)
				return now.Sub(start) >= 1100*time.Millisecond
			},
			ReadFailure: func(string, time.Time) (HeadlessKeepaliveStatus, bool) {
				return HeadlessKeepaliveStatus{}, false
			},
			Sleep: func(d time.Duration) {
				now = now.Add(d)
			},
			Now: func() time.Time { return now },
		})
		if unlocked || authFailed || errMsg != "" {
			t.Fatalf("expected clean timeout without late success, got unlocked=%t authFailed=%t err=%q", unlocked, authFailed, errMsg)
		}
		if checks != 2 {
			t.Fatalf("expected exactly 2 checks before 1s deadline, got %d", checks)
		}
		if elapsed := now.Sub(start); elapsed != time.Second {
			t.Fatalf("expected clamped elapsed duration 1s, got %s", elapsed)
		}
	})
}
