package releases

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A new version of an app, uploaded in the admin panel: its installer in parts, then PublishApp checks it and
// offers it instead of the one before.

const appUploadFile = "app-upload.part"

var (
	// ErrAppInvalid: the uploaded file is not an installer that the installed apps would accept.
	ErrAppInvalid = errors.New("not a usable installer")
	// ErrAppOtherVersion: the uploaded file is a good installer, but of another version.
	ErrAppOtherVersion = errors.New("the installer has another version")
	// ErrAppNotNewer: apps are only offered a newer version.
	ErrAppNotNewer = errors.New("not newer than the version on offer")
	// ErrReleaseNotFound: the platform has no release on offer.
	ErrReleaseNotFound = errors.New("no release on offer")
	// ErrReleaseChanged: another version is on offer than the administrator saw.
	ErrReleaseChanged = errors.New("another version is on offer")
	// ErrMinimumInvalid: nobody could update to the minimum version.
	ErrMinimumInvalid = errors.New("the minimum version is newer than the version on offer")
)

// App is what an administrator says about the uploaded installer.
type App struct {
	Platform string // its key
	Version  Version
	// Older apps must update before they keep working. Otherwise the minimum version stays as it was: an
	// update that is not forced does not lift an earlier one that was.
	Forced bool
	Notes  string
	// The contents of the installer's .sig file, for KindDesktop.
	Signature string
}

// AddAppPart adds data to the uploaded installer, which has offset bytes so far; 0 starts a new upload.
func (s *Store) AddAppPart(offset int64, data []byte) error {
	return s.addPart(appUploadFile, offset, data)
}

// PublishApp offers the uploaded installer. The upload is over afterwards, also if it fails.
func (s *Store) PublishApp(app App) error {
	s.upload.Lock()
	defer s.upload.Unlock()
	uploaded := filepath.Join(s.dir, appUploadFile)
	defer os.Remove(uploaded)
	if _, err := os.Stat(uploaded); err != nil {
		return ErrUploadPart
	}

	on, ok := s.platform(app.Platform)
	if !ok {
		return ErrPlatformNotFound
	}
	installer := Platform{File: on.installer(app.Version)}
	before := on.release()
	if before != nil && !before.Version.Less(app.Version) {
		return ErrAppNotNewer
	}
	var err error
	switch on.Kind {
	case KindDesktop:
		installer.Signature = strings.TrimSpace(app.Signature)
		err = checkInstaller(uploaded, installer.Signature, s.updaterKey, app.Version)
	case KindAPK:
		installer.SHA256, err = s.checkAPK(uploaded, on.Key, app.Version, before)
	default:
		installer.SHA256, err = fileHash(uploaded)
	}
	if err != nil {
		return err
	}

	description := releaseFile{
		Version: app.Version.String(), Notes: app.Notes, PubDate: time.Now().UTC().Format(time.RFC3339),
		Platforms: map[string]Platform{on.Key: installer},
	}
	if app.Forced {
		description.MinimumVersion = app.Version.String()
	} else if before != nil && before.MinimumVersion != (Version{}) {
		description.MinimumVersion = before.MinimumVersion.String()
	}
	path := filepath.Join(s.dir, installer.File)
	if err := os.Rename(uploaded, path); err != nil {
		return err
	}
	if err := writeDescription(on.path, description); err != nil {
		_ = os.Remove(path)
		return err
	}
	if err := on.reload(); err != nil {
		return err
	}
	s.removeInstallers(before)
	return nil
}

// onOffer is the platform and its release, which must be of this version.
func (s *Store) onOffer(key string, version Version) (platform, *Release, error) {
	p, ok := s.platform(key)
	if !ok {
		return platform{}, nil, ErrPlatformNotFound
	}
	release := p.release()
	if release == nil {
		return platform{}, nil, ErrReleaseNotFound
	}
	if release.Version != version {
		return platform{}, nil, ErrReleaseChanged
	}
	return p, release, nil
}

// ChangeRelease sets the notes and the minimum version (zero: none) of the release on offer. Version, installer
// and signature belong together and stay.
func (s *Store) ChangeRelease(key string, version, minimum Version, notes string) error {
	s.upload.Lock()
	defer s.upload.Unlock()
	p, release, err := s.onOffer(key, version)
	if err != nil {
		return err
	}
	if version.Less(minimum) {
		return ErrMinimumInvalid
	}
	description := releaseFile{Version: version.String(), Notes: notes, Platforms: release.Platforms}
	if minimum != (Version{}) {
		description.MinimumVersion = minimum.String()
	}
	if !release.PubDate.IsZero() {
		description.PubDate = release.PubDate.Format(time.RFC3339)
	}
	if err := writeDescription(p.path, description); err != nil {
		return err
	}
	return p.reload()
}

// RemoveRelease withdraws the release on offer and removes its installer.
func (s *Store) RemoveRelease(key string, version Version) error {
	s.upload.Lock()
	defer s.upload.Unlock()
	p, release, err := s.onOffer(key, version)
	if err != nil {
		return err
	}
	if err := os.Remove(p.path); err != nil {
		return err
	}
	s.removeInstallers(release)
	return nil
}

// removeInstallers removes the installers of a release (nil: none) that nothing offers any more.
func (s *Store) removeInstallers(before *Release) {
	if before == nil {
		return
	}
	for _, p := range before.Platforms {
		if s.offered(p.File) {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, p.File)); err != nil {
			slog.Warn("old installer not removed", "file", p.File, "error", err)
		}
	}
}
