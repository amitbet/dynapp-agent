package fs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestTreeBundleRoundTrip(t *testing.T) {
	source := t.TempDir()
	for _, dir := range []string{".git", "bin", "empty"} {
		if err := os.Mkdir(filepath.Join(source, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{".git/config": "[core]\n", "bin/run": "#!/bin/sh\n"} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(filepath.Join(source, "bin/run"), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	const externalLink = "../outside"
	haveSymlink := os.Symlink(externalLink, filepath.Join(source, "link")) == nil
	archive, err := prepareTreeBundle(source)
	if err != nil {
		t.Fatal(err)
	}
	bundle := archive["path"].(string)
	t.Cleanup(func() { _ = os.Remove(bundle) })
	target := filepath.Join(t.TempDir(), "Git Checkout")
	if err := expandTreeBundle(bundle, target); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{".git/config": "[core]\n", "bin/run": "#!/bin/sh\n"} {
		if got, err := os.ReadFile(filepath.Join(target, name)); err != nil || string(got) != want {
			t.Fatalf("copied %s = %q, %v", name, got, err)
		}
	}
	info, err := os.Stat(filepath.Join(target, "bin/run"))
	if err != nil || !info.ModTime().Equal(stamp) || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o755) {
		t.Fatalf("executable metadata = %v, %v", info, err)
	}
	if entries, err := os.ReadDir(filepath.Join(target, "empty")); err != nil || len(entries) != 0 {
		t.Fatalf("empty directory = %v, %v", entries, err)
	}
	if haveSymlink {
		if got, err := os.Readlink(filepath.Join(target, "link")); err != nil || got != externalLink {
			t.Fatalf("symlink = %q, %v", got, err)
		}
	}
	existing := filepath.Join(t.TempDir(), "existing")
	if err := os.Mkdir(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := expandTreeBundle(bundle, existing); err == nil {
		t.Fatal("archive replaced an existing directory")
	}
	if entries, err := os.ReadDir(existing); err != nil || len(entries) != 0 {
		t.Fatalf("existing directory changed: %v, %v", entries, err)
	}
}

func TestTreeBundleRejectsEscapingAndCorruptArchives(t *testing.T) {
	for _, header := range []*tar.Header{
		{Name: "../escaped", Typeflag: tar.TypeReg},
		{Name: "link/file", Typeflag: tar.TypeReg},
		{Name: "safe", Typeflag: tar.TypeReg},
	} {
		t.Run(header.Name, func(t *testing.T) {
			var buffer bytes.Buffer
			gzipWriter := gzip.NewWriter(&buffer)
			tarWriter := tar.NewWriter(gzipWriter)
			if header.Name == "link/file" {
				if err := tarWriter.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: ".."}); err != nil {
					t.Fatal(err)
				}
			}
			if err := tarWriter.WriteHeader(header); err != nil {
				t.Fatal(err)
			}
			if err := tarWriter.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gzipWriter.Close(); err != nil {
				t.Fatal(err)
			}
			payload := buffer.Bytes()
			if header.Name == "safe" {
				payload[len(payload)-8] ^= 1 // corrupt the gzip checksum
			}
			parent := t.TempDir()
			bundle := filepath.Join(parent, "bundle")
			if err := os.WriteFile(bundle, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := expandTreeBundle(bundle, filepath.Join(parent, "target")); err == nil {
				t.Fatal("invalid bundle was accepted")
			}
			if entries, err := os.ReadDir(parent); err != nil || len(entries) != 1 || entries[0].Name() != "bundle" {
				t.Fatalf("invalid bundle left files behind: %v, %v", entries, err)
			}
		})
	}
}
