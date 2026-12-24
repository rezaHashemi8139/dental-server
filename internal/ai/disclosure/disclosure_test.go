package disclosure

import (
	"bytes"
	"strings"
	"testing"
)

func TestApproval(t *testing.T) {
	for _, test := range []struct {
		name, file      string
		valid, approved bool
	}{
		{"placeholder", `{"version": 1, "approval": "", "texts": {"fa": "PLACEHOLDER"}}`, true, false},
		{"finished but not approved", `{"version": 1, "approval": " ", "texts": {"fa": "Text"}}`, true, false},
		{"approved", `{"version": 1, "approval": "D-1", "texts": {"fa": "Text", "en": "Text"}}`, true, true},
		{"approved placeholder", `{"version": 1, "approval": "D-1", "texts": {"fa": "Text", "en": "PLACEHOLDER. Text"}}`, false, false},
		{"approved without Persian", `{"version": 1, "approval": "D-1", "texts": {"en": "Text"}}`, false, false},
		{"approved with an empty text", `{"version": 1, "approval": "D-1", "texts": {"fa": "Text", "de": " "}}`, false, false},
		{"approved, too long", `{"version": 1, "approval": "D-1", "texts": {"fa": "` + strings.Repeat("x", maxCharacters+1) + `"}}`, false, false},
		{"approved with Windows line ends", `{"version": 1, "approval": "D-1", "texts": {"fa": "Text\r\nText"}}`, false, false},
		{"no version", `{"approval": "D-1", "texts": {"fa": "Text"}}`, false, false},
		{"unknown field", `{"version": 1, "approved": true, "texts": {"fa": "Text"}}`, false, false},
	} {
		d, approved, err := parse([]byte(test.file))
		if (err == nil) != test.valid || approved != test.approved || (d != nil) != test.valid {
			t.Errorf("%s: %+v, approved %v, %v", test.name, d, approved, err)
		}
	}
}

// A text covers voice only if its file says so: version 1 is about typed text alone (D-131).
func TestVoice(t *testing.T) {
	for file, want := range map[string]bool{
		`{"version": 1, "approval": "D-1", "texts": {"fa": "Text"}}`:                false,
		`{"version": 2, "approval": "D-1", "voice": true, "texts": {"fa": "Text"}}`: true,
	} {
		if d, _, err := parse([]byte(file)); err != nil || d.Voice != want {
			t.Errorf("%s: %+v, %v", file, d, err)
		}
	}
	data, err := files.ReadFile("v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if d, _, err := parse(data); err != nil || d.Voice {
		t.Errorf("version 1: %v, %v", d, err)
	}
}

// The same for photos: under version 1 none is ever sent.
func TestPhotos(t *testing.T) {
	d, _, err := parse([]byte(`{"version": 2, "approval": "D-1", "photos": true, "texts": {"fa": "Text"}}`))
	if err != nil || !d.Photos || d.Voice {
		t.Errorf("%+v, %v", d, err)
	}
	data, err := files.ReadFile("v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if d, _, err := parse(data); err != nil || d.Photos {
		t.Errorf("version 1: %v, %v", d, err)
	}
}

// Version 2 (D-140) covers voice and photos, and only adds to version 1: every line of it is still
// there, in its order, at most with more sentences behind it.
func TestVersion2OnlyAddsToVersion1(t *testing.T) {
	read := func(name string) *Disclosure {
		data, err := files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		d, approved, err := parse(data)
		if err != nil || !approved {
			t.Fatalf("%s: approved %v, %v", name, approved, err)
		}
		return d
	}
	first, second := read("v1.json"), read("v2.json")
	if !second.Voice || !second.Photos || len(second.Texts) != len(first.Texts) {
		t.Errorf("version 2: voice %v, photos %v, %d languages", second.Voice, second.Photos, len(second.Texts))
	}
	if d := Current(); d.Version != second.Version {
		t.Errorf("this build has version %d", d.Version)
	}
	for language, text := range first.Texts {
		lines, kept, added := strings.Split(text, "\n"), 0, 0
		for _, line := range strings.Split(second.Texts[language], "\n") {
			if kept < len(lines) && (line == lines[kept] || (lines[kept] != "" && strings.HasPrefix(line, lines[kept]+" "))) {
				if line != lines[kept] {
					added++
				}
				kept++
			} else {
				added++
			}
		}
		if kept != len(lines) || added != 5 {
			t.Errorf("%s: %d of %d lines of version 1, %d additions, want 5", language, kept, len(lines), added)
		}
	}
}

// The built-in files are the same bytes in every checkout (.gitattributes).
func TestFilesHaveNoWindowsLineEnds(t *testing.T) {
	entries, err := files.ReadDir(".")
	if err != nil || len(entries) == 0 {
		t.Fatalf("%d files, %v", len(entries), err)
	}
	for _, entry := range entries {
		data, err := files.ReadFile(entry.Name())
		if err != nil || bytes.Contains(data, []byte(carriageReturn)) {
			t.Errorf("%s has Windows line ends, or %v", entry.Name(), err)
		}
	}
}

func TestTextFallsBackToPersian(t *testing.T) {
	d := &Disclosure{Version: 1, Texts: map[string]string{"fa": "Persian", "en": "English"}}
	for language, want := range map[string][2]string{"en": {"English", "en"}, "fa": {"Persian", "fa"}, "lrc": {"Persian", "fa"}, "": {"Persian", "fa"}} {
		if text, shown := d.Text(language); text != want[0] || shown != want[1] {
			t.Errorf("%q: %q in %q", language, text, shown)
		}
	}
}
