package releases

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Archives as models are published (tar -cj), as Go cannot write bzip2.
const (
	// fa.tzf ("TZF7 weights"), silero_vad.onnx, LICENSE and README.md.
	goodArchive = "QlpoOTFBWSZTWdwPEHsAANz/gcsAQABAAX+ALyc8sO/n3/AAAKSIMADYkNUnlNPUPSbKNA0NGhjUAGnoNPVDAaAAAaAAAAAAFUk1GTTKNGm0mQAD1NBoZAD++O26+0wrCT52apiJY4hEKc2XPcZBcZ5yVGIiEiJbhsKCyve39VRu1hF/VffaFlMZDko0zMJlJ5lULSkxQoOAlgmK+JRjJ4JTB5BzRXcpWTsm1UOYlZdYTvdmmA6VcbZ7AG0Cu8KjN7usubiwW5sn5SkV0ocpD80QEcCSICEBelaSAI6Y8sA3AQf4u5IpwoSG4HiD2A=="
	// The same with "weights of whisper".
	otherModelArchive = "QlpoOTFBWSZTWWAZwsAAAOZ/gcsAQABAAX+ALic4oO/n3/AACISIMADYkNU9KPU2p6T01AAZBmpoDQ9GjKGAAGgADJoAAA0AVRQmk8p+pG1HqekADQAAAf3x1a8qGZskvP57KxE3xCIW4ZMTaGJkzTaZyISRNChUX+unb025zVcEc3TrmgWaJwJ4ZqLDA1bkTjChabBUXFlY301XF5iERyMWZ/KdlDOlL2JlhUaJpAWT3UuAb8FpCwzar5DuetKJEXHVWlceO2tF+XQjE7nkVqAKgpYLgBGAvTnOqAEK6MN3Q4iD/F3JFOFCQYBnCwA="
	// Only fa.tzf.
	noVADArchive = "QlpoOTFBWSZTWc4H4n8AAHT/gMoAAQBAAW+AAQAEEGPgHpAECCAAVDQp6j1AA0AzKCSk09RoNAaDQH0oVvQgmyEIjGBGiDIEOToToy2pYFJgZ7Zmt1eC7BNzQWtJBfC8nKbx29KdNH0PE7NCIgPxdyRThQkM4H4n8A=="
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
		if model == nil || model.Version != want || model.Size() != 32 || len(model.Files) != 3 {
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
	content, err := os.ReadFile(filepath.Join(store.Dir(), "speech-1.0.1-model.tzf"))
	if err != nil || string(content) != "TZF7 weights" {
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
		"no VAD":        {noVADArchive, Version{2, 0, 0}, ErrSpeechArchive},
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
