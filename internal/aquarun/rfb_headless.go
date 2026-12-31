package aquarun

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	DefaultHeadlessRFBAddr       = "127.0.0.1:5900"
	defaultRFBDialTimeout        = 10 * time.Second
	defaultRFBHandshakeTimeout   = 15 * time.Second
	defaultRFBClickHoldoff       = 2600 * time.Millisecond
	defaultRFBPostClickDelay     = 1200 * time.Millisecond
	defaultRFBKeyDelay           = 25 * time.Millisecond
	defaultRFBUnlockWait         = 8 * time.Second
	rfbDisarmIntervalUS          = uint32(0xffffffff)
	rfbArmIntervalUS             = uint32(1000000)
	rfbKeysymBackSpace           = uint32(0xff08)
	rfbKeysymShiftL              = uint32(0xffe1)
	rfbKeysymCommandL            = uint32(0xffeb)
	rfbKeysymReturn              = uint32(0xff0d)
	rfbMacKeyCodeANSI_A          = uint16(0x00)
	rfbMacKeyCodeBackSpace       = uint16(0x33)
	rfbMacKeyCodeCommandL        = uint16(0x37)
	rfbMacKeyCodeShiftL          = uint16(0x38)
	rfbMacKeyCodeReturn          = uint16(0x24)
	rfbAppleKeyboardType         = uint16(0x005b)
	rfbSecurityTypeAppleDH       = byte(30)
	rfbClientInitExtendedSession = byte(0xc1)
)

var ErrRFBAuthFailed = errors.New("RFB authentication or unlock failed")

type RFBClientOptions struct {
	Addr           string
	User           string
	Password       string
	DialTimeout    time.Duration
	ClickHoldoff   time.Duration
	PostClickDelay time.Duration
	KeyDelay       time.Duration
	UnlockWait     time.Duration
	IsLockedFn     func(user string) bool
}

type RFBClient struct {
	mu              sync.Mutex
	conn            net.Conn
	width           uint16
	height          uint16
	displayClick    rfbDisplayPoint
	hasDisplayClick bool
	wrapKey         [16]byte
	recKey          [16]byte
	encMode         cipher.BlockMode
	decMode         cipher.BlockMode
	encSeq          uint32
	encrypted       bool
	lastInputAt     time.Time
	done            chan struct{}
	closed          bool
}

type rfbMacKeySpec struct {
	code    uint16
	shifted bool
}

var rfbANSIKeyMap = map[rune]rfbMacKeySpec{
	'a': {0x00, false}, 'A': {0x00, true},
	's': {0x01, false}, 'S': {0x01, true},
	'd': {0x02, false}, 'D': {0x02, true},
	'f': {0x03, false}, 'F': {0x03, true},
	'h': {0x04, false}, 'H': {0x04, true},
	'g': {0x05, false}, 'G': {0x05, true},
	'z': {0x06, false}, 'Z': {0x06, true},
	'x': {0x07, false}, 'X': {0x07, true},
	'c': {0x08, false}, 'C': {0x08, true},
	'v': {0x09, false}, 'V': {0x09, true},
	'b': {0x0b, false}, 'B': {0x0b, true},
	'q': {0x0c, false}, 'Q': {0x0c, true},
	'w': {0x0d, false}, 'W': {0x0d, true},
	'e': {0x0e, false}, 'E': {0x0e, true},
	'r': {0x0f, false}, 'R': {0x0f, true},
	'y': {0x10, false}, 'Y': {0x10, true},
	't': {0x11, false}, 'T': {0x11, true},
	'1': {0x12, false}, '!': {0x12, true},
	'2': {0x13, false}, '@': {0x13, true},
	'3': {0x14, false}, '#': {0x14, true},
	'4': {0x15, false}, '$': {0x15, true},
	'6': {0x16, false}, '^': {0x16, true},
	'5': {0x17, false}, '%': {0x17, true},
	'=': {0x18, false}, '+': {0x18, true},
	'9': {0x19, false}, '(': {0x19, true},
	'7': {0x1a, false}, '&': {0x1a, true},
	'-': {0x1b, false}, '_': {0x1b, true},
	'8': {0x1c, false}, '*': {0x1c, true},
	'0': {0x1d, false}, ')': {0x1d, true},
	']': {0x1e, false}, '}': {0x1e, true},
	'o': {0x1f, false}, 'O': {0x1f, true},
	'u': {0x20, false}, 'U': {0x20, true},
	'[': {0x21, false}, '{': {0x21, true},
	'i': {0x22, false}, 'I': {0x22, true},
	'p': {0x23, false}, 'P': {0x23, true},
	'l': {0x25, false}, 'L': {0x25, true},
	'j': {0x26, false}, 'J': {0x26, true},
	'\'': {0x27, false}, '"': {0x27, true},
	'k': {0x28, false}, 'K': {0x28, true},
	';': {0x29, false}, ':': {0x29, true},
	'\\': {0x2a, false}, '|': {0x2a, true},
	',': {0x2b, false}, '<': {0x2b, true},
	'/': {0x2c, false}, '?': {0x2c, true},
	'n': {0x2d, false}, 'N': {0x2d, true},
	'm': {0x2e, false}, 'M': {0x2e, true},
	'.': {0x2f, false}, '>': {0x2f, true},
	' ': {0x31, false},
	'`': {0x32, false}, '~': {0x32, true},
}

func ValidateLoopbackRFBAddr(addr string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("invalid RFB address %q: %w", addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return fmt.Errorf("RFB address %q missing port", addr)
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h != "127.0.0.1" && h != "::1" && h != "localhost" {
		return fmt.Errorf("refusing non-loopback RFB address %q (loopback only)", addr)
	}
	return nil
}

func rfbSealARDCredentials(wrapKey [16]byte, user, pass string) ([]byte, error) {
	if len(user) >= 64 {
		return nil, errors.New("RFB username exceeds 63 bytes")
	}
	if len(pass) >= 64 {
		return nil, errors.New("RFB password exceeds 63 bytes")
	}
	plain := make([]byte, 128)
	if _, err := io.ReadFull(rand.Reader, plain); err != nil {
		return nil, err
	}
	copy(plain[0:], user)
	plain[len(user)] = 0
	copy(plain[64:], pass)
	plain[64+len(pass)] = 0

	block, err := aes.NewCipher(wrapKey[:])
	if err != nil {
		for i := range plain {
			plain[i] = 0
		}
		return nil, err
	}
	enc := make([]byte, 128)
	for off := 0; off < 128; off += 16 {
		block.Encrypt(enc[off:off+16], plain[off:off+16])
	}
	for i := range plain {
		plain[i] = 0
	}
	return enc, nil
}

func rfbReadU16(r io.Reader) (uint16, error) {
	var b [2]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(b[:]), nil
}

func rfbReadU32(r io.Reader) (uint32, error) {
	var b [4]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b[:]), nil
}

func rfbBuildViewerInfo() []byte {
	b := make([]byte, 66)
	b[0] = 0x21
	binary.BigEndian.PutUint16(b[2:4], 62)
	binary.BigEndian.PutUint16(b[4:6], 1)
	binary.BigEndian.PutUint32(b[6:10], 2)
	binary.BigEndian.PutUint32(b[10:14], 6)
	binary.BigEndian.PutUint32(b[14:18], 1)
	binary.BigEndian.PutUint32(b[18:22], 0)
	binary.BigEndian.PutUint32(b[22:26], 26)
	binary.BigEndian.PutUint32(b[26:30], 6)
	binary.BigEndian.PutUint32(b[30:34], 2)
	b[34] = 0xb0
	b[36] = 0x0c
	b[37] = 0x03
	b[38] = 0x90
	b[44] = 0x40
	return b
}

func rfbBuildSetModeControl() []byte {
	return []byte{0x0a, 0x00, 0x00, 0x01}
}

func rfbBuildSetEncryption1() []byte {
	return []byte{0x12, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01}
}

func rfbBuildSetEncryption2() []byte {
	return []byte{0x12, 0x00, 0x00, 0x02, 0x00, 0x01, 0x00, 0x00}
}

func rfbBuildSetPixelFormat() []byte {
	b := make([]byte, 20)
	b[0] = 0x00
	b[4] = 32
	b[5] = 24
	b[6] = 0
	b[7] = 1
	binary.BigEndian.PutUint16(b[8:10], 255)
	binary.BigEndian.PutUint16(b[10:12], 255)
	binary.BigEndian.PutUint16(b[12:14], 255)
	b[14] = 16
	b[15] = 8
	b[16] = 0
	return b
}

func rfbBuildSetEncodings() []byte {
	encs := []uint32{0x451, 0x44d, 0x10, 0x06}
	b := make([]byte, 4+4*len(encs))
	b[0] = 0x02
	binary.BigEndian.PutUint16(b[2:4], uint16(len(encs)))
	for i, e := range encs {
		binary.BigEndian.PutUint32(b[4+4*i:8+4*i], e)
	}
	return b
}

func rfbBuildAutoFramebufferUpdate(intervalUS uint32, x, y, w, h uint16) []byte {
	b := make([]byte, 16)
	b[0] = 0x09
	binary.BigEndian.PutUint16(b[2:4], 1)
	binary.BigEndian.PutUint32(b[4:8], intervalUS)
	binary.BigEndian.PutUint16(b[8:10], x)
	binary.BigEndian.PutUint16(b[10:12], y)
	binary.BigEndian.PutUint16(b[12:14], w)
	binary.BigEndian.PutUint16(b[14:16], h)
	return b
}

func rfbRuneToKeysym(r rune) uint32 {
	if r <= 0xff {
		return uint32(r)
	}
	return 0x01000000 | uint32(r)
}

func isUserLockedInIoreg(user string) bool {
	locked, err := offscreenLockState(user)
	return err == nil && locked
}

func offscreenLockState(user string) (bool, error) {
	u := strings.TrimSpace(user)
	if u == "" {
		return false, errors.New("offscreen user is empty")
	}
	out, err := exec.Command("ioreg", "-n", "Root", "-d1", "-a").Output()
	if err != nil {
		return false, fmt.Errorf("query ioreg console users: %w", err)
	}
	return parseIoregUserLockState(out, u)
}

func parseIoregUserLocked(raw []byte, user string) bool {
	locked, err := parseIoregUserLockState(raw, user)
	return err == nil && locked
}

func parseIoregUserLockState(raw []byte, user string) (bool, error) {
	root, err := parsePlistXML(raw)
	if err != nil {
		return false, fmt.Errorf("parse ioreg plist: %w", err)
	}
	if arr, ok := root.([]any); ok && len(arr) == 1 {
		root = arr[0]
	}
	dict, ok := root.(map[string]any)
	if !ok {
		return false, errors.New("cannot determine macOS desktop sessions from ioreg")
	}
	users, _ := dict["IOConsoleUsers"].([]any)
	for _, entry := range users {
		s, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if name, ok := s["kCGSSessionUserNameKey"].(string); ok && name == user {
			locked, _ := s["CGSSessionScreenIsLocked"].(bool)
			return locked, nil
		}
	}
	return false, fmt.Errorf("user %q not found in active macOS desktop sessions", user)
}

func DialHeadlessRFB(ctx context.Context, opts RFBClientOptions) (*RFBClient, error) {
	client, err := dialHeadlessRFBBase(ctx, opts)
	if err != nil {
		return nil, err
	}
	if err := client.sendMessage(rfbBuildSetPixelFormat()); err != nil {
		_ = client.Close()
		return nil, err
	}
	if err := client.sendMessage(rfbBuildSetEncodings()); err != nil {
		_ = client.Close()
		return nil, err
	}
	if err := client.sendMessage(rfbBuildAutoFramebufferUpdate(rfbArmIntervalUS, 0, 0, 64, 64)); err != nil {
		_ = client.Close()
		return nil, err
	}

	conn := client.conn
	decMode := client.decMode
	go func() {
		consumeEncryptedRFBServerFrames(conn, decMode, func(body []byte) {
			if pt, ok := parseRFBDisplayInfoClickPoint(body, client.width, client.height); ok {
				client.mu.Lock()
				client.displayClick = pt
				client.hasDisplayClick = true
				client.mu.Unlock()
			}
		})
		close(client.done)
	}()
	return client, nil
}

func dialHeadlessRFBBase(ctx context.Context, opts RFBClientOptions) (*RFBClient, error) {
	addr := strings.TrimSpace(opts.Addr)
	if addr == "" {
		addr = DefaultHeadlessRFBAddr
	}
	if err := ValidateLoopbackRFBAddr(addr); err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.User) == "" {
		return nil, errors.New("RFB target user must not be empty")
	}
	if opts.Password == "" {
		return nil, errors.New("RFB password must not be empty")
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultRFBDialTimeout
	}
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial loopback RFB %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(defaultRFBHandshakeTimeout))
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	fail := func(err error) (*RFBClient, error) {
		stopCancel()
		_ = conn.Close()
		return nil, err
	}

	var banner [12]byte
	if _, err := io.ReadFull(conn, banner[:]); err != nil {
		return fail(fmt.Errorf("read RFB banner: %w", err))
	}
	if !strings.HasPrefix(string(banner[:]), "RFB ") {
		return fail(fmt.Errorf("unexpected RFB banner %q", string(banner[:])))
	}
	if _, err := conn.Write([]byte("RFB 003.889\n")); err != nil {
		return fail(fmt.Errorf("write RFB version: %w", err))
	}

	var countBuf [1]byte
	if _, err := io.ReadFull(conn, countBuf[:]); err != nil {
		return fail(fmt.Errorf("read RFB security count: %w", err))
	}
	if countBuf[0] == 0 {
		return fail(errors.New("RFB server refused connection"))
	}
	secTypes := make([]byte, countBuf[0])
	if _, err := io.ReadFull(conn, secTypes); err != nil {
		return fail(fmt.Errorf("read RFB security types: %w", err))
	}
	hasType30 := false
	for _, st := range secTypes {
		if st == rfbSecurityTypeAppleDH {
			hasType30 = true
			break
		}
	}
	if !hasType30 {
		return fail(fmt.Errorf("RFB security type 30 not offered (%v)", secTypes))
	}
	if _, err := conn.Write([]byte{rfbSecurityTypeAppleDH}); err != nil {
		return fail(fmt.Errorf("select RFB security type 30: %w", err))
	}

	gen, err := rfbReadU16(conn)
	if err != nil {
		return fail(fmt.Errorf("read DH generator: %w", err))
	}
	keyLen, err := rfbReadU16(conn)
	if err != nil {
		return fail(fmt.Errorf("read DH key length: %w", err))
	}
	if keyLen < 64 || keyLen > 1024 {
		return fail(fmt.Errorf("unsupported DH key length %d", keyLen))
	}
	primeBytes := make([]byte, keyLen)
	if _, err := io.ReadFull(conn, primeBytes); err != nil {
		return fail(fmt.Errorf("read DH prime: %w", err))
	}
	serverPubBytes := make([]byte, keyLen)
	if _, err := io.ReadFull(conn, serverPubBytes); err != nil {
		return fail(fmt.Errorf("read DH server public key: %w", err))
	}

	p := new(big.Int).SetBytes(primeBytes)
	g := new(big.Int).SetUint64(uint64(gen))
	sPub := new(big.Int).SetBytes(serverPubBytes)
	maxPriv := new(big.Int).Sub(p, big.NewInt(3))
	if maxPriv.Sign() <= 0 {
		return fail(errors.New("invalid DH prime"))
	}
	priv, err := rand.Int(rand.Reader, maxPriv)
	if err != nil {
		return fail(fmt.Errorf("generate DH private key: %w", err))
	}
	priv.Add(priv, big.NewInt(2))

	cPub := new(big.Int).Exp(g, priv, p)
	shared := new(big.Int).Exp(sPub, priv, p)
	cPubBytes := make([]byte, keyLen)
	cPub.FillBytes(cPubBytes)
	sharedBytes := make([]byte, keyLen)
	shared.FillBytes(sharedBytes)

	wrapKey := md5.Sum(sharedBytes)
	for i := range sharedBytes {
		sharedBytes[i] = 0
	}

	encCreds, err := rfbSealARDCredentials(wrapKey, opts.User, opts.Password)
	if err != nil {
		return fail(err)
	}
	if _, err := conn.Write(append(encCreds, cPubBytes...)); err != nil {
		return fail(fmt.Errorf("write DH auth response: %w", err))
	}

	secRes, err := rfbReadU32(conn)
	if err != nil {
		return fail(fmt.Errorf("read RFB SecurityResult: %w", err))
	}
	if secRes != 0 {
		return fail(fmt.Errorf("%w: SecurityResult=%d", ErrRFBAuthFailed, secRes))
	}

	if _, err := conn.Write([]byte{rfbClientInitExtendedSession}); err != nil {
		return fail(fmt.Errorf("write ClientInit: %w", err))
	}
	width, err := rfbReadU16(conn)
	if err != nil {
		return fail(fmt.Errorf("read ServerInit width: %w", err))
	}
	height, err := rfbReadU16(conn)
	if err != nil {
		return fail(fmt.Errorf("read ServerInit height: %w", err))
	}
	var pf [16]byte
	if _, err := io.ReadFull(conn, pf[:]); err != nil {
		return fail(fmt.Errorf("read ServerInit pixel format: %w", err))
	}
	nameLen, err := rfbReadU32(conn)
	if err != nil {
		return fail(fmt.Errorf("read ServerInit name length: %w", err))
	}
	if nameLen > 4096 {
		return fail(fmt.Errorf("ServerInit name length too large: %d", nameLen))
	}
	nameField := make([]byte, nameLen)
	if _, err := io.ReadFull(conn, nameField); err != nil {
		return fail(fmt.Errorf("read ServerInit name: %w", err))
	}
	var flags uint32
	if len(nameField) >= 22 && binary.BigEndian.Uint16(nameField[0:2]) == 0 {
		flags = binary.BigEndian.Uint32(nameField[2:6])
	}

	if flags&0x04 != 0 {
		offerLen, err := rfbReadU16(conn)
		if err != nil {
			return fail(fmt.Errorf("read SessionSelect offer length: %w", err))
		}
		if offerLen < 10 || offerLen > 1024 {
			return fail(fmt.Errorf("unexpected SessionSelect offer length %d", offerLen))
		}
		offerBody := make([]byte, offerLen)
		if _, err := io.ReadFull(conn, offerBody); err != nil {
			return fail(fmt.Errorf("read SessionSelect offer: %w", err))
		}
		commands := binary.BigEndian.Uint32(offerBody[2:6])
		if commands&(1<<2) == 0 {
			return fail(fmt.Errorf("SessionSelect Command 2 not offered (mask=0x%x)", commands))
		}
		sealed2, err := rfbSealARDCredentials(wrapKey, opts.User, opts.Password)
		if err != nil {
			return fail(err)
		}
		body := make([]byte, 0, 200)
		var hdr [8]byte
		binary.BigEndian.PutUint16(hdr[0:2], 2)
		hdr[6] = 2
		body = append(body, hdr[:]...)
		var viewerName [64]byte
		copy(viewerName[:], "aquarun")
		body = append(body, viewerName[:]...)
		body = append(body, sealed2...)
		pkt := make([]byte, 2+len(body))
		binary.BigEndian.PutUint16(pkt[0:2], uint16(len(body)))
		copy(pkt[2:], body)
		if _, err := conn.Write(pkt); err != nil {
			return fail(fmt.Errorf("write SessionSelect Command 2: %w", err))
		}
		resLen, err := rfbReadU16(conn)
		if err != nil {
			return fail(fmt.Errorf("read SessionSelect verdict length: %w", err))
		}
		if resLen < 4 || resLen > 1024 {
			return fail(fmt.Errorf("unexpected SessionSelect verdict length %d", resLen))
		}
		resBody := make([]byte, resLen)
		if _, err := io.ReadFull(conn, resBody); err != nil {
			return fail(fmt.Errorf("read SessionSelect verdict: %w", err))
		}
		if resBody[2] != 0 {
			return fail(fmt.Errorf("%w: SessionSelect Command 2 status=%d", ErrRFBAuthFailed, resBody[2]))
		}
	}

	if _, err := conn.Write(rfbBuildViewerInfo()); err != nil {
		return fail(fmt.Errorf("write ViewerInfo: %w", err))
	}
	if _, err := conn.Write(rfbBuildSetModeControl()); err != nil {
		return fail(fmt.Errorf("write SetMode: %w", err))
	}

	client := &RFBClient{
		conn:    conn,
		width:   width,
		height:  height,
		wrapKey: wrapKey,
		done:    make(chan struct{}),
	}
	if err := client.enableRecordEncryption(); err != nil {
		stopCancel()
		_ = client.Close()
		return nil, fmt.Errorf("enable RFB record encryption: %w", err)
	}
	stopCancel()
	_ = conn.SetDeadline(time.Time{})
	return client, nil
}

func (c *RFBClient) enableRecordEncryption() error {
	if _, err := c.conn.Write(rfbBuildSetEncryption1()); err != nil {
		return err
	}
	if _, err := c.conn.Write(rfbBuildSetEncryption2()); err != nil {
		return err
	}
	for {
		var msgType [1]byte
		if _, err := io.ReadFull(c.conn, msgType[:]); err != nil {
			return fmt.Errorf("read rekey message type: %w", err)
		}
		switch msgType[0] {
		case 0x00:
			var pad [1]byte
			if _, err := io.ReadFull(c.conn, pad[:]); err != nil {
				return err
			}
			nRects, err := rfbReadU16(c.conn)
			if err != nil {
				return err
			}
			for i := 0; i < int(nRects); i++ {
				var hdr [12]byte
				if _, err := io.ReadFull(c.conn, hdr[:]); err != nil {
					return err
				}
				encType := binary.BigEndian.Uint32(hdr[8:12])
				if encType == 0x44f {
					var body [36]byte
					if _, err := io.ReadFull(c.conn, body[:]); err != nil {
						return err
					}
					wrapBlk, err := aes.NewCipher(c.wrapKey[:])
					if err != nil {
						return err
					}
					var key [16]byte
					var iv [16]byte
					wrapBlk.Decrypt(key[:], body[4:20])
					wrapBlk.Decrypt(iv[:], body[20:36])
					recBlk, err := aes.NewCipher(key[:])
					if err != nil {
						return err
					}
					decBlk, err := aes.NewCipher(key[:])
					if err != nil {
						return err
					}
					c.recKey = key
					c.encMode = cipher.NewCBCEncrypter(recBlk, iv[:])
					c.decMode = cipher.NewCBCDecrypter(decBlk, iv[:])
					c.encSeq = 0
					c.encrypted = true
					for j := range c.wrapKey {
						c.wrapKey[j] = 0
					}
					return nil
				}
				return fmt.Errorf("unexpected framebuffer encoding 0x%x before rekey", encType)
			}
		case 0x02:
		case 0x0c:
			var hdr [7]byte
			if _, err := io.ReadFull(c.conn, hdr[:]); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected RFB server message 0x%02x before rekey", msgType[0])
		}
	}
}

func (c *RFBClient) sendMessage(body []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sendMessageLocked(body)
}

func (c *RFBClient) sendMessageLocked(body []byte) error {
	if c.closed {
		return net.ErrClosed
	}
	if !c.encrypted {
		_, err := c.conn.Write(body)
		return err
	}
	baseLen := 2 + len(body)
	rem := (baseLen + 20) % 16
	fillLen := 0
	if rem != 0 {
		fillLen = 16 - rem
	}
	plain := make([]byte, baseLen+fillLen+20)
	binary.BigEndian.PutUint16(plain[0:2], uint16(len(body)))
	copy(plain[2:], body)

	h := sha1.New()
	var seqBuf [4]byte
	binary.BigEndian.PutUint32(seqBuf[:], c.encSeq)
	h.Write(seqBuf[:])
	h.Write(plain[:baseLen+fillLen])
	copy(plain[baseLen+fillLen:], h.Sum(nil))
	c.encSeq++

	ct := make([]byte, len(plain))
	c.encMode.CryptBlocks(ct, plain)
	for i := range plain {
		plain[i] = 0
	}

	frame := make([]byte, 2+len(ct))
	binary.BigEndian.PutUint16(frame[0:2], uint16(len(ct)))
	copy(frame[2:], ct)
	_, err := c.conn.Write(frame)
	return err
}

func (c *RFBClient) nextInputDeltaUSLocked() uint32 {
	now := time.Now()
	usec := uint32(50000)
	if !c.lastInputAt.IsZero() {
		d := now.Sub(c.lastInputAt).Microseconds()
		if d > 0 && d < 0x7fffffff {
			usec = uint32(d)
		}
	}
	c.lastInputAt = now
	return usec
}

func (c *RFBClient) sendEncryptedKey(keysym uint32, keyCode uint16, useKeyCode bool, down bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	var blk [16]byte
	blk[0] = 0xff
	if down {
		blk[1] = 1
	}
	binary.BigEndian.PutUint32(blk[2:6], keysym)
	binary.BigEndian.PutUint32(blk[6:10], c.nextInputDeltaUSLocked())
	flags := byte(0x01)
	if useKeyCode {
		flags = 0x03
		binary.BigEndian.PutUint16(blk[12:14], rfbAppleKeyboardType)
		binary.BigEndian.PutUint16(blk[14:16], keyCode)
	}

	aesBlk, err := aes.NewCipher(c.recKey[:])
	if err != nil {
		for i := range blk {
			blk[i] = 0
		}
		return err
	}
	var enc [16]byte
	aesBlk.Encrypt(enc[:], blk[:])
	for i := range blk {
		blk[i] = 0
	}

	msg := make([]byte, 18)
	msg[0] = 0x10
	msg[1] = flags
	copy(msg[2:], enc[:])
	return c.sendMessageLocked(msg)
}

func (c *RFBClient) sendEncryptedPointer(flags, mask byte, x, y uint16) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	var blk [16]byte
	binary.BigEndian.PutUint32(blk[6:10], c.nextInputDeltaUSLocked())
	blk[10] = 0xff
	blk[11] = mask
	binary.BigEndian.PutUint16(blk[12:14], x)
	binary.BigEndian.PutUint16(blk[14:16], y)

	aesBlk, err := aes.NewCipher(c.recKey[:])
	if err != nil {
		return err
	}
	var enc [16]byte
	aesBlk.Encrypt(enc[:], blk[:])

	msg := make([]byte, 18)
	msg[0] = 0x10
	msg[1] = flags
	copy(msg[2:], enc[:])
	return c.sendMessageLocked(msg)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *RFBClient) tapKey(ctx context.Context, keysym uint32, keyCode uint16, useKeyCode bool, delay time.Duration) error {
	if err := c.sendEncryptedKey(keysym, keyCode, useKeyCode, true); err != nil {
		return err
	}
	if err := sleepWithContext(ctx, delay); err != nil {
		return err
	}
	if err := c.sendEncryptedKey(keysym, keyCode, useKeyCode, false); err != nil {
		return err
	}
	return sleepWithContext(ctx, delay)
}

func (c *RFBClient) clearPasswordField(ctx context.Context, delay time.Duration) error {
	if err := c.sendEncryptedKey(rfbKeysymCommandL, rfbMacKeyCodeCommandL, true, true); err != nil {
		return err
	}
	if err := sleepWithContext(ctx, delay); err != nil {
		_ = c.sendEncryptedKey(rfbKeysymCommandL, rfbMacKeyCodeCommandL, true, false)
		return err
	}
	if err := c.tapKey(ctx, rfbRuneToKeysym('a'), rfbMacKeyCodeANSI_A, true, delay); err != nil {
		_ = c.sendEncryptedKey(rfbKeysymCommandL, rfbMacKeyCodeCommandL, true, false)
		return err
	}
	if err := c.sendEncryptedKey(rfbKeysymCommandL, rfbMacKeyCodeCommandL, true, false); err != nil {
		return err
	}
	if err := sleepWithContext(ctx, delay); err != nil {
		return err
	}
	if err := c.tapKey(ctx, rfbKeysymBackSpace, rfbMacKeyCodeBackSpace, true, delay); err != nil {
		return err
	}
	return sleepWithContext(ctx, delay*2)
}

func (c *RFBClient) DisarmUpdates() error {
	return c.sendMessage(rfbBuildAutoFramebufferUpdate(rfbDisarmIntervalUS, 0, 0, 0, 0))
}

func (c *RFBClient) unlockClickPoint() (uint16, uint16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasDisplayClick {
		return c.displayClick.X, c.displayClick.Y
	}
	cx := c.width / 2
	cy := c.height / 2
	if cx == 0 {
		cx = 640
	}
	if cy == 0 {
		cy = 400
	}
	return cx, cy
}

func (c *RFBClient) UnlockIfLocked(ctx context.Context, opts RFBClientOptions) (bool, error) {
	isLocked := opts.IsLockedFn
	if isLocked == nil {
		isLocked = isUserLockedInIoreg
	}
	holdoff := opts.ClickHoldoff
	if holdoff <= 0 {
		holdoff = defaultRFBClickHoldoff
	}
	postClick := opts.PostClickDelay
	if postClick <= 0 {
		postClick = defaultRFBPostClickDelay
	}
	keyDelay := opts.KeyDelay
	if keyDelay <= 0 {
		keyDelay = defaultRFBKeyDelay
	}
	unlockWait := opts.UnlockWait
	if unlockWait <= 0 {
		unlockWait = defaultRFBUnlockWait
	}

	if err := sleepWithContext(ctx, holdoff); err != nil {
		return false, err
	}
	if !isLocked(opts.User) {
		_ = c.DisarmUpdates()
		return false, nil
	}

	cx, cy := c.unlockClickPoint()
	if err := c.sendEncryptedPointer(0x01, 0x00, cx, cy); err != nil {
		return false, err
	}
	if err := sleepWithContext(ctx, keyDelay*4); err != nil {
		return false, err
	}
	if err := c.sendEncryptedPointer(0x03, 0x01, cx, cy); err != nil {
		return false, err
	}
	if err := sleepWithContext(ctx, keyDelay*2); err != nil {
		return false, err
	}
	if err := c.sendEncryptedPointer(0x01, 0x00, cx, cy); err != nil {
		return false, err
	}
	if err := sleepWithContext(ctx, postClick); err != nil {
		return false, err
	}
	if !isLocked(opts.User) {
		_ = c.DisarmUpdates()
		return false, nil
	}

	if err := c.clearPasswordField(ctx, keyDelay); err != nil {
		return false, err
	}

	for _, r := range opts.Password {
		spec, hasCode := rfbANSIKeyMap[r]
		ks := rfbRuneToKeysym(r)
		if hasCode && spec.shifted {
			if err := c.sendEncryptedKey(rfbKeysymShiftL, rfbMacKeyCodeShiftL, true, true); err != nil {
				return false, err
			}
			if err := sleepWithContext(ctx, keyDelay); err != nil {
				return false, err
			}
		}
		if err := c.tapKey(ctx, ks, spec.code, hasCode, keyDelay); err != nil {
			return false, err
		}
		if hasCode && spec.shifted {
			if err := c.sendEncryptedKey(rfbKeysymShiftL, rfbMacKeyCodeShiftL, true, false); err != nil {
				return false, err
			}
			if err := sleepWithContext(ctx, keyDelay); err != nil {
				return false, err
			}
		}
	}
	if err := sleepWithContext(ctx, keyDelay*8); err != nil {
		return false, err
	}
	if err := c.tapKey(ctx, rfbKeysymReturn, rfbMacKeyCodeReturn, true, keyDelay); err != nil {
		return false, err
	}

	deadline := time.Now().Add(unlockWait)
	pollInterval := 350 * time.Millisecond
	if unlockWait < pollInterval {
		pollInterval = unlockWait / 4
		if pollInterval <= 0 {
			pollInterval = 5 * time.Millisecond
		}
	}
	for {
		if !isLocked(opts.User) {
			_ = c.DisarmUpdates()
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, fmt.Errorf("%w: session for %q remained locked after unlock keystrokes", ErrRFBAuthFailed, opts.User)
		}
		if err := sleepWithContext(ctx, pollInterval); err != nil {
			return false, err
		}
	}
}

func (c *RFBClient) Done() <-chan struct{} {
	return c.done
}

func (c *RFBClient) Alive() bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *RFBClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	for i := range c.wrapKey {
		c.wrapKey[i] = 0
	}
	for i := range c.recKey {
		c.recKey[i] = 0
	}
	return c.conn.Close()
}
