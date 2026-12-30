// Package disclosure holds what a clinic's owner reads before switching AI on, one embedded
// file per version. An approved file never changes: new words are a new version, which every
// owner must accept again, and it must stay provable what each owner accepted.
package disclosure

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

//go:embed v*.json
var files embed.FS

const (
	defaultLanguage = "fa"
	// Marks a text that is not ready. An approved file must not contain it.
	placeholder = "PLACEHOLDER"
	// Windows line ends would make the stored words differ between builds.
	carriageReturn = "\r"
	// The limit of the column ai_disclosures.body.
	maxCharacters = 20000
)

// Disclosure is one approved version.
type Disclosure struct {
	Version uint32
	// The text tells what is sent when someone speaks. Without that, voice cannot be switched on.
	Voice bool
	// The yes to this text is also the yes to voice, which then has no switch of its own. An earlier
	// text said that voice is off until it is switched on, so a yes to that one never turns it on.
	VoiceIncluded bool
	// The text tells that photos are sent. Without that, none can be.
	Photos bool
	// The text names no AI company and covers every AI server. Without that, nothing goes to a second company.
	AnyServer bool
	// The exact words by language code; Persian is always there.
	Texts map[string]string
}

// Text returns the words to show for an interface language and the language they are in:
// Persian when there are none in that one.
func (d *Disclosure) Text(language string) (text, shown string) {
	if text, ok := d.Texts[language]; ok {
		return text, language
	}
	return d.Texts[defaultLanguage], defaultLanguage
}

var current = mustLoad()

// Current is the latest approved version, or nil: then AI cannot be switched on for any clinic.
func Current() *Disclosure {
	return current
}

func mustLoad() *Disclosure {
	entries, err := files.ReadDir(".")
	if err != nil {
		panic(err)
	}
	var latest *Disclosure
	for _, entry := range entries {
		data, err := files.ReadFile(entry.Name())
		if err != nil {
			panic(err)
		}
		d, approved, err := parse(data)
		if err != nil || entry.Name() != fmt.Sprintf("v%d.json", d.Version) {
			panic(fmt.Sprintf("disclosure %s: %v", entry.Name(), err))
		}
		if approved && (latest == nil || d.Version > latest.Version) {
			latest = d
		}
	}
	return latest
}

// parse reads a file. It is approved once "approval" names the decision that approved it.
func parse(data []byte) (d *Disclosure, approved bool, err error) {
	var file struct {
		Version  uint32
		Approval string
		Voice    bool
		Photos   bool
		Texts    map[string]string

		VoiceIncluded bool `json:"voice_included"`
		AnyServer     bool `json:"any_ai_server"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return nil, false, err
	}
	d = &Disclosure{Version: file.Version, Voice: file.Voice, VoiceIncluded: file.VoiceIncluded, Photos: file.Photos, AnyServer: file.AnyServer, Texts: file.Texts}
	if d.Version == 0 {
		return nil, false, errors.New("no version")
	}
	if d.VoiceIncluded && !d.Voice {
		return nil, false, errors.New("voice is included, but the text does not cover it")
	}
	if strings.TrimSpace(file.Approval) == "" {
		return d, false, nil
	}
	if d.Texts[defaultLanguage] == "" {
		return nil, false, errors.New("approved without a Persian text")
	}
	for language, text := range d.Texts {
		if strings.TrimSpace(text) == "" || strings.Contains(text, placeholder) || strings.Contains(text, carriageReturn) || utf8.RuneCountInString(text) > maxCharacters {
			return nil, false, fmt.Errorf("approved, but the text in %q is empty, too long, a placeholder or has Windows line ends", language)
		}
	}
	return d, true, nil
}
