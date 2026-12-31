package aquarun

import (
	"crypto/cipher"
	"encoding/binary"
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

func parseRFBDisplayInfoClickPoint(fbu []byte, serverWidth, serverHeight uint16) (rfbDisplayPoint, bool) {
	if len(fbu) < 18 || fbu[0] != 0x00 {
		return rfbDisplayPoint{}, false
	}
	if binary.BigEndian.Uint16(fbu[2:4]) == 0 {
		return rfbDisplayPoint{}, false
	}
	if binary.BigEndian.Uint32(fbu[12:16]) != rfbEncodingDisplayInfo {
		return rfbDisplayPoint{}, false
	}
	dataLen := int(binary.BigEndian.Uint16(fbu[16:18]))
	if dataLen < rfbDisplayInfoHeaderLen || 18+dataLen > len(fbu) {
		return rfbDisplayPoint{}, false
	}
	payload := fbu[18 : 18+dataLen]
	logicalW := binary.BigEndian.Uint16(payload[2:4])
	logicalH := binary.BigEndian.Uint16(payload[4:6])
	pixelW := binary.BigEndian.Uint16(payload[6:8])
	pixelH := binary.BigEndian.Uint16(payload[8:10])
	activeID := binary.BigEndian.Uint32(payload[10:14])
	count := int(binary.BigEndian.Uint16(payload[18:20]))
	if count <= 0 || dataLen != rfbDisplayInfoHeaderLen+count*rfbDisplayInfoEntryLen {
		return rfbDisplayPoint{}, false
	}

	chosen := 0
	foundMain := false
	for i := 0; i < count; i++ {
		off := rfbDisplayInfoHeaderLen + i*rfbDisplayInfoEntryLen
		if binary.BigEndian.Uint32(payload[off+36:off+40])&rfbDisplayFlagMain != 0 {
			chosen = i
			foundMain = true
			break
		}
	}
	if !foundMain && activeID != 0xffffffff {
		for i := 0; i < count; i++ {
			off := rfbDisplayInfoHeaderLen + i*rfbDisplayInfoEntryLen
			if binary.BigEndian.Uint32(payload[off+16:off+20]) == activeID {
				chosen = i
				break
			}
		}
	}

	off := rfbDisplayInfoHeaderLen + chosen*rfbDisplayInfoEntryLen
	lTop := binary.BigEndian.Uint16(payload[off+20 : off+22])
	lLeft := binary.BigEndian.Uint16(payload[off+22 : off+24])
	lBottom := binary.BigEndian.Uint16(payload[off+24 : off+26])
	lRight := binary.BigEndian.Uint16(payload[off+26 : off+28])
	pTop := binary.BigEndian.Uint16(payload[off+28 : off+30])
	pLeft := binary.BigEndian.Uint16(payload[off+30 : off+32])
	pBottom := binary.BigEndian.Uint16(payload[off+32 : off+34])
	pRight := binary.BigEndian.Uint16(payload[off+34 : off+36])

	var boundW, boundH uint16
	var top, left, bottom, right uint16
	switch {
	case serverWidth == pixelW && serverHeight == pixelH && pixelW > 0 && pixelH > 0:
		boundW, boundH = pixelW, pixelH
		top, left, bottom, right = pTop, pLeft, pBottom, pRight
		if (right <= left || bottom <= top) && logicalW == pixelW && logicalH == pixelH {
			top, left, bottom, right = lTop, lLeft, lBottom, lRight
		}
	case serverWidth == logicalW && serverHeight == logicalH && logicalW > 0 && logicalH > 0:
		boundW, boundH = logicalW, logicalH
		top, left, bottom, right = lTop, lLeft, lBottom, lRight
	default:
		return rfbDisplayPoint{}, false
	}
	if right <= left || bottom <= top || right > boundW || bottom > boundH {
		return rfbDisplayPoint{}, false
	}
	return rfbDisplayPoint{
		X: left + (right-left)/2,
		Y: top + (bottom-top)/2,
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
