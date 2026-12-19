package hosted

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

const authenticatedWSSource = `
globalThis.server = {
  handle(req, ctx) {
    if (req.path === "/push") { for (const id of host.ws.list()) host.ws.send(id, "push"); return { json: { n: host.ws.list().length } }; }
    return { json: { path: req.path } };
  },
  websocket(event) {
    if (event.event === "open") {
      if (event.req.query.deny === "1") return { accept: false };
      return { accept: true, send: [JSON.stringify({ sub: event.ctx.user && event.ctx.user.sub, public: !!event.ctx.public,
        auth: event.req.headers.authorization || null })] };
    }
    if (event.event === "message") return { send: ["echo:" + event.text] };
    return null;
  },
};`

// server.websocket upgrades on the serverkit-authenticated listener, with
// the DynApp token checked before the guest sees the open event.
func TestAuthenticatedListenerWebSockets(t *testing.T) {
	manifest := notesManifest()
	manifest["server"].(map[string]any)["websocket"] = []any{"/live", "/rooms/*"}
	dyner := newFakeDyner(t, manifest, authenticatedWSSource)
	m := newTestManager(t, dyner, t.TempDir(), nil)
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	if entry.PublicPort != 0 {
		t.Fatalf("server.websocket must not open a public listener: %d", entry.PublicPort)
	}
	base := fmt.Sprintf("ws://127.0.0.1:%d", entry.Port)
	token := dyner.token(t, entry.InstanceID, "acme/notes", "u1")
	bearer := &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, response, err := websocket.Dial(ctx, base+"/live", nil); err == nil || response == nil || response.StatusCode != 401 {
		t.Fatalf("without a token: %v %v", response, err)
	}
	other := &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + dyner.token(t, "other", "acme/notes", "u1")}}}
	if _, response, err := websocket.Dial(ctx, base+"/live", other); err == nil || response == nil || response.StatusCode != 401 {
		t.Fatalf("token for another server: %v %v", response, err)
	}

	conn, _, err := websocket.Dial(ctx, base+"/live", bearer)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var open map[string]any
	if json.Unmarshal(data, &open) != nil || open["sub"] != "u1" || open["public"] != false || open["auth"] != nil {
		t.Fatalf("open event saw %s", data)
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := conn.Read(ctx); err != nil || string(data) != "echo:hi" {
		t.Fatalf("echo %q %v", data, err)
	}
	// host.ws reaches connections from either listener.
	if response, body := get(t, fmt.Sprintf("http://127.0.0.1:%d/push", entry.Port), map[string]string{"Authorization": "Bearer " + token}); response.StatusCode != 200 || !strings.Contains(string(body), `"n":1`) {
		t.Fatalf("push %d %s", response.StatusCode, body)
	}
	if _, data, err := conn.Read(ctx); err != nil || string(data) != "push" {
		t.Fatalf("pushed frame %q %v", data, err)
	}

	// A prefix pattern; a refusal answers 403 before the upgrade.
	if extra, _, err := websocket.Dial(ctx, base+"/rooms/a", bearer); err != nil {
		t.Fatal(err)
	} else {
		extra.Close(websocket.StatusNormalClosure, "")
	}
	if _, response, err := websocket.Dial(ctx, base+"/live?deny=1", bearer); err == nil || response == nil || response.StatusCode != 403 {
		t.Fatalf("refused: %v %v", response, err)
	}
	cross := &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}, "Origin": {"https://evil.example"}}}
	if _, response, err := websocket.Dial(ctx, base+"/live", cross); err == nil || response == nil || response.StatusCode != 403 {
		t.Fatalf("cross-origin: %v %v", response, err)
	}
	// An undeclared path is an ordinary request.
	if _, response, err := websocket.Dial(ctx, base+"/other", bearer); err == nil || response == nil || response.StatusCode == http.StatusSwitchingProtocols {
		t.Fatalf("undeclared path upgraded: %v %v", response, err)
	}

	// Stopping the server closes the connection with 1001.
	if _, err := m.StopServer("acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("after stop: %v", err)
	}
}

func TestServerWebSocketPathsValidation(t *testing.T) {
	for _, paths := range [][]any{{"/v1/assistant"}, {"/v1/assistant/x"}, {"/health"}, {"relative"}, {"/a", "/a"}} {
		spec := &Spec{}
		if err := spec.parsePublic(map[string]any{"websocket": paths}); err == nil {
			t.Fatalf("server.websocket %v accepted", paths)
		}
	}
	spec := &Spec{}
	if err := spec.parsePublic(map[string]any{"websocket": []any{"/live", "/rooms/*"}}); err != nil || !spec.webSocketPath("/rooms/x", false) || spec.webSocketPath("/rooms/x", true) || !spec.hasWebSockets() {
		t.Fatalf("valid paths: %v %+v", err, spec)
	}
}
