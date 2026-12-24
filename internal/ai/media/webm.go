package media

import "time"

// Elements of a WebM file, by their id.
const (
	idEBML        = 0x1A45DFA3
	idDocType     = 0x4282
	idSegment     = 0x18538067
	idInfo        = 0x1549A966
	idTimeScale   = 0x2AD7B1
	idTracks      = 0x1654AE6B
	idTrackEntry  = 0xAE
	idTrackNumber = 0xD7
	idTrackType   = 0x83
	idCodec       = 0x86
	idCluster     = 0x1F43B675
	idClusterTime = 0xE7
	idSimpleBlock = 0xA3
	idBlockGroup  = 0xA0
	idBlock       = 0xA1
)

// webmSkipped are the elements that say nothing about the length and hold no sound. An element
// that is in neither list is refused: a decoder could find sound in it that was not counted.
var webmSkipped = map[uint32]bool{
	0x4286: true, 0x42F7: true, 0x42F2: true, 0x42F3: true, 0x4287: true, 0x4285: true, // EBML header
	0xEC: true, 0xBF: true, // Void, CRC-32
	0x114D9B74: true, 0x1C53BB6B: true, 0x1254C367: true, // SeekHead, Cues, Tags
	0x4489: true, 0x4D80: true, 0x5741: true, 0x4461: true, 0x73A4: true, 0x7BA9: true, // Info
	0x73C5: true, 0x9C: true, 0x22B59C: true, 0x22B59D: true, 0x63A2: true, 0x56AA: true, 0x56BB: true, 0xE1: true, // TrackEntry
	0x23E383: true, 0x536E: true, 0x258688: true, 0x88: true, 0x55AA: true, 0xB9: true, 0x6DE7: true, 0x55EE: true, 0xAA: true, 0x23314F: true,
	0xAB: true, 0xA7: true, 0x9B: true, 0xFB: true, 0x75A2: true, // Cluster and BlockGroup
}

// 3 minutes of the shortest packets are 72,000 blocks.
const maxElements = 200_000

// webmLength is the larger of two lengths: the end of the last block, and the sound in the
// Opus packets. Whoever made the file can write false times, but not packets that play
// without being counted.
//
// The elements are read one after the other: a container is entered by reading on after its
// header, so its own size, which a recorder may leave open, does not matter.
func webmLength(data []byte) (time.Duration, bool) {
	var headers, segments, tracks int
	var track, clusterTime uint64
	var isWebM, isAudio, isOpus, inCluster bool
	var packets, end time.Duration
	for elements := 0; len(data) > 0; elements++ {
		id, idSize := webmNumber(data, 4, false)
		size, sizeSize := webmNumber(data[idSize:], 8, true)
		if idSize == 0 || sizeSize == 0 || elements > maxElements {
			return 0, false
		}
		data = data[idSize+sizeSize:]
		switch id {
		case idEBML:
			headers++
			continue
		case idSegment:
			segments++
			continue
		case idTrackEntry:
			tracks++
			continue
		case idCluster:
			clusterTime, inCluster = 0, true
			continue
		case idInfo, idTracks, idBlockGroup:
			continue
		}
		if size > uint64(len(data)) { // also a size that was left open
			return 0, false
		}
		content := data[:size]
		data = data[size:]
		switch id {
		case idDocType:
			isWebM = string(content) == "webm"
		case idTimeScale:
			// Milliseconds, as every recorder writes them.
			if scale, ok := webmUint(content); !ok || scale != 1_000_000 {
				return 0, false
			}
		case idTrackNumber:
			track, _ = webmUint(content)
		case idTrackType:
			kind, _ := webmUint(content)
			isAudio = kind == 2
		case idCodec:
			isOpus = string(content) == "A_OPUS"
		case idClusterTime:
			var ok bool
			// No later than a day, so that nothing overflows.
			if clusterTime, ok = webmUint(content); !ok || clusterTime > 86_400_000 {
				return 0, false
			}
		case idSimpleBlock, idBlock:
			number, n := webmNumber(content, 8, true)
			if n == 0 || number != track || !inCluster || len(content) < n+4 || content[n+2]&0x06 != 0 { // no lacing
				return 0, false
			}
			length, ok := opusLength(content[n+3:])
			if !ok {
				return 0, false
			}
			start := time.Duration(clusterTime)*time.Millisecond + time.Duration(int16(uint16(content[n])<<8|uint16(content[n+1])))*time.Millisecond
			packets += length
			end = max(end, start+length)
		default:
			if !webmSkipped[uint32(id)] {
				return 0, false
			}
		}
	}
	return max(packets, end), headers == 1 && segments == 1 && tracks == 1 && isWebM && isAudio && isOpus && packets > 0
}

// webmNumber reads a number of variable length: an id with its marker, or a size without it.
// It returns how many bytes it took, 0 if there is none.
func webmNumber(data []byte, limit int, size bool) (value uint64, n int) {
	if len(data) == 0 {
		return 0, 0
	}
	n = 1
	for mask := byte(0x80); n <= limit && data[0]&mask == 0; mask >>= 1 {
		n++
	}
	if n > limit || n > len(data) {
		return 0, 0
	}
	value = uint64(data[0])
	if size {
		value &= 1<<(8-n) - 1
	}
	for _, b := range data[1:n] {
		value = value<<8 | uint64(b)
	}
	if size && value == 1<<(7*n)-1 { // left open
		value = 1 << 63
	}
	return value, n
}

func webmUint(content []byte) (value uint64, ok bool) {
	for _, b := range content {
		value = value<<8 | uint64(b)
	}
	return value, len(content) > 0 && len(content) <= 8
}

// opusLength is how long an Opus packet plays (RFC 6716, section 3).
func opusLength(packet []byte) (time.Duration, bool) {
	if len(packet) == 0 {
		return 0, false
	}
	config := packet[0] >> 3
	var frame time.Duration
	switch {
	case config < 12:
		frame = [...]time.Duration{10, 20, 40, 60}[config&3] * time.Millisecond
	case config < 16:
		frame = [...]time.Duration{10, 20}[config&1] * time.Millisecond
	default:
		frame = 2500 * time.Microsecond << (config & 3)
	}
	frames := time.Duration(1)
	switch packet[0] & 3 {
	case 1, 2:
		frames = 2
	case 3:
		if len(packet) < 2 {
			return 0, false
		}
		frames = time.Duration(packet[1] & 0x3F)
	}
	length := frames * frame
	return length, length > 0 && length <= 120*time.Millisecond
}
