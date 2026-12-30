package releases

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Archives as models are published (tar -cj shenava), as Go cannot write bzip2.
const (
	// model.int8.onnx ("weights EncDecCTCModel"), tokens.txt, LICENSE and README.md.
	goodArchive = "QlpoOTFBWSZTWZZ2aHAAART/gcuAIABAAf/ALie8QG/vn8AAgAQoMAD42Qygo9QehNGgyAANAD01PKDSKYj9RMJpiNGQYTNBNGmhgkogyQyDTQAAGgBoB+91bsMsxOwdMhh0paJENZtdCSLr56LzAgtCJETwxudEh4iRiQDUkyVHhDQpZVauY4IkORYRICSz69eymUEOtoY+jJoRAECIY0Mo0NRma+NF95oIMmAwbADyNhrEEEDWSbQDJElPSF+uydCq1VPtKprtLkQF51qBg8ichxFaHWBTef7wHEPa/qQ+85qQmhJGNaWYKZ8N3uQ9VuyaEaYkQZQRiySxImIaxEt8kAaC7kinChISzs0OAA=="
	// The same with "weights of whisper".
	otherModelArchive = "QlpoOTFBWSZTWQZyoPAAARH/gcuAIABAAf/ALie4QGfv38AACAQoMADY2DKmUN6obRqZADQAAD1PKbUGlNGk/REYRgRo0yD1NDI0GCSiamamh6gZAAGmmgAA/e/FGO1AvsJIIYd6WiQ6VthCSJnk+BgNtiHovOnkwVkVxErEgGpJkEQQ0KWeKuk2Z0aHotIlBJaqKN1UARJeQx+jWhoYkOjRPpiwxNQx8aMhqaILMB03QDhQlSSCSCkqeAWRIRwkjsZ1Z0NnJja5AvMoGyBE5DiHfe3L94cQ+Es0OpCQvvvItdSiFyJRRxwJNL3I9W0e2yOWeJFiMIpqbEhpDKUU1hIA/i7kinChIAzlQeA="
	// Only model.int8.onnx.
	noTokensArchive = "QlpoOTFBWSZTWTjTzZ0AAIF/gMoABABAAf/ADiIEAG5nn0AECCAAdRFPUbTUDQDQAGTJoMpGTIANAAAGjvoVvkEDZRBBCZlh6hCSAQgoX08tuSm0sAN7AGC0JRaaxQVlZEInM7bgIFqAwS5gvDpoe/eGDBbK+fz5m3roJHKfaSQPxdyRThQkDjTzZ0A="
)

func TestUploadedSpeechModel(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "updates"))
	if err != nil {
		t.Fatal(err)
	}
	publish := func(archive string, version Version) error {
		t.Helper()
		data, err := base64.StdEncoding.DecodeString(archive)
		if err != nil {
			t.Fatal(err)
		}
		half := len(data) / 2
		if err := errors.Join(store.AddSpeechPart(0, data[:half]), store.AddSpeechPart(int64(half), data[half:])); err != nil {
			t.Fatal(err)
		}
		return store.PublishSpeech(version)
	}
	offered := func(want string) {
		t.Helper()
		model := store.SpeechModel()
		if model == nil || model.Version != want || model.Size() != 29 || len(model.Files) != 3 {
			t.Fatalf("on offer: %+v, want version %s", model, want)
		}
		// Its own files and speech.json, nothing left over.
		if entries, _ := os.ReadDir(store.Dir()); len(entries) != 4 {
			t.Errorf("files left: %v", entries)
		}
	}

	if err := store.PublishSpeech(Version{1, 0, 0}); !errors.Is(err, ErrUploadPart) {
		t.Errorf("nothing uploaded: %v", err)
	}
	if err := publish(goodArchive, Version{1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	offered("1.0.0")
	if err := publish(goodArchive, Version{1, 0, 1}); err != nil {
		t.Fatal(err)
	}
	offered("1.0.1")
	content, err := os.ReadFile(filepath.Join(store.Dir(), "speech-1.0.1-model.onnx"))
	if err != nil || string(content) != "weights EncDecCTCModel" {
		t.Errorf("model = %q, %v", content, err)
	}

	// Nothing else takes its place.
	for name, c := range map[string]struct {
		archive string
		version Version
		want    error
	}{
		"same version":  {goodArchive, Version{1, 0, 1}, ErrSpeechVersion},
		"older version": {goodArchive, Version{1, 0, 0}, ErrSpeechVersion},
		"another type":  {otherModelArchive, Version{2, 0, 0}, ErrSpeechArchive},
		"no tokens":     {noTokensArchive, Version{2, 0, 0}, ErrSpeechArchive},
		"no archive":    {base64.StdEncoding.EncodeToString([]byte("a photo")), Version{2, 0, 0}, ErrSpeechArchive},
		"cut off":       {goodArchive[:len(goodArchive)/8*4], Version{2, 0, 0}, ErrSpeechArchive},
	} {
		if err := publish(c.archive, c.version); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		offered("1.0.1")
	}

	// A part was lost on the way.
	if err := store.AddSpeechPart(0, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSpeechPart(4, []byte("e")); !errors.Is(err, ErrUploadPart) {
		t.Errorf("a part too far: %v", err)
	}
}
