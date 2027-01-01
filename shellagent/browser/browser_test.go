package browser

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSafeName(t *testing.T) {
	for name, want := range map[string]string{
		"report.pdf": "report.pdf", "../../etc/passwd": "passwd", `C:\x\evil.exe`: "evil.exe",
		"a:b?.txt": "a_b_.txt", "..": "file-", "": "file-", "con.txt": "file-con.txt", ".bashrc": "bashrc",
	} {
		if got := safeName(name); got != want {
			t.Errorf("safeName(%q) = %q, want %q", name, got, want)
		}
	}
	if got := safeName(strings.Repeat("x", 400) + ".zip"); len(got) != 180 || !strings.HasSuffix(got, ".zip") {
		t.Errorf("long name = %q", got)
	}
}

func TestAllowedURL(t *testing.T) {
	for raw, want := range map[string]bool{
		"http://localhost:3000/": true, "https://example.com": true, "about:blank": true,
		"file:///etc/passwd": false, "chrome://settings": false, "javascript:alert(1)": false, "view-source:http://a/": false, "data:text/html,x": false, "": false,
	} {
		if allowedURL(raw) != want {
			t.Errorf("allowedURL(%q) != %v", raw, want)
		}
	}
	if got := displayURL("http://user:secret@host/x"); got != "http://host/x" {
		t.Errorf("displayURL kept credentials: %s", got)
	}
}

func TestSaveDownloadNeverReplaces(t *testing.T) {
	dir := t.TempDir()
	previous := downloadsDir
	downloadsDir = func() (string, error) { return dir, nil }
	defer func() { downloadsDir = previous }()
	for _, want := range []string{"a.txt", "a (1).txt", "a (2).txt"} {
		partial := filepath.Join(t.TempDir(), "guid")
		if err := os.WriteFile(partial, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		saved, err := saveDownload(partial, "../a.txt")
		if err != nil || saved != filepath.Join(dir, want) {
			t.Fatalf("saved %q, %v; want %s", saved, err, want)
		}
		if data, _ := os.ReadFile(saved); string(data) != want {
			t.Fatalf("content = %q", data)
		}
	}
}

// app is the other end of a bridge.
type app struct {
	t        *testing.T
	conn     net.Conn
	messages chan map[string]any
}

func connect(t *testing.T, manager *Manager) *app {
	t.Helper()
	conn, err := manager.Open("owner/app")
	if err != nil {
		t.Fatal(err)
	}
	a := &app{t: t, conn: conn, messages: make(chan map[string]any, 4096)}
	go func() {
		defer close(a.messages)
		for {
			var header map[string]any
			var prefix [8]byte
			if _, err := readFull(conn, prefix[:]); err != nil {
				return
			}
			text := make([]byte, int(prefix[1])<<16|int(prefix[2])<<8|int(prefix[3]))
			body := make([]byte, int(prefix[5])<<16|int(prefix[6])<<8|int(prefix[7]))
			if _, err := readFull(conn, text); err != nil {
				return
			}
			if _, err := readFull(conn, body); err != nil {
				return
			}
			_ = json.Unmarshal(text, &header)
			if header["t"] == "frame" {
				header["body"] = body
				go a.send(map[string]any{"t": "ack", "seq": header["seq"]}, nil)
			}
			a.messages <- header
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return a
}

func readFull(conn net.Conn, data []byte) (int, error) {
	total := 0
	for total < len(data) {
		n, err := conn.Read(data[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (a *app) send(header map[string]any, body []byte) {
	record, _ := encodeRecord(header, body)
	_, _ = a.conn.Write(record)
}

func (a *app) wait(what string, match func(map[string]any) bool) map[string]any {
	a.t.Helper()
	deadline := time.After(time.Minute)
	var seen []string
	for {
		select {
		case message, ok := <-a.messages:
			if !ok {
				a.t.Fatalf("connection closed while waiting for %s", what)
			}
			if match(message) {
				return message
			}
			delete(message, "body")
			seen = append(seen, fmt.Sprint(message))
		case <-deadline:
			a.t.Fatalf("timed out waiting for %s; last saw:\n%s", what, strings.Join(seen[max(0, len(seen)-12):], "\n"))
		}
	}
}

func kind(name string) func(map[string]any) bool {
	return func(message map[string]any) bool { return message["t"] == name }
}

func activeTab(message map[string]any) map[string]any {
	if message["t"] != "tabs" {
		return nil
	}
	for _, entry := range message["tabs"].([]any) {
		if tab := entry.(map[string]any); tab["id"] == message["active"] {
			return tab
		}
	}
	return nil
}

func titled(title string) func(map[string]any) bool {
	return func(message map[string]any) bool { return activeTab(message)["title"] == title }
}

func (a *app) click(x, y int) {
	for _, kind := range []string{"move", "down", "up"} {
		buttons := 0
		if kind == "down" {
			buttons = 1
		}
		button := "left"
		if kind == "move" {
			button = "none"
		}
		a.send(map[string]any{"t": "mouse", "kind": kind, "x": x, "y": y, "button": button, "buttons": buttons, "clicks": 1}, nil)
	}
}

const testPage = `<!doctype html><title>Home</title><body style="margin:0"><style>body>*{position:absolute;left:10px;width:200px;height:24px;display:block}</style>
<select style="top:10px" onchange="document.title='picked '+this.value"><option>one<option>two</select>
<input style="top:50px" oninput="document.title='typed '+this.value">
<a style="top:90px" href="/second" target="_blank">second</a>
<button style="top:130px" onclick="document.title='confirm '+confirm('Sure?')">ask</button>
<input type="file" style="top:170px" onchange="this.files[0].text().then(text => document.title = this.files[0].name + ' ' + text)">
<a style="top:210px" href="/download">download</a>
<a style="top:250px" href="/third">third</a></body>`

func TestSession(t *testing.T) {
	if _, err := Find(); err != nil {
		t.Skip(err)
	}
	if os.Geteuid() == 0 {
		t.Skip("browser sessions refuse to run as root")
	}
	downloads := t.TempDir()
	previous := downloadsDir
	downloadsDir = func() (string, error) { return downloads, nil }
	defer func() { downloadsDir = previous }()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte(testPage))
	})
	mux.HandleFunc("/second", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<title>Second</title>"))
	})
	mux.HandleFunc("/third", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html")
		_, _ = fmt.Fprintf(w, "<title>Third %s</title>", map[bool]string{true: "robot", false: "person"}[strings.Contains(r.UserAgent(), "Headless")])
	})
	mux.HandleFunc("/private", func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := r.BasicAuth(); user != "me" || password != "p@ss" {
			w.Header().Set("www-authenticate", `Basic realm="test"`)
			w.WriteHeader(401)
			return
		}
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<title>Private</title>"))
	})
	mux.HandleFunc("/download", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-disposition", `attachment; filename="report.txt"`)
		_, _ = w.Write([]byte("contents"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	secure := httptest.NewTLSServer(mux)
	defer secure.Close()
	hit := make(chan string, 10)
	// The agent's own port: bound on every address so only the browser's
	// block can keep a page away from it.
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	agent := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit <- r.Host })}}
	agent.Start()
	defer agent.Close()
	port := listener.Addr().(*net.TCPAddr).Port

	manager := &Manager{StateDir: t.TempDir(), BlockedPorts: []int{port}}
	defer manager.Close()
	a := connect(t, manager)
	a.send(map[string]any{"t": "view", "width": 800, "height": 600, "scale": 2}, nil)
	a.wait("ready", kind("ready"))
	a.send(map[string]any{"t": "navigate", "url": server.URL + "/"}, nil)
	a.wait("home", titled("Home"))
	a.wait("a sharp frame", func(message map[string]any) bool {
		if message["t"] != "frame" {
			return false
		}
		image, err := jpeg.DecodeConfig(bytes.NewReader(message["body"].([]byte)))
		return err == nil && image.Width == 1600 && image.Height == 1200 && message["width"] == 800.0
	})

	a.click(60, 62)
	a.wait("focus", func(m map[string]any) bool { return m["t"] == "focus" && m["editable"] == true })
	a.wait("text cursor or tabs", func(m map[string]any) bool { return m["t"] == "cursor" || m["t"] == "tabs" || m["t"] == "frame" })
	a.send(map[string]any{"t": "key", "kind": "down", "key": "h", "code": "KeyH", "keyCode": 72, "text": "h"}, nil)
	a.send(map[string]any{"t": "key", "kind": "up", "key": "h", "code": "KeyH", "keyCode": 72}, nil)
	a.send(map[string]any{"t": "text", "text": "éllo"}, nil)
	a.wait("typing", titled("typed héllo"))
	a.send(map[string]any{"t": "key", "kind": "down", "key": "a", "code": "KeyA", "keyCode": 65, "mods": 2, "commands": []string{"selectAll"}}, nil)
	a.send(map[string]any{"t": "copy"}, nil)
	if got := a.wait("copy", kind("copied")); got["text"] != "héllo" {
		t.Fatalf("copied %q", got["text"])
	}

	a.click(60, 22)
	menu := a.wait("select menu", kind("select"))
	if options := menu["options"].([]any); len(options) != 2 || options[1].(map[string]any)["label"] != "two" {
		t.Fatalf("menu = %v", menu)
	}
	a.send(map[string]any{"t": "pick", "index": 1}, nil)
	a.wait("picked", titled("picked two"))

	a.click(40, 142)
	dialog := a.wait("dialog", kind("dialog"))
	if dialog["kind"] != "confirm" || dialog["message"] != "Sure?" {
		t.Fatalf("dialog = %v", dialog)
	}
	a.send(map[string]any{"t": "dialog", "id": dialog["id"], "accept": true}, nil)
	a.wait("dialog result", titled("confirm true"))

	a.click(40, 182)
	a.wait("file chooser", kind("chooser"))
	a.send(map[string]any{"t": "file", "name": "../note.txt", "start": true}, []byte("hel"))
	a.send(map[string]any{"t": "file"}, []byte("lo"))
	a.send(map[string]any{"t": "files.done"}, nil)
	a.wait("upload", titled("note.txt hello"))

	a.click(20, 222)
	saved := a.wait("download", kind("download"))
	if data, err := os.ReadFile(saved["path"].(string)); err != nil || string(data) != "contents" || saved["path"] != filepath.Join(downloads, "report.txt") {
		t.Fatalf("download = %v, %q, %v", saved, data, err)
	}

	a.click(20, 100)
	second := a.wait("popup tab", titled("Second"))
	if len(second["tabs"].([]any)) != 2 {
		t.Fatalf("tabs = %v", second)
	}
	a.send(map[string]any{"t": "tab.close", "id": second["active"]}, nil)
	a.wait("opener again", titled("note.txt hello"))
	a.click(20, 262)
	a.wait("link and user agent", titled("Third person"))
	a.wait("history", func(m map[string]any) bool { return activeTab(m)["back"] == true })
	a.send(map[string]any{"t": "back"}, nil)
	a.wait("back", func(m map[string]any) bool {
		tab := activeTab(m)
		return tab["title"] == "Home" && tab["forward"] == true
	})

	a.send(map[string]any{"t": "navigate", "url": server.URL + "/private"}, nil)
	auth := a.wait("auth", kind("auth"))
	a.send(map[string]any{"t": "auth", "id": auth["tab"], "user": "me", "password": "p@ss"}, nil)
	private := activeTab(a.wait("signed in", titled("Private")))
	if strings.Contains(private["url"].(string), "ss") {
		t.Fatalf("address shows credentials: %v", private["url"])
	}

	a.send(map[string]any{"t": "navigate", "url": secure.URL + "/second"}, nil)
	certificate := a.wait("certificate", kind("certificate"))
	target, _ := url.Parse(secure.URL)
	if certificate["host"] != target.Host {
		t.Fatalf("certificate = %v", certificate)
	}
	a.send(map[string]any{"t": "certificate", "id": certificate["tab"], "host": certificate["host"], "url": certificate["url"]}, nil)
	a.wait("accepted certificate", titled("Second"))

	a.send(map[string]any{"t": "navigate", "url": "file:///etc/hosts"}, nil)
	a.wait("file refusal", func(m map[string]any) bool { return m["t"] == "notice" && m["level"] == "error" })
	for _, host := range []string{"127.0.0.1", "localhost", "0.0.0.0", "[::ffff:127.0.0.1]", "x.localhost"} {
		a.send(map[string]any{"t": "navigate", "url": fmt.Sprintf("http://%s:%d/", host, port)}, nil)
		a.wait("blocked page", func(m map[string]any) bool { tab := activeTab(m); return tab != nil && tab["loading"] == true })
		a.wait("blocked page", func(m map[string]any) bool { tab := activeTab(m); return tab != nil && tab["loading"] == false })
	}
	select {
	case host := <-hit:
		t.Fatalf("a page reached the agent through %s", host)
	case <-time.After(300 * time.Millisecond):
	}

	// A second connection takes over and finds the same tabs.
	b := connect(t, manager)
	b.send(map[string]any{"t": "view", "width": 400, "height": 300, "scale": 1}, nil)
	if closed := a.wait("replaced", kind("closed")); closed["reason"] != "replaced" {
		t.Fatalf("closed = %v", closed)
	}
	if tabs := b.wait("tabs", kind("tabs")); len(tabs["tabs"].([]any)) != 1 {
		t.Fatalf("tabs = %v", tabs)
	}
	b.wait("resized frame", func(m map[string]any) bool { return m["t"] == "frame" && m["width"] == 400.0 })
	b.send(map[string]any{"t": "reset"}, nil)
	if closed := b.wait("reset", kind("closed")); closed["reason"] != "reset" {
		t.Fatalf("closed = %v", closed)
	}
	if left, _ := filepath.Glob(filepath.Join(manager.StateDir, "browser", "*")); len(left) != 0 {
		t.Fatalf("browsing data left: %v", left)
	}
}

// Chrome shows a background tab at its window's size, so a tab that missed a
// resize must still come back at the size of the view.
func TestTabsReturnAtTheViewSize(t *testing.T) {
	if _, err := Find(); err != nil {
		t.Skip(err)
	}
	if os.Geteuid() == 0 {
		t.Skip("browser sessions refuse to run as root")
	}
	manager := &Manager{StateDir: t.TempDir()}
	defer manager.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html")
		_, _ = fmt.Fprintf(w, "<title>%s</title>", r.URL.Path)
	}))
	defer server.Close()
	a := connect(t, manager)
	a.send(map[string]any{"t": "view", "width": 1200, "height": 676, "scale": 1}, nil)
	a.send(map[string]any{"t": "navigate", "url": server.URL + "/one"}, nil)
	one := a.wait("first tab", titled("/one"))["active"]
	a.send(map[string]any{"t": "tab.new", "url": server.URL + "/two"}, nil)
	two := a.wait("second tab", titled("/two"))["active"]
	a.send(map[string]any{"t": "view", "width": 390, "height": 674, "scale": 2}, nil)
	for range 3 {
		for _, id := range []any{one, two} {
			a.send(map[string]any{"t": "tab.select", "id": id}, nil)
			a.wait("a frame at the view size", func(m map[string]any) bool {
				if m["t"] != "frame" || m["tab"] != id || m["width"] != 390.0 || m["height"] != 674.0 {
					return false
				}
				image, err := jpeg.DecodeConfig(bytes.NewReader(m["body"].([]byte)))
				return err == nil && image.Width == 780 && image.Height == 1348
			})
		}
	}
}

// scripted is a browser whose page answers only when told to.
type scripted struct {
	commands chan map[string]any
	replies  chan []byte
}

func (s *scripted) read() ([]byte, error) {
	data, ok := <-s.replies
	if !ok {
		return nil, net.ErrClosed
	}
	return data, nil
}
func (s *scripted) write(data []byte) error {
	var command map[string]any
	_ = json.Unmarshal(data, &command)
	s.commands <- command
	return nil
}
func (s *scripted) close() {}

func TestNavigationWaitsForANewTab(t *testing.T) {
	tools := &scripted{commands: make(chan map[string]any, 100), replies: make(chan []byte)}
	b := &Browser{cdp: newCDP(tools), tabs: map[string]*tab{}, sessions: map[string]string{"s": "t"}}
	go b.cdp.run(func(cdpEvent) {})
	defer close(tools.replies)
	page := &tab{id: "t", session: "s"}
	b.tabs["t"] = page
	b.mu.Lock()
	b.setup("s", true)
	b.navigate(page, "http://first.test/")
	b.navigate(page, "http://second.test/")
	b.mu.Unlock()
	var resume map[string]any
	for len(tools.commands) > 0 {
		command := <-tools.commands
		if command["method"] == "Page.navigate" {
			t.Fatal("navigated before the tab answered")
		}
		resume = command
	}
	tools.replies <- []byte(fmt.Sprintf(`{"id":%v,"result":{}}`, resume["id"]))
	select {
	case command := <-tools.commands:
		if command["method"] != "Page.navigate" || command["params"].(map[string]any)["url"] != "http://second.test/" {
			t.Fatalf("command = %v", command)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting address never opened")
	}
}
