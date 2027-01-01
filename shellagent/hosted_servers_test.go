package shellagent

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/catalog"
	"github.com/amitbet/dynapp-agent/shellagent/hosted"
)

func TestHostedServersPermissionGating(t *testing.T) {
	for _, method := range []string{"list", "install", "update", "uninstall", "start", "stop", "restart", "setEnabled", "setAutoUpdate", "logs", "settingsPanel", "getConfig", "setConfig", "status",
		"backup", "snapshots", "restore", "readSnapshot", "deleteSnapshot", "beginSnapshotUpload", "writeSnapshotUpload", "finishSnapshotUpload", "cancelSnapshotUpload"} {
		request := message{Type: "rpc", Service: "hostedServers", Method: method, Args: []any{map[string]any{"storeId": "acme/notes-server"}}}
		if required := rpcCapability(request); required != "servers.manage" {
			t.Fatalf("%s requires %q", method, required)
		}
		scoped := scopedServersAuth("127.0.0.1:9100")
		request.auth = scoped
		if sharedScopeError(scoped, request) != errNotShared {
			t.Fatalf("a shared (scoped) socket must not reach hostedServers.%s", method)
		}
		if _, err := (&Server{StateDir: t.TempDir()}).handleHostedServersRPC(context.Background(), request); err == nil || err.Error() != errNotShared {
			t.Fatalf("scoped %s = %v", method, err)
		}
	}
	if !slices.Contains(capabilities(), "servers.manage") {
		t.Fatal("the agent must advertise servers.manage")
	}
	if catalog.Danger("servers.manage") != "very-high" || !catalog.IsDangerous("servers.manage") {
		t.Fatal("servers.manage is a very-high, never-suggested permission")
	}
	if socketAllows(sharedCapabilityCeiling, "servers.manage") {
		t.Fatal("shares can never carry servers.manage")
	}
}

const hostedTestSource = `globalThis.server = { handle(req, ctx) { return { json: { ok: true, user: ctx.user.sub } }; } };`

func hostedTestDyner(t *testing.T) *httptest.Server {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, _ := writer.Create("server.js")
	_, _ = file.Write([]byte(hostedTestSource))
	_ = writer.Close()
	manifest := map[string]any{"schemaVersion": 2, "id": "notes-server", "name": "Notes Server", "version": "0.1.0",
		"server": map[string]any{"entry": "server.js", "provides": []any{map[string]any{"api": "acme/notes", "v": 1}}}}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/apps/acme/notes-server":
			_ = json.NewEncoder(w).Encode(map[string]any{"latestRevision": map[string]any{"id": "rev_1", "version": "0.1.0", "manifest": manifest,
				"runnable_url": srv.URL + "/blob/content.zip"}})
		case "/blob/content.zip":
			_, _ = w.Write(archive.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHostedServersRPCRegistersServer(t *testing.T) {
	dyner := hostedTestDyner(t)
	agent := &Server{StateDir: t.TempDir(), Config: Config{DynerBaseURL: dyner.URL}}
	t.Cleanup(agent.stopHostedServers)
	owner := &socketAuthentication{ok: true, capabilities: []string{"servers.manage"}}
	call := func(method string, args map[string]any) (any, error) {
		return agent.handleHostedServersRPC(context.Background(), message{Type: "rpc", Service: "hostedServers", Method: method, Args: []any{args}, auth: owner})
	}
	result, err := call("install", map[string]any{"storeId": "acme/notes-server"})
	if err != nil {
		t.Fatal(err)
	}
	entry := result.(hosted.Entry)
	if entry.Status != hosted.StatusRunning || entry.Port < 9100 || entry.Port > 9199 {
		t.Fatalf("%+v", entry)
	}
	address := targetKey("127.0.0.1", entry.Port)
	deadline := time.Now().Add(10 * time.Second)
	for {
		list := agent.servers.list()
		if len(list) == 1 && list[0].Address == address && list[0].Source == "hosted" && list[0].InstanceID == entry.InstanceID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the hosted server was not recorded: %+v", list)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !agent.servers.recentlyVerified(address, "http", []ServerAPI{{API: "acme/notes", Min: 1, Max: 1}}) {
		t.Fatal("apps with servers.connect may reach the hosted server")
	}
	listed, err := call("list", nil)
	if err != nil || len(listed.(map[string]any)["servers"].([]hosted.Entry)) != 1 {
		t.Fatalf("%v %v", listed, err)
	}
	if _, err := call("logs", map[string]any{"storeId": "acme/notes-server", "after": float64(0), "limit": float64(10)}); err != nil {
		t.Fatal(err)
	}
	// A backup leaves and comes back through the RPC alone.
	store := func(args map[string]any) map[string]any { args["storeId"] = "acme/notes-server"; return args }
	made, err := call("backup", store(map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := made.(hosted.Snapshot)
	read, err := call("readSnapshot", store(map[string]any{"snapshotId": snapshot.ID, "offset": float64(0), "length": float64(1 << 20)}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = call("deleteSnapshot", store(map[string]any{"snapshotId": snapshot.ID})); err != nil {
		t.Fatal(err)
	}
	begun, err := call("beginSnapshotUpload", store(map[string]any{"size": float64(snapshot.Bytes)}))
	if err != nil {
		t.Fatal(err)
	}
	upload := begun.(map[string]any)["uploadId"]
	if _, err = call("writeSnapshotUpload", store(map[string]any{"uploadId": upload, "offset": float64(0), "base64": read.(hosted.SnapshotChunk).Base64})); err != nil {
		t.Fatal(err)
	}
	if back, err := call("finishSnapshotUpload", store(map[string]any{"uploadId": upload})); err != nil || back != made {
		t.Fatalf("%v %v", back, err)
	}
	if _, err = call("restore", store(map[string]any{"snapshotId": snapshot.ID})); err != nil {
		t.Fatal(err)
	}
	after, err := call("snapshots", store(map[string]any{}))
	if err != nil || len(after.(map[string]any)["snapshots"].([]hosted.Snapshot)) != 2 || after.(map[string]any)["folder"] == "" {
		t.Fatalf("%v %v", after, err)
	}
	if _, err := call("setEnabled", map[string]any{"storeId": "acme/notes-server"}); err == nil {
		t.Fatal("setEnabled needs a boolean")
	}
	if _, err := call("stop", map[string]any{"storeId": "acme/notes-server"}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for len(agent.servers.list()) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("a stopped hosted server must leave the registry")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if result, err := call("uninstall", map[string]any{"storeId": "acme/notes-server", "keepData": false}); err != nil || result.(map[string]any)["ok"] != true {
		t.Fatalf("%v %v", result, err)
	}
	if _, err := call("nope", nil); err == nil {
		t.Fatal("unknown methods fail")
	}
}
