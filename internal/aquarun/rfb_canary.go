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

type RFBCanaryResult struct {
	Banner          string
	SecurityTypes   []byte
	SupportsAppleDH bool
	DHGenerator     uint16
	DHKeyBytes      uint16
}

var rfbCanaryCheckFn = CheckRFBProtocolCanary

func ProbeRFBProtocolCanary(ctx context.Context, addr string) (RFBCanaryResult, error) {
	target := strings.TrimSpace(addr)
	if target == "" {
		target = DefaultHeadlessRFBAddr
	}
	if err := ValidateLoopbackRFBAddr(target); err != nil {
		return RFBCanaryResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dialer := &net.Dialer{Timeout: defaultRFBCanaryTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		return RFBCanaryResult{}, fmt.Errorf("dial loopback RFB canary %s: %w", target, err)
	}
	defer conn.Close()

	deadline := time.Now().Add(defaultRFBCanaryTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancel()

	var banner [12]byte
	if _, err := io.ReadFull(conn, banner[:]); err != nil {
		return RFBCanaryResult{}, fmt.Errorf("read RFB canary banner: %w", err)
	}
	bannerText := strings.TrimRight(string(banner[:]), "\r\n")
	if bannerText != expectedAppleRFBBanner {
		return RFBCanaryResult{}, fmt.Errorf("unexpected RFB canary banner %q (want %q)", bannerText, expectedAppleRFBBanner)
	}
	if _, err := conn.Write([]byte("RFB 003.889\n")); err != nil {
		return RFBCanaryResult{}, fmt.Errorf("write RFB canary version: %w", err)
	}

	var countBuf [1]byte
	if _, err := io.ReadFull(conn, countBuf[:]); err != nil {
		return RFBCanaryResult{}, fmt.Errorf("read RFB canary security count: %w", err)
	}
	if countBuf[0] == 0 {
		return RFBCanaryResult{}, errors.New("RFB server refused canary handshake")
	}
	secTypes := make([]byte, countBuf[0])
	if _, err := io.ReadFull(conn, secTypes); err != nil {
		return RFBCanaryResult{}, fmt.Errorf("read RFB canary security types: %w", err)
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
		return res, fmt.Errorf("RFB security type 30 not offered (%v)", secTypes)
	}

	if _, err := conn.Write([]byte{rfbSecurityTypeAppleDH}); err != nil {
		return res, fmt.Errorf("select RFB canary security type 30: %w", err)
	}
	gen, err := rfbReadU16(conn)
	if err != nil {
		return res, fmt.Errorf("read RFB canary DH generator: %w", err)
	}
	if gen < 2 {
		return res, fmt.Errorf("invalid RFB canary DH generator %d", gen)
	}
	keyLen, err := rfbReadU16(conn)
	if err != nil {
		return res, fmt.Errorf("read RFB canary DH key length: %w", err)
	}
	if keyLen < 64 || keyLen > 1024 {
		return res, fmt.Errorf("unsupported RFB canary DH key length %d", keyLen)
	}
	dhPayload := make([]byte, int(keyLen)*2)
	if _, err := io.ReadFull(conn, dhPayload); err != nil {
		return res, fmt.Errorf("read RFB canary DH challenge: %w", err)
	}
	prime := new(big.Int).SetBytes(dhPayload[:keyLen])
	serverPub := new(big.Int).SetBytes(dhPayload[keyLen:])
	maxPriv := new(big.Int).Sub(prime, big.NewInt(3))
	if maxPriv.Sign() <= 0 {
		return res, errors.New("invalid RFB canary DH prime")
	}
	maxPub := new(big.Int).Sub(prime, big.NewInt(1))
	if serverPub.Cmp(big.NewInt(1)) <= 0 || serverPub.Cmp(maxPub) >= 0 {
		return res, errors.New("invalid RFB canary DH server public key")
	}
	res.DHGenerator = gen
	res.DHKeyBytes = keyLen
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
