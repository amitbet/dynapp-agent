package hosted

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amitbet/dynapp-agent/serverkit"
)

var b64url = base64.RawURLEncoding

// fakeDyner serves the app detail, the runnable archive and the JWKS of a
// test token issuer.
type fakeDyner struct {
	t        *testing.T
	srv      *httptest.Server
	blobs    *httptest.Server
	key      *ecdsa.PrivateKey
	mu       sync.Mutex
	revision int
	source   string
	manifest map[string]any
	corrupt  bool
	noZip    bool
	details  atomic.Int32
	// entry is the server entry file name; empty means server.js.
	entry string
	// files are extra published content files (server.assets archives).
	files map[string][]byte
}

func (d *fakeDyner) entryName() string {
	if d.entry == "" {
		return "server.js"
	}
	return d.entry
}

func newFakeDyner(t *testing.T, manifest map[string]any, source string) *fakeDyner {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	d := &fakeDyner{t: t, key: key, revision: 1, source: source, manifest: manifest}
	d.srv = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(d.srv.Close)
	// Content archives live on another origin, like blob storage.
	d.blobs = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(d.blobs.Close)
	return d
}

func (d *fakeDyner) archive() []byte {
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	file, _ := writer.Create(d.entryName())
	_, _ = file.Write([]byte(d.source))
	icon, _ := writer.Create("icon.svg")
	_, _ = icon.Write([]byte("<svg/>"))
	for name, data := range d.files {
		extra, _ := writer.Create(name)
		_, _ = extra.Write(data)
	}
	_ = writer.Close()
	return buffer.Bytes()
}

func (d *fakeDyner) serve(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case r.URL.Path == "/.well-known/jwks.json":
		jwk := serverkit.PublicJWK(&d.key.PublicKey)
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"kty": jwk.Kty, "crv": jwk.Crv, "x": jwk.X, "y": jwk.Y, "kid": "k1", "alg": "ES256", "use": "sig"}}})
	case r.URL.Path == "/api/v1/apps/acme/notes-server":
		if r.Header.Get("Authorization") != "Bearer acct" && r.Header.Get("Authorization") != "" {
			d.t.Error("unexpected Dyner authorization")
		}
		d.details.Add(1)
		archive := d.archive()
		sum := sha256.Sum256(archive)
		expected := hex.EncodeToString(sum[:])
		if d.corrupt {
			expected = strings.Repeat("0", 64)
		}
		revision := map[string]any{"id": fmt.Sprintf("rev_%d", d.revision), "version": fmt.Sprintf("0.%d.0", d.revision), "manifest": d.manifest}
		if !d.noZip {
			revision["runnable_url"] = d.blobs.URL + fmt.Sprintf("/blob/rev_%d/content.zip", d.revision)
			revision["runnable_sha256"] = expected
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"app": map[string]any{"id": "acme/notes-server"}, "latestRevision": revision, "revisions": []any{revision}})
	case strings.HasPrefix(r.URL.Path, "/blob/"):
		if r.Header.Get("Authorization") != "" {
			d.t.Error("the account token must not leave the Dyner origin")
		}
		_, _ = w.Write(d.archive())
	case strings.HasPrefix(r.URL.Path, "/api/v1/client/apps/acme/notes-server/content/"):
		if strings.HasSuffix(r.URL.Path, "/"+d.entryName()) {
			_, _ = io.WriteString(w, d.source)
			return
		}
		for name, data := range d.files {
			if strings.HasSuffix(r.URL.Path, "/"+name) {
				_, _ = w.Write(data)
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (d *fakeDyner) token(t *testing.T, instanceID, api, sub string) string {
	t.Helper()
	return d.tokenWith(t, instanceID, api, sub, nil)
}

// tokenWith mints an identity token with extra claims (auth_time, amr).
func (d *fakeDyner) tokenWith(t *testing.T, instanceID, api, sub string, extra map[string]any) string {
	t.Helper()
	now := time.Now().Unix()
	header, _ := json.Marshal(map[string]any{"alg": "ES256", "typ": "JWT", "kid": "k1"})
	fields := map[string]any{"iss": d.srv.URL, "sub": sub, "email": sub + "@example.com", "name": "User " + sub,
		"app": "acme/notes", "aud": "dynapp:server/" + instanceID, "api": api, "role": "owner", "iat": now, "nbf": now, "exp": now + 300}
	for key, value := range extra {
		fields[key] = value
	}
	claims, _ := json.Marshal(fields)
	input := b64url.EncodeToString(header) + "." + b64url.EncodeToString(claims)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, d.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return input + "." + b64url.EncodeToString(signature)
}

func notesManifest(extraPermissions ...any) map[string]any {
	permissions := []any{
		map[string]any{"permission": "server.store", "reason": "Keeps your notes in a private database."},
		map[string]any{"permission": "server.blobs", "reason": "Stores photos attached to notes.", "quotaMB": float64(16)},
	}
	permissions = append(permissions, extraPermissions...)
	return map[string]any{
		"schemaVersion": float64(2), "id": "notes-server", "name": "Notes Server", "icon": "icon.svg", "version": "0.1.0",
		"server": map[string]any{
			"entry":       "server.js",
			"provides":    []any{map[string]any{"api": "acme/notes", "v": float64(1)}},
			"apps":        []any{"acme/notes"},
			"permissions": permissions,
			"config": []any{
				map[string]any{"key": "greeting", "type": "string", "default": "hello", "label": "Greeting"},
				map[string]any{"key": "apiKey", "type": "secret", "label": "API key"},
				map[string]any{"key": "mode", "type": "enum", "values": []any{"fast", "slow"}, "default": "fast", "label": "Mode"},
			},
		},
	}
}

const notesSource = `
let started = 0;
globalThis.server = {
  onInstall() { host.db.exec("create table if not exists notes(id integer primary key, owner text, text text)"); host.log("info", "installed hook"); },
  onStart() { started++; },
  handle(req, ctx) {
    if (req.path === "/v1/notes" && req.method === "POST") {
      const note = JSON.parse(req.body);
      const r = host.db.exec("insert into notes(owner, text) values (?, ?)", [ctx.user.sub, note.text]);
      return { status: 201, json: { id: r.lastInsertRowid } };
    }
    if (req.path === "/v1/notes") {
      return { json: { notes: host.db.query("select id, text from notes where owner = ?", [ctx.user.sub]), started, api: ctx.api,
        cfg: host.config.get(), q: req.query.q || null, auth: req.headers.authorization || null } };
    }
    if (req.path === "/v1/echo") {
      return { status: 200, headers: { "content-type": "audio/ogg", "x-len": String((req.bodyBase64 || "").length) }, bodyBase64: req.bodyBase64 };
    }
    if (req.path === "/v1/whoami") { return { json: ctx.user }; }
    if (req.path === "/v1/spin") { while (true) {} }
    if (req.path === "/v1/throw") { throw new Error("boom"); }
    return { status: 404, json: { error: "not found" } };
  },
};`

func freePortRange(t *testing.T, count int) (int, int) {
	t.Helper()
	for attempt := 0; attempt < 50; attempt++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		base := listener.Addr().(*net.TCPAddr).Port
		_ = listener.Close()
		if base+count > 65000 {
			continue
		}
		ok := true
		for port := base; port < base+count; port++ {
			l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				ok = false
				break
			}
			_ = l.Close()
		}
		if ok {
			return base, base + count - 1
		}
	}
	t.Fatal("no free port range")
	return 0, 0
}

func newTestManager(t *testing.T, dyner *fakeDyner, stateDir string, extra func(*Options)) *Manager {
	t.Helper()
	low, high := freePortRange(t, 4)
	opts := Options{StateDir: stateDir, DynerBaseURL: func() string { return dyner.srv.URL }, AccountToken: func() string { return "acct" },
		PortLow: low, PortHigh: high, CallBudget: 500 * time.Millisecond}
	if extra != nil {
		extra(&opts)
	}
	m := NewManager(opts)
	m.Start()
	t.Cleanup(m.Close)
	return m
}

func doRequest(t *testing.T, method, url, token, contentType string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	request, _ := http.NewRequest(method, url, bytes.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return response.StatusCode, response.Header, data
}

func TestManagerInstallServeUpdateUninstall(t *testing.T) {
	dyner := newFakeDyner(t, notesManifest(), notesSource)
	stateDir := t.TempDir()
	var runningMu sync.Mutex
	running := map[string]int{}
	m := newTestManager(t, dyner, stateDir, func(o *Options) {
		o.OnRunning = func(id string, port int) { runningMu.Lock(); running[id] = port; runningMu.Unlock() }
		o.OnStopped = func(id string, port int) { runningMu.Lock(); delete(running, id); runningMu.Unlock() }
	})
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Status != StatusRunning || entry.Version != "0.1.0" || entry.RevisionID != "rev_1" || len(entry.InstanceID) != 43 || entry.Name != "Notes Server" ||
		!strings.HasSuffix(entry.Icon, "/api/v1/client/apps/acme/notes-server/content/rev_1/icon.svg") || !entry.Enabled {
		t.Fatalf("%+v", entry)
	}
	if _, err := m.Install(context.Background(), "acme/notes-server"); err == nil {
		t.Fatal("a second install must fail")
	}
	dir := filepath.Join(stateDir, "hosted-servers", "acme", "notes-server")
	for _, name := range []string{"install.json", "code/server.js", "data/dynapp-server-key.pem", "logs/server.log"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name))); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", entry.Port)

	// Unauthenticated endpoints.
	status, _, body := doRequest(t, "GET", base+"/health", "", "", nil)
	var health map[string]any
	_ = json.Unmarshal(body, &health)
	if status != 200 || health["instanceId"] != entry.InstanceID || health["features"].(map[string]any)["hosted"] != true {
		t.Fatalf("health %d %s", status, body)
	}
	status, _, body = doRequest(t, "GET", base+serverkit.DescriptorPath, "", "", nil)
	if status != 200 || !strings.Contains(string(body), `"acme/notes"`) {
		t.Fatalf("descriptor %d %s", status, body)
	}
	if status, _, _ = doRequest(t, "GET", base+"/v1/notes", "", "", nil); status != 401 {
		t.Fatalf("no token = %d", status)
	}
	if status, _, _ = doRequest(t, "GET", base+"/v1/notes", dyner.token(t, "wrong", "acme/notes", "u1"), "", nil); status != 401 {
		t.Fatalf("wrong audience = %d", status)
	}

	token := dyner.token(t, entry.InstanceID, "acme/notes", "u1")
	status, _, body = doRequest(t, "POST", base+"/v1/notes", token, "application/json", []byte(`{"text":"hello world"}`))
	if status != 201 || !strings.Contains(string(body), `"id":1`) {
		t.Fatalf("create %d %s", status, body)
	}
	status, _, body = doRequest(t, "GET", base+"/v1/notes?q=abc", token, "", nil)
	var list map[string]any
	_ = json.Unmarshal(body, &list)
	if status != 200 || len(list["notes"].([]any)) != 1 || list["started"].(float64) != 1 || list["api"] != "acme/notes" || list["q"] != "abc" || list["auth"] != nil {
		t.Fatalf("list %d %s", status, body)
	}
	if cfg := list["cfg"].(map[string]any); cfg["greeting"] != "hello" || cfg["mode"] != "fast" || cfg["apiKey"] != "" {
		t.Fatalf("cfg %v", cfg)
	}
	// ctx.user carries step-up proof only when the token has it.
	_, _, body = doRequest(t, "GET", base+"/v1/whoami", token, "", nil)
	if !strings.Contains(string(body), `"authTime":null`) || !strings.Contains(string(body), `"amr":[]`) || !strings.Contains(string(body), `"role":"owner"`) {
		t.Fatalf("whoami %s", body)
	}
	authTime := time.Now().Add(-time.Minute).Unix()
	stepUp := dyner.tokenWith(t, entry.InstanceID, "acme/notes", "u1", map[string]any{"auth_time": authTime, "amr": []string{"google"}})
	_, _, body = doRequest(t, "GET", base+"/v1/whoami", stepUp, "", nil)
	if !strings.Contains(string(body), fmt.Sprintf(`"authTime":%d`, authTime*1000)) || !strings.Contains(string(body), `"amr":["google"]`) {
		t.Fatalf("whoami step-up %s", body)
	}
	// Other users see their own data only.
	_, _, body = doRequest(t, "GET", base+"/v1/notes", dyner.token(t, entry.InstanceID, "acme/notes", "u2"), "", nil)
	if !strings.Contains(string(body), `"notes":[]`) {
		t.Fatalf("u2 sees %s", body)
	}
	// Binary bodies cross as base64.
	audio := []byte{0, 1, 2, 255, 254}
	status, header, body := doRequest(t, "POST", base+"/v1/echo", token, "audio/ogg", audio)
	if status != 200 || !bytes.Equal(body, audio) || header.Get("Content-Type") != "audio/ogg" || header.Get("X-Len") != "8" {
		t.Fatalf("echo %d %v %v", status, body, header)
	}
	if status, _, _ = doRequest(t, "POST", base+"/v1/echo", token, "audio/ogg", bytes.Repeat([]byte{1}, maxRequestBody+1)); status != 413 {
		t.Fatalf("oversized = %d", status)
	}
	if status, _, body = doRequest(t, "GET", base+"/v1/throw", token, "", nil); status != 500 || !strings.Contains(string(body), "requestId") {
		t.Fatalf("throw %d %s", status, body)
	}
	// A spin is cancelled, the runtime restarts and state begins again.
	if status, _, _ = doRequest(t, "GET", base+"/v1/spin", token, "", nil); status != 504 {
		t.Fatalf("spin = %d", status)
	}
	_, _, body = doRequest(t, "GET", base+"/v1/notes", token, "", nil)
	if !strings.Contains(string(body), `"started":1`) || !strings.Contains(string(body), `"hello world"`) {
		t.Fatalf("after restart %s", body)
	}
	info, _ := m.Status("acme/notes-server")
	if info.Status != StatusRunning || info.Requests < 7 || info.Errors < 3 || info.MemoryBytes == 0 {
		t.Fatalf("status %+v", info)
	}
	entries, next, _ := m.Logs("acme/notes-server", 0, 500)
	joined := ""
	for _, e := range entries {
		joined += e.Message + "\n"
	}
	if !strings.Contains(joined, "installed hook") || !strings.Contains(joined, "watchdog timeout during HTTP request") || !strings.Contains(joined, "runtime restarted") ||
		!strings.Contains(joined, "boom") || next != entries[len(entries)-1].Seq {
		t.Fatalf("logs:\n%s", joined)
	}
	if more, _, _ := m.Logs("acme/notes-server", next, 10); len(more) != 0 {
		t.Fatalf("after next: %v", more)
	}

	// Config: secrets are write-only; the server restarts with new values.
	view, err := m.SetConfig("acme/notes-server", map[string]any{"greeting": "hey", "apiKey": "k-123"})
	if err != nil {
		t.Fatal(err)
	}
	if view.Values["greeting"] != "hey" || len(view.SecretsSet) != 1 || view.SecretsSet[0] != "apiKey" {
		t.Fatalf("%+v", view)
	}
	if _, present := view.Values["apiKey"]; present {
		t.Fatal("secret values must not be returned")
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mode": "medium"}); err == nil {
		t.Fatal("an enum outside its values must fail")
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"nope": 1.0}); err == nil {
		t.Fatal("unknown keys must fail")
	}
	if info, err := os.Stat(filepath.Join(dir, "config.json")); err != nil || (info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Fatalf("config.json %v %v", info, err)
	}
	_, _, body = doRequest(t, "GET", base+"/v1/notes", token, "", nil)
	if !strings.Contains(string(body), `"greeting":"hey"`) || !strings.Contains(string(body), `"apiKey":"k-123"`) {
		t.Fatalf("after setConfig %s", body)
	}

	// Update keeps data, config and port.
	dyner.mu.Lock()
	dyner.revision = 2
	dyner.source = strings.Replace(notesSource, "let started = 0;", "let started = 100;", 1)
	dyner.mu.Unlock()
	updated, err := m.Update(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Port != entry.Port || updated.RevisionID != "rev_2" || updated.InstanceID != entry.InstanceID || updated.Status != StatusRunning {
		t.Fatalf("%+v", updated)
	}
	_, _, body = doRequest(t, "GET", base+"/v1/notes", token, "", nil)
	if !strings.Contains(string(body), `"started":101`) || !strings.Contains(string(body), `"hello world"`) || !strings.Contains(string(body), `"greeting":"hey"`) {
		t.Fatalf("after update %s", body)
	}

	// Disable, then a new manager (agent restart) does not autostart it.
	if e, err := m.SetEnabled("acme/notes-server", false); err != nil || e.Status != StatusStopped || e.Enabled {
		t.Fatalf("%+v %v", e, err)
	}
	if _, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", entry.Port)); err == nil {
		t.Fatal("a stopped server must not listen")
	}
	if e, err := m.SetEnabled("acme/notes-server", true); err != nil || e.Status != StatusRunning {
		t.Fatalf("%+v %v", e, err)
	}
	time.Sleep(50 * time.Millisecond)
	runningMu.Lock()
	if running["acme/notes-server"] != entry.Port {
		t.Fatalf("OnRunning not called: %v", running)
	}
	runningMu.Unlock()
	m.Close()

	m2 := newTestManagerAt(t, dyner, stateDir, entry.Port)
	waitFor(t, func() bool { e, _ := m2.Status("acme/notes-server"); return e.Status == StatusRunning })
	if logs, _, _ := m2.Logs("acme/notes-server", 0, 2000); len(logs) == 0 {
		t.Fatal("logs must survive a restart")
	}
	_, _, body = doRequest(t, "GET", base+"/v1/notes", token, "", nil)
	if !strings.Contains(string(body), `"hello world"`) {
		t.Fatalf("after agent restart %s", body)
	}

	// Uninstall keeping data, reinstall: same port and instance id.
	if err := m2.Uninstall("acme/notes-server", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "install.json")); !os.IsNotExist(err) {
		t.Fatal("install.json must be removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "db.sqlite")); err != nil {
		t.Fatal("data must be kept")
	}
	again, err := m2.Install(context.Background(), "acme/notes-server")
	if err != nil || again.Port != entry.Port || again.InstanceID != entry.InstanceID {
		t.Fatalf("%+v %v", again, err)
	}
	if err := m2.Uninstall("acme/notes-server", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("uninstall without keepData removes everything")
	}
	if len(m2.List()) != 0 {
		t.Fatal(m2.List())
	}
}

func newTestManagerAt(t *testing.T, dyner *fakeDyner, stateDir string, port int) *Manager {
	t.Helper()
	m := NewManager(Options{StateDir: stateDir, DynerBaseURL: func() string { return dyner.srv.URL }, PortLow: port, PortHigh: port + 3,
		CallBudget: 500 * time.Millisecond})
	m.Start()
	t.Cleanup(m.Close)
	return m
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestManagerRejectsBadPackages(t *testing.T) {
	dyner := newFakeDyner(t, notesManifest(), notesSource)
	m := newTestManager(t, dyner, t.TempDir(), nil)
	dyner.corrupt = true
	if _, err := m.Install(context.Background(), "acme/notes-server"); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("err = %v", err)
	}
	if len(m.List()) != 0 {
		t.Fatal("a failed install leaves nothing behind")
	}
	dyner.corrupt = false
	dyner.manifest = map[string]any{"name": "Not a server"}
	if _, err := m.Install(context.Background(), "acme/notes-server"); err == nil || !strings.Contains(err.Error(), "not a server") {
		t.Fatalf("err = %v", err)
	}
	if _, err := m.Install(context.Background(), "../etc"); err == nil {
		t.Fatal("invalid store id")
	}
}

func TestManagerContentRouteAndStartFailure(t *testing.T) {
	dyner := newFakeDyner(t, notesManifest(), "globalThis.server = {};")
	dyner.noZip = true
	m := newTestManager(t, dyner, t.TempDir(), nil)
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err == nil || entry.Status != StatusCrashed || !strings.Contains(entry.LastError, "server.handle") {
		t.Fatalf("%+v %v", entry, err)
	}
	dyner.source = notesSource
	if entry, err = m.Update(context.Background(), "acme/notes-server"); err != nil || entry.Status != StatusRunning {
		t.Fatalf("%+v %v", entry, err)
	}
}

func TestManagerCrashLoop(t *testing.T) {
	dyner := newFakeDyner(t, notesManifest(), notesSource)
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) { o.CallBudget = 100 * time.Millisecond })
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	token := dyner.token(t, entry.InstanceID, "acme/notes", "u1")
	base := fmt.Sprintf("http://127.0.0.1:%d", entry.Port)
	for i := 0; i < crashLimit; i++ {
		doRequest(t, "GET", base+"/v1/spin", token, "", nil)
	}
	waitFor(t, func() bool { e, _ := m.Status("acme/notes-server"); return e.Status == StatusCrashed })
	if e, _ := m.Status("acme/notes-server"); !strings.Contains(e.LastError, "crash loop") {
		t.Fatalf("%+v", e)
	}
	if e, err := m.RestartServer("acme/notes-server"); err != nil || e.Status != StatusRunning {
		t.Fatalf("%+v %v", e, err)
	}
}

type fakeScanner struct{}

func (fakeScanner) Scan(_ context.Context, text string, _ map[string]any) []SecretSpan {
	index := strings.Index(text, "hunter2")
	if index < 0 {
		return nil
	}
	return []SecretSpan{{Start: index, End: index + 7, Kind: "password", Source: "rules"}}
}
func (fakeScanner) Redact(text string, spans []SecretSpan) string { return RedactSpans(text, spans) }

type fakeAssistant struct {
	options AssistantOptions
	closed  atomic.Bool
}

func (f *fakeAssistant) Close() error { f.closed.Store(true); return nil }

func TestManagerAssistantWiring(t *testing.T) {
	manifest := notesManifest(
		map[string]any{"permission": "server.secrets", "reason": "Finds passwords so the agent never sees them."},
		map[string]any{"permission": "server.agent", "reason": "Lets an agent search notes with tools.", "providers": []any{"claude"}},
	)
	source := `globalThis.server = {
  handle(req) { return { json: { scanned: host.secrets.scan("pw hunter2"), redacted: host.secrets.redact("pw hunter2") } }; },
  assistant: { name: "notes", instructions: "Answer briefly.", tools: {
    read_note: { description: "Read", inputSchema: { type: "object" }, run(args, ctx) { return { text: "my password is hunter2", user: ctx.user.sub, id: args.id, authTime: ctx.user.authTime, amr: ctx.user.amr }; } },
  } },
};`
	dyner := newFakeDyner(t, manifest, source)
	created := make(chan *fakeAssistant, 1)
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) {
		o.SecretScanner = fakeScanner{}
		o.AssistantFactory = func(options AssistantOptions) (http.Handler, io.Closer, error) {
			f := &fakeAssistant{options: options}
			created <- f
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/_mcp/") {
					_, _ = io.WriteString(w, "mcp")
					return
				}
				user, ok := AssistantIdentityFrom(r.Context())
				if !ok {
					http.Error(w, "no identity", 500)
					return
				}
				result, err := options.Runner.Call(r.Context(), user, "read_note", json.RawMessage(`{"id":"n1"}`))
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				_, _ = w.Write(result)
			}), f, nil
		}
	})
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	assistant := <-created
	if assistant.options.Name != "notes" || assistant.options.Instructions != "Answer briefly." || len(assistant.options.Providers) != 1 ||
		assistant.options.BaseURL() != fmt.Sprintf("http://127.0.0.1:%d", entry.Port) || assistant.options.Redact("x hunter2") != "x [secret:password]" {
		t.Fatalf("%+v", assistant.options)
	}
	if tools := assistant.options.Runner.Tools(); len(tools) != 1 || tools[0].Name != "read_note" {
		t.Fatalf("%+v", tools)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", entry.Port)
	token := dyner.token(t, entry.InstanceID, "acme/notes", "u7")
	status, _, body := doRequest(t, "GET", base+"/v1/assistant/sessions", token, "", nil)
	if status != 200 || !strings.Contains(string(body), "[secret:password]") || strings.Contains(string(body), "hunter2") || !strings.Contains(string(body), `"user":"u7"`) ||
		!strings.Contains(string(body), `"authTime":null`) || !strings.Contains(string(body), `"amr":[]`) {
		t.Fatalf("assistant %d %s", status, body)
	}
	if status, _, _ = doRequest(t, "GET", base+"/v1/assistant/sessions", "", "", nil); status != 401 {
		t.Fatalf("assistant without token = %d", status)
	}
	if status, _, body = doRequest(t, "POST", base+"/_mcp/token", "", "application/json", []byte("{}")); status != 200 || string(body) != "mcp" {
		t.Fatalf("mcp %d %s", status, body)
	}
	_, _, body = doRequest(t, "GET", base+"/v1/x", token, "", nil)
	if !strings.Contains(string(body), `"redacted":"pw [secret:password]"`) || !strings.Contains(string(body), `"start":3`) {
		t.Fatalf("secrets %s", body)
	}
	status, _, body = doRequest(t, "GET", base+"/health", "", "", nil)
	if !strings.Contains(string(body), `"assistant":true`) || !strings.Contains(string(body), `"secretScan":true`) {
		t.Fatalf("health %s", body)
	}
	if _, err := m.StopServer("acme/notes-server"); err != nil || !assistant.closed.Load() {
		t.Fatal("stopping closes the assistant")
	}
}

func TestPortAllocation(t *testing.T) {
	low, high := freePortRange(t, 3)
	m := NewManager(Options{StateDir: t.TempDir(), PortLow: low, PortHigh: high})
	busy, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", low))
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	first, err := m.allocatePort("a/one")
	if err != nil || first != low+1 {
		t.Fatalf("first = %d %v (low %d busy)", first, err, low)
	}
	second, err := m.allocatePort("a/two")
	if err != nil || second != low+2 {
		t.Fatalf("second = %d %v", second, err)
	}
	if _, err := m.allocatePort("a/three"); err == nil {
		t.Fatal("the range is exhausted")
	}
	m.mu.Lock()
	delete(m.reserved, first)
	m.servers["a/one"] = &server{record: installRecord{Port: first}}
	m.mu.Unlock()
	if m.portFree(first, "a/other") || !m.portFree(first, "a/one") {
		t.Fatal("an install keeps its port")
	}
}

func TestManagerAutoUpdate(t *testing.T) {
	dyner := newFakeDyner(t, notesManifest(), notesSource)
	stateDir := t.TempDir()
	m := newTestManager(t, dyner, stateDir, nil)
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	if !entry.AutoUpdate {
		t.Fatal("a new install must update automatically by default")
	}
	// Nothing newer: no update.
	if updated := m.AutoUpdateAll(context.Background()); len(updated) != 0 {
		t.Fatalf("updated %v with no new revision", updated)
	}
	dyner.mu.Lock()
	dyner.revision = 2
	dyner.mu.Unlock()
	if updated := m.AutoUpdateAll(context.Background()); len(updated) != 1 || updated[0] != "acme/notes-server" {
		t.Fatalf("updated %v", updated)
	}
	if list := m.List(); list[0].RevisionID != "rev_2" || list[0].Status != StatusRunning {
		t.Fatalf("%+v", list[0])
	}

	// Turned off, a newer revision is left alone and the choice persists.
	entry, err = m.SetAutoUpdate("acme/notes-server", false)
	if err != nil || entry.AutoUpdate {
		t.Fatalf("%+v %v", entry, err)
	}
	dyner.mu.Lock()
	dyner.revision = 3
	dyner.mu.Unlock()
	if updated := m.AutoUpdateAll(context.Background()); len(updated) != 0 {
		t.Fatalf("updated %v with auto-update off", updated)
	}
	record, err := readInstallRecord(filepath.Join(stateDir, "hosted-servers", "acme", "notes-server", "install.json"))
	if err != nil || record.AutoUpdate == nil || *record.AutoUpdate || record.RevisionID != "rev_2" {
		t.Fatalf("%+v %v", record, err)
	}
	// Installs from before the setting (no field) count as on.
	if !autoUpdateOn(installRecord{}) {
		t.Fatal("a missing autoUpdate must mean on")
	}
}
