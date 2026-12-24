package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"testing"
	"time"
)

func wav(samples int) []byte {
	b := append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(36+2*samples))...)
	b = append(b, "WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data"...)
	b = binary.LittleEndian.AppendUint32(b, uint32(2*samples))
	return append(b, make([]byte, 2*samples)...)
}

// mp3 is n silent frames of MPEG 1 layer III, 128 kbit/s, 44,100 Hz: 417 bytes and 1,152 samples each.
func mp3(n int) []byte {
	return bytes.Repeat(append([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 413)...), n)
}

func element(id uint32, content ...byte) []byte {
	return append(open(id, len(content)), content...)
}

// open is an element's header; size -1 leaves it open.
func open(id uint32, size int) []byte {
	b := bytes.TrimLeft(binary.BigEndian.AppendUint32(nil, id), "\x00")
	if size < 0 {
		return append(b, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
	}
	return append(b, 0x10|byte(size>>24), byte(size>>16), byte(size>>8), byte(size))
}

const opus20ms = 0x78 // one frame of 20 ms

func block(at int16, packet ...byte) []byte {
	return element(idSimpleBlock, append([]byte{0x81, byte(uint16(at) >> 8), byte(at), 0x80}, packet...)...)
}

// webm is a file as the browser's recorder writes it: segment and clusters are left open.
func webm(blocks ...[]byte) []byte {
	return webmWith(element(idTrackEntry, bytes.Join([][]byte{
		element(idTrackNumber, 1), element(idTrackType, 2), element(idCodec, []byte("A_OPUS")...), element(0x63A2, 1, 2, 3)}, nil)...), blocks...)
}

func webmWith(track []byte, blocks ...[]byte) []byte {
	return bytes.Join(append([][]byte{
		element(idEBML, element(idDocType, []byte("webm")...)...), open(idSegment, -1),
		element(idInfo, element(idTimeScale, 0x0F, 0x42, 0x40)...), element(idTracks, track...),
		open(idCluster, -1), element(idClusterTime, 0)}, blocks...), nil)
}

func blocks(n int) [][]byte {
	var list [][]byte
	for i := range n {
		list = append(list, block(int16(20*i), opus20ms, 1, 2))
	}
	return list
}

func TestReadAudio(t *testing.T) {
	tagged := append([]byte("ID3\x04\x00\x00\x00\x00\x01\x00"), make([]byte, 128)...)
	tagged = append(tagged, mp3(100)...)
	tagged = append(tagged, append([]byte("TAG"), bytes.Repeat([]byte("n"), 125)...)...)
	second := append(append(webm(blocks(50)...), open(idCluster, -1)...), element(idClusterTime, 0x03, 0xE8)...)
	for name, test := range map[string]struct {
		data []byte
		mime string
		want time.Duration
	}{
		"WAV":                       {wav(16000 * 90), WAV, 90 * time.Second},
		"MP3":                       {mp3(100), MP3, 100 * 1152 * time.Second / 44100},
		"MP3, last frame cut off":   {mp3(100)[:99*417+50], MP3, 100 * 1152 * time.Second / 44100},
		"MP3 with tags":             {tagged, MP3, 100 * 1152 * time.Second / 44100},
		"WebM":                      {webm(blocks(50)...), WebM, time.Second},
		"WebM with two clusters":    {append(second, block(980, opus20ms)...), WebM, 2 * time.Second},
		"WebM with false times":     {webm(block(0, opus20ms), block(0, opus20ms), block(0, opus20ms)), WebM, 60 * time.Millisecond},
		"WebM with a gap":           {webm(block(0, opus20ms), block(5000, opus20ms)), WebM, 5020 * time.Millisecond},
		"WebM, several in a packet": {webm(block(0, opus20ms|3, 6)), WebM, 120 * time.Millisecond},
		"WebM, block group":         {webm(element(idBlockGroup, element(idBlock, 0x81, 0, 0, 0, opus20ms)...)), WebM, 20 * time.Millisecond},
	} {
		got, err := ReadAudio(test.data)
		if err != nil || got.MimeType != test.mime || got.Length != test.want {
			t.Errorf("%s: %s, %v, %v; want %v", name, got.MimeType, got.Length, err, test.want)
		}
	}
	if got, _ := ReadAudio(tagged); !bytes.Equal(got.Data, mp3(100)) {
		t.Error("the tags of an MP3 file are kept")
	}
}

func TestRefusedAudio(t *testing.T) {
	change := func(data []byte, at int, value byte) []byte {
		data = bytes.Clone(data)
		data[at] = value
		return data
	}
	track := func(parts ...[]byte) []byte { return webmWith(element(idTrackEntry, bytes.Join(parts, nil)...), blocks(3)...) }
	good := webm(blocks(3)...)
	for name, data := range map[string][]byte{
		"nothing":               {},
		"text":                  []byte("this is no recording at all"),
		"M4A":                   []byte("\x00\x00\x00\x20ftypM4A \x00\x00\x00\x00"),
		"OGG":                   []byte("OggS\x00\x02\x00\x00\x00\x00"),
		"WAV without sound":     wav(0),
		"WAV, stereo":           change(wav(100), 22, 2),
		"WAV, 8 bit":            change(wav(100), 34, 8),
		"WAV, wrong length":     append(wav(100), 0, 0),
		"WAV, cut off":          wav(100)[:100],
		"MP3, two frames":       mp3(2),
		"MP3, something inside": append(append(mp3(10), "hidden"...), mp3(10)...),
		"MP3, layer II":         change(mp3(10), 1, 0xFD),
		"MP3, free bit rate":    change(mp3(10), 2, 0x00),
		"MP3, another rate":     change(mp3(10), 417*5+2, 0x94),
		"MP3, tag too long":     append([]byte("ID3\x04\x00\x00\x7F\x7F\x7F\x7F"), mp3(10)...),
		"WebM without sound":    webm(),
		"WebM, cut off":         good[:len(good)-1],
		"WebM, video track":     track(element(idTrackNumber, 1), element(idTrackType, 1), element(idCodec, []byte("V_VP8")...)),
		"WebM, video as audio":  track(element(idTrackNumber, 1), element(idTrackType, 1), element(idCodec, []byte("A_OPUS")...)),
		"WebM, Vorbis":          track(element(idTrackNumber, 1), element(idTrackType, 2), element(idCodec, []byte("A_VORBIS")...)),
		"WebM, other track":     webm(element(idSimpleBlock, 0x82, 0, 0, 0x80, opus20ms)),
		"WebM, laced":           webm(element(idSimpleBlock, 0x81, 0, 0, 0x82, opus20ms)),
		"WebM, two tracks":      append(webm(blocks(3)...), element(idTrackEntry)...),
		"WebM, two files":       append(webm(blocks(3)...), good...),
		"WebM, encrypted":       track(element(idTrackNumber, 1), element(idTrackType, 2), element(idCodec, []byte("A_OPUS")...), element(0x6D80, 1)),
		"WebM, empty packet":    webm(block(0)),
		"WebM, packet too long": webm(block(0, opus20ms|3, 63)),
		"WebM, other element":   append(webm(blocks(3)...), element(0xFA, 1)...),
		"Matroska":              bytes.Replace(good, []byte("webm"), []byte("mkvm"), 1),
	} {
		if got, err := ReadAudio(data); !errors.Is(err, ErrUnsupported) || got.Data != nil {
			t.Errorf("%s: %s, %v, %v", name, got.MimeType, got.Length, err)
		}
	}
}

// Whatever arrives, reading it ends without a panic, and a length is never negative or without sound.
func FuzzReadAudio(f *testing.F) {
	for _, seed := range [][]byte{webm(blocks(3)...), mp3(4), wav(10), {0x1A, 0x45, 0xDF, 0xA3}, []byte("ID3")} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := ReadAudio(data)
		if (err == nil) != (r.Length > 0) || len(r.Data) > len(data) {
			t.Errorf("%v, %v, %d of %d bytes", r.Length, err, len(r.Data), len(data))
		}
	})
}

// What the desktop's recorder really makes: the web view's MediaRecorder writes neither sizes nor a length.
// The sound is the browser's test tone, no one's voice.
func TestReadBrowserRecording(t *testing.T) {
	data, err := os.ReadFile("testdata/browser-recording.webm")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadAudio(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.MimeType != "audio/webm" || got.Length < 2*time.Second || got.Length > 3500*time.Millisecond {
		t.Fatalf("got %s of %s, want a recording of about 3 s", got.MimeType, got.Length)
	}
}
