package aquarun

import (
	"crypto/cipher"
	"encoding/binary"
	"image"
	"io"
)

const (
	rfbEncodingDisplayInfo  = uint32(0x451)
	rfbDisplayInfoHeaderLen = 20
	rfbDisplayInfoEntryLen  = 56
	rfbDisplayFlagMain      = uint32(0x1)
	rfbEncryptedFrameMinLen = 32
)

type rfbDisplayPoint struct {
	X uint16
	Y uint16
}

type rfbDisplayRect struct {
	ID     uint32
	Main   bool
	Bounds image.Rectangle
}

type rfbDisplayLayout struct {
	Displays  []rfbDisplayRect
	MainIndex int
}

func parseRFBDisplayInfoPayload(payload []byte, serverWidth, serverHeight uint16) (rfbDisplayLayout, bool) {
	if len(payload) < rfbDisplayInfoHeaderLen {
		return rfbDisplayLayout{}, false
	}
	logicalW := binary.BigEndian.Uint16(payload[2:4])
	logicalH := binary.BigEndian.Uint16(payload[4:6])
	pixelW := binary.BigEndian.Uint16(payload[6:8])
	pixelH := binary.BigEndian.Uint16(payload[8:10])
	activeID := binary.BigEndian.Uint32(payload[10:14])
	count := int(binary.BigEndian.Uint16(payload[18:20]))
	if count <= 0 || len(payload) != rfbDisplayInfoHeaderLen+count*rfbDisplayInfoEntryLen {
		return rfbDisplayLayout{}, false
	}

	usePixel := false
	var boundW, boundH uint16
	switch {
	case serverWidth == pixelW && serverHeight == pixelH && pixelW > 0 && pixelH > 0:
		usePixel = true
		boundW, boundH = pixelW, pixelH
	case serverWidth == logicalW && serverHeight == logicalH && logicalW > 0 && logicalH > 0:
		usePixel = false
		boundW, boundH = logicalW, logicalH
	default:
		return rfbDisplayLayout{}, false
	}

	displays := make([]rfbDisplayRect, 0, count)
	mainIdx := 0
	foundMain := false
	for i := 0; i < count; i++ {
		off := rfbDisplayInfoHeaderLen + i*rfbDisplayInfoEntryLen
		id := binary.BigEndian.Uint32(payload[off+16 : off+20])
		lTop := binary.BigEndian.Uint16(payload[off+20 : off+22])
		lLeft := binary.BigEndian.Uint16(payload[off+22 : off+24])
		lBottom := binary.BigEndian.Uint16(payload[off+24 : off+26])
		lRight := binary.BigEndian.Uint16(payload[off+26 : off+28])
		pTop := binary.BigEndian.Uint16(payload[off+28 : off+30])
		pLeft := binary.BigEndian.Uint16(payload[off+30 : off+32])
		pBottom := binary.BigEndian.Uint16(payload[off+32 : off+34])
		pRight := binary.BigEndian.Uint16(payload[off+34 : off+36])
		flags := binary.BigEndian.Uint32(payload[off+36 : off+40])

		var top, left, bottom, right uint16
		if usePixel {
			top, left, bottom, right = pTop, pLeft, pBottom, pRight
			if (right <= left || bottom <= top) && logicalW == pixelW && logicalH == pixelH {
				top, left, bottom, right = lTop, lLeft, lBottom, lRight
			}
		} else {
			top, left, bottom, right = lTop, lLeft, lBottom, lRight
		}
		if right <= left || bottom <= top || right > boundW || bottom > boundH {
			return rfbDisplayLayout{}, false
		}
		isMain := flags&rfbDisplayFlagMain != 0
		if isMain && !foundMain {
			mainIdx = i
			foundMain = true
		}
		displays = append(displays, rfbDisplayRect{
			ID:     id,
			Main:   isMain,
			Bounds: image.Rect(int(left), int(top), int(right), int(bottom)),
		})
	}
	if !foundMain && activeID != 0xffffffff {
		for i, d := range displays {
			if d.ID == activeID {
				mainIdx = i
				break
			}
		}
	}
	return rfbDisplayLayout{
		Displays:  displays,
		MainIndex: mainIdx,
	}, true
}

func parseRFBDisplayInfoLayout(fbu []byte, serverWidth, serverHeight uint16) (rfbDisplayLayout, bool) {
	if len(fbu) < 18 || fbu[0] != 0x00 {
		return rfbDisplayLayout{}, false
	}
	if binary.BigEndian.Uint16(fbu[2:4]) == 0 {
		return rfbDisplayLayout{}, false
	}
	if binary.BigEndian.Uint32(fbu[12:16]) != rfbEncodingDisplayInfo {
		return rfbDisplayLayout{}, false
	}
	dataLen := int(binary.BigEndian.Uint16(fbu[16:18]))
	if dataLen < rfbDisplayInfoHeaderLen || 18+dataLen > len(fbu) {
		return rfbDisplayLayout{}, false
	}
	return parseRFBDisplayInfoPayload(fbu[18:18+dataLen], serverWidth, serverHeight)
}

func parseRFBDisplayInfoClickPoint(fbu []byte, serverWidth, serverHeight uint16) (rfbDisplayPoint, bool) {
	layout, ok := parseRFBDisplayInfoLayout(fbu, serverWidth, serverHeight)
	if !ok || len(layout.Displays) == 0 {
		return rfbDisplayPoint{}, false
	}
	b := layout.Displays[layout.MainIndex].Bounds
	return rfbDisplayPoint{
		X: uint16(b.Min.X + b.Dx()/2),
		Y: uint16(b.Min.Y + b.Dy()/2),
	}, true
}

func consumeEncryptedRFBServerFrames(r io.Reader, decMode cipher.BlockMode, onBody func([]byte)) {
	if decMode == nil {
		_, _ = io.Copy(io.Discard, r)
		return
	}
	for {
		ctLen, err := rfbReadU16(r)
		if err != nil {
			return
		}
		if ctLen < rfbEncryptedFrameMinLen || ctLen%16 != 0 {
			_, _ = io.Copy(io.Discard, r)
			return
		}
		ct := make([]byte, ctLen)
		if _, err := io.ReadFull(r, ct); err != nil {
			return
		}
		plain := make([]byte, ctLen)
		decMode.CryptBlocks(plain, ct)
		bodyLen := int(binary.BigEndian.Uint16(plain[0:2]))
		if bodyLen == 0 || 2+bodyLen+20 > len(plain) {
			_, _ = io.Copy(io.Discard, r)
			return
		}
		if onBody != nil {
			onBody(plain[2 : 2+bodyLen])
		}
	}
}
