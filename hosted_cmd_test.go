package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestHostedImportDBCommand(t *testing.T) {
	state := t.TempDir()
	dir := filepath.Join(state, "hosted-servers", "acme", "photos-server")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	record := map[string]any{"storeId": "acme/photos-server", "version": "1.0.0", "manifest": map[string]any{
		"id": "photos-server", "name": "Photos", "version": "1.0.0",
		"server": map[string]any{"entry": "server.js", "provides": []any{map[string]any{"api": "acme/photos", "v": 1}},
			"permissions": []any{map[string]any{"permission": "server.store", "reason": "Keeps the photo catalog in SQLite.", "databases": []any{"catalog"}}}},
	}}
	data, _ := json.Marshal(record)
	if err := os.WriteFile(filepath.Join(dir, "install.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "index.sqlite3")
	db, err := sql.Open("sqlite", source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t(x); INSERT INTO t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	var stdout, stderr bytes.Buffer
	if code := runHostedCommand([]string{"import-db", "acme/photos-server", "catalog", source}, state, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "databases", "catalog.sqlite")); err != nil || !strings.Contains(stdout.String(), "Imported") {
		t.Fatal(err, stdout.String())
	}
	stderr.Reset()
	if code := runHostedCommand([]string{"import-db", "acme/photos-server", "other", source}, state, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), `does not declare database "other"`) {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if code := runHostedCommand([]string{"import-db", "acme/photos-server", "catalog", source}, state, &stdout, &stderr); code != 1 {
		t.Fatal("overwrote without --replace")
	}
	if code := runHostedCommand([]string{"import-db", "--replace", "acme/photos-server", "catalog", source}, state, &stdout, &stderr); code != 0 {
		t.Fatalf("replace: %s", stderr.String())
	}
	if code := runHostedCommand([]string{"import-db", "acme/photos-server"}, state, &stdout, &stderr); code != 2 {
		t.Fatal("usage")
	}
	if code := runHostedCommand(nil, state, &stdout, &stderr); code != 2 {
		t.Fatal("usage")
	}
}
