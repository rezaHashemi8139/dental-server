// Package media reads just enough of a photo or a recording to know what it is, how large or how long,
// without decoding it. The length decides what a transcription may cost, so whatever cannot
// be measured for certain is refused.
package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"time"
)

// The three formats of the contract (AssistantAttachment).
const (
	WebM = "audio/webm" // one Opus track
	MP3  = "audio/mpeg"
	WAV  = "audio/wav" // PCM, 16 bit, mono, 16,000 Hz, plain header
)

// ErrUnsupported is the error for everything else, damaged files included.
var ErrUnsupported = errors.New("not a recording in one of the three formats")

// Recording is audio whose format and length are known.
type Recording struct {
	MimeType string
	// The recording without the tags of an MP3 file, which can hold names.
	Data   []byte
	Length time.Duration
}

// ReadAudio recognises a recording by its content alone. Data is a part of the input, not a copy.
func ReadAudio(data []byte) (Recording, error) {
	r := Recording{Data: data}
	ok := false
	switch {
	case bytes.HasPrefix(data, []byte("RIFF")):
		r.MimeType = WAV
		r.Length, ok = wavLength(data)
	case bytes.HasPrefix(data, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		r.MimeType = WebM
		r.Length, ok = webmLength(data)
	default:
		r.MimeType, r.Data = MP3, withoutTags(data)
		r.Length, ok = mp3Length(r.Data)
	}
	if !ok || r.Length <= 0 {
		return Recording{}, ErrUnsupported
	}
	return r, nil
}

const (
	wavHeader         = 44
	wavBytesPerSecond = 32000
)

// wavLength accepts the one header that the phone's recorder writes.
func wavLength(data []byte) (time.Duration, bool) {
	if len(data) <= wavHeader || len(data)%2 != 0 {
		return 0, false
	}
	size := len(data) - wavHeader
	want := make([]byte, 0, wavHeader)
	want = append(want, "RIFF"...)
	want = binary.LittleEndian.AppendUint32(want, uint32(len(data)-8))
	want = append(want, "WAVEfmt "...)
	want = binary.LittleEndian.AppendUint32(want, 16)
	want = binary.LittleEndian.AppendUint16(want, 1) // PCM
	want = binary.LittleEndian.AppendUint16(want, 1) // mono
	want = binary.LittleEndian.AppendUint32(want, 16000)
	want = binary.LittleEndian.AppendUint32(want, wavBytesPerSecond)
	want = binary.LittleEndian.AppendUint16(want, 2)
	want = binary.LittleEndian.AppendUint16(want, 16)
	want = append(want, "data"...)
	want = binary.LittleEndian.AppendUint32(want, uint32(size))
	return time.Duration(size) * time.Second / wavBytesPerSecond, bytes.Equal(data[:wavHeader], want)
}

// withoutTags cuts the ID3 tags off both ends of an MP3 file.
func withoutTags(data []byte) []byte {
	for len(data) >= 10 && bytes.HasPrefix(data, []byte("ID3")) {
		size := 10
		for i, b := range data[6:10] {
			if b >= 0x80 {
				return nil
			}
			size += int(b) << (7 * (3 - i))
		}
		if data[5]&0x10 != 0 { // a footer
			size += 10
		}
		if size > len(data) {
			return nil
		}
		data = data[size:]
	}
	if len(data) >= 128 && bytes.HasPrefix(data[len(data)-128:], []byte("TAG")) {
		data = data[:len(data)-128]
	}
	return data
}

// Fewer frames than this could be chance. 3 frames are 0.08 seconds.
const minFrames = 3

var (
	mp3BitRates1 = [...]int{1: 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 15: 0} // MPEG 1, kbit/s
	mp3BitRates2 = [...]int{1: 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 15: 0}     // MPEG 2 and 2.5
	mp3Rates     = [...]int{44100, 48000, 32000, 0}
)

// mp3Length adds up the frames. They must follow each other from the first byte to the last;
// only the last one may be cut off.
func mp3Length(data []byte) (time.Duration, bool) {
	var samples, rate, frames int
	for len(data) > 0 {
		if len(data) < 4 {
			if data[0] != 0xFF {
				return 0, false
			}
			break
		}
		version, layer := data[1]>>3&3, data[1]>>1&3 // 3: MPEG 1, 2: MPEG 2, 0: MPEG 2.5; layer 1: III
		if data[0] != 0xFF || data[1]&0xE0 != 0xE0 || version == 1 || layer != 1 {
			return 0, false
		}
		bitRate, frameRate, perFrame := mp3BitRates1[data[2]>>4], mp3Rates[data[2]>>2&3], 1152
		if version != 3 {
			bitRate, frameRate, perFrame = mp3BitRates2[data[2]>>4], frameRate/2, 576
		}
		if version == 0 {
			frameRate /= 2
		}
		if bitRate == 0 || frameRate == 0 || (rate != 0 && frameRate != rate) {
			return 0, false
		}
		rate = frameRate
		size := perFrame/8*bitRate*1000/frameRate + int(data[2]>>1&1)
		samples += perFrame
		frames++
		data = data[min(size, len(data)):]
	}
	if frames < minFrames {
		return 0, false
	}
	return time.Duration(samples) * time.Second / time.Duration(rate), true
}
