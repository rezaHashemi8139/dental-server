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

// The platforms an administrator can publish for, as they are named in the descriptions.
const (
	WindowsPlatform = "windows-x86_64" // in release.json
	AndroidPlatform = "android"        // in phone.json
)

var (
	// ErrAppInvalid: the uploaded file is not an installer that the installed apps would accept.
	ErrAppInvalid = errors.New("not a usable installer")
	// ErrAppOtherVersion: the uploaded file is a good installer, but of another version.
	ErrAppOtherVersion = errors.New("the installer has another version")
	// ErrAppNotNewer: apps are only offered a newer version.
	ErrAppNotNewer = errors.New("not newer than the version on offer")
)

// App is what an administrator says about the uploaded installer.
type App struct {
	Platform string
	Version  Version
	// Older apps must update before they keep working. Otherwise the minimum version stays as it was: an
	// update that is not forced does not lift an earlier one that was.
	Forced bool
	Notes  string
	// The contents of the installer's .sig file; not for Android.
	Signature string
}

// Phone is the phone app on offer, or nil if there is none.
func (s *Store) Phone() *Release {
	return s.phone.release()
}

// AddAppPart adds data to the uploaded installer, which has offset bytes so far; 0 starts a new upload.
func (s *Store) AddAppPart(offset int64, data []byte) error {
	return s.addPart(appUploadFile, offset, data)
}

// PublishApp offers the uploaded installer. The upload is over afterwards, also if it fails. The platforms of a
// description share one version, so the installers of the others are no longer offered.
func (s *Store) PublishApp(app App) error {
	s.upload.Lock()
	defer s.upload.Unlock()
	uploaded := filepath.Join(s.dir, appUploadFile)
	defer os.Remove(uploaded)
	if _, err := os.Stat(uploaded); err != nil {
		return ErrUploadPart
	}

	on, platform := &s.desktop, Platform{File: "dental-desktop-" + app.Version.String() + "-" + app.Platform + ".exe"}
	if app.Platform == AndroidPlatform {
		on, platform = &s.phone, Platform{File: "dental-android-" + app.Version.String() + ".apk"}
	}
	before := on.release()
	if before != nil && !before.Version.Less(app.Version) {
		return ErrAppNotNewer
	}
	var err error
	if app.Platform == AndroidPlatform {
		platform.SHA256, err = s.checkAPK(uploaded, app.Version, before)
	} else {
		platform.Signature = strings.TrimSpace(app.Signature)
		err = checkInstaller(uploaded, platform.Signature, s.updaterKey, app.Version)
	}
	if err != nil {
		return err
	}

	description := releaseFile{
		Version: app.Version.String(), Notes: app.Notes, PubDate: time.Now().UTC().Format(time.RFC3339),
		Platforms: map[string]Platform{app.Platform: platform},
	}
	if app.Forced {
		description.MinimumVersion = app.Version.String()
	} else if before != nil && before.MinimumVersion != (Version{}) {
		description.MinimumVersion = before.MinimumVersion.String()
	}
	installer := filepath.Join(s.dir, platform.File)
	if err := os.Rename(uploaded, installer); err != nil {
		return err
	}
	if err := writeDescription(on.path, description); err != nil {
		_ = os.Remove(installer)
		return err
	}
	if before != nil {
		for _, p := range before.Platforms {
			if p.File == platform.File {
				continue
			}
			if err := os.Remove(filepath.Join(s.dir, p.File)); err != nil {
				slog.Warn("old installer not removed", "file", p.File, "error", err)
			}
		}
	}
	return on.reload()
}
