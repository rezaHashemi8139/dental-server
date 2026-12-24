package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"testing"
)

func photo(t testing.TB, mimeType string, width, height int) []byte {
	t.Helper()
	var b bytes.Buffer
	picture := image.NewGray(image.Rect(0, 0, width, height))
	var err error
	if mimeType == PNG {
		err = png.Encode(&b, picture)
	} else {
		err = jpeg.Encode(&b, picture, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// webpFile is a file with one chunk.
func webpFile(kind string, content ...byte) []byte {
	b := binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(12+len(content)))
	b = append(append(b, "WEBP"...), kind...)
	return append(binary.LittleEndian.AppendUint32(b, uint32(len(content))), content...)
}

func vp8(width, height uint16) []byte {
	b := binary.LittleEndian.AppendUint16([]byte{0x10, 0, 0, 0x9D, 0x01, 0x2A}, width)
	return webpFile("VP8 ", append(binary.LittleEndian.AppendUint16(b, height), 1, 2)...)
}

func vp8l(width, height uint32) []byte {
	return webpFile("VP8L", append(binary.LittleEndian.AppendUint32([]byte{0x2F}, width-1|(height-1)<<14), 1, 2, 3, 4, 5)...)
}

func vp8x(flags byte, width, height int) []byte {
	w, h := width-1, height-1
	return webpFile("VP8X", flags, 0, 0, 0, byte(w), byte(w>>8), byte(w>>16), byte(h), byte(h>>8), byte(h>>16))
}

func TestReadImage(t *testing.T) {
	for name, test := range map[string]struct {
		data     []byte
		mimeType string
		err      error
	}{
		"JPEG":              {photo(t, JPEG, 1600, 1200), JPEG, nil},
		"PNG":               {photo(t, PNG, 3, 2), PNG, nil},
		"WebP":              {vp8(1600, 1200), WebP, nil},
		"WebP, scaled":      {vp8(0x4000|100, 100), WebP, nil},
		"WebP, lossless":    {vp8l(4096, 100), WebP, nil},
		"WebP, extended":    {vp8x(0x10, 100, 4096), WebP, nil},
		"longest side":      {photo(t, JPEG, 4096, 10), JPEG, nil},
		"JPEG too wide":     {photo(t, JPEG, 4097, 1), "", ErrTooLarge},
		"PNG too high":      {photo(t, PNG, 1, 4097), "", ErrTooLarge},
		"too many pixels":   {photo(t, PNG, 4096, 4000), "", ErrTooLarge},
		"WebP too wide":     {vp8x(0, 1<<24, 1), "", ErrTooLarge},
		"lossless too high": {vp8l(1, 1<<14), "", ErrTooLarge},
		"WebP animation":    {vp8x(0x02, 100, 100), "", ErrUnsupported},
		"WebP without size": {vp8(0, 100), "", ErrUnsupported},
		"WebP, more bytes":  {append(vp8(10, 10), 0), "", ErrUnsupported},
		"WebP, other chunk": {webpFile("EXIF", make([]byte, 20)...), "", ErrUnsupported},
		"JPEG, header only": {[]byte{0xFF, 0xD8, 0xFF}, "", ErrUnsupported},
		"PNG, header only":  {[]byte("\x89PNG\r\n\x1a\n"), "", ErrUnsupported},
		"GIF":               {[]byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;xxxxxxxxxxxxxxxxxxxx"), "", ErrUnsupported},
		"SVG":               {[]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"/>`), "", ErrUnsupported},
		"PDF":               {[]byte("%PDF-1.7 xxxxxxxxxxxxxxxxxxxxxxxxxxxx"), "", ErrUnsupported},
		"a recording":       {wav(100), "", ErrUnsupported},
		"nothing":           {nil, "", ErrUnsupported},
	} {
		if mimeType, err := ReadImage(test.data); mimeType != test.mimeType || !errors.Is(err, test.err) {
			t.Errorf("%s: %q, %v", name, mimeType, err)
		}
	}
}

func FuzzReadImage(f *testing.F) {
	for _, seed := range [][]byte{photo(f, JPEG, 20, 10), photo(f, PNG, 20, 10), vp8(20, 10), vp8l(20, 10), vp8x(0, 20, 10), wav(10)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if mimeType, err := ReadImage(data); (mimeType == "") != (err != nil) {
			t.Errorf("%q, %v", mimeType, err)
		}
	})
}
