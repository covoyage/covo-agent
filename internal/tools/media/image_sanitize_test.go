package media

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

func makePNGWithTextChunk(t *testing.T, w, h int, secret string) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.NRGBA{R: 255, G: 10, B: 20, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	// Insert a tEXt chunk immediately after IHDR (8-byte sig + 25-byte IHDR = 33).
	payload := append([]byte("Comment\x00"), []byte(secret)...)
	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.BigEndian, uint32(len(payload)))
	chunk.WriteString("tEXt")
	chunk.Write(payload)
	crc := crc32.ChecksumIEEE(append([]byte("tEXt"), payload...))
	_ = binary.Write(&chunk, binary.BigEndian, crc)

	out := make([]byte, 0, len(raw)+chunk.Len())
	out = append(out, raw[:33]...)
	out = append(out, chunk.Bytes()...)
	out = append(out, raw[33:]...)
	return out
}

func makeJPEGWithExifOrientation(t *testing.T, w, h int, orientation uint16) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	// Build minimal APP1 Exif segment with LittleEndian TIFF + 1 IFD entry (Orientation=0x0112).
	var tiff bytes.Buffer
	tiff.WriteString("II")
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x002a))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(8))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(1))      // 1 entry
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x0112)) // Orientation tag
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(3))      // SHORT
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))      // count
	_ = binary.Write(&tiff, binary.LittleEndian, orientation)
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0)) // pad
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0)) // next IFD
	tiff.WriteString("GPS_SECRET_EXIF_MARKER")

	app1Body := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var app1 bytes.Buffer
	app1.Write([]byte{0xff, 0xe1})
	_ = binary.Write(&app1, binary.BigEndian, uint16(len(app1Body)+2))
	app1.Write(app1Body)

	// Insert APP1 right after SOI (0xff, 0xd8).
	out := make([]byte, 0, len(raw)+app1.Len())
	out = append(out, raw[:2]...)
	out = append(out, app1.Bytes()...)
	out = append(out, raw[2:]...)
	return out
}

func TestPrepareImageBytesBlocksPixelBombsWithoutDecodingPixels(t *testing.T) {
	// Forge a tiny 33-byte PNG header claiming 10000x5000 (50M pixels > 40M limit).
	var hdr bytes.Buffer
	hdr.Write([]byte("\x89PNG\r\n\x1a\n"))
	_ = binary.Write(&hdr, binary.BigEndian, uint32(13))
	ihdr := make([]byte, 17)
	copy(ihdr[0:4], "IHDR")
	binary.BigEndian.PutUint32(ihdr[4:8], 10000)
	binary.BigEndian.PutUint32(ihdr[8:12], 5000)
	ihdr[12] = 8 // bit depth
	ihdr[13] = 2 // color type RGB
	hdr.Write(ihdr)
	_ = binary.Write(&hdr, binary.BigEndian, crc32.ChecksumIEEE(ihdr))

	if _, _, err := PrepareImageBytes(hdr.Bytes(), "image/png", false); err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("expected pixel bomb to be rejected even when sanitize=false, got %v", err)
	}

	// Oversized WebP VP8X header (20000x10 exceeds MaxImageDimension=16384).
	webp := make([]byte, 30)
	copy(webp[0:4], "RIFF")
	copy(webp[8:12], "WEBP")
	copy(webp[12:16], "VP8X")
	wMinus1, hMinus1 := 20000-1, 10-1
	webp[24], webp[25], webp[26] = byte(wMinus1), byte(wMinus1>>8), byte(wMinus1>>16)
	webp[27], webp[28], webp[29] = byte(hMinus1), byte(hMinus1>>8), byte(hMinus1>>16)
	if _, _, err := PrepareImageBytes(webp, "image/webp", false); err == nil || !strings.Contains(err.Error(), "exceed limit") {
		t.Fatalf("expected oversized webp to be rejected, got %v", err)
	}
}

func TestPrepareImageBytesSanitizesPNGMetadataAndNormalizesJPEGOrientation(t *testing.T) {
	pngWithSecret := makePNGWithTextChunk(t, 4, 2, "SECRET_PNG_METADATA")
	if !bytes.Contains(pngWithSecret, []byte("SECRET_PNG_METADATA")) {
		t.Fatal("fixture missing metadata")
	}

	// Default (sanitize=false) keeps exact bytes.
	unchanged, mime, err := PrepareImageBytes(pngWithSecret, "image/png", false)
	if err != nil || mime != "image/png" || !bytes.Equal(unchanged, pngWithSecret) {
		t.Fatalf("unsanitized path mutated bytes: mime=%q err=%v", mime, err)
	}

	// Sanitized PNG strips tEXt metadata cleanly.
	cleanPNG, mime, err := PrepareImageBytes(pngWithSecret, "image/png", true)
	if err != nil || mime != "image/png" {
		t.Fatalf("sanitized PNG failed: mime=%q err=%v", mime, err)
	}
	if bytes.Contains(cleanPNG, []byte("SECRET_PNG_METADATA")) {
		t.Fatal("sanitized PNG retained tEXt metadata")
	}

	// Sanitized JPEG strips EXIF and applies Orientation=6 (4x2 -> 2x4).
	jpegOriented := makeJPEGWithExifOrientation(t, 4, 2, 6)
	cleanJPEG, mime, err := PrepareImageBytes(jpegOriented, "image/jpeg", true)
	if err != nil || mime != "image/jpeg" {
		t.Fatalf("sanitized JPEG failed: mime=%q err=%v", mime, err)
	}
	if bytes.Contains(cleanJPEG, []byte("GPS_SECRET_EXIF_MARKER")) {
		t.Fatal("sanitized JPEG retained EXIF metadata")
	}
	w, h, _, err := ValidateImageDimensions(cleanJPEG)
	if err != nil || w != 2 || h != 4 {
		t.Fatalf("expected EXIF orientation 6 to rotate 4x2 -> 2x4, got %dx%d err=%v", w, h, err)
	}
}
