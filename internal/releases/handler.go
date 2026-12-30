package releases

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Paths served by Handler (see Register).
const (
	// GET: what the updater plugin asks; {target}-{arch} is the platform, e.g.
	// "windows" and "x86_64". 204 when there is nothing newer than {current}.
	checkPattern = "GET /updates/{target}/{arch}/{current}"
	// GET: what the phone app asks; {platform} is e.g. "android". 204 when there is nothing newer than {current}.
	phonePattern = "GET /updates/phone/{platform}/{current}"
	// GET: an installer named in release.json or phone.json, or a file of the speech model.
	filePattern = "GET /updates/files/{name}"
	// GET: the speech model on offer (speech.go). 204 when there is none.
	speechPattern = "GET /updates/speech"
)

// CheckURL is the updater endpoint, as the desktop app writes it (Tauri fills in the variables).
const CheckURL = "/updates/{{target}}/{{arch}}/{{current_version}}"

// Register adds the update endpoints to mux.
func Register(mux *http.ServeMux, s *Store, signer SpeechSigner) {
	mux.HandleFunc(checkPattern, s.check)
	mux.HandleFunc(phonePattern, s.checkPhone)
	mux.HandleFunc(filePattern, s.file)
	mux.HandleFunc(speechPattern, s.offerSpeech(signer))
}

// updateResponse is the updater plugin's "dynamic" format.
type updateResponse struct {
	Version   string `json:"version"`
	Notes     string `json:"notes,omitempty"`
	PubDate   string `json:"pub_date,omitempty"`
	URL       string `json:"url"`
	Signature string `json:"signature"`
}

func (s *Store) check(w http.ResponseWriter, r *http.Request) {
	release := s.Current()
	current, err := ParseVersion(r.PathValue("current"))
	if err != nil {
		http.Error(w, "invalid version", http.StatusBadRequest)
		return
	}
	platform, ok := release.newerFor(current, r.PathValue("target")+"-"+r.PathValue("arch"))
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	res := updateResponse{
		Version:   release.Version.String(),
		Notes:     release.Notes,
		URL:       fileURL(r, platform),
		Signature: platform.Signature,
	}
	if !release.PubDate.IsZero() {
		res.PubDate = release.PubDate.Format(time.RFC3339)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(res)
}

// file serves only what is on offer, nothing else in the folder.
func (s *Store) file(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !s.offered(name) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(s.dir, name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	contentType := "application/octet-stream"
	if filepath.Ext(name) == ".apk" {
		contentType = "application/vnd.android.package-archive" // so that Android's browser offers to install it
	}
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, name, info.ModTime(), f)
}

// newerFor is the installer for a platform, if the release is newer than current.
func (r *Release) newerFor(current Version, platform string) (Platform, bool) {
	if r == nil || !current.Less(r.Version) {
		return Platform{}, false
	}
	p, ok := r.Platforms[platform]
	return p, ok
}

func fileURL(r *http.Request, p Platform) string {
	return baseURL(r) + "/updates/files/" + p.File
}

// baseURL is the address the request came to, so download links point back at
// this server. X-Forwarded-Proto is honored for a TLS-terminating proxy in front.
func baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}
