//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/amitbet/dynapp-agent/shellagent"
)

func TestCopyCompanionFilesInstallsLibraryAndLicenses(t *testing.T) {
	source, target := t.TempDir(), t.TempDir()
	library := shellagent.CompanionLibraryName()
	files := map[string]string{
		library:                  "dll",
		"THIRD-PARTY-NOTICES.md": "notices",
		filepath.Join("licenses", "libjpeg-turbo", "LICENSE.md"): "license",
	}
	for name, data := range files {
		path := filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(target, library), []byte("old dll"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyCompanionFiles(source, target); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		got, err := os.ReadFile(filepath.Join(target, name))
		if err != nil || string(got) != data {
			t.Fatalf("%s = %q, %v; want %q", name, got, err, data)
		}
	}
}

func TestCopyCompanionFilesWithBareExecutable(t *testing.T) {
	target := t.TempDir()
	if err := copyCompanionFiles(t.TempDir(), target); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatalf("copied files from an empty folder: %v", entries)
	}
}
