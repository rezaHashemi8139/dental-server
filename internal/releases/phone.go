package releases

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"time"
)

// PhoneFileName describes, in UPDATES_DIR, the phone app on offer (AndroidPlatform): like release.json, but with
// versions of its own, and a hash where the desktop's updater needs a signature. Android itself
// refuses an update that is not signed with the key of the installed app.
//
//	{
//	  "version": "1.1.0",
//	  "minimumVersion": "1.0.0", // older apps must update before they keep working ("" = none)
//	  "notes": "...",
//	  "pubDate": "2026-12-31T10:00:00Z",
//	  "platforms": {
//	    "android": { "file": "dental-android-1.1.0.apk", "sha256": "<hex>" }
//	  }
//	}
//
// An administrator uploads a new one in the panel (app_upload.go). The other platforms that are not of
// KindDesktop have the same description, in app-<key>.json, and their apps ask in the same way.
const PhoneFileName = "phone.json"

// phoneResponse says that a newer phone app is there.
type phoneResponse struct {
	Version string `json:"version"`
	// The version that asked may not be used any more.
	Required bool   `json:"required"`
	Notes    string `json:"notes,omitempty"`
	PubDate  string `json:"pub_date,omitempty"`
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
}

func (s *Store) checkPhone(w http.ResponseWriter, r *http.Request) {
	current, err := ParseVersion(r.PathValue("current"))
	if err != nil {
		http.Error(w, "invalid version", http.StatusBadRequest)
		return
	}
	release, platform, ok := s.newerFor(current, r.PathValue("platform"), false)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	res := phoneResponse{
		Version:  release.Version.String(),
		Required: release.Requires(current),
		Notes:    release.Notes,
		URL:      fileURL(r, platform),
		SHA256:   platform.SHA256,
	}
	if !release.PubDate.IsZero() {
		res.PubDate = release.PubDate.Format(time.RFC3339)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(res)
}

// checkHash also catches a file that is still being copied: the release is then tried again with the next request.
func checkHash(path string, p Platform) error {
	hash, err := fileHash(path)
	if err != nil {
		return err
	}
	if hash != p.SHA256 {
		return errors.New("the file does not have this sha256")
	}
	return nil
}

func fileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
