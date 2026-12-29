package releases

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// SpeechFileName describes, in UPDATES_DIR, the speech model on offer. Desktop apps download it once, apart
// from their own updates, and are offered another one when "version" changes:
//
//	{
//	  "version": "1.0.0",
//	  "engine": "nemo-ctc", // how the app has to run it; an app that cannot ignores the offer
//	  "files": [{ "name": "model.onnx", "file": "<file name here>", "size": 174183383, "sha256": "<hex>" }]
//	}
//
// It is written, with its files, by `pnpm speech-model` in the desktop repository, and picked up without a restart.
const SpeechFileName = "speech.json"

// SpeechSigner signs the description, so an app knows that the hashes in it come from this server.
type SpeechSigner interface {
	SignSpeechModel(description []byte) []byte
}

type speechModel struct {
	Version string `json:"version"`
	Files   []struct {
		File string `json:"file"`
		Size int64  `json:"size"`
	} `json:"files"`
}

// signedSpeechModel is the answer: the description as it is in the file, and its signature.
type signedSpeechModel struct {
	Description []byte `json:"description"`
	Signature   []byte `json:"signature"`
}

// speech reads speech.json; nil without an error if there is none. Its files must be in the folder.
func (s *Store) speech() (description []byte, files []string, err error) {
	description, err = os.ReadFile(filepath.Join(s.dir, SpeechFileName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var model speechModel
	if err := json.Unmarshal(description, &model); err != nil {
		return nil, nil, err
	}
	if _, err := ParseVersion(model.Version); err != nil {
		return nil, nil, err
	}
	for _, f := range model.Files {
		if f.File == "" || f.File != filepath.Base(f.File) || strings.HasPrefix(f.File, ".") {
			return nil, nil, fmt.Errorf("%q is not a file name", f.File)
		}
		info, err := os.Stat(filepath.Join(s.dir, f.File))
		if err != nil || !info.Mode().IsRegular() || info.Size() != f.Size {
			return nil, nil, fmt.Errorf("%s with %d bytes not found in %s", f.File, f.Size, s.dir)
		}
		files = append(files, f.File)
	}
	return description, files, nil
}

// speechFiles are the names of the model's files; none if the model is not on offer.
func (s *Store) speechFiles() []string {
	_, files, err := s.speech()
	if err != nil {
		return nil
	}
	return files
}

func (s *Store) offerSpeech(signer SpeechSigner) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		description, files, err := s.speech()
		if err != nil {
			slog.Error("speech model not offered", "file", filepath.Join(s.dir, SpeechFileName), "error", err)
		}
		if len(files) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(signedSpeechModel{Description: description, Signature: signer.SignSpeechModel(description)})
	}
}

// offered reports whether name belongs to the release or the speech model on offer.
func (s *Store) offered(name string) bool {
	if release := s.Current(); release != nil {
		for _, p := range release.Platforms {
			if p.File == name {
				return true
			}
		}
	}
	return slices.Contains(s.speechFiles(), name)
}
