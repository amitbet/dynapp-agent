package hosted

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

// TestWasmGuestMediaHelpers runs wasmserver/testdata/mediaguest, which uses
// the Go SDK's FS, Image, WS and Response.File helpers, on the public
// listener.
func TestWasmGuestMediaHelpers(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goTool); err != nil {
		goTool = "go"
	}
	output := filepath.Join(t.TempDir(), "server.wasm")
	command := exec.Command(goTool, "build", "-buildmode=c-shared", "-o", output, "./testdata/mediaguest")
	command.Dir = filepath.Join("..", "..", "wasmserver")
	command.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("building the media guest: %v\n%s", err, out)
	}
	code, _ := os.ReadFile(output)

	manifest := publicManifest(0)
	server := manifest["server"].(map[string]any)
	server["runtime"], server["entry"], server["assets"] = "wasm", "server.wasm", []any{}
	dyner := newFakeDyner(t, manifest, string(code))
	dyner.entry = "server.wasm"
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) { o.CallBudget = 5 * time.Second })
	if _, err := m.Install(context.Background(), "acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	media := t.TempDir()
	if err := os.WriteFile(filepath.Join(media, "poster.png"), testPNG(t, 40, 20), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{media}}); err != nil {
		t.Fatal(err)
	}
	entry, _ := m.Status("acme/notes-server")
	public := fmt.Sprintf("http://127.0.0.1:%d", entry.PublicPort)

	response, body := get(t, public+"/library?outside="+url.QueryEscape(t.TempDir()), nil)
	var library map[string]any
	_ = json.Unmarshal(body, &library)
	if response.StatusCode != 200 || library["entries"].(float64) != 1 || library["head"] != "PNG" || library["width"].(float64) != 40 ||
		library["height"].(float64) != 20 || library["mime"] != "image/png" || library["thumb"].(float64) != 10 || library["public"] != true ||
		library["anonymous"] != true || library["scheme"] != "http" || library["deniedCode"] != "PermissionDenied" {
		t.Fatalf("library %d %s", response.StatusCode, body)
	}
	if response, body := get(t, public+"/poster?p="+url.QueryEscape(filepath.Join(media, "poster.png")), map[string]string{"Range": "bytes=1-3"}); response.StatusCode != 206 ||
		string(body) != "PNG" || response.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("poster %d %q", response.StatusCode, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/socket", entry.PublicPort), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	_ = conn.Write(ctx, websocket.MessageText, []byte("ping"))
	if _, data, err := conn.Read(ctx); err != nil || string(data) != "go:ping" {
		t.Fatalf("ws reply %q %v", data, err)
	}
	if _, body := get(t, public+"/notify", nil); string(body) != `{"n":1}` {
		t.Fatalf("notify %s", body)
	}
	if _, data, err := conn.Read(ctx); err != nil || string(data) != "notified" {
		t.Fatalf("ws.send %q %v", data, err)
	}
}
