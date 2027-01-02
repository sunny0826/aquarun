package aquarun

import (
	"bytes"
	"compress/zlib"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
)

var errInvalidEncryptedRFBFrame = errors.New("invalid encrypted RFB frame")

func readEncryptedRFBRecord(r io.Reader, decMode cipher.BlockMode) ([]byte, error) {
	ctLen, err := rfbReadU16(r)
	if err != nil {
		return nil, err
	}
	if ctLen < rfbEncryptedFrameMinLen || ctLen%16 != 0 {
		return nil, fmt.Errorf("%w: length %d", errInvalidEncryptedRFBFrame, ctLen)
	}
	ct := make([]byte, ctLen)
	if _, err := io.ReadFull(r, ct); err != nil {
		return nil, err
	}
	plain := make([]byte, ctLen)
	decMode.CryptBlocks(plain, ct)
	bodyLen := int(binary.BigEndian.Uint16(plain[0:2]))
	if bodyLen == 0 || 2+bodyLen+20 > len(plain) {
		return nil, fmt.Errorf("%w: body length %d in %d-byte record", errInvalidEncryptedRFBFrame, bodyLen, ctLen)
	}
	return plain[2 : 2+bodyLen], nil
}

type rfbEncryptedStreamReader struct {
	r       io.Reader
	decMode cipher.BlockMode
	pending []byte
}

func (s *rfbEncryptedStreamReader) Read(p []byte) (int, error) {
	for len(s.pending) == 0 {
		body, err := readEncryptedRFBRecord(s.r, s.decMode)
		if err != nil {
			return 0, err
		}
		s.pending = body
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

type rfbZlibBufferSource struct {
	buf bytes.Buffer
}

func (s *rfbZlibBufferSource) Read(p []byte) (int, error) {
	if s.buf.Len() == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	return s.buf.Read(p)
}

type rfbPersistentZlib struct {
	src rfbZlibBufferSource
	zr  io.ReadCloser
}

func (z *rfbPersistentZlib) feed(data []byte) (io.Reader, error) {
	z.src.buf.Write(data)
	if z.zr == nil {
		r, err := zlib.NewReader(&z.src)
		if err != nil {
			return nil, fmt.Errorf("init RFB zlib stream: %w", err)
		}
		z.zr = r
	}
	return z.zr, nil
}

func (z *rfbPersistentZlib) Close() {
	if z.zr != nil {
		_ = z.zr.Close()
		z.zr = nil
	}
}

func rfbSetPixelBGR(fb *image.RGBA, x, y int, b, g, r byte) {
	if x < 0 || y < 0 || x >= fb.Bounds().Dx() || y >= fb.Bounds().Dy() {
		return
	}
	off := fb.PixOffset(x, y)
	fb.Pix[off] = r
	fb.Pix[off+1] = g
	fb.Pix[off+2] = b
	fb.Pix[off+3] = 255
}

func rfbDecodeRawRect(fb *image.RGBA, rx, ry, rw, rh int, r io.Reader) error {
	row := make([]byte, rw*4)
	for y := 0; y < rh; y++ {
		if _, err := io.ReadFull(r, row); err != nil {
			return err
		}
		for x := 0; x < rw; x++ {
			off := x * 4
			rfbSetPixelBGR(fb, rx+x, ry+y, row[off], row[off+1], row[off+2])
		}
	}
	return nil
}

func rfbDecodeCopyRect(fb *image.RGBA, rx, ry, rw, rh, srcX, srcY int) error {
	if rw == 0 || rh == 0 {
		return nil
	}
	if rw < 0 || rh < 0 || rw > fb.Bounds().Dx() || rh > fb.Bounds().Dy() {
		return fmt.Errorf("RFB CopyRect dimensions %dx%d exceed framebuffer %dx%d", rw, rh, fb.Bounds().Dx(), fb.Bounds().Dy())
	}
	tmp := make([]byte, rw*rh*4)
	for y := 0; y < rh; y++ {
		for x := 0; x < rw; x++ {
			sx, sy := srcX+x, srcY+y
			dstOff := (y*rw + x) * 4
			if sx >= 0 && sy >= 0 && sx < fb.Bounds().Dx() && sy < fb.Bounds().Dy() {
				srcOff := fb.PixOffset(sx, sy)
				copy(tmp[dstOff:dstOff+4], fb.Pix[srcOff:srcOff+4])
			}
		}
	}
	for y := 0; y < rh; y++ {
		for x := 0; x < rw; x++ {
			dx, dy := rx+x, ry+y
			if dx >= 0 && dy >= 0 && dx < fb.Bounds().Dx() && dy < fb.Bounds().Dy() {
				srcOff := (y*rw + x) * 4
				dstOff := fb.PixOffset(dx, dy)
				copy(fb.Pix[dstOff:dstOff+4], tmp[srcOff:srcOff+4])
			}
		}
	}
	return nil
}

func rfbReadByte(r io.Reader) (byte, error) {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

func rfbReadRunLength(r io.Reader) (int, error) {
	total := 1
	for {
		b, err := rfbReadByte(r)
		if err != nil {
			return 0, err
		}
		total += int(b)
		if b != 255 {
			return total, nil
		}
	}
}

func rfbDecodeZRLERect(fb *image.RGBA, rx, ry, rw, rh int, r io.Reader) error {
	var px [3]byte
	for ty := 0; ty < rh; ty += 64 {
		th := 64
		if ty+th > rh {
			th = rh - ty
		}
		for tx := 0; tx < rw; tx += 64 {
			tw := 64
			if tx+tw > rw {
				tw = rw - tx
			}
			sub, err := rfbReadByte(r)
			if err != nil {
				return err
			}
			switch {
			case sub == 0:
				row := make([]byte, tw*3)
				for y := 0; y < th; y++ {
					if _, err := io.ReadFull(r, row); err != nil {
						return err
					}
					for x := 0; x < tw; x++ {
						off := x * 3
						rfbSetPixelBGR(fb, rx+tx+x, ry+ty+y, row[off], row[off+1], row[off+2])
					}
				}
			case sub == 1:
				if _, err := io.ReadFull(r, px[:]); err != nil {
					return err
				}
				for y := 0; y < th; y++ {
					for x := 0; x < tw; x++ {
						rfbSetPixelBGR(fb, rx+tx+x, ry+ty+y, px[0], px[1], px[2])
					}
				}
			case sub >= 2 && sub <= 16:
				pal := make([][3]byte, sub)
				for i := range pal {
					if _, err := io.ReadFull(r, pal[i][:]); err != nil {
						return err
					}
				}
				bitsPerIdx := 4
				mask := byte(0x0f)
				if sub == 2 {
					bitsPerIdx = 1
					mask = 0x01
				} else if sub <= 4 {
					bitsPerIdx = 2
					mask = 0x03
				}
				pixelsPerByte := 8 / bitsPerIdx
				rowBytes := (tw + pixelsPerByte - 1) / pixelsPerByte
				row := make([]byte, rowBytes)
				for y := 0; y < th; y++ {
					if _, err := io.ReadFull(r, row); err != nil {
						return err
					}
					for x := 0; x < tw; x++ {
						bVal := row[x/pixelsPerByte]
						shift := uint(8 - bitsPerIdx*(x%pixelsPerByte+1))
						idx := int((bVal >> shift) & mask)
						if idx >= len(pal) {
							return fmt.Errorf("ZRLE packed palette index %d out of range %d", idx, len(pal))
						}
						c := pal[idx]
						rfbSetPixelBGR(fb, rx+tx+x, ry+ty+y, c[0], c[1], c[2])
					}
				}
			case sub == 128:
				total := tw * th
				pos := 0
				for pos < total {
					if _, err := io.ReadFull(r, px[:]); err != nil {
						return err
					}
					runLen, err := rfbReadRunLength(r)
					if err != nil {
						return err
					}
					for k := 0; k < runLen && pos < total; k++ {
						rfbSetPixelBGR(fb, rx+tx+pos%tw, ry+ty+pos/tw, px[0], px[1], px[2])
						pos++
					}
				}
			case sub >= 130:
				palSize := int(sub - 128)
				pal := make([][3]byte, palSize)
				for i := range pal {
					if _, err := io.ReadFull(r, pal[i][:]); err != nil {
						return err
					}
				}
				total := tw * th
				pos := 0
				for pos < total {
					idxByte, err := rfbReadByte(r)
					if err != nil {
						return err
					}
					idx := int(idxByte & 0x7f)
					if idx >= palSize {
						return fmt.Errorf("ZRLE RLE palette index %d out of range %d", idx, palSize)
					}
					runLen := 1
					if idxByte&0x80 != 0 {
						runLen, err = rfbReadRunLength(r)
						if err != nil {
							return err
						}
					}
					c := pal[idx]
					for k := 0; k < runLen && pos < total; k++ {
						rfbSetPixelBGR(fb, rx+tx+pos%tw, ry+ty+pos/tw, c[0], c[1], c[2])
						pos++
					}
				}
			default:
				return fmt.Errorf("unsupported ZRLE subencoding %d", sub)
			}
		}
	}
	return nil
}
