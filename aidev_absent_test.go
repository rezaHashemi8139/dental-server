package main

import (
	"bytes"
	"go/build"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The trial's commands are only in builds with the tag aidev: no file of a usual build knows them.
func TestAiDevCommandsNeedTheTag(t *testing.T) {
	usual, tagged := build.Default, build.Default
	usual.BuildTags, tagged.BuildTags = nil, []string{"aidev"}
	found := 0
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Contains(bytes.ToLower(data), []byte("aidev")) && !bytes.Contains(data, []byte("ai-dev")) {
			return nil
		}
		found++
		dir, name := filepath.Split(path)
		if dir == "" {
			dir = "."
		}
		if in, err := usual.MatchFile(dir, name); err != nil || in {
			t.Errorf("%s is part of a usual build (%v)", path, err)
		}
		if in, err := tagged.MatchFile(dir, name); err != nil || !in {
			t.Errorf("%s is not part of a build with the tag (%v)", path, err)
		}
		return nil
	})
	if err != nil || found != 2 {
		t.Errorf("%d files with the commands, want 2 (%v)", found, err)
	}
}
