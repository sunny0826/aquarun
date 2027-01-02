package aquarun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	rfbEncodingRaw                 = uint32(0)
	rfbEncodingCopyRect            = uint32(1)
	rfbEncodingZlib                = uint32(6)
	rfbEncodingZRLE                = uint32(16)
	rfbEncodingAppleCaps           = uint32(0x44d)
	rfbEncodingLastRect            = uint32(0xffffff20)
	rfbEncodingDesktopSize         = uint32(0xffffff21)
	rfbEncodingExtendedDesktopSize = uint32(0xfffffecc)
	rfbMaxFramebufferDim           = 16384
	rfbMaxCompressedRectBytes      = 64 * 1024 * 1024
	defaultRFBScreenshotTimeout    = 15 * time.Second
)

var rfbScreenshotLayoutGraceWait = 200 * time.Millisecond

type RFBScreenshotOptions struct {
	Addr        string
	User        string
	Password    string
	Display     string
	DialTimeout time.Duration
}

type RFBScreenshotResult struct {
	PNG          []byte
	Width        int
	Height       int
	Display      string
	DisplayCount int
}

func rfbBuildFramebufferUpdateRequest(incremental bool, x, y, w, h uint16) []byte {
	b := make([]byte, 10)
	b[0] = 0x03
	if incremental {
		b[1] = 1
	}
	binary.BigEndian.PutUint16(b[2:4], x)
	binary.BigEndian.PutUint16(b[4:6], y)
	binary.BigEndian.PutUint16(b[6:8], w)
	binary.BigEndian.PutUint16(b[8:10], h)
	return b
}

func validateRFBDisplaySelector(selector string) error {
	sel := strings.ToLower(strings.TrimSpace(selector))
	if sel == "" || sel == "main" || sel == "all" {
		return nil
	}
	n, err := strconv.Atoi(sel)
	if err != nil || n < 1 {
		return fmt.Errorf("invalid display selector %q (expected main, all, or positive display index)", selector)
	}
	return nil
}

func selectRFBDisplayTarget(fbW, fbH int, layout *rfbDisplayLayout, selector string) (image.Rectangle, []image.Rectangle, string, int, error) {
	sel := strings.ToLower(strings.TrimSpace(selector))
	if sel == "" {
		sel = "main"
	}
	full := image.Rect(0, 0, fbW, fbH)
	count := 1
	if layout != nil && len(layout.Displays) > 0 {
		count = len(layout.Displays)
	}
	switch sel {
	case "all":
		if layout != nil && len(layout.Displays) > 0 {
			rects := make([]image.Rectangle, len(layout.Displays))
			for i, d := range layout.Displays {
				rects[i] = d.Bounds
			}
			return full, rects, "all", count, nil
		}
		return full, []image.Rectangle{full}, "all", count, nil
	case "main":
		if layout != nil && len(layout.Displays) > 0 {
			b := layout.Displays[layout.MainIndex].Bounds
			return b, []image.Rectangle{b}, "main", count, nil
		}
		return full, []image.Rectangle{full}, "main", count, nil
	default:
		n, err := strconv.Atoi(sel)
		if err != nil || n < 1 {
			return image.Rectangle{}, nil, "", count, fmt.Errorf("invalid display selector %q (expected main, all, or 1..%d)", selector, count)
		}
		if layout == nil || len(layout.Displays) == 0 {
			if n == 1 {
				return full, []image.Rectangle{full}, "1", 1, nil
			}
			return image.Rectangle{}, nil, "", 1, fmt.Errorf("display %d out of range (only 1 display available)", n)
		}
		if n > len(layout.Displays) {
			return image.Rectangle{}, nil, "", count, fmt.Errorf("display %d out of range (1..%d available)", n, len(layout.Displays))
		}
		b := layout.Displays[n-1].Bounds
		return b, []image.Rectangle{b}, strconv.Itoa(n), count, nil
	}
}

func rfbRectFullyPainted(fb *image.RGBA, rect image.Rectangle) bool {
	if rect.Empty() {
		return false
	}
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		off := fb.PixOffset(rect.Min.X, y)
		for x := rect.Min.X; x < rect.Max.X; x++ {
			if fb.Pix[off+3] != 255 {
				return false
			}
			off += 4
		}
	}
	return true
}

func rfbAllRectsPainted(fb *image.RGBA, rects []image.Rectangle) bool {
	if len(rects) == 0 {
		return false
	}
	for _, r := range rects {
		if !rfbRectFullyPainted(fb, r) {
			return false
		}
	}
	return true
}

func rfbCropOpaqueRGBA(fb *image.RGBA, rect image.Rectangle) *image.RGBA {
	out := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
	for y := 0; y < rect.Dy(); y++ {
		srcOff := fb.PixOffset(rect.Min.X, rect.Min.Y+y)
		dstOff := out.PixOffset(0, y)
		for x := 0; x < rect.Dx(); x++ {
			so := srcOff + x*4
			do := dstOff + x*4
			if fb.Pix[so+3] == 255 {
				out.Pix[do] = fb.Pix[so]
				out.Pix[do+1] = fb.Pix[so+1]
				out.Pix[do+2] = fb.Pix[so+2]
				out.Pix[do+3] = 255
			} else {
				out.Pix[do] = 0
				out.Pix[do+1] = 0
				out.Pix[do+2] = 0
				out.Pix[do+3] = 255
			}
		}
	}
	return out
}

func rfbEncodeScreenshot(fb *image.RGBA, cropRect image.Rectangle, displayLabel string, displayCount int) (RFBScreenshotResult, error) {
	cropped := rfbCropOpaqueRGBA(fb, cropRect)
	var buf bytes.Buffer
	if err := png.Encode(&buf, cropped); err != nil {
		return RFBScreenshotResult{}, fmt.Errorf("encode screenshot PNG: %w", err)
	}
	return RFBScreenshotResult{
		PNG:          buf.Bytes(),
		Width:        cropRect.Dx(),
		Height:       cropRect.Dy(),
		Display:      displayLabel,
		DisplayCount: displayCount,
	}, nil
}

func isNetTimeoutErr(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

type rfbScreenshotState struct {
	transport            *rfbTransport
	stream               io.Reader
	display              string
	fb                   *image.RGBA
	fbW                  int
	fbH                  int
	layout               *rfbDisplayLayout
	fullPaintedAt        time.Time
	requestedAfterLayout bool
	zlibDec              rfbPersistentZlib
	zrleDec              rfbPersistentZlib
}

func (s *rfbScreenshotState) close() {
	s.zlibDec.Close()
	s.zrleDec.Close()
}

func (s *rfbScreenshotState) resetFramebuffer(w, h int) {
	s.fbW, s.fbH = w, h
	s.fb = image.NewRGBA(image.Rect(0, 0, w, h))
	s.layout = nil
	s.fullPaintedAt = time.Time{}
	s.requestedAfterLayout = false
}

func (s *rfbScreenshotState) applyReadDeadline(hasCtxDeadline bool, ctxDeadline time.Time) {
	if s.layout == nil && !s.fullPaintedAt.IsZero() {
		graceAt := s.fullPaintedAt.Add(rfbScreenshotLayoutGraceWait)
		if !hasCtxDeadline || graceAt.Before(ctxDeadline) {
			_ = s.transport.setDeadline(graceAt)
		} else {
			_ = s.transport.setDeadline(ctxDeadline)
		}
		return
	}
	if hasCtxDeadline {
		_ = s.transport.setDeadline(ctxDeadline)
		return
	}
	_ = s.transport.setDeadline(time.Time{})
}

func (s *rfbScreenshotState) readCompressedRect(dec *rfbPersistentZlib, label string) (io.Reader, error) {
	compLen, err := rfbReadU32(s.stream)
	if err != nil {
		return nil, err
	}
	if compLen > rfbMaxCompressedRectBytes {
		return nil, fmt.Errorf("RFB %s rect too large: %d bytes", label, compLen)
	}
	comp := make([]byte, compLen)
	if _, err := io.ReadFull(s.stream, comp); err != nil {
		return nil, err
	}
	return dec.feed(comp)
}

func (s *rfbScreenshotState) decodeRect(rx, ry, rw, rh int, enc uint32) (stopRects, resized, gotLayout bool, err error) {
	switch enc {
	case rfbEncodingLastRect:
		return true, false, false, nil
	case rfbEncodingDesktopSize:
		if rw <= 0 || rh <= 0 || rw > rfbMaxFramebufferDim || rh > rfbMaxFramebufferDim {
			return false, false, false, fmt.Errorf("invalid RFB desktop resize %dx%d", rw, rh)
		}
		if rw != s.fbW || rh != s.fbH {
			s.resetFramebuffer(rw, rh)
			return false, true, false, nil
		}
		return false, false, false, nil
	case rfbEncodingExtendedDesktopSize:
		var extHdr [4]byte
		if _, err := io.ReadFull(s.stream, extHdr[:]); err != nil {
			return false, false, false, err
		}
		if numScreens := int(extHdr[0]); numScreens > 0 {
			skip := make([]byte, numScreens*16)
			if _, err := io.ReadFull(s.stream, skip); err != nil {
				return false, false, false, err
			}
		}
		if rw > 0 && rh > 0 && rw <= rfbMaxFramebufferDim && rh <= rfbMaxFramebufferDim && (rw != s.fbW || rh != s.fbH) {
			s.resetFramebuffer(rw, rh)
			return false, true, false, nil
		}
		return false, false, false, nil
	case rfbEncodingDisplayInfo:
		dataLen, err := rfbReadU16(s.stream)
		if err != nil {
			return false, false, false, err
		}
		payload := make([]byte, dataLen)
		if _, err := io.ReadFull(s.stream, payload); err != nil {
			return false, false, false, err
		}
		if parsed, ok := parseRFBDisplayInfoPayload(payload, uint16(s.fbW), uint16(s.fbH)); ok {
			copyLayout := parsed
			s.layout = &copyLayout
			s.fullPaintedAt = time.Time{}
			return false, false, true, nil
		}
		return false, false, false, nil
	case rfbEncodingRaw:
		if err := rfbDecodeRawRect(s.fb, rx, ry, rw, rh, s.stream); err != nil {
			return false, false, false, fmt.Errorf("decode raw RFB rect: %w", err)
		}
		return false, false, false, nil
	case rfbEncodingCopyRect:
		srcX, err := rfbReadU16(s.stream)
		if err != nil {
			return false, false, false, err
		}
		srcY, err := rfbReadU16(s.stream)
		if err != nil {
			return false, false, false, err
		}
		if err := rfbDecodeCopyRect(s.fb, rx, ry, rw, rh, int(srcX), int(srcY)); err != nil {
			return false, false, false, err
		}
		return false, false, false, nil
	case rfbEncodingZlib:
		zr, err := s.readCompressedRect(&s.zlibDec, "zlib")
		if err != nil {
			return false, false, false, err
		}
		if err := rfbDecodeRawRect(s.fb, rx, ry, rw, rh, zr); err != nil {
			return false, false, false, fmt.Errorf("decode zlib RFB rect: %w", err)
		}
		return false, false, false, nil
	case rfbEncodingZRLE:
		zr, err := s.readCompressedRect(&s.zrleDec, "ZRLE")
		if err != nil {
			return false, false, false, err
		}
		if err := rfbDecodeZRLERect(s.fb, rx, ry, rw, rh, zr); err != nil {
			return false, false, false, fmt.Errorf("decode ZRLE RFB rect: %w", err)
		}
		return false, false, false, nil
	default:
		return false, false, false, fmt.Errorf("unsupported RFB rectangle encoding 0x%x", enc)
	}
}

func (s *rfbScreenshotState) handleFramebufferUpdate() (*RFBScreenshotResult, error) {
	if _, err := rfbReadByte(s.stream); err != nil {
		return nil, err
	}
	nRects, err := rfbReadU16(s.stream)
	if err != nil {
		return nil, err
	}
	resized := false
	gotLayoutNow := false
	for i := 0; i < int(nRects); i++ {
		var hdr [12]byte
		if _, err := io.ReadFull(s.stream, hdr[:]); err != nil {
			return nil, err
		}
		rx := int(binary.BigEndian.Uint16(hdr[0:2]))
		ry := int(binary.BigEndian.Uint16(hdr[2:4]))
		rw := int(binary.BigEndian.Uint16(hdr[4:6]))
		rh := int(binary.BigEndian.Uint16(hdr[6:8]))
		enc := binary.BigEndian.Uint32(hdr[8:12])
		stopRects, rectResized, rectLayout, err := s.decodeRect(rx, ry, rw, rh, enc)
		if err != nil {
			return nil, err
		}
		if rectResized {
			resized = true
		}
		if rectLayout {
			gotLayoutNow = true
		}
		if stopRects {
			break
		}
	}
	if resized {
		if err := s.transport.sendMessage(rfbBuildFramebufferUpdateRequest(false, 0, 0, uint16(s.fbW), uint16(s.fbH))); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if s.layout != nil {
		cropRect, requiredRects, displayLabel, displayCount, err := selectRFBDisplayTarget(s.fbW, s.fbH, s.layout, s.display)
		if err != nil {
			return nil, err
		}
		if rfbAllRectsPainted(s.fb, requiredRects) {
			_ = s.transport.DisarmUpdates()
			res, err := rfbEncodeScreenshot(s.fb, cropRect, displayLabel, displayCount)
			if err != nil {
				return nil, err
			}
			return &res, nil
		}
		if gotLayoutNow && !s.requestedAfterLayout {
			s.requestedAfterLayout = true
			for _, r := range requiredRects {
				if !rfbRectFullyPainted(s.fb, r) {
					if err := s.transport.sendMessage(rfbBuildFramebufferUpdateRequest(false, uint16(r.Min.X), uint16(r.Min.Y), uint16(r.Dx()), uint16(r.Dy()))); err != nil {
						return nil, err
					}
				}
			}
		}
		return nil, nil
	}
	if s.fullPaintedAt.IsZero() && rfbRectFullyPainted(s.fb, image.Rect(0, 0, s.fbW, s.fbH)) {
		s.fullPaintedAt = time.Now()
	}
	return nil, nil
}

func (s *rfbScreenshotState) skipServerMessage(msgType byte) error {
	switch msgType {
	case 0x01:
		var hdr [5]byte
		if _, err := io.ReadFull(s.stream, hdr[:]); err != nil {
			return err
		}
		if nColors := int(binary.BigEndian.Uint16(hdr[3:5])); nColors > 0 {
			if _, err := io.CopyN(io.Discard, s.stream, int64(nColors)*6); err != nil {
				return err
			}
		}
		return nil
	case 0x02:
		return nil
	case 0x03:
		var hdr [7]byte
		if _, err := io.ReadFull(s.stream, hdr[:]); err != nil {
			return err
		}
		if cutLen := int64(binary.BigEndian.Uint32(hdr[3:7])); cutLen > 0 {
			if _, err := io.CopyN(io.Discard, s.stream, cutLen); err != nil {
				return err
			}
		}
		return nil
	case 0x0c:
		var hdr [7]byte
		_, err := io.ReadFull(s.stream, hdr[:])
		return err
	default:
		return fmt.Errorf("unexpected RFB server message 0x%02x", msgType)
	}
}

func CaptureHeadlessRFBScreenshot(ctx context.Context, opts RFBScreenshotOptions) (RFBScreenshotResult, error) {
	if err := validateRFBDisplaySelector(opts.Display); err != nil {
		return RFBScreenshotResult{}, err
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), defaultRFBScreenshotTimeout)
		defer cancel()
	}
	transport, err := dialHeadlessRFBReadOnly(ctx, opts)
	if err != nil {
		return RFBScreenshotResult{}, err
	}
	defer transport.Close()

	ctxDeadline, hasCtxDeadline := ctx.Deadline()
	if hasCtxDeadline {
		_ = transport.setDeadline(ctxDeadline)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = transport.setDeadline(time.Now())
	})
	defer stopCancel()

	if err := transport.sendMessage(rfbBuildSetPixelFormat()); err != nil {
		return RFBScreenshotResult{}, err
	}
	if err := transport.sendMessage(rfbBuildSetEncodings(
		rfbEncodingDisplayInfo,
		rfbEncodingAppleCaps,
		rfbEncodingZlib,
		rfbEncodingZRLE,
		rfbEncodingRaw,
		rfbEncodingCopyRect,
		rfbEncodingLastRect,
	)); err != nil {
		return RFBScreenshotResult{}, err
	}

	fbW, fbH := transport.framebufferSize()
	if fbW <= 0 || fbH <= 0 || fbW > rfbMaxFramebufferDim || fbH > rfbMaxFramebufferDim {
		return RFBScreenshotResult{}, fmt.Errorf("invalid RFB framebuffer size %dx%d", fbW, fbH)
	}
	state := &rfbScreenshotState{
		transport: transport,
		stream:    transport.encryptedStreamReader(),
		display:   opts.Display,
	}
	defer state.close()
	state.resetFramebuffer(fbW, fbH)

	if err := transport.sendMessage(rfbBuildAutoFramebufferUpdate(rfbArmIntervalUS, 0, 0, uint16(fbW), uint16(fbH))); err != nil {
		return RFBScreenshotResult{}, err
	}
	if err := transport.sendMessage(rfbBuildFramebufferUpdateRequest(false, 0, 0, uint16(fbW), uint16(fbH))); err != nil {
		return RFBScreenshotResult{}, err
	}

	for {
		state.applyReadDeadline(hasCtxDeadline, ctxDeadline)
		msgType, err := rfbReadByte(state.stream)
		if err != nil {
			if state.layout == nil && !state.fullPaintedAt.IsZero() && ctx.Err() == nil && isNetTimeoutErr(err) {
				cropRect, requiredRects, displayLabel, displayCount, selErr := selectRFBDisplayTarget(state.fbW, state.fbH, nil, opts.Display)
				if selErr != nil {
					return RFBScreenshotResult{}, selErr
				}
				if rfbAllRectsPainted(state.fb, requiredRects) {
					_ = transport.DisarmUpdates()
					return rfbEncodeScreenshot(state.fb, cropRect, displayLabel, displayCount)
				}
			}
			if ctx.Err() != nil {
				return RFBScreenshotResult{}, fmt.Errorf("RFB screenshot timed out waiting for framebuffer: %w", ctx.Err())
			}
			return RFBScreenshotResult{}, fmt.Errorf("read RFB server message: %w", err)
		}
		if msgType == 0x00 {
			res, err := state.handleFramebufferUpdate()
			if err != nil {
				return RFBScreenshotResult{}, err
			}
			if res != nil {
				return *res, nil
			}
			continue
		}
		if err := state.skipServerMessage(msgType); err != nil {
			return RFBScreenshotResult{}, err
		}
	}
}
