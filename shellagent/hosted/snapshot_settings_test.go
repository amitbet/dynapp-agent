package hosted

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestPortableSettings(t *testing.T) {
	manifest := notesManifest()
	serverSpec := manifest["server"].(map[string]any)
	serverSpec["config"] = append(serverSpec["config"].([]any), map[string]any{"key": "folders", "type": "paths", "label": "Folders"})
	d := newFakeDyner(t, manifest, notesSource)
	install := func() *Manager {
		m := newTestManager(t, d, t.TempDir(), nil)
		if _, err := m.Install(context.Background(), exampleStore); err != nil {
			t.Fatal(err)
		}
		return m
	}
	source, target := install(), install()
	folder := t.TempDir()
	if _, err := source.SetConfig(exampleStore, map[string]any{"greeting": "portable", "apiKey": "source-only", "folders": []string{folder}}); err != nil {
		t.Fatal(err)
	}
	if _, err := target.SetConfig(exampleStore, map[string]any{"greeting": "before", "apiKey": "local"}); err != nil {
		t.Fatal(err)
	}
	snap, err := source.Backup(exampleStore)
	if err != nil || !snap.Settings {
		t.Fatal(snap, err)
	}
	data := readSnapshot(t, source, snap.ID, 65536)
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	h, err := readHeader(z)
	if _, found := h.Settings["apiKey"]; err != nil || found {
		t.Fatal("secret in snapshot or bad header", err)
	}
	received, err := uploadSnapshot(target, data, 65536)
	if err != nil || received != snap {
		t.Fatal(received, err)
	}
	var review SettingsReview
	safety, err := target.RestoreWithSettings(exampleStore, received.ID, &review)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := target.get(exampleStore)
	c := s.config()
	if c["greeting"] != "portable" || c["apiKey"] != "local" || len(c["folders"].([]string)) != 0 || len(review.Suggestions) != 1 || review.Suggestions[0].Key != "folders" {
		t.Fatal("settings were not merged safely", review)
	}
	if _, err = target.Restore(exampleStore, safety.ID); err != nil || s.config()["greeting"] != "before" {
		t.Fatal("safety rollback failed", err)
	}
}

func TestSnapshotSettingsPolicy(t *testing.T) {
	spec := Spec{HTTP: &HTTPSpec{LANConfigKey: "lan"}, Permissions: []Permission{{Permission: PermNet, ConfigKeys: []string{"origin"}}}}
	if spec.portable(ConfigField{Key: "lan"}) || spec.portable(ConfigField{Key: "origin"}) || spec.portable(ConfigField{Type: "secret"}) {
		t.Fatal("authority was portable")
	}
	if validLocalSetting([]string{filepath.Join(t.TempDir(), "absent")}) || validLocalSetting("relative") {
		t.Fatal("invalid path")
	}
}

func TestInterruptedSettingsSwap(t *testing.T) {
	s := &server{dir: t.TempDir()}
	if err := os.Mkdir(filepath.Join(s.dir, "data.previous"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"config.previous", "config.json"} {
		if err := writeConfigFile(filepath.Join(s.dir, file), map[string]any{"value": file}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.recoverSwap(); err != nil {
		t.Fatal(err)
	}
	values, err := readConfigFile(filepath.Join(s.dir, "config.json"))
	if err != nil || values["value"] != "config.previous" {
		t.Fatal(values, err)
	}
}
