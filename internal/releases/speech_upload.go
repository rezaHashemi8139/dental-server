package releases

import (
	"archive/tar"
	"bytes"
	"compress/bzip2"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
)

// A new speech model, uploaded in the admin panel: the .tar.bz2 archive it is published as, in parts, then
// PublishSpeech unpacks it and offers it instead of the one before.

const (
	speechUploadFile = "speech-upload.part"
	// What the desktop app calls the files (src-tauri/src/speech_model.rs) and can run (speech.rs).
	speechModelName   = "model.onnx"
	speechTokensName  = "tokens.txt"
	speechLicenseName = "LICENSE"
	speechEngine      = "nemo-ctc"
	maxSpeechFile     = 2 << 30
	// The end of an ONNX file holds its description.
	modelDescriptionBytes = 64 << 10
)

// modelType is in the description of every model that speechEngine runs. Another one would break the
// app of every clinic.
var modelType = []byte("EncDecCTCModel")

var (
	// ErrSpeechPart: a part does not follow the one before; the upload has to start again.
	ErrSpeechPart = errors.New("not the next part of the upload")
	// ErrSpeechArchive: the uploaded file is not a speech model the apps can run.
	ErrSpeechArchive = errors.New("not a usable speech model")
	// ErrSpeechVersion: apps are only offered a newer version.
	ErrSpeechVersion = errors.New("not newer than the speech model on offer")
)

// AddSpeechPart adds data to the uploaded archive, which has offset bytes so far; 0 starts a new upload.
func (s *Store) AddSpeechPart(offset int64, data []byte) error {
	s.upload.Lock()
	defer s.upload.Unlock()
	flags := os.O_CREATE | os.O_WRONLY
	if offset == 0 {
		flags |= os.O_TRUNC
		if err := os.MkdirAll(s.dir, 0o755); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(filepath.Join(s.dir, speechUploadFile), flags, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != offset {
		return ErrSpeechPart
	}
	_, err = f.WriteAt(data, offset)
	return err
}

// PublishSpeech offers the uploaded archive as version. The upload is over afterwards, also if it fails.
func (s *Store) PublishSpeech(version Version) error {
	s.upload.Lock()
	defer s.upload.Unlock()
	defer os.Remove(filepath.Join(s.dir, speechUploadFile))
	before := s.SpeechModel()
	if before != nil {
		if current, err := ParseVersion(before.Version); err != nil || !current.Less(version) {
			return ErrSpeechVersion
		}
	}
	model := &SpeechModel{Version: version.String(), Engine: speechEngine}
	if err := s.offerUploaded(model); err != nil {
		s.removeFiles(model)
		return err
	}
	if before != nil {
		s.removeFiles(before)
	}
	return nil
}

// offerUploaded unpacks the archive into model and, last, names it in speech.json.
func (s *Store) offerUploaded(model *SpeechModel) error {
	if err := s.unpackSpeech(model); err != nil {
		return err
	}
	description, err := json.MarshalIndent(model, "", "  ")
	if err != nil {
		return err
	}
	target := filepath.Join(s.dir, SpeechFileName)
	if err := os.WriteFile(target+".part", description, 0o644); err != nil {
		return err
	}
	return os.Rename(target+".part", target)
}

func (s *Store) unpackSpeech(model *SpeechModel) error {
	archive, err := os.Open(filepath.Join(s.dir, speechUploadFile))
	if err != nil {
		return ErrSpeechPart
	}
	defer archive.Close()
	files := tar.NewReader(bzip2.NewReader(archive))
	for {
		header, err := files.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: %w", ErrSpeechArchive, err)
		}
		name := speechFileName(header)
		if name == "" {
			continue
		}
		if header.Size > maxSpeechFile || model.has(name) {
			return fmt.Errorf("%w: %s", ErrSpeechArchive, header.Name)
		}
		file := SpeechFile{Name: name, File: "speech-" + model.Version + "-" + name, Size: header.Size}
		model.Files = append(model.Files, file)
		if model.Files[len(model.Files)-1].SHA256, err = s.writeFile(file.File, files); err != nil {
			return err
		}
	}
	if !model.has(speechModelName) || !model.has(speechTokensName) {
		return fmt.Errorf("%w: a file is missing", ErrSpeechArchive)
	}
	return s.checkModelType("speech-" + model.Version + "-" + speechModelName)
}

// speechFileName is what the app calls a file of the archive; "" for one it does not need.
func speechFileName(header *tar.Header) string {
	name := path.Base(header.Name)
	switch {
	case header.Typeflag != tar.TypeReg:
		return ""
	case path.Ext(name) == ".onnx":
		return speechModelName
	case name == speechTokensName, name == speechLicenseName:
		return name
	}
	return ""
}

// writeFile writes a file of the archive and returns its hash.
func (s *Store) writeFile(name string, content io.Reader) (string, error) {
	f, err := os.Create(filepath.Join(s.dir, name))
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(f, io.TeeReader(content, hash)); err != nil {
		var disk *os.PathError
		if errors.As(err, &disk) {
			return "", err
		}
		return "", fmt.Errorf("%w: %w", ErrSpeechArchive, err)
	}
	return hex.EncodeToString(hash.Sum(nil)), f.Close()
}

func (s *Store) checkModelType(name string) error {
	f, err := os.Open(filepath.Join(s.dir, name))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	end, err := io.ReadAll(io.NewSectionReader(f, max(0, info.Size()-modelDescriptionBytes), modelDescriptionBytes))
	if err != nil {
		return err
	}
	if !bytes.Contains(end, modelType) {
		return fmt.Errorf("%w: another type of model", ErrSpeechArchive)
	}
	return nil
}

func (m *SpeechModel) has(name string) bool {
	return slices.ContainsFunc(m.Files, func(f SpeechFile) bool { return f.Name == name })
}

// removeFiles deletes the files of a model that is not on offer (any more).
func (s *Store) removeFiles(model *SpeechModel) {
	for _, f := range model.Files {
		if err := os.Remove(filepath.Join(s.dir, f.File)); err != nil {
			slog.Warn("speech model file not removed", "file", f.File, "error", err)
		}
	}
}
