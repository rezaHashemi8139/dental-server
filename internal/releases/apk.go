package releases

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf16"
)

const (
	// The phone app downloads no more.
	maxAPK = 64 << 20
	// The phone app's application id. Android updates an app only with one of the same id.
	phoneAppID = "ir.dental.mobile.personal"
)

// signingBlock is in every APK that is signed as Android 8 and later want it.
var signingBlock = []byte("APK Sig Block 42")

// apkInfo is what an APK's manifest says about it.
type apkInfo struct {
	appID       string
	versionName string
	versionCode uint32
}

// checkAPK checks an uploaded Android app against the platform's one on offer (nil: none) and returns its hash. Whose
// key it is signed with is not checked: Android does, and refuses any other than that of the installed app.
func (s *Store) checkAPK(path, key string, version Version, before *Release) (hash string, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Size() > maxAPK {
		return "", fmt.Errorf("%w: larger than %d bytes", ErrAppInvalid, maxAPK)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	app, err := readAPK(data)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrAppInvalid, err)
	}
	// Which app a platform is for is only known of the phone app. The first release of another one decides it.
	appID, versionCode := app.appID, uint32(0)
	if before != nil {
		// One that cannot be read was put there by hand, and there is nothing to compare with.
		if old, err := os.ReadFile(filepath.Join(s.dir, before.Platforms[key].File)); err == nil {
			if on, err := readAPK(old); err == nil {
				appID, versionCode = on.appID, on.versionCode
			}
		}
	}
	if key == AndroidPlatform {
		appID = phoneAppID
	}
	if app.appID != appID {
		return "", fmt.Errorf("%w: application id %q", ErrAppInvalid, app.appID)
	}
	if !bytes.Contains(data, signingBlock) {
		return "", fmt.Errorf("%w: not signed", ErrAppInvalid)
	}
	if app.versionName != version.String() {
		return "", fmt.Errorf("%w: %q", ErrAppOtherVersion, app.versionName)
	}
	if before != nil && app.versionCode <= versionCode {
		return "", fmt.Errorf("%w: versionCode %d after %d", ErrAppNotNewer, app.versionCode, versionCode)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func readAPK(data []byte) (apkInfo, error) {
	files, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return apkInfo{}, err
	}
	f, err := files.Open("AndroidManifest.xml")
	if err != nil {
		return apkInfo{}, err
	}
	defer f.Close()
	manifest, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return apkInfo{}, err
	}
	return readManifest(manifest)
}

// Android's binary XML, as far as the first element needs it (ResourceTypes.h in Android's source).
const (
	xmlStringPool   = 0x0001
	xmlResourceMap  = 0x0180
	xmlStartElement = 0x0102

	poolUTF8 = 1 << 8

	valueString     = 0x03
	attrVersionCode = 0x0101021b
	attrVersionName = 0x0101021c
)

// binaryXML reads little-endian numbers; past the end everything is 0.
type binaryXML []byte

func (x binaryXML) at(offset, size uint64) []byte {
	if offset > uint64(len(x)) || uint64(len(x))-offset < size {
		return make([]byte, size)
	}
	return x[offset : offset+size]
}
func (x binaryXML) u8(offset uint64) uint64 { return uint64(x.at(offset, 1)[0]) }
func (x binaryXML) u16(offset uint64) uint64 {
	return uint64(binary.LittleEndian.Uint16(x.at(offset, 2)))
}
func (x binaryXML) u32(offset uint64) uint64 {
	return uint64(binary.LittleEndian.Uint32(x.at(offset, 4)))
}

// readManifest reads the attributes of the first element, <manifest>.
func readManifest(x binaryXML) (info apkInfo, err error) {
	var pool, resources binaryXML
	for offset := x.u16(2); offset+8 <= uint64(len(x)); {
		size := x.u32(offset + 4)
		if size < 8 || size > uint64(len(x))-offset {
			break
		}
		chunk := x[offset : offset+size]
		switch chunk.u16(0) {
		case xmlStringPool:
			pool = chunk
		case xmlResourceMap:
			resources = chunk[8:]
		case xmlStartElement:
			first, width := 16+chunk.u16(24), chunk.u16(26)
			for i := range chunk.u16(28) {
				attribute := first + i*width
				name, value := chunk.u32(attribute+4), chunk.u32(attribute+16)
				text := ""
				if chunk.u8(attribute+15) == valueString {
					text = pool.text(value)
				}
				switch id := resources.u32(name * 4); {
				case id == attrVersionCode:
					info.versionCode = uint32(value)
				case id == attrVersionName:
					info.versionName = text
				case id == 0 && pool.text(name) == "package":
					info.appID = text
				}
			}
			return info, nil
		}
		offset += size
	}
	return info, errors.New("no manifest")
}

// text is a string of the pool, "" if there is none.
func (x binaryXML) text(index uint64) string {
	if index >= x.u32(8) {
		return ""
	}
	offset := x.u32(20) + x.u32(x.u16(2)+index*4)
	if x.u32(16)&poolUTF8 != 0 {
		// The length in characters, then in bytes; each takes two bytes from 128 on.
		var length uint64
		for range 2 {
			length = x.u8(offset)
			offset++
			if length&0x80 != 0 {
				length = length&0x7f<<8 | x.u8(offset)
				offset++
			}
		}
		return string(x.at(offset, length))
	}
	length := x.u16(offset) // longer ones, from 32768 on, are none of ours
	units := make([]uint16, 0, 64)
	for i := range min(length, 1024) {
		units = append(units, uint16(x.u16(offset+2+i*2)))
	}
	return string(utf16.Decode(units))
}
