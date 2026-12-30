// Package releases publishes new versions of the desktop app, for its built-in
// updater (Tauri's updater plugin), and says which versions must update before
// they may keep working (a forced update).
//
// The folder UPDATES_DIR holds what the desktop app's `pnpm build` writes to its
// build/update folder: the installer and release.json:
//
//	{
//	  "version": "0.2.0",          // the version on offer
//	  "minimumVersion": "0.2.0",   // older apps are locked until they update ("" = none)
//	  "notes": "...",              // shown to the user, optional
//	  "pubDate": "2026-11-24T10:00:00Z",
//	  "platforms": {
//	    "windows-x86_64": { "file": "<installer file name>", "signature": "<contents of its .sig file>" }
//	  }
//	}
//
// An administrator uploads a new one in the panel (app_upload.go), or it is copied over the old one; it is picked
// up without a restart.
// minimumVersion can also be raised by hand at any time, to force an update later.
//
// The phone app has versions of its own, see phone.go.
package releases

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FileName is the release description in UPDATES_DIR.
const FileName = "release.json"

// Version is a "major.minor.patch" version, the only form the app uses.
type Version [3]uint64

// ParseVersion reads "1.2.3".
func ParseVersion(s string) (Version, error) {
	var v Version
	parts := strings.Split(strings.TrimSpace(s), ".")
	if len(parts) != 3 {
		return v, fmt.Errorf("version %q is not major.minor.patch", s)
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return v, fmt.Errorf("version %q is not major.minor.patch", s)
		}
		v[i] = n
	}
	return v, nil
}

// Less reports whether v is older than other.
func (v Version) Less(other Version) bool {
	for i := range v {
		if v[i] != other[i] {
			return v[i] < other[i]
		}
	}
	return false
}

func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
}

// Platform is the installer for one platform, e.g. "windows-x86_64".
type Platform struct {
	File      string `json:"file"`
	Signature string `json:"signature,omitempty"`
	// In lower-case hex, for the phone app only.
	SHA256 string `json:"sha256,omitempty"`
	// In bytes.
	Size int64 `json:"-"`
}

// Release is a checked release.json or phone.json.
type Release struct {
	Version Version
	// Zero when no version is forced to update.
	MinimumVersion Version
	Notes          string
	PubDate        time.Time
	Platforms      map[string]Platform
}

// Requires reports whether an app of version v must update before working.
// An app that does not say its version counts as the oldest.
func (r *Release) Requires(v Version) bool {
	return r != nil && v.Less(r.MinimumVersion)
}

type releaseFile struct {
	Version        string              `json:"version"`
	MinimumVersion string              `json:"minimumVersion"`
	Notes          string              `json:"notes"`
	PubDate        string              `json:"pubDate"`
	Platforms      map[string]Platform `json:"platforms"`
}

// parse checks a description; the installers it names must be in dir and pass check.
func parse(dir string, content []byte, check func(path string, p Platform) error) (*Release, error) {
	var f releaseFile
	if err := json.Unmarshal(content, &f); err != nil {
		return nil, err
	}
	version, err := ParseVersion(f.Version)
	if err != nil {
		return nil, err
	}
	r := &Release{Version: version, Notes: f.Notes, Platforms: f.Platforms}
	if f.MinimumVersion != "" {
		if r.MinimumVersion, err = ParseVersion(f.MinimumVersion); err != nil {
			return nil, fmt.Errorf("minimumVersion: %w", err)
		}
		if version.Less(r.MinimumVersion) {
			return nil, fmt.Errorf("minimumVersion %s is newer than version %s: nobody could update to it", r.MinimumVersion, version)
		}
	}
	if f.PubDate != "" {
		if r.PubDate, err = time.Parse(time.RFC3339, f.PubDate); err != nil {
			return nil, fmt.Errorf("pubDate: %w", err)
		}
	}
	if len(f.Platforms) == 0 {
		return nil, errors.New(`no "platforms"`)
	}
	for name, p := range f.Platforms {
		if p.File == "" || p.File != filepath.Base(p.File) || strings.HasPrefix(p.File, ".") {
			return nil, fmt.Errorf("platform %s: %q is not a file name", name, p.File)
		}
		path := filepath.Join(dir, p.File)
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("platform %s: installer %s not found in %s", name, p.File, dir)
		}
		if err := check(path, p); err != nil {
			return nil, fmt.Errorf("platform %s: %w", name, err)
		}
		p.Size = info.Size()
		r.Platforms[name] = p
	}
	return r, nil
}

// Store reads the releases in UPDATES_DIR, each again whenever its file changes.
type Store struct {
	dir     string
	desktop offer
	phone   offer // phone.go

	// The key that signs the desktop app's updates: desktopUpdaterKey, but for tests.
	updaterKey string

	// One upload at a time.
	upload sync.Mutex
}

// offer is the release that one file in UPDATES_DIR describes.
type offer struct {
	path string
	// Checks what a platform's installer needs besides being there.
	check func(path string, p Platform) error

	mu      sync.Mutex
	current *Release
	// Of the file last read, to notice changes.
	modTime time.Time
	size    int64
}

// Open reads the releases in dir, if any. A broken description is an error: it should never ship.
func Open(dir string) (*Store, error) {
	s := &Store{
		dir:     dir,
		desktop: offer{path: filepath.Join(dir, FileName), check: checkSignature},
		phone:   offer{path: filepath.Join(dir, PhoneFileName), check: checkHash},

		updaterKey: desktopUpdaterKey,
	}
	for _, o := range []*offer{&s.desktop, &s.phone} {
		if err := o.reload(); err != nil {
			return nil, fmt.Errorf("%s: %w", o.path, err)
		}
	}
	return s, nil
}

// Dir is the folder the installers are in.
func (s *Store) Dir() string {
	return s.dir
}

// Current is the desktop release on offer, or nil if there is none (or no store).
func (s *Store) Current() *Release {
	if s == nil {
		return nil
	}
	return s.desktop.release()
}

// release is the release on offer, or nil. A description broken after startup is
// logged and the last good release kept.
func (o *offer) release() *Release {
	if err := o.reload(); err != nil {
		slog.Error("release not updated: keeping the previous one", "file", o.path, "error", err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.current
}

func (o *offer) reload() error {
	info, err := os.Stat(o.path)
	o.mu.Lock()
	defer o.mu.Unlock()
	if errors.Is(err, fs.ErrNotExist) {
		o.current, o.modTime, o.size = nil, time.Time{}, 0
		return nil
	}
	if err != nil {
		return err
	}
	if info.ModTime().Equal(o.modTime) && info.Size() == o.size {
		return nil
	}
	content, err := os.ReadFile(o.path)
	if err != nil {
		return err
	}
	release, err := parse(filepath.Dir(o.path), content, o.check)
	if err != nil {
		return err
	}
	o.current, o.modTime, o.size = release, info.ModTime(), info.Size()
	slog.Info("app release", "file", filepath.Base(o.path), "version", release.Version, "minimumVersion", release.MinimumVersion)
	return nil
}

// checkSignature: the desktop app installs nothing without one, and checks it itself.
func checkSignature(_ string, p Platform) error {
	if strings.TrimSpace(p.Signature) == "" {
		return errors.New("no signature")
	}
	return nil
}
