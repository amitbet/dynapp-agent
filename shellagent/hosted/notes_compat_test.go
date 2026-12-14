package hosted

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestNotesServerPackage runs the real Notes Server from a DynApp checkout
// through install, the QuickJS sandbox and the loopback HTTP surface. Set
// DYNAPP_NOTES_SERVER_DIR to apps/notes-server (it reads app.json and
// src/server.js); without it the test is skipped.
func TestNotesServerPackage(t *testing.T) {
	dir := os.Getenv("DYNAPP_NOTES_SERVER_DIR")
	if dir == "" {
		t.Skip("set DYNAPP_NOTES_SERVER_DIR to a DynApp apps/notes-server checkout")
	}
	manifestData, err := os.ReadFile(filepath.Join(dir, "app.json"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(dir, "src", "server.js"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		t.Fatal(err)
	}
	dyner := newFakeDyner(t, manifest, string(source))
	assistants := make(chan AssistantOptions, 1)
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) {
		o.CallBudget = 10 * time.Second
		o.SecretScanner = fakeScanner{}
		o.AssistantFactory = func(options AssistantOptions) (http.Handler, io.Closer, error) {
			assistants <- options
			return http.NotFoundHandler(), io.NopCloser(nil), nil
		}
	})
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Status != StatusRunning {
		t.Fatalf("%+v", entry)
	}
	api := manifest["server"].(map[string]any)["provides"].([]any)[0].(map[string]any)["api"].(string)
	base := fmt.Sprintf("http://127.0.0.1:%d", entry.Port)
	token := dyner.token(t, entry.InstanceID, api, "u1")
	request := func(method, path, contentType string, body string) (int, map[string]any) {
		t.Helper()
		status, _, data := doRequest(t, method, base+path, token, contentType, []byte(body))
		var decoded map[string]any
		_ = json.Unmarshal(data, &decoded)
		if status >= 500 {
			t.Fatalf("%s %s = %d %s", method, path, status, data)
		}
		return status, decoded
	}

	status, created := request("POST", "/v1/notes", "application/json", `{"text":"Buy milk and bread\n* call the plumber","tags":["home"]}`)
	if status != 200 && status != 201 {
		t.Fatalf("create %d %v", status, created)
	}
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatalf("create %v", created)
	}
	if status, note := request("GET", "/v1/notes/"+id, "", ""); status != 200 || !strings.Contains(fmt.Sprint(note["text"]), "milk") {
		t.Fatalf("read %d %v", status, note)
	}
	if status, list := request("GET", "/v1/notes?limit=10", "", ""); status != 200 || len(list["notes"].([]any)) != 1 {
		t.Fatalf("list %d %v", status, list)
	}
	if status, found := request("GET", "/v1/search?q=plumber", "", ""); status != 200 || len(found["notes"].([]any)) != 1 {
		t.Fatalf("search %d %v", status, found)
	}
	if status, tags := request("GET", "/v1/tags", "", ""); status != 200 || !strings.Contains(fmt.Sprint(tags["tags"]), "home") {
		t.Fatalf("tags %d %v", status, tags)
	}
	if status, updated := request("PUT", "/v1/notes/"+id, "application/json", `{"pinned":true}`); status != 200 || updated["pinned"] != true {
		t.Fatalf("update %d %v", status, updated)
	}
	if status, prefs := request("PUT", "/v1/preferences", "application/json", `{"preferences":{"theme":"dark"}}`); status != 200 {
		t.Fatalf("preferences %d %v", status, prefs)
	}
	if status, vault := request("GET", "/v1/vault", "", ""); status != 200 {
		t.Fatalf("vault %d %v", status, vault)
	}
	other := dyner.token(t, entry.InstanceID, api, "u2")
	if status, _, data := doRequest(t, "GET", base+"/v1/notes/"+id, other, "", nil); status != 404 && status != 403 {
		t.Fatalf("another user's note = %d %s", status, data)
	}
	if status, removed := request("DELETE", "/v1/notes/"+id, "", ""); status != 200 {
		t.Fatalf("delete %d %v", status, removed)
	}

	select {
	case options := <-assistants:
		tools := options.Runner.Tools()
		names := []string{}
		for _, tool := range tools {
			names = append(names, tool.Name)
		}
		if !strings.Contains(strings.Join(names, ","), "search_notes") {
			t.Fatalf("tools %v", names)
		}
		result, err := options.Runner.Call(context.Background(), AssistantIdentity{Sub: "u1"}, "list_tags", json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("list_tags %v", err)
		}
		t.Logf("list_tags: %s", result)
	default:
		t.Log("the package declares no server.agent; assistant not checked")
	}
	status, _, data := doRequest(t, "GET", base+"/health", "", "", nil)
	if status != 200 || !strings.Contains(string(data), `"hosted":true`) {
		t.Fatalf("health %d %s", status, data)
	}
}
