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

func rfbBuildScreenshotEncodings() []byte {
	encs := []uint32{
		rfbEncodingDisplayInfo,
		rfbEncodingAppleCaps,
		rfbEncodingZlib,
		rfbEncodingZRLE,
		rfbEncodingRaw,
		rfbEncodingCopyRect,
		rfbEncodingLastRect,
	}
	b := make([]byte, 4+4*len(encs))
	b[0] = 0x02
	binary.BigEndian.PutUint16(b[2:4], uint16(len(encs)))
	for i, e := range encs {
		binary.BigEndian.PutUint32(b[4+4*i:8+4*i], e)
	}
	return b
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

func CaptureHeadlessRFBScreenshot(ctx context.Context, opts RFBScreenshotOptions) (RFBScreenshotResult, error) {
	if err := validateRFBDisplaySelector(opts.Display); err != nil {
		return RFBScreenshotResult{}, err
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), defaultRFBScreenshotTimeout)
		defer cancel()
	}
	client, err := dialHeadlessRFBBase(ctx, RFBClientOptions{
		Addr:        opts.Addr,
		User:        opts.User,
		Password:    opts.Password,
		DialTimeout: opts.DialTimeout,
	})
	if err != nil {
		return RFBScreenshotResult{}, err
	}
	defer client.Close()

	ctxDeadline, hasCtxDeadline := ctx.Deadline()
	if hasCtxDeadline {
		_ = client.conn.SetDeadline(ctxDeadline)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = client.conn.SetDeadline(time.Now())
	})
	defer stopCancel()

	if err := client.sendMessage(rfbBuildSetPixelFormat()); err != nil {
		return RFBScreenshotResult{}, err
	}
	if err := client.sendMessage(rfbBuildScreenshotEncodings()); err != nil {
		return RFBScreenshotResult{}, err
	}

	fbW := int(client.width)
	fbH := int(client.height)
	if fbW <= 0 || fbH <= 0 || fbW > rfbMaxFramebufferDim || fbH > rfbMaxFramebufferDim {
		return RFBScreenshotResult{}, fmt.Errorf("invalid RFB framebuffer size %dx%d", fbW, fbH)
	}
	fb := image.NewRGBA(image.Rect(0, 0, fbW, fbH))

	if err := client.sendMessage(rfbBuildAutoFramebufferUpdate(rfbArmIntervalUS, 0, 0, uint16(fbW), uint16(fbH))); err != nil {
		return RFBScreenshotResult{}, err
	}
	if err := client.sendMessage(rfbBuildFramebufferUpdateRequest(false, 0, 0, uint16(fbW), uint16(fbH))); err != nil {
		return RFBScreenshotResult{}, err
	}

	stream := &rfbEncryptedStreamReader{r: client.conn, decMode: client.decMode}
	var zlibDec rfbPersistentZlib
	defer zlibDec.Close()
	var zrleDec rfbPersistentZlib
	defer zrleDec.Close()
	var layout *rfbDisplayLayout
	fullPaintedAt := time.Time{}
	requestedAfterLayout := false

	for {
		if layout == nil && !fullPaintedAt.IsZero() {
			graceAt := fullPaintedAt.Add(rfbScreenshotLayoutGraceWait)
			if !hasCtxDeadline || graceAt.Before(ctxDeadline) {
				_ = client.conn.SetDeadline(graceAt)
			} else {
				_ = client.conn.SetDeadline(ctxDeadline)
			}
		} else if hasCtxDeadline {
			_ = client.conn.SetDeadline(ctxDeadline)
		} else {
			_ = client.conn.SetDeadline(time.Time{})
		}

		msgType, err := rfbReadByte(stream)
		if err != nil {
			if layout == nil && !fullPaintedAt.IsZero() && ctx.Err() == nil && isNetTimeoutErr(err) {
				cropRect, requiredRects, displayLabel, displayCount, selErr := selectRFBDisplayTarget(fbW, fbH, nil, opts.Display)
				if selErr != nil {
					return RFBScreenshotResult{}, selErr
				}
				if rfbAllRectsPainted(fb, requiredRects) {
					_ = client.DisarmUpdates()
					return rfbEncodeScreenshot(fb, cropRect, displayLabel, displayCount)
				}
			}
			if ctx.Err() != nil {
				return RFBScreenshotResult{}, fmt.Errorf("RFB screenshot timed out waiting for framebuffer: %w", ctx.Err())
			}
			return RFBScreenshotResult{}, fmt.Errorf("read RFB server message: %w", err)
		}
		switch msgType {
		case 0x00:
			if _, err := rfbReadByte(stream); err != nil {
				return RFBScreenshotResult{}, err
			}
			nRects, err := rfbReadU16(stream)
			if err != nil {
				return RFBScreenshotResult{}, err
			}
			resized := false
			gotLayoutNow := false
			for i := 0; i < int(nRects); i++ {
				var hdr [12]byte
				if _, err := io.ReadFull(stream, hdr[:]); err != nil {
					return RFBScreenshotResult{}, err
				}
				rx := int(binary.BigEndian.Uint16(hdr[0:2]))
				ry := int(binary.BigEndian.Uint16(hdr[2:4]))
				rw := int(binary.BigEndian.Uint16(hdr[4:6]))
				rh := int(binary.BigEndian.Uint16(hdr[6:8]))
				enc := binary.BigEndian.Uint32(hdr[8:12])
				switch enc {
				case rfbEncodingLastRect:
					i = int(nRects)
				case rfbEncodingDesktopSize:
					if rw <= 0 || rh <= 0 || rw > rfbMaxFramebufferDim || rh > rfbMaxFramebufferDim {
						return RFBScreenshotResult{}, fmt.Errorf("invalid RFB desktop resize %dx%d", rw, rh)
					}
					if rw != fbW || rh != fbH {
						fbW, fbH = rw, rh
						fb = image.NewRGBA(image.Rect(0, 0, fbW, fbH))
						layout = nil
						fullPaintedAt = time.Time{}
						requestedAfterLayout = false
						resized = true
					}
				case rfbEncodingExtendedDesktopSize:
					var extHdr [4]byte
					if _, err := io.ReadFull(stream, extHdr[:]); err != nil {
						return RFBScreenshotResult{}, err
					}
					numScreens := int(extHdr[0])
					if numScreens > 0 {
						skip := make([]byte, numScreens*16)
						if _, err := io.ReadFull(stream, skip); err != nil {
							return RFBScreenshotResult{}, err
						}
					}
					if rw > 0 && rh > 0 && rw <= rfbMaxFramebufferDim && rh <= rfbMaxFramebufferDim && (rw != fbW || rh != fbH) {
						fbW, fbH = rw, rh
						fb = image.NewRGBA(image.Rect(0, 0, fbW, fbH))
						layout = nil
						fullPaintedAt = time.Time{}
						requestedAfterLayout = false
						resized = true
					}
				case rfbEncodingDisplayInfo:
					dataLen, err := rfbReadU16(stream)
					if err != nil {
						return RFBScreenshotResult{}, err
					}
					payload := make([]byte, dataLen)
					if _, err := io.ReadFull(stream, payload); err != nil {
						return RFBScreenshotResult{}, err
					}
					if parsed, ok := parseRFBDisplayInfoPayload(payload, uint16(fbW), uint16(fbH)); ok {
						copyLayout := parsed
						layout = &copyLayout
						gotLayoutNow = true
						fullPaintedAt = time.Time{}
					}
				case rfbEncodingRaw:
					if err := rfbDecodeRawRect(fb, rx, ry, rw, rh, stream); err != nil {
						return RFBScreenshotResult{}, fmt.Errorf("decode raw RFB rect: %w", err)
					}
				case rfbEncodingCopyRect:
					srcX, err := rfbReadU16(stream)
					if err != nil {
						return RFBScreenshotResult{}, err
					}
					srcY, err := rfbReadU16(stream)
					if err != nil {
						return RFBScreenshotResult{}, err
					}
					rfbDecodeCopyRect(fb, rx, ry, rw, rh, int(srcX), int(srcY))
				case rfbEncodingZlib:
					compLen, err := rfbReadU32(stream)
					if err != nil {
						return RFBScreenshotResult{}, err
					}
					if compLen > rfbMaxCompressedRectBytes {
						return RFBScreenshotResult{}, fmt.Errorf("RFB zlib rect too large: %d bytes", compLen)
					}
					comp := make([]byte, compLen)
					if _, err := io.ReadFull(stream, comp); err != nil {
						return RFBScreenshotResult{}, err
					}
					zr, err := zlibDec.feed(comp)
					if err != nil {
						return RFBScreenshotResult{}, err
					}
					if err := rfbDecodeRawRect(fb, rx, ry, rw, rh, zr); err != nil {
						return RFBScreenshotResult{}, fmt.Errorf("decode zlib RFB rect: %w", err)
					}
				case rfbEncodingZRLE:
					compLen, err := rfbReadU32(stream)
					if err != nil {
						return RFBScreenshotResult{}, err
					}
					if compLen > rfbMaxCompressedRectBytes {
						return RFBScreenshotResult{}, fmt.Errorf("RFB ZRLE rect too large: %d bytes", compLen)
					}
					comp := make([]byte, compLen)
					if _, err := io.ReadFull(stream, comp); err != nil {
						return RFBScreenshotResult{}, err
					}
					zr, err := zrleDec.feed(comp)
					if err != nil {
						return RFBScreenshotResult{}, err
					}
					if err := rfbDecodeZRLERect(fb, rx, ry, rw, rh, zr); err != nil {
						return RFBScreenshotResult{}, fmt.Errorf("decode ZRLE RFB rect: %w", err)
					}
				default:
					return RFBScreenshotResult{}, fmt.Errorf("unsupported RFB rectangle encoding 0x%x", enc)
				}
			}
			if resized {
				if err := client.sendMessage(rfbBuildFramebufferUpdateRequest(false, 0, 0, uint16(fbW), uint16(fbH))); err != nil {
					return RFBScreenshotResult{}, err
				}
				continue
			}
			if layout != nil {
				cropRect, requiredRects, displayLabel, displayCount, err := selectRFBDisplayTarget(fbW, fbH, layout, opts.Display)
				if err != nil {
					return RFBScreenshotResult{}, err
				}
				if rfbAllRectsPainted(fb, requiredRects) {
					_ = client.DisarmUpdates()
					return rfbEncodeScreenshot(fb, cropRect, displayLabel, displayCount)
				}
				if gotLayoutNow && !requestedAfterLayout {
					requestedAfterLayout = true
					for _, r := range requiredRects {
						if !rfbRectFullyPainted(fb, r) {
							if err := client.sendMessage(rfbBuildFramebufferUpdateRequest(false, uint16(r.Min.X), uint16(r.Min.Y), uint16(r.Dx()), uint16(r.Dy()))); err != nil {
								return RFBScreenshotResult{}, err
							}
						}
					}
				}
				continue
			}
			if fullPaintedAt.IsZero() && rfbRectFullyPainted(fb, image.Rect(0, 0, fbW, fbH)) {
				fullPaintedAt = time.Now()
			}
		case 0x01:
			var hdr [5]byte
			if _, err := io.ReadFull(stream, hdr[:]); err != nil {
				return RFBScreenshotResult{}, err
			}
			nColors := int(binary.BigEndian.Uint16(hdr[3:5]))
			if nColors > 0 {
				if _, err := io.CopyN(io.Discard, stream, int64(nColors)*6); err != nil {
					return RFBScreenshotResult{}, err
				}
			}
		case 0x02:
		case 0x03:
			var hdr [7]byte
			if _, err := io.ReadFull(stream, hdr[:]); err != nil {
				return RFBScreenshotResult{}, err
			}
			cutLen := int64(binary.BigEndian.Uint32(hdr[3:7]))
			if cutLen > 0 {
				if _, err := io.CopyN(io.Discard, stream, cutLen); err != nil {
					return RFBScreenshotResult{}, err
				}
			}
		case 0x0c:
			var hdr [7]byte
			if _, err := io.ReadFull(stream, hdr[:]); err != nil {
				return RFBScreenshotResult{}, err
			}
		default:
			return RFBScreenshotResult{}, fmt.Errorf("unexpected RFB server message 0x%02x", msgType)
		}
	}
}
