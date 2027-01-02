package aquarun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"time"
)

const (
	defaultRFBCanaryTimeout = 5 * time.Second
	expectedAppleRFBBanner  = "RFB 003.889"
)

var (
	ErrRFBCanaryBanner       = errors.New("unexpected RFB canary banner")
	ErrRFBCanarySecurityType = errors.New("RFB security type 30 not offered")
	ErrRFBCanaryDHParams     = errors.New("invalid RFB canary DH parameters")
)

type RFBCanaryResult struct {
	Banner          string
	SecurityTypes   []byte
	SupportsAppleDH bool
	DHGenerator     uint16
	DHKeyBytes      uint16
}

type rfbDHChallengeConn struct {
	conn       net.Conn
	stopCancel func() bool
	result     RFBCanaryResult
	prime      *big.Int
	serverPub  *big.Int
}

func (d *rfbDHChallengeConn) close() {
	if d == nil {
		return
	}
	if d.stopCancel != nil {
		d.stopCancel()
	}
	if d.conn != nil {
		_ = d.conn.Close()
	}
}

var rfbCanaryCheckFn = CheckRFBProtocolCanary

func dialAppleRFBDHChallenge(ctx context.Context, addr string, dialTimeout, handshakeTimeout time.Duration) (*rfbDHChallengeConn, RFBCanaryResult, error) {
	target := strings.TrimSpace(addr)
	if target == "" {
		target = DefaultHeadlessRFBAddr
	}
	if err := ValidateLoopbackRFBAddr(target); err != nil {
		return nil, RFBCanaryResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if dialTimeout <= 0 {
		dialTimeout = defaultRFBDialTimeout
	}
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultRFBHandshakeTimeout
	}
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		return nil, RFBCanaryResult{}, fmt.Errorf("dial loopback RFB %s: %w", target, err)
	}

	deadline := time.Now().Add(handshakeTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	fail := func(res RFBCanaryResult, err error) (*rfbDHChallengeConn, RFBCanaryResult, error) {
		stopCancel()
		_ = conn.Close()
		return nil, res, err
	}

	var banner [12]byte
	if _, err := io.ReadFull(conn, banner[:]); err != nil {
		return fail(RFBCanaryResult{}, fmt.Errorf("read RFB banner: %w", err))
	}
	bannerText := strings.TrimRight(string(banner[:]), "\r\n")
	if bannerText != expectedAppleRFBBanner {
		return fail(RFBCanaryResult{}, fmt.Errorf("%w %q (want %q)", ErrRFBCanaryBanner, bannerText, expectedAppleRFBBanner))
	}
	if _, err := conn.Write([]byte("RFB 003.889\n")); err != nil {
		return fail(RFBCanaryResult{}, fmt.Errorf("write RFB version: %w", err))
	}

	var countBuf [1]byte
	if _, err := io.ReadFull(conn, countBuf[:]); err != nil {
		return fail(RFBCanaryResult{}, fmt.Errorf("read RFB security count: %w", err))
	}
	if countBuf[0] == 0 {
		return fail(RFBCanaryResult{}, errors.New("RFB server refused connection"))
	}
	secTypes := make([]byte, countBuf[0])
	if _, err := io.ReadFull(conn, secTypes); err != nil {
		return fail(RFBCanaryResult{}, fmt.Errorf("read RFB security types: %w", err))
	}
	res := RFBCanaryResult{
		Banner:        bannerText,
		SecurityTypes: secTypes,
	}
	for _, st := range secTypes {
		if st == rfbSecurityTypeAppleDH {
			res.SupportsAppleDH = true
			break
		}
	}
	if !res.SupportsAppleDH {
		return fail(res, fmt.Errorf("%w (%v)", ErrRFBCanarySecurityType, secTypes))
	}

	if _, err := conn.Write([]byte{rfbSecurityTypeAppleDH}); err != nil {
		return fail(res, fmt.Errorf("select RFB security type 30: %w", err))
	}
	gen, err := rfbReadU16(conn)
	if err != nil {
		return fail(res, fmt.Errorf("read RFB DH generator: %w", err))
	}
	if gen < 2 {
		return fail(res, fmt.Errorf("%w: generator %d", ErrRFBCanaryDHParams, gen))
	}
	keyLen, err := rfbReadU16(conn)
	if err != nil {
		return fail(res, fmt.Errorf("read RFB DH key length: %w", err))
	}
	if keyLen < 64 || keyLen > 1024 {
		return fail(res, fmt.Errorf("%w: key length %d", ErrRFBCanaryDHParams, keyLen))
	}
	dhPayload := make([]byte, int(keyLen)*2)
	if _, err := io.ReadFull(conn, dhPayload); err != nil {
		return fail(res, fmt.Errorf("read RFB DH challenge: %w", err))
	}
	prime := new(big.Int).SetBytes(dhPayload[:keyLen])
	serverPub := new(big.Int).SetBytes(dhPayload[keyLen:])
	maxPriv := new(big.Int).Sub(prime, big.NewInt(3))
	if maxPriv.Sign() <= 0 {
		return fail(res, fmt.Errorf("%w: prime", ErrRFBCanaryDHParams))
	}
	maxPub := new(big.Int).Sub(prime, big.NewInt(1))
	if serverPub.Cmp(big.NewInt(1)) <= 0 || serverPub.Cmp(maxPub) >= 0 {
		return fail(res, fmt.Errorf("%w: server public key", ErrRFBCanaryDHParams))
	}
	res.DHGenerator = gen
	res.DHKeyBytes = keyLen
	return &rfbDHChallengeConn{
		conn:       conn,
		stopCancel: stopCancel,
		result:     res,
		prime:      prime,
		serverPub:  serverPub,
	}, res, nil
}

func ProbeRFBProtocolCanary(ctx context.Context, addr string) (RFBCanaryResult, error) {
	ch, res, err := dialAppleRFBDHChallenge(ctx, addr, defaultRFBCanaryTimeout, defaultRFBCanaryTimeout)
	if err != nil {
		return res, err
	}
	ch.close()
	return res, nil
}

func CheckRFBProtocolCanary(addr string) DoctorCheck {
	ctx, cancel := context.WithTimeout(context.Background(), defaultRFBCanaryTimeout)
	defer cancel()
	res, err := ProbeRFBProtocolCanary(ctx, addr)
	if err != nil {
		return DoctorCheck{
			Name:   "RFB headless protocol canary",
			Status: "WARN",
			Detail: firstLine(err.Error()),
			Fix:    "macOS Screen Sharing protocol may have changed; inspect RFB compatibility or use native 'aquarun connect'",
		}
	}
	return DoctorCheck{
		Name:   "RFB headless protocol canary",
		Status: "PASS",
		Detail: fmt.Sprintf("%s / Apple DH type 30 (gen=%d dh=%dB)", res.Banner, res.DHGenerator, res.DHKeyBytes),
	}
}
