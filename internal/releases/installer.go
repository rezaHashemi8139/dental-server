package releases

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"golang.org/x/crypto/blake2b"
)

// desktopUpdaterKey is plugins.updater.pubkey in the desktop app's src-tauri/tauri.conf.json: the public half of
// the key that signs its updates. Installed apps accept no other, so neither does an upload.
const desktopUpdaterKey = "dW50cnVzdGVkIGNvbW1lbnQ6IG1pbmlzaWduIHB1YmxpYyBrZXk6IDk2NEM2NzM1NUU1RjhCNUQKUldSZGkxOWVOV2RNbG5jVDd5Lzg5a3ZmNk1ia0dvMUNLZzFKUGxnV2hiQnptdFgyeFVxYithcW4K"

const trustedComment = "trusted comment: "

// checkInstaller checks a desktop installer as the app's updater does: the signature is minisign's, and its
// trusted comment names the version it was made for. key and signature are in base64, as Tauri writes them.
func checkInstaller(path, signature, key string, version Version) error {
	invalid := func(what string) error { return fmt.Errorf("%w: %s", ErrAppInvalid, what) }
	keyLines, signed := minisignLines(key), minisignLines(signature)
	if len(keyLines) < 2 || len(signed) < 4 || !strings.HasPrefix(signed[2], trustedComment) {
		return invalid("no signature")
	}
	// The algorithm (2 bytes), the key's id (8) and the key, or the signature.
	public, _ := base64.StdEncoding.DecodeString(keyLines[1])
	own, _ := base64.StdEncoding.DecodeString(signed[1])
	global, _ := base64.StdEncoding.DecodeString(signed[3])
	if len(public) != 10+ed25519.PublicKeySize || len(own) != 10+ed25519.SignatureSize || len(global) != ed25519.SignatureSize {
		return invalid("no signature")
	}
	// "ED": of the file's BLAKE2b hash, the only kind Tauri makes.
	if string(own[:2]) != "ED" || !bytes.Equal(own[2:10], public[2:10]) {
		return invalid("signed with another key")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hash, err := blake2b.New512(nil)
	if err != nil {
		return err
	}
	if _, err := io.Copy(hash, f); err != nil {
		return err
	}
	verifier, comment := ed25519.PublicKey(public[10:]), strings.TrimPrefix(signed[2], trustedComment)
	if !ed25519.Verify(verifier, hash.Sum(nil), own[10:]) || !ed25519.Verify(verifier, slices.Concat(own[10:], []byte(comment)), global) {
		return invalid("the signature is of another file")
	}
	if !slices.Contains(strings.Split(comment, "\t"), "version:"+version.String()) {
		return ErrAppOtherVersion
	}
	return nil
}

func minisignLines(encoded string) []string {
	text, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil
	}
	return strings.Split(strings.ReplaceAll(string(text), "\r\n", "\n"), "\n")
}
