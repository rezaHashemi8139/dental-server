package releases

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// The platforms there is an app for. An administrator changes the list in the panel; it is kept in
// PlatformsFileName, and is WindowsPlatform and AndroidPlatform until then. Each platform has a
// description of its release, and so versions, of its own.

// PlatformsFileName is the list in UPDATES_DIR. It is read when the server starts:
//
//	{ "platforms": [{ "key": "linux-x86_64", "name": "Linux", "kind": "desktop", "extension": ".AppImage" }] }
const PlatformsFileName = "platforms.json"

// The platforms that installed apps ask for already.
const (
	WindowsPlatform = "windows-x86_64" // described in release.json
	AndroidPlatform = "android"        // described in phone.json
)

// Kind is how the installers of a platform are checked, and how its apps ask.
type Kind string

const (
	KindDesktop Kind = "desktop" // Tauri's updater: signed installers
	KindAPK     Kind = "apk"     // asks like the phone app
	KindOther   Kind = "other"   // asks like the phone app; any file
)

const maxPlatforms = 50

var (
	// ErrPlatformNotFound: no platform has this key.
	ErrPlatformNotFound = errors.New("no such platform")
	// ErrPlatformKeyTaken: another platform has this key.
	ErrPlatformKeyTaken = errors.New("the platform exists already")
	// ErrPlatformInvalid: the values do not fit together.
	ErrPlatformInvalid = errors.New("not a usable platform")
)

// AppPlatform is a system that there is an app for. Key and Kind never change: installed apps ask with them.
type AppPlatform struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	Kind Kind   `json:"kind"`
	// Of its installers, with the dot.
	Extension string `json:"extension"`
}

type platformsFile struct {
	Platforms []AppPlatform `json:"platforms"`
}

func defaultPlatforms() []AppPlatform {
	return []AppPlatform{
		{Key: WindowsPlatform, Name: "Windows", Kind: KindDesktop, Extension: ".exe"},
		{Key: AndroidPlatform, Name: "Android", Kind: KindAPK, Extension: ".apk"},
	}
}

var (
	keyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	// {target}-{arch}: the updater plugin asks with both.
	desktopKeyPattern = regexp.MustCompile(`^[a-z0-9_]+-[a-z0-9_]+$`)
	extensionPattern  = regexp.MustCompile(`^(\.[A-Za-z0-9]{1,10}){1,3}$`)
)

func (p AppPlatform) check() error {
	invalid := func(what string) error { return fmt.Errorf("%w: %s", ErrPlatformInvalid, what) }
	if !keyPattern.MatchString(p.Key) {
		return invalid("key")
	}
	if n := utf8.RuneCountInString(p.Name); n < 1 || n > 60 || strings.TrimSpace(p.Name) != p.Name {
		return invalid("name")
	}
	if !extensionPattern.MatchString(p.Extension) {
		return invalid("extension")
	}
	switch p.Kind {
	case KindDesktop:
		// "phone" is the path of the others (handler.go).
		if !desktopKeyPattern.MatchString(p.Key) || strings.HasPrefix(p.Key, "phone-") {
			return invalid("the key of a desktop system is its name and processor")
		}
	case KindAPK:
		if p.Extension != ".apk" {
			return invalid("extension")
		}
	case KindOther:
	default:
		return invalid("kind")
	}
	for _, known := range defaultPlatforms() {
		if p.Key == known.Key && p.Kind != known.Kind {
			return invalid("the installed apps with this key are of another kind")
		}
	}
	return nil
}

// description is the name of the file that describes the release of the platform.
func (p AppPlatform) description() string {
	switch p.Key {
	case WindowsPlatform:
		return FileName
	case AndroidPlatform:
		return PhoneFileName
	}
	return "app-" + p.Key + ".json"
}

// installer is the name of the platform's installer of a version.
func (p AppPlatform) installer(version Version) string {
	if p.Kind == KindDesktop {
		return "dental-desktop-" + version.String() + "-" + p.Key + p.Extension
	}
	return "dental-" + p.Key + "-" + version.String() + p.Extension
}

// platform is a platform with its release.
type platform struct {
	AppPlatform
	*offer
}

func (s *Store) newPlatform(p AppPlatform) platform {
	check := checkHash
	if p.Kind == KindDesktop {
		check = checkSignature
	}
	return platform{p, &offer{path: filepath.Join(s.dir, p.description()), check: check}}
}

// readPlatforms reads the list, and the release of every platform.
func (s *Store) readPlatforms() error {
	list := platformsFile{Platforms: defaultPlatforms()}
	content, err := os.ReadFile(filepath.Join(s.dir, PlatformsFileName))
	if err == nil {
		list = platformsFile{}
		err = json.Unmarshal(content, &list)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", PlatformsFileName, err)
	}
	for _, p := range list.Platforms {
		err := p.check()
		if _, taken := s.platform(p.Key); taken {
			err = ErrPlatformKeyTaken
		}
		if err != nil {
			return fmt.Errorf("%s: %q: %w", PlatformsFileName, p.Key, err)
		}
		added := s.newPlatform(p)
		if err := added.reload(); err != nil {
			return fmt.Errorf("%s: %w", added.path, err)
		}
		s.platforms = append(s.platforms, added)
	}
	return nil
}

// list is the platforms now; nobody changes the slice.
func (s *Store) list() []platform {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.platforms
}

func (s *Store) platform(key string) (platform, bool) {
	list := s.list()
	i := slices.IndexFunc(list, func(p platform) bool { return p.Key == key })
	if i < 0 {
		return platform{}, false
	}
	return list[i], true
}

// save makes list the platforms, first in the file.
func (s *Store) save(list []platform) error {
	content := platformsFile{Platforms: []AppPlatform{}}
	for _, p := range list {
		content.Platforms = append(content.Platforms, p.AppPlatform)
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	if err := writeDescription(filepath.Join(s.dir, PlatformsFileName), content); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.platforms = list
	return nil
}

// Platforms are all platforms, in the order they were added.
func (s *Store) Platforms() []AppPlatform {
	var out []AppPlatform
	for _, p := range s.list() {
		out = append(out, p.AppPlatform)
	}
	return out
}

// AddPlatform adds a platform. A description that was copied to UPDATES_DIR for it before counts.
func (s *Store) AddPlatform(p AppPlatform) error {
	if err := p.check(); err != nil {
		return err
	}
	s.upload.Lock()
	defer s.upload.Unlock()
	if _, taken := s.platform(p.Key); taken {
		return ErrPlatformKeyTaken
	}
	list := s.list()
	if len(list) >= maxPlatforms {
		return fmt.Errorf("%w: there are %d already", ErrPlatformInvalid, maxPlatforms)
	}
	return s.save(append(slices.Clone(list), s.newPlatform(p)))
}

// ChangePlatform sets the name and the extension of the platform.
func (s *Store) ChangePlatform(key, name, extension string) (AppPlatform, error) {
	s.upload.Lock()
	defer s.upload.Unlock()
	list := slices.Clone(s.list())
	i := slices.IndexFunc(list, func(p platform) bool { return p.Key == key })
	if i < 0 {
		return AppPlatform{}, ErrPlatformNotFound
	}
	list[i].Name, list[i].Extension = name, extension
	if err := list[i].AppPlatform.check(); err != nil {
		return AppPlatform{}, err
	}
	return list[i].AppPlatform, s.save(list)
}

// RemovePlatform removes the platform and withdraws its release. The description goes first: if the rest
// fails, no release is left that would come back with a new platform of the same key.
func (s *Store) RemovePlatform(key string) error {
	s.upload.Lock()
	defer s.upload.Unlock()
	p, ok := s.platform(key)
	if !ok {
		return ErrPlatformNotFound
	}
	before := p.release()
	if err := os.Remove(p.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := s.save(slices.DeleteFunc(slices.Clone(s.list()), func(p platform) bool { return p.Key == key })); err != nil {
		return err
	}
	s.removeInstallers(before)
	return nil
}
