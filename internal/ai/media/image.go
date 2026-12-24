package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
)

const (
	JPEG = "image/jpeg"
	PNG  = "image/png"
	WebP = "image/webp"
)

const (
	maxSide   = 4096
	maxPixels = 16_000_000
)

// ErrTooLarge is the error for a photo with too many pixels.
var ErrTooLarge = errors.New("photo with too many pixels")

// ReadImage recognises a photo by its content alone and returns its MIME type. Only the header
// is read: to decode a photo would let a small file fill the server's memory.
func ReadImage(data []byte) (mimeType string, err error) {
	var size image.Config
	switch {
	case bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}):
		mimeType = JPEG
		size, err = jpeg.DecodeConfig(bytes.NewReader(data))
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		mimeType = PNG
		size, err = png.DecodeConfig(bytes.NewReader(data))
	default:
		mimeType = WebP
		size.Width, size.Height = webpSize(data)
	}
	if err != nil || size.Width <= 0 || size.Height <= 0 {
		return "", ErrUnsupported
	}
	if size.Width > maxSide || size.Height > maxSide || size.Width*size.Height > maxPixels {
		return "", ErrTooLarge
	}
	return mimeType, nil
}

// webpSize reads the size of a WebP photo from its first chunk, 0 for anything else, animations included.
func webpSize(data []byte) (width, height int) {
	const start = 20 // of the first chunk's content, after two headers
	if len(data) < start+10 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" ||
		uint64(binary.LittleEndian.Uint32(data[4:]))+8 != uint64(len(data)) {
		return 0, 0
	}
	content := data[start:]
	switch string(data[12:16]) {
	case "VP8 ": // a key frame: 3 bytes of tag, a start code, then two times 14 bits
		if content[0]&1 != 0 || !bytes.Equal(content[3:6], []byte{0x9D, 0x01, 0x2A}) {
			return 0, 0
		}
		return int(binary.LittleEndian.Uint16(content[6:]) & 0x3FFF), int(binary.LittleEndian.Uint16(content[8:]) & 0x3FFF)
	case "VP8L": // a signature, then two times 14 bits, each less one
		if content[0] != 0x2F {
			return 0, 0
		}
		bits := binary.LittleEndian.Uint32(content[1:])
		return int(bits&0x3FFF) + 1, int(bits>>14&0x3FFF) + 1
	case "VP8X": // flags, 3 bytes unused, then two times 24 bits, each less one
		const animated = 0x02
		if content[0]&animated != 0 {
			return 0, 0
		}
		size := func(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }
		return size(content[4:]) + 1, size(content[7:]) + 1
	}
	return 0, 0
}
