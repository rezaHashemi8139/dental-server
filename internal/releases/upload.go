package releases

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// What the two uploads of the admin panel have in common: a speech model (speech_upload.go) and an
// app (app_upload.go). Each comes in parts, into a file of its own.

// ErrUploadPart: a part does not follow the one before, or nothing was uploaded; the upload has to start again.
var ErrUploadPart = errors.New("not the next part of the upload")

// addPart adds data to the uploaded file, which has offset bytes so far; 0 starts a new upload.
func (s *Store) addPart(name string, offset int64, data []byte) error {
	s.upload.Lock()
	defer s.upload.Unlock()
	flags := os.O_CREATE | os.O_WRONLY
	if offset == 0 {
		flags |= os.O_TRUNC
		if err := os.MkdirAll(s.dir, 0o755); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(filepath.Join(s.dir, name), flags, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != offset {
		return ErrUploadPart
	}
	_, err = f.WriteAt(data, offset)
	return err
}

// writeDescription replaces the description at path in one step: nobody reads half of it.
func writeDescription(path string, description any) error {
	content, err := json.MarshalIndent(description, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".part", content, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".part", path)
}
