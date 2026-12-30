package releases

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"unicode/utf16"

	"golang.org/x/crypto/blake2b"
)

// updaterTestKey is a key pair as Tauri's: the public half in its own format, and what signs.
func updaterTestKey(t *testing.T) (public string, sign func(data []byte, comment string) string) {
	t.Helper()
	key, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.StdEncoding.EncodeToString
	const id = "12345678"
	public = encode([]byte("untrusted comment: key\n" + encode(slices.Concat([]byte("Ed"+id), key)) + "\n"))
	return public, func(data []byte, comment string) string {
		hash := blake2b.Sum512(data)
		own := ed25519.Sign(private, hash[:])
		global := ed25519.Sign(private, slices.Concat(own, []byte(comment)))
		return encode([]byte("untrusted comment: signature\n" + encode(slices.Concat([]byte("ED"+id), own)) + "\n" +
			trustedComment + comment + "\n" + encode(global) + "\n"))
	}
}

// testManifest is a binary AndroidManifest.xml with <manifest package, versionCode, versionName>.
func testManifest(appID, versionName string, versionCode uint32, utf8 bool) []byte {
	le := binary.LittleEndian
	chunk := func(kind, header uint16, body []byte) []byte {
		out := le.AppendUint16(nil, kind)
		out = le.AppendUint16(out, header)
		return append(le.AppendUint32(out, uint32(8+len(body))), body...)
	}
	texts := []string{"versionCode", "versionName", "package", "manifest", appID, versionName}
	var offsets, data []byte
	for _, text := range texts {
		offsets = le.AppendUint32(offsets, uint32(len(data)))
		if utf8 {
			data = append(append(data, byte(len(text)), byte(len(text))), text...)
			data = append(data, 0)
			continue
		}
		data = le.AppendUint16(data, uint16(len(text)))
		for _, unit := range utf16.Encode([]rune(text)) {
			data = le.AppendUint16(data, unit)
		}
		data = le.AppendUint16(data, 0)
	}
	for len(data)%4 != 0 {
		data = append(data, 0)
	}
	flags := uint32(0)
	if utf8 {
		flags = poolUTF8
	}
	var pool []byte
	for _, n := range []uint32{uint32(len(texts)), 0, flags, uint32(28 + len(offsets)), 0} {
		pool = le.AppendUint32(pool, n)
	}
	ids := le.AppendUint32(le.AppendUint32(nil, attrVersionCode), attrVersionName)

	const none = 0xffffffff
	var element []byte
	for _, n := range []uint32{1, none, none, 3} { // line, comment, namespace, name
		element = le.AppendUint32(element, n)
	}
	for _, n := range []uint16{20, 20, 3, 0, 0, 0} { // first attribute, its size, their number
		element = le.AppendUint16(element, n)
	}
	attribute := func(name uint32, kind byte, value uint32) {
		for _, n := range []uint32{none, name, none, uint32(kind)<<24 | 8, value} {
			element = le.AppendUint32(element, n)
		}
	}
	attribute(0, 0x10, versionCode)
	attribute(1, valueString, 5)
	attribute(2, valueString, 4)
	return chunk(3, 8, slices.Concat(chunk(xmlStringPool, 28, slices.Concat(pool, offsets, data)), chunk(xmlResourceMap, 8, ids),
		chunk(xmlStartElement, 16, element)))
}

func testAPK(t *testing.T, manifest []byte, extra string) []byte {
	t.Helper()
	var out bytes.Buffer
	files := zip.NewWriter(&out)
	f, err := files.Create("AndroidManifest.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(manifest); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(files.SetComment(extra), files.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func uploadStore(t *testing.T) (*Store, func(data []byte, app App) error) {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "updates"))
	if err != nil {
		t.Fatal(err)
	}
	return store, func(data []byte, app App) error {
		t.Helper()
		half := len(data) / 2
		if err := errors.Join(store.AddAppPart(0, data[:half]), store.AddAppPart(int64(half), data[half:])); err != nil {
			t.Fatal(err)
		}
		return store.PublishApp(app)
	}
}

// wantFiles checks that nothing is left over in the folder.
func wantFiles(t *testing.T, store *Store, want ...string) {
	t.Helper()
	entries, _ := os.ReadDir(store.Dir())
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if !slices.Equal(got, want) {
		t.Errorf("files: %v, want %v", got, want)
	}
}

func TestPublishDesktopApp(t *testing.T) {
	store, publish := uploadStore(t)
	public, sign := updaterTestKey(t)
	store.updaterKey = public
	installer := []byte("a desktop installer")
	app := func(version Version, forced bool) App {
		return App{Platform: WindowsPlatform, Version: version, Forced: forced, Notes: "Fixes",
			Signature: sign(installer, "timestamp:1\tfile:setup.exe\tversion:"+version.String())}
	}

	if err := store.PublishApp(app(Version{0, 2, 0}, false)); !errors.Is(err, ErrUploadPart) {
		t.Errorf("nothing uploaded: %v", err)
	}
	if err := publish(installer, app(Version{0, 2, 0}, true)); err != nil {
		t.Fatal(err)
	}
	got := store.Release(WindowsPlatform)
	if got.Version != (Version{0, 2, 0}) || got.MinimumVersion != (Version{0, 2, 0}) || got.Notes != "Fixes" || got.PubDate.IsZero() ||
		got.Platforms[WindowsPlatform].Size != int64(len(installer)) {
		t.Errorf("on offer: %+v", got)
	}

	// Not forced: the earlier minimum stays.
	if err := publish(installer, app(Version{0, 3, 0}, false)); err != nil {
		t.Fatal(err)
	}
	if got := store.Release(WindowsPlatform); got.Version != (Version{0, 3, 0}) || got.MinimumVersion != (Version{0, 2, 0}) {
		t.Errorf("after an update that is not forced: %+v", got)
	}
	wantFiles(t, store, "dental-desktop-0.3.0-windows-x86_64.exe", FileName)

	if err := store.AddAppPart(0, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAppPart(2, []byte("two")); !errors.Is(err, ErrUploadPart) {
		t.Errorf("a part that does not follow: %v", err)
	}

	_, otherKey := updaterTestKey(t)
	next := app(Version{0, 4, 0}, true)
	for name, test := range map[string]struct {
		data      []byte
		version   Version
		signature string
		want      error
	}{
		"no signature":    {installer, next.Version, "", ErrAppInvalid},
		"no version":      {installer, next.Version, sign(installer, "timestamp:1\tfile:setup.exe"), ErrAppOtherVersion},
		"other version":   {installer, Version{0, 5, 0}, next.Signature, ErrAppOtherVersion},
		"other file":      {[]byte("something else"), next.Version, next.Signature, ErrAppInvalid},
		"other key":       {installer, next.Version, otherKey(installer, "version:0.4.0"), ErrAppInvalid},
		"same version":    {installer, Version{0, 3, 0}, app(Version{0, 3, 0}, true).Signature, ErrAppNotNewer},
		"changed comment": {installer, Version{0, 9, 0}, changeComment(t, next.Signature, "version:0.4.0", "version:0.9.0"), ErrAppInvalid},
	} {
		if err := publish(test.data, App{Platform: WindowsPlatform, Version: test.version, Forced: true, Signature: test.signature}); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", name, err, test.want)
		}
	}
	// Nothing of that changed what is on offer.
	if got := store.Release(WindowsPlatform); got.Version != (Version{0, 3, 0}) || got.MinimumVersion != (Version{0, 2, 0}) {
		t.Errorf("after refused uploads: %+v", got)
	}
	wantFiles(t, store, "dental-desktop-0.3.0-windows-x86_64.exe", FileName)
}

func changeComment(t *testing.T, signature, from, to string) string {
	t.Helper()
	text, err := base64.StdEncoding.DecodeString(signature)
	if err != nil || !bytes.Contains(text, []byte(from)) {
		t.Fatalf("%s, %v", text, err)
	}
	return base64.StdEncoding.EncodeToString(bytes.ReplaceAll(text, []byte(from), []byte(to)))
}

func TestPublishPhoneApp(t *testing.T) {
	store, publish := uploadStore(t)
	signed := string(signingBlock)
	apk := func(versionName string, versionCode uint32) []byte {
		return testAPK(t, testManifest(phoneAppID, versionName, versionCode, versionCode%2 == 0), signed)
	}
	app := func(version Version, forced bool) App {
		return App{Platform: AndroidPlatform, Version: version, Forced: forced}
	}

	if err := publish(apk("1.0.0", 2), app(Version{1, 0, 0}, true)); err != nil {
		t.Fatal(err)
	}
	if err := publish(apk("1.1.0", 3), app(Version{1, 1, 0}, false)); err != nil {
		t.Fatal(err)
	}
	if got := store.Release(AndroidPlatform); got.Version != (Version{1, 1, 0}) || got.MinimumVersion != (Version{1, 0, 0}) {
		t.Errorf("on offer: %+v", got)
	}
	if store.Release(WindowsPlatform) != nil {
		t.Error("a phone app is offered to the desktop")
	}
	wantFiles(t, store, "dental-android-1.1.0.apk", PhoneFileName)

	manifest := testManifest(phoneAppID, "1.2.0", 4, true)
	for name, test := range map[string]struct {
		data    []byte
		version Version
		want    error
	}{
		"not an APK":       {[]byte("something else"), Version{1, 2, 0}, ErrAppInvalid},
		"broken manifest":  {testAPK(t, manifest[:len(manifest)/2], signed), Version{1, 2, 0}, ErrAppInvalid},
		"another app":      {testAPK(t, testManifest("ir.dental.other", "1.2.0", 4, true), signed), Version{1, 2, 0}, ErrAppInvalid},
		"not signed":       {testAPK(t, manifest, ""), Version{1, 2, 0}, ErrAppInvalid},
		"other version":    {apk("1.2.0", 4), Version{1, 3, 0}, ErrAppOtherVersion},
		"same version":     {apk("1.1.0", 4), Version{1, 1, 0}, ErrAppNotNewer},
		"same versionCode": {apk("1.2.0", 3), Version{1, 2, 0}, ErrAppNotNewer},
	} {
		if err := publish(test.data, app(test.version, true)); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", name, err, test.want)
		}
	}
	wantFiles(t, store, "dental-android-1.1.0.apk", PhoneFileName)
}

// A manifest that lies about its sizes and offsets is refused or read wrongly, but never crashes the server.
func TestReadBrokenManifest(t *testing.T) {
	manifest := testManifest(phoneAppID, "1.2.0", 4, false)
	for i := range manifest {
		for _, b := range []byte{0, 1, 0x7f, 0xff} {
			broken := slices.Clone(manifest)
			broken[i] = b
			_, _ = readManifest(broken)
		}
		_, _ = readManifest(manifest[:i])
	}
}
