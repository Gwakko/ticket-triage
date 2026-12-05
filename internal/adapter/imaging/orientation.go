package imaging

import (
	"bytes"
	"encoding/binary"
	"image"
)

// tagOrientation is the EXIF Orientation tag (0x0112) in IFD0.
const tagOrientation = 0x0112

// JPEGOrientation reads the EXIF Orientation tag from the APP1 segment of a JPEG file with a
// minimal parser: only IFD0 and only this one tag are looked at. Any parsing problem, a missing
// tag or a value outside 1..8 yields 1 (no transformation); the function never panics and never
// reads outside data.
func JPEGOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xFF {
			return 1
		}
		marker := data[pos+1]
		switch {
		case marker == 0xFF: // fill byte
			pos++
			continue
		case marker == 0x01 || (marker >= 0xD0 && marker <= 0xD8): // standalone markers
			pos += 2
			continue
		case marker == 0xD9 || marker == 0xDA: // EOI or start of scan: no metadata after this
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(data[pos+2:]))
		if segLen < 2 || pos+2+segLen > len(data) {
			return 1
		}
		seg := data[pos+4 : pos+2+segLen]
		if marker == 0xE1 && bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
			return tiffOrientation(seg[6:])
		}
		pos += 2 + segLen
	}
	return 1
}

// tiffOrientation parses the TIFF structure inside the EXIF segment and returns the Orientation
// value, or 1 when it cannot be found or is invalid.
func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(t[0:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	if order.Uint16(t[2:]) != 42 {
		return 1
	}
	ifd := int64(order.Uint32(t[4:]))
	if ifd+2 > int64(len(t)) {
		return 1
	}
	n := int64(order.Uint16(t[ifd:]))
	for i := range n {
		e := ifd + 2 + i*12
		if e+12 > int64(len(t)) {
			return 1
		}
		if order.Uint16(t[e:]) != tagOrientation {
			continue
		}
		typ, count := order.Uint16(t[e+2:]), order.Uint32(t[e+4:])
		if typ != 3 || count != 1 { // SHORT, one value
			return 1
		}
		v := int(order.Uint16(t[e+8:]))
		if v < 1 || v > 8 {
			return 1
		}
		return v
	}
	return 1
}

// ApplyOrientation returns a copy of src transformed so that the pixels are shown upright for the
// given EXIF orientation (1..8): 2 mirror, 3 rotate 180, 4 flip vertical, 5 transpose, 6 rotate
// 90 clockwise, 7 transverse, 8 rotate 270 clockwise. For 1 (and any invalid value) src itself is
// returned. For 5..8 the width and height are swapped.
func ApplyOrientation(src *image.NRGBA, orientation int) *image.NRGBA {
	if orientation < 2 || orientation > 8 {
		return src
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := w, h
	if orientation >= 5 {
		dw, dh = h, w
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for y := range dh {
		for x := range dw {
			var sx, sy int
			switch orientation {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			default: // 8
				sx, sy = w-1-y, x
			}
			si := src.PixOffset(sx, sy)
			di := dst.PixOffset(x, y)
			copy(dst.Pix[di:di+4], src.Pix[si:si+4])
		}
	}
	return dst
}
