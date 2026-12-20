package hosted

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

const publicSource = `
let opens = 0;
globalThis.server = {
  handle(req, ctx) {
    if (req.path === "/opens") return { json: { opens } };
    if (req.path === "/spin") { while (true) {} }
    if (req.path === "/status") return { status: 203, headers: { "Content-Type": "video/x-custom" }, file: { path: req.query.p } };
    if (req.path === "/asset-type") return { headers: { "Content-Type": "text/plain" }, asset: { archive: "web.zip", path: "app.js" } };
    if (req.path === "/echo") return { json: { user: ctx.user, public: !!ctx.public, auth: req.headers.authorization || null,
      cookie: req.headers.cookie || null, queryAll: req.queryAll || null, scheme: req.scheme || null, host: req.host || null, remote: !!req.remoteAddr } };
    if (req.path === "/file") return { file: { path: req.query.p, download: req.query.d || "" }, headers: { "Cache-Control": "max-age=60" } };
    if (req.path === "/blob") { host.blobs.put("b1", host.crypto.utf8ToBase64("0123456789"), "text/plain"); return { blob: { key: "b1" } }; }
    if (req.path === "/asset") return { asset: { archive: "web.zip", path: "app.js" } };
    if (req.path === "/two") return { asset: { archive: "web.zip", path: "app.js" }, json: {} };
    if (req.path === "/roots") return { json: host.fs.roots() };
    if (req.path === "/broadcast") { const ids = host.ws.list(); for (const id of ids) host.ws.send(id, "broadcast"); return { json: { n: ids.length } }; }
    if (req.path === "/kick") { for (const id of host.ws.list()) host.ws.close(id, 4001); return { json: {} }; }
    if (req.path === "/cookie") return { headers: { "Set-Cookie": ["a=b", "c=d"] }, json: {} };
    return { status: 404, json: { error: "not found" } };
  },
  websocket(event) {
    if (event.event === "open") opens++;
    if (event.event === "open") return { accept: event.req.query.deny !== "1", send: ["hello " + event.connId.length] };
    if (event.event === "message" && event.binary !== undefined) return { sendBinary: [event.binary] };
    if (event.event === "message") return { send: ["echo:" + event.text] };
    return null;
  },
};`

func webArchive(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	add := func(name string, method uint16, data string) {
		file, err := writer.CreateHeader(&zip.FileHeader{Name: name, Method: method, Modified: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(file, data)
	}
	add("index.html", zip.Store, "<html>index</html>")
	add("app.js", zip.Deflate, "console.log('app');"+strings.Repeat("/* padding */", 200))
	add("img/logo.svg", zip.Store, "<svg/>")
	add("../evil.txt", zip.Store, "nope")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func publicManifest(port int) map[string]any {
	httpBlock := map[string]any{"websocket": []any{"/socket"}}
	if port > 0 {
		httpBlock["port"] = float64(port)
	}
	return map[string]any{
		"schemaVersion": float64(2), "id": "notes-server", "name": "Media Server", "icon": "icon.svg", "version": "0.1.0",
		"server": map[string]any{
			"entry":    "server.js",
			"provides": []any{map[string]any{"api": "acme/notes", "v": float64(1)}},
			"http":     httpBlock,
			"assets":   []any{map[string]any{"archive": "web.zip", "mount": "/web/", "spa": true}},
			"requires": []any{"http.public", "fs.read", "body.stream", "ws", "media.tools", "media.transcode"},
			"permissions": []any{
				map[string]any{"permission": "server.http", "reason": "Lets players on your network sign in with their own accounts."},
				map[string]any{"permission": "server.files", "reason": "Reads the media folders you choose; never writes.", "configKey": "mediaFolders"},
				map[string]any{"permission": "server.media", "reason": "Reads media details and makes thumbnails with ffmpeg.", "transcode": true},
				map[string]any{"permission": "server.blobs", "reason": "Stores cached artwork for the media library."},
			},
			"config": []any{map[string]any{"key": "mediaFolders", "type": "paths", "label": "Media folders"}},
		},
	}
}

func get(t *testing.T, url string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	request, _ := http.NewRequest("GET", url, nil)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return response, data
}

func TestPublicListener(t *testing.T) {
	// The preferred port is busy, so the listener falls back to the range.
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	preferred := busy.Addr().(*net.TCPAddr).Port
	dyner := newFakeDyner(t, publicManifest(preferred), publicSource)
	dyner.files = map[string][]byte{"web.zip": webArchive(t)}
	stateDir := t.TempDir()
	m := newTestManager(t, dyner, stateDir, nil)
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	if entry.PublicPort == 0 || entry.PublicPort == preferred || entry.PublicPort == entry.Port {
		t.Fatalf("public port %d (preferred %d, loopback %d)", entry.PublicPort, preferred, entry.Port)
	}
	record, _ := readInstallRecord(filepath.Join(stateDir, "hosted-servers", "acme", "notes-server", "install.json"))
	if record.PublicPort != entry.PublicPort || len(record.AssetSHA256["web.zip"]) != 64 {
		t.Fatalf("record = %+v", record)
	}
	public := fmt.Sprintf("http://127.0.0.1:%d", entry.PublicPort)
	loopback := fmt.Sprintf("http://127.0.0.1:%d", entry.Port)
	token := dyner.token(t, entry.InstanceID, "acme/notes", "u1")

	// Public requests reach the guest without a token.
	response, body := get(t, public+"/echo?x=1&x=2", map[string]string{"Authorization": "MediaBrowser Token=abc", "Cookie": "a=1"})
	var echo map[string]any
	_ = json.Unmarshal(body, &echo)
	if response.StatusCode != 200 || echo["user"] != nil || echo["public"] != true || echo["auth"] != "MediaBrowser Token=abc" || echo["cookie"] != "a=1" ||
		echo["scheme"] != "http" || echo["host"] != fmt.Sprintf("127.0.0.1:%d", entry.PublicPort) || echo["remote"] != true {
		t.Fatalf("public echo %d %s", response.StatusCode, body)
	}
	if all := echo["queryAll"].(map[string]any)["x"].([]any); len(all) != 2 {
		t.Fatalf("queryAll %v", echo["queryAll"])
	}
	// A DynApp token still identifies the user and never reaches the guest.
	_, body = get(t, public+"/echo", map[string]string{"Authorization": "Bearer " + token})
	echo = nil
	_ = json.Unmarshal(body, &echo)
	if user, _ := echo["user"].(map[string]any); user == nil || user["sub"] != "u1" || echo["auth"] != nil || echo["public"] != true {
		t.Fatalf("bearer echo %s", body)
	}
	_, body = get(t, public+"/echo", map[string]string{"Authorization": "Bearer " + dyner.token(t, "other", "acme/notes", "u1")})
	echo = nil
	_ = json.Unmarshal(body, &echo)
	if echo["user"] != nil || echo["auth"] != nil {
		t.Fatalf("a DynApp token for another server must be dropped: %s", body)
	}
	// The serverkit loopback port is unchanged.
	if response, _ := get(t, loopback+"/echo", nil); response.StatusCode != 401 {
		t.Fatalf("loopback without a token = %d", response.StatusCode)
	}
	_, body = get(t, loopback+"/echo", map[string]string{"Authorization": "Bearer " + token, "Cookie": "a=1"})
	echo = nil
	_ = json.Unmarshal(body, &echo)
	if echo["public"] != false || echo["cookie"] != nil || echo["queryAll"] != nil {
		t.Fatalf("loopback echo %s", body)
	}
	if response, _ := get(t, public+"/health", nil); response.StatusCode != 200 {
		t.Fatalf("public health = %d", response.StatusCode)
	}
	// Cookies pass only on the public listener.
	if response, _ := get(t, public+"/cookie", nil); len(response.Header.Values("Set-Cookie")) != 2 {
		t.Fatalf("public Set-Cookie = %v", response.Header.Values("Set-Cookie"))
	}
	if response, _ := get(t, loopback+"/cookie", map[string]string{"Authorization": "Bearer " + token}); len(response.Header.Values("Set-Cookie")) != 0 {
		t.Fatal("loopback responses must not set cookies")
	}

	// Static assets straight from the zip.
	for _, path := range []string{"/web/", "/web", "/web/missing/route"} {
		response, body := get(t, public+path, nil)
		if response.StatusCode != 200 || string(body) != "<html>index</html>" || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/html") {
			t.Fatalf("%s: %d %q %s", path, response.StatusCode, body, response.Header.Get("Content-Type"))
		}
	}
	response, body = get(t, public+"/web/app.js", map[string]string{"Range": "bytes=8-10"})
	if response.StatusCode != 206 || string(body) != "log" || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/javascript") {
		t.Fatalf("deflated range %d %q", response.StatusCode, body)
	}
	etag := response.Header.Get("ETag")
	if response, _ := get(t, public+"/web/app.js", map[string]string{"If-None-Match": etag}); etag == "" || response.StatusCode != 304 {
		t.Fatalf("etag %q -> %d", etag, response.StatusCode)
	}
	if response, body := get(t, public+"/web/img/logo.svg", map[string]string{"Range": "bytes=1-3"}); response.StatusCode != 206 || string(body) != "svg" {
		t.Fatalf("stored range %d %q", response.StatusCode, body)
	}
	if response, body := get(t, public+"/web/../evil.txt", nil); strings.Contains(string(body), "nope") {
		t.Fatalf("escaped archive entry served: %d", response.StatusCode)
	}
	if response, body := get(t, public+"/asset", map[string]string{"Range": "bytes=0-6"}); response.StatusCode != 206 || string(body) != "console" {
		t.Fatalf("asset body %d %q", response.StatusCode, body)
	}
	if response, _ := get(t, public+"/two", nil); response.StatusCode != 500 {
		t.Fatalf("two bodies = %d", response.StatusCode)
	}

	// Blobs with Range.
	if response, body := get(t, public+"/blob", map[string]string{"Range": "bytes=2-4"}); response.StatusCode != 206 || string(body) != "234" || response.Header.Get("Content-Type") != "text/plain" {
		t.Fatalf("blob %d %q", response.StatusCode, body)
	}

	// Files under a media folder.
	media := t.TempDir()
	movie := filepath.Join(media, "movie.bin")
	_ = os.WriteFile(movie, []byte("abcdefghijklmnopqrstuvwxyz"), 0o600)
	if response, _ := get(t, public+"/file?p="+movie, nil); response.StatusCode != 403 {
		t.Fatalf("file before configuring folders = %d", response.StatusCode)
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{media}}); err != nil {
		t.Fatal(err)
	}
	response, body = get(t, public+"/file?p="+movie, map[string]string{"Range": "bytes=10-12"})
	if response.StatusCode != 206 || string(body) != "klm" || response.Header.Get("Cache-Control") != "max-age=60" || response.Header.Get("ETag") == "" {
		t.Fatalf("file range %d %q %v", response.StatusCode, body, response.Header)
	}
	response, _ = get(t, public+"/file?p="+movie+"&d=My%20Movie.bin", nil)
	if !strings.Contains(response.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("download disposition %q", response.Header.Get("Content-Disposition"))
	}
	headResponse, err := http.Head(public + "/file?p=" + movie)
	if err != nil || headResponse.StatusCode != 200 || headResponse.ContentLength != 26 {
		t.Fatalf("HEAD %v %v", headResponse, err)
	}
	if response, _ := get(t, public+"/file?p="+filepath.Join(media, "..", "x"), nil); response.StatusCode != 403 {
		t.Fatalf("traversal = %d", response.StatusCode)
	}
	if response, _ := get(t, public+"/file?p="+filepath.Join(media, "missing"), nil); response.StatusCode != 404 {
		t.Fatalf("missing = %d", response.StatusCode)
	}

	// WebSockets.
	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/socket", entry.PublicPort)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	readText := func() string {
		t.Helper()
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if text := readText(); text != "hello 24" {
		t.Fatalf("greeting %q", text)
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if text := readText(); text != "echo:hi" {
		t.Fatalf("echo %q", text)
	}
	if kind, data, err := conn.Read(ctx); err != nil || kind != websocket.MessageBinary || !bytes.Equal(data, []byte{1, 2, 3}) {
		t.Fatalf("binary echo %v %v %v", kind, data, err)
	}
	if _, body := get(t, public+"/broadcast", nil); !strings.Contains(string(body), `"n":1`) {
		t.Fatalf("broadcast %s", body)
	}
	if text := readText(); text != "broadcast" {
		t.Fatalf("broadcast frame %q", text)
	}
	if _, response, err := websocket.Dial(ctx, wsURL+"?deny=1", nil); err == nil || response == nil || response.StatusCode != 403 {
		t.Fatalf("refused connection: %v %v", response, err)
	}
	get(t, public+"/kick", nil)
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != 4001 {
		t.Fatalf("close status %v", err)
	}
	if response, _ := get(t, public+"/socket", nil); response.StatusCode != 404 {
		t.Fatalf("plain GET on a WebSocket path = %d", response.StatusCode)
	}

	// Finding 17: a guest status and Content-Type win; no Range then.
	response, body = get(t, public+"/status?p="+movie, map[string]string{"Range": "bytes=0-1"})
	if response.StatusCode != 203 || string(body) != "abcdefghijklmnopqrstuvwxyz" || response.Header.Get("Content-Type") != "video/x-custom" || response.Header.Get("Accept-Ranges") != "" {
		t.Fatalf("guest status %d %q %v", response.StatusCode, body, response.Header)
	}
	if response, _ := get(t, public+"/asset-type", nil); response.Header.Get("Content-Type") != "text/plain" {
		t.Fatalf("asset Content-Type %q", response.Header.Get("Content-Type"))
	}

	// Finding 11: a DynApp bearer next to another credential is refused.
	request, _ := http.NewRequest("GET", public+"/echo", nil)
	request.Header.Add("Authorization", "MediaBrowser Token=abc")
	request.Header.Add("Authorization", "Bearer "+token)
	if response, err := http.DefaultClient.Do(request); err != nil || response.StatusCode != 400 {
		t.Fatalf("two Authorization headers: %v %v", response, err)
	}
	if response, body := get(t, public+"/echo", map[string]string{"Authorization": "Bearer " + token + ", MediaBrowser Token=abc"}); response.StatusCode != 400 || strings.Contains(string(body), token) {
		t.Fatalf("combined Authorization: %d %s", response.StatusCode, body)
	}

	// Finding 12: origin and handshake are checked before the guest runs.
	_, body = get(t, public+"/opens", nil)
	before := string(body)
	if _, response, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://evil.example"}}}); err == nil || response == nil || response.StatusCode != 403 {
		t.Fatalf("cross-origin WebSocket: %v %v", response, err)
	}
	badVersion, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/socket", entry.PublicPort), nil)
	for name, value := range map[string]string{"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "8", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="} {
		badVersion.Header.Set(name, value)
	}
	if response, err := http.DefaultClient.Do(badVersion); err != nil || response.StatusCode != 403 {
		t.Fatalf("bad WebSocket version: %v %v", response, err)
	}
	if _, body := get(t, public+"/opens", nil); string(body) != before {
		t.Fatalf("the guest saw a refused handshake: %s -> %s", before, body)
	}

	// Finding 6: oversized bodies are refused before reading.
	big, _ := http.NewRequest("POST", public+"/echo", strings.NewReader("x"))
	big.ContentLength = 20 << 20
	big.Body = io.NopCloser(io.LimitReader(neverEnding('x'), 20<<20))
	if response, err := http.DefaultClient.Do(big); err == nil && response.StatusCode != 413 {
		t.Fatalf("20 MiB body = %d", response.StatusCode)
	}

	// Finding 16: a runtime restart closes WebSockets.
	restartConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := restartConn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if response, _ := get(t, public+"/spin", nil); response.StatusCode != 504 {
		t.Fatalf("spin = %d", response.StatusCode)
	}
	if _, _, err := restartConn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("after a restart the WebSocket got %v", err)
	}

	info := m.RuntimeInfo()
	for _, name := range []string{"http.public", "fs.read", "media.tools", "media.transcode", "body.stream", "ws"} {
		found := false
		for _, have := range info.Capabilities {
			found = found || have == name
		}
		if !found {
			t.Errorf("runtimeInfo lacks %s", name)
		}
	}
	// Stopping the server closes the public listener.
	if _, err := m.StopServer("acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	if _, err := http.Get(public + "/health"); err == nil {
		t.Fatal("the public listener is still open after stop")
	}
}

func TestPublicListenerPreferredPort(t *testing.T) {
	probe, _ := net.Listen("tcp", "127.0.0.1:0")
	preferred := probe.Addr().(*net.TCPAddr).Port
	probe.Close()
	manifest := publicManifest(preferred)
	server := manifest["server"].(map[string]any)
	server["assets"] = []any{}
	dyner := newFakeDyner(t, manifest, publicSource)
	dyner.noZip = true // per-file content route
	m := newTestManager(t, dyner, t.TempDir(), nil)
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	if entry.PublicPort != preferred {
		t.Fatalf("public port %d, want %d", entry.PublicPort, preferred)
	}
}

func TestAssetsFromContentRoute(t *testing.T) {
	dyner := newFakeDyner(t, publicManifest(0), publicSource)
	dyner.files = map[string][]byte{"web.zip": webArchive(t)}
	dyner.noZip = true
	m := newTestManager(t, dyner, t.TempDir(), nil)
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	if response, body := get(t, fmt.Sprintf("http://127.0.0.1:%d/web/img/logo.svg", entry.PublicPort), nil); response.StatusCode != 200 || string(body) != "<svg/>" {
		t.Fatalf("asset %d %q", response.StatusCode, body)
	}
	// A broken archive fails the install.
	dyner.files = map[string][]byte{"web.zip": []byte("not a zip")}
	if _, err := m.Update(context.Background(), "acme/notes-server"); err == nil || !strings.Contains(err.Error(), "zip") {
		t.Fatalf("update with a broken archive: %v", err)
	}
}

type neverEnding byte

func (b neverEnding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

func TestPublicAdmission(t *testing.T) {
	a := newPublicAdmission()
	request := func(size int64) *http.Request {
		r, _ := http.NewRequest("POST", "/", nil)
		r.ContentLength = size
		return r
	}
	if release, status := a.admit(request(maxRequestBody + 1)); release != nil || status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized: %d", status)
	}
	var releases []func()
	for i := 0; i < 4; i++ {
		release, status := a.admit(request(maxRequestBody))
		if release == nil {
			t.Fatalf("request %d refused: %d", i, status)
		}
		releases = append(releases, release)
	}
	if release, status := a.admit(request(1)); release != nil || status != http.StatusServiceUnavailable {
		t.Fatalf("body budget not enforced: %d", status)
	}
	for _, release := range releases {
		release()
		release() // idempotent
	}
	releases = nil
	for i := 0; i < maxPublicInFlight; i++ {
		release, _ := a.admit(request(0))
		if release == nil {
			t.Fatalf("slot %d refused", i)
		}
		releases = append(releases, release)
	}
	if release, status := a.admit(request(0)); release != nil || status != http.StatusServiceUnavailable {
		t.Fatalf("in-flight bound not enforced: %d", status)
	}
	for _, release := range releases {
		release()
	}
	if release, _ := a.admit(request(-1)); release == nil {
		t.Fatal("slots were not returned")
	}
}

func TestWebSocketQueueBudgets(t *testing.T) {
	hub := newWSHub()
	newConn := func() *wsConn {
		ctx, cancel := context.WithCancel(context.Background())
		return &wsConn{id: randomID(), send: make(chan wsFrame, wsSendQueue), ctx: ctx, cancel: cancel, hub: hub}
	}
	frame := strings.Repeat("x", maxWSFrame)
	slow := newConn()
	for i := 0; i < 4; i++ {
		if err := slow.enqueueText(frame); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	if err := slow.enqueueText("more"); err == nil || slow.ctx.Err() == nil {
		t.Fatalf("a client past its budget must be closed: %v", err)
	}
	var conns []*wsConn
	total := 0
	for i := 0; i < 64 && total < wsServerQueueBytes+wsConnQueueBytes; i++ {
		c := newConn()
		conns = append(conns, c)
		for j := 0; j < 3; j++ {
			if err := c.enqueueText(frame); err != nil {
				if hub.queued.Load() > wsServerQueueBytes {
					t.Fatalf("server budget exceeded: %d", hub.queued.Load())
				}
				goto done
			}
			total += len(frame)
		}
	}
	t.Fatal("the server budget never applied")
done:
	if hub.queued.Load() > wsServerQueueBytes {
		t.Fatalf("queued %d", hub.queued.Load())
	}
	for _, c := range append(conns, slow) {
		for len(c.send) > 0 {
			c.dequeued(int64(len((<-c.send).data)))
		}
	}
	if hub.queued.Load() != 0 {
		t.Fatalf("budget leaked: %d", hub.queued.Load())
	}
}

func TestTrackedListenerClosesConnections(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &trackedListener{Listener: inner, conns: map[*trackedConn]struct{}{}}
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	client, err := net.Dial("tcp", inner.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	<-accepted
	if listener.open() != 1 {
		t.Fatalf("open = %d", listener.open())
	}
	_ = listener.Close()
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("the established connection survived revocation: %v", err)
	}
	if listener.open() != 0 {
		t.Fatalf("open after close = %d", listener.open())
	}
}

// TestPublicLANConfigKey: with lanConfigKey the public listener binds LAN
// addresses only while the owner's boolean config entry is on; changing
// it applies at once (the server restarts).
func TestPublicLANConfigKey(t *testing.T) {
	manifest := publicManifest(0)
	server := manifest["server"].(map[string]any)
	server["http"].(map[string]any)["lan"] = true
	server["http"].(map[string]any)["lanConfigKey"] = "shareOnLan"
	server["requires"] = append(server["requires"].([]any), CapHTTPLANConfig)
	server["config"] = append(server["config"].([]any), map[string]any{"key": "shareOnLan", "type": "boolean", "label": "Share on the local network"})
	dyner := newFakeDyner(t, manifest, publicSource)
	dyner.files = map[string][]byte{"web.zip": webArchive(t)}
	var scans atomic.Int64
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) {
		o.LANAddresses = func() []net.IP { scans.Add(1); return nil }
	})
	if _, err := m.Install(context.Background(), "acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	lanOn := func() bool {
		s, _ := m.get("acme/notes-server")
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.public != nil && s.public.lan != nil
	}
	if lanOn() || scans.Load() != 0 {
		t.Fatal("LAN sockets without the owner's consent")
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"shareOnLan": true}); err != nil {
		t.Fatal(err)
	}
	if !lanOn() || scans.Load() == 0 {
		t.Fatal("the owner turned LAN access on, but the listener did not follow")
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"shareOnLan": false}); err != nil {
		t.Fatal(err)
	}
	if lanOn() {
		t.Fatal("LAN access stayed on after the owner turned it off")
	}
}
