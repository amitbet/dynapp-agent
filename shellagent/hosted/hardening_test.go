package hosted

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Finding 1: a package cannot grant itself folders.
func TestPathsDefaultsAreRejected(t *testing.T) {
	for _, value := range []any{[]any{"/"}, []any{"/media"}} {
		_, err := parseConfigField(map[string]any{"key": "folders", "type": "paths", "label": "Folders", "default": value})
		if err == nil {
			t.Errorf("default %v accepted", value)
		}
	}
	if _, err := parseConfigField(map[string]any{"key": "folders", "type": "paths", "label": "Folders", "default": []any{}}); err != nil {
		t.Fatalf("an empty default must stay valid: %v", err)
	}
	// A spec built without validation (an old install record) still grants
	// nothing until the owner stores folders.
	spec := &Spec{Permissions: []Permission{{Permission: PermFiles, ConfigKey: "folders"}},
		Config: []ConfigField{{Key: "folders", Type: "paths", Label: "Folders", Default: []string{t.TempDir()}}}}
	h := &hostAPI{spec: spec, config: func() map[string]any { return effectiveConfig(spec.Config, map[string]any{}) }}
	if roots := h.fileRoots(); len(roots) != 0 {
		t.Fatalf("default folders granted: %v", roots)
	}
}

func TestPathsDefaultsBlockInstallAndAutoUpdate(t *testing.T) {
	withDefault := func(dir string) map[string]any {
		manifest := mediaManifest()
		server := manifest["server"].(map[string]any)
		server["config"] = []any{map[string]any{"key": "mediaFolders", "type": "paths", "label": "Media folders", "default": []any{dir}}}
		return manifest
	}
	dyner := newFakeDyner(t, withDefault("/"), mediaSource)
	m := newTestManager(t, dyner, t.TempDir(), nil)
	if _, err := m.Install(context.Background(), "acme/notes-server"); err == nil || !strings.Contains(err.Error(), "default") {
		t.Fatalf("install with a folder default: %v", err)
	}
	dyner.manifest = mediaManifest()
	if _, err := m.Install(context.Background(), "acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	dyner.mu.Lock()
	dyner.manifest, dyner.revision = withDefault("/"), 2
	dyner.mu.Unlock()
	if updated := m.AutoUpdateAll(context.Background()); len(updated) != 0 {
		t.Fatalf("auto-update applied a folder default: %v", updated)
	}
	if entry, _ := m.Status("acme/notes-server"); entry.RevisionID != "rev_1" {
		t.Fatalf("revision %s", entry.RevisionID)
	}
}

// Finding 5: device, UNC and stream names are refused before any access.
func TestValidateNamespace(t *testing.T) {
	cases := []struct {
		path  string
		roots []string
		ok    bool
	}{
		{`C:\Media\a.mkv`, nil, true},
		{`c:/Media/a.mkv`, nil, true},
		{`\\?\C:\Media\a.mkv`, nil, false},
		{`\\.\PhysicalDrive0`, nil, false},
		{`//./pipe/x`, nil, false},
		{`\??\C:\x`, nil, false},
		{`\\server\share\a.mkv`, nil, false},
		{`\\server\share\a.mkv`, []string{`\\server\share`}, true},
		{`\\server\share\a.mkv:stream`, []string{`\\server\share`}, false},
		{`C:\Media\a.mkv:secret`, nil, false},
		{`C:\Media\a.mkv::$DATA`, nil, false},
		{`C:\Media\CON`, nil, false},
		{`C:\Media\nul.txt`, nil, false},
		{`C:\Media\COM1.mkv`, nil, false},
		{`C:\Media\console.mkv`, nil, true},
		{`Media\a.mkv`, nil, false},
	}
	for _, c := range cases {
		if err := validateNamespace(c.path, c.roots, "windows"); (err == nil) != c.ok {
			t.Errorf("%q (roots %v): %v", c.path, c.roots, err)
		}
	}
	if validateNamespace("/media/a:b.mkv", nil, "linux") != nil || validateNamespace("/a\x00b", nil, "linux") == nil {
		t.Error("unix rules")
	}
}

// Finding 19: drive-qualified and absolute zip entry names are dropped.
func TestArchiveNames(t *testing.T) {
	for name, want := range map[string]string{
		"a/b.js": "a/b.js", "./a.js": "a.js", "C:/x.js": "", "c:x.js": "", `D:\x.js`: "", "/abs.js": "", `\\server\x`: "", "../x": "", "a/../../x": "",
	} {
		if got := cleanArchiveName(name); got != want {
			t.Errorf("%q -> %q, want %q", name, got, want)
		}
	}
}

// Finding 7: the global media process bound.
func TestMediaProcessBound(t *testing.T) {
	held := 0
	for ; held < cap(mediaProcesses); held++ {
		if err := acquireMediaProcess(context.Background(), 50*time.Millisecond); err != nil {
			break
		}
	}
	defer func() {
		for ; held > 0; held-- {
			releaseMediaProcess()
		}
	}()
	if err := acquireMediaProcess(context.Background(), 50*time.Millisecond); err == nil {
		releaseMediaProcess()
		t.Fatal("more media processes than the bound")
	}
	if _, err := runTool(context.Background(), 100*time.Millisecond, 1024, "true", nil); err == nil {
		t.Fatal("runTool ignored the bound")
	}
}
