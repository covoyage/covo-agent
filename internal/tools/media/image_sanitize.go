package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	"image/png"
)

const (
	// MaxImageDimension caps width/height independently to prevent oversized
	// raster allocations.
	MaxImageDimension = 16384
	// MaxImagePixels caps total decoded pixel count (width * height) to block
	// PNG/GIF/JPEG decompression bombs before pixel decoding.
	MaxImagePixels int64 = 40_000_000
)

// ValidateImageDimensions checks image header dimensions without decoding full
// pixel data and rejects decompression bombs or malformed headers.
func ValidateImageDimensions(data []byte) (width, height int, format string, err error) {
	if len(data) == 0 {
		return 0, 0, "", fmt.Errorf("image payload is empty")
	}
	if w, h, ok := parseWebPDimensions(data); ok {
		if err := checkImageBounds(w, h); err != nil {
			return 0, 0, "webp", err
		}
		return w, h, "webp", nil
	}
	cfg, fmtName, decErr := image.DecodeConfig(bytes.NewReader(data))
	if decErr != nil {
		return 0, 0, "", fmt.Errorf("invalid image header: %w", decErr)
	}
	if err := checkImageBounds(cfg.Width, cfg.Height); err != nil {
		return 0, 0, fmtName, err
	}
	return cfg.Width, cfg.Height, fmtName, nil
}

func checkImageBounds(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("invalid image dimensions %dx%d", w, h)
	}
	if w > MaxImageDimension || h > MaxImageDimension {
		return fmt.Errorf("image dimensions %dx%d exceed limit %d", w, h, MaxImageDimension)
	}
	if int64(w)*int64(h) > MaxImagePixels {
		return fmt.Errorf("image pixel count %d (%dx%d) exceeds limit %d", int64(w)*int64(h), w, h, MaxImagePixels)
	}
	return nil
}

// PrepareImageBytes enforces decoded-pixel bounds whenever image dimensions
// can be parsed (blocking PNG/JPEG/GIF/WebP decompression bombs even in
// default mode). When sanitize is true (safe-image-decoder), headers and
// pixels must decode cleanly, EXIF/text metadata is stripped, and JPEG
// orientation is normalized before re-encoding.
func PrepareImageBytes(data []byte, mediaType string, sanitize bool) ([]byte, string, error) {
	w, h, format, err := parseImageDimensions(data)
	if err == nil {
		if bErr := checkImageBounds(w, h); bErr != nil {
			return nil, "", bErr
		}
	} else if sanitize {
		return nil, "", err
	}
	if !sanitize || format == "webp" {
		return data, mediaType, nil
	}

	orientation := 1
	if format == "jpeg" {
		orientation = parseJPEGExifOrientation(data)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("decode image for sanitization: %w", err)
	}
	if orientation >= 2 && orientation <= 8 {
		img = applyExifOrientation(img, orientation)
	}

	var out bytes.Buffer
	switch format {
	case "jpeg":
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 90}); err != nil {
			return nil, "", fmt.Errorf("re-encode sanitized jpeg: %w", err)
		}
		return out.Bytes(), "image/jpeg", nil
	default:
		// PNG and GIF re-encode cleanly to metadata-free PNG.
		if err := png.Encode(&out, img); err != nil {
			return nil, "", fmt.Errorf("re-encode sanitized png: %w", err)
		}
		return out.Bytes(), "image/png", nil
	}
}

func parseImageDimensions(data []byte) (width, height int, format string, err error) {
	if len(data) == 0 {
		return 0, 0, "", fmt.Errorf("image payload is empty")
	}
	if w, h, ok := parseWebPDimensions(data); ok {
		return w, h, "webp", nil
	}
	cfg, fmtName, decErr := image.DecodeConfig(bytes.NewReader(data))
	if decErr != nil {
		return 0, 0, "", fmt.Errorf("invalid image header: %w", decErr)
	}
	return cfg.Width, cfg.Height, fmtName, nil
}

func parseWebPDimensions(hdr []byte) (width, height int, ok bool) {
	if len(hdr) < 30 || string(hdr[0:4]) != "RIFF" || string(hdr[8:12]) != "WEBP" {
		return 0, 0, false
	}
	switch string(hdr[12:16]) {
	case "VP8 ":
		if hdr[23] != 0x9d || hdr[24] != 0x01 || hdr[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(hdr[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(hdr[28:30]) & 0x3fff)
		return w, h, w > 0 && h > 0
	case "VP8L":
		if hdr[20] != 0x2f {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(hdr[21:25])
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return w, h, w > 0 && h > 0
	case "VP8X":
		w := (int(hdr[24]) | int(hdr[25])<<8 | int(hdr[26])<<16) + 1
		h := (int(hdr[27]) | int(hdr[28])<<8 | int(hdr[29])<<16) + 1
		return w, h, w > 0 && h > 0
	default:
		return 0, 0, false
	}
}

// parseJPEGExifOrientation scans APP1 Exif markers for TIFF orientation tag 0x0112.
func parseJPEGExifOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return 1
	}
	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xff {
			return 1
		}
		for pos < len(data) && data[pos] == 0xff {
			pos++
		}
		if pos >= len(data) {
			return 1
		}
		marker := data[pos]
		pos++
		if marker == 0xd9 || marker == 0xda { // EOI / SOS
			return 1
		}
		if pos+2 > len(data) {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			return 1
		}
		seg := data[pos+2 : pos+segLen]
		if marker == 0xe1 && len(seg) >= 14 && string(seg[:6]) == "Exif\x00\x00" {
			return parseTIFFOrientation(seg[6:])
		}
		pos += segLen
	}
	return 1
}

func parseTIFFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	if order.Uint16(tiff[2:4]) != 0x002a {
		return 1
	}
	ifdOffset := int(order.Uint32(tiff[4:8]))
	if ifdOffset < 8 || ifdOffset+2 > len(tiff) {
		return 1
	}
	count := int(order.Uint16(tiff[ifdOffset : ifdOffset+2]))
	for i := 0; i < count; i++ {
		entry := ifdOffset + 2 + i*12
		if entry+12 > len(tiff) {
			return 1
		}
		tag := order.Uint16(tiff[entry : entry+2])
		if tag == 0x0112 {
			val := int(order.Uint16(tiff[entry+8 : entry+10]))
			if val >= 1 && val <= 8 {
				return val
			}
			return 1
		}
	}
	return 1
}

func applyExifOrientation(src image.Image, orientation int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	nrgba := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(nrgba, nrgba.Bounds(), src, b.Min, draw.Src)

	dstW, dstH := w, h
	if orientation >= 5 && orientation <= 8 {
		dstW, dstH = h, w
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch orientation {
			case 2: // flip horizontal
				dx, dy = w-1-x, y
			case 3: // rotate 180
				dx, dy = w-1-x, h-1-y
			case 4: // flip vertical
				dx, dy = x, h-1-y
			case 5: // transpose
				dx, dy = y, x
			case 6: // rotate 90 CW
				dx, dy = h-1-y, x
			case 7: // transverse
				dx, dy = h-1-y, w-1-x
			case 8: // rotate 270 CW
				dx, dy = y, w-1-x
			default:
				dx, dy = x, y
			}
			sOff := nrgba.PixOffset(x, y)
			dOff := dst.PixOffset(dx, dy)
			copy(dst.Pix[dOff:dOff+4], nrgba.Pix[sOff:sOff+4])
		}
	}
	return dst
}
