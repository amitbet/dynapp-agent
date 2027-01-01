package browser

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed helper.js
var helperSource string

const (
	startTimeout = 30 * time.Second
	callTimeout  = 5 * time.Second
	typedTimeout = time.Second
	helperWorld  = "dynapp"
	helperReport = "dynappReport"
	maxTabs      = 40
)

type tab struct {
	// answering is false until the page has answered its setup. Chrome can
	// hang a navigation that overtakes a new tab's first page, so an address
	// opened before then waits in next.
	answering bool
	next      string
	id        string // target id, which is also the main frame id
	session   string
	title     string
	url       string
	loading   bool
	canBack   bool
	canNext   bool
	crashed   bool
	context   int64  // helper world of the main frame
	document  string // URL of the main document being loaded
	frames    map[string]bool
	authURL   string
	openerTab string
	refused   map[string]any // certificate question for the failing load
}

type view struct {
	Width, Height int
	Scale         float64
}

// Browser is one Chromium process with its tabs and, at most, one app
// connection driving it.
type Browser struct {
	executable string
	dir        string
	blocked    []int
	ready      chan struct{}
	gone       chan struct{}
	onGone     func()
	startErr   error
	attached   chan struct{} // closed once the first tab is there

	cdp       *cdp
	stop      func()
	version   string
	userAgent string

	mu        sync.Mutex
	client    *client
	idle      *time.Timer
	tabs      map[string]*tab
	order     []string
	active    string
	sessions  map[string]string // DevTools session → tab id
	view      view
	paused    bool
	certs     map[string]bool // host:port the user accepted
	cast      screencast
	menu      menuRef
	lastTyped typing
	upload    upload
	saves     map[string]string // download guid → file name
	dialogs   map[string]bool   // sessions with an open dialog
}

// typing is the page's pending answer to the latest key or text.
type typing struct {
	id    int64
	reply chan cdpReply
}

type menuRef struct {
	session string
	context int64
}

func (b *Browser) start() {
	defer close(b.ready)
	if err := b.launch(); err != nil {
		b.startErr = err
		if b.stop != nil {
			b.stop()
		}
		close(b.gone)
		b.onGone()
	}
}

func (b *Browser) launch() error {
	profile := filepath.Join(b.dir, "profile")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		return err
	}
	_ = os.RemoveAll(filepath.Join(b.dir, "transfer"))
	rules := make([]string, 0, len(b.blocked))
	for _, port := range b.blocked {
		// Every host: an address list would miss spellings of loopback such
		// as [::ffff:127.0.0.1].
		rules = append(rules, fmt.Sprintf("MAP *:%d ~NOTFOUND", port))
	}
	command := exec.Command(b.executable,
		"--headless=new", "--user-data-dir="+profile,
		"--no-first-run", "--no-default-browser-check", "--hide-crash-restore-bubble",
		// Frames follow the browser's own scale, not the emulated one.
		"--force-device-scale-factor=2",
		"--host-resolver-rules="+strings.Join(rules, ","),
		"--mute-audio", "--disable-extensions", "--disable-sync", "--disable-component-update",
		// Headless has nobody to answer a keychain prompt. The profile
		// directory is private to this user.
		"--password-store=basic", "--use-mock-keychain",
	)
	var output tail
	command.Stderr = &output
	tools, stop, err := startDevtools(command, profile, startTimeout)
	if err != nil {
		return fmt.Errorf("The browser could not start: %w", err)
	}
	b.stop = stop
	b.cdp = newCDP(tools)
	b.attached = make(chan struct{})
	b.tabs, b.sessions = map[string]*tab{}, map[string]string{}
	b.certs, b.saves, b.dialogs = map[string]bool{}, map[string]string{}, map[string]bool{}
	b.view = view{Width: 1280, Height: 800, Scale: 1}
	go func() {
		b.cdp.run(b.handle)
		stop()
		_ = command.Wait()
		tools.close()
		b.ended()
	}()
	var version struct {
		Product   string `json:"product"`
		UserAgent string `json:"userAgent"`
	}
	if err := b.cdp.call("", "Browser.getVersion", nil, &version, startTimeout); err != nil {
		if detail := output.last(); detail != "" {
			return fmt.Errorf("The browser could not start: %s", detail)
		}
		return fmt.Errorf("The browser could not start: %w", err)
	}
	b.version = version.Product
	// Sites treat the headless token as a robot and refuse to serve it.
	b.userAgent = strings.ReplaceAll(version.UserAgent, "HeadlessChrome", "Chrome")
	transfer := filepath.Join(b.dir, "transfer", "downloads")
	if err := os.MkdirAll(transfer, 0o700); err != nil {
		return err
	}
	b.cdp.send("", "Browser.setDownloadBehavior", map[string]any{"behavior": "allowAndName", "downloadPath": transfer, "eventsEnabled": true})
	pages := []map[string]any{{"type": "page"}}
	b.cdp.send("", "Target.setDiscoverTargets", map[string]any{"discover": true, "filter": pages})
	b.cdp.send("", "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true, "filter": pages})
	select {
	case <-b.attached:
		return nil
	case <-b.cdp.done:
		return fmt.Errorf("The browser could not start: %s", output.last())
	case <-time.After(startTimeout):
		return errors.New("The browser opened no page in time")
	}
}

// ended runs once the process is gone, for whatever reason.
func (b *Browser) ended() {
	<-b.ready
	b.mu.Lock()
	c := b.client
	b.client = nil
	if b.idle != nil {
		b.idle.Stop()
	}
	b.upload.reset()
	b.mu.Unlock()
	if b.startErr == nil {
		close(b.gone)
		b.onGone()
	}
	if c != nil {
		c.send(map[string]any{"t": "closed", "reason": "exited"})
		c.finish()
	}
}

// shutdown lets the browser save cookies, then makes sure it is gone.
func (b *Browser) shutdown() {
	<-b.ready
	if b.startErr != nil {
		return
	}
	b.cdp.send("", "Browser.close", nil)
	select {
	case <-b.gone:
	case <-time.After(5 * time.Second):
		b.stop()
		<-b.gone
	}
}

// serve runs one app connection.
func (b *Browser) serve(c *client, first request) {
	b.mu.Lock()
	previous := b.client
	b.client = c
	b.paused = false
	if b.idle != nil {
		b.idle.Stop()
		b.idle = nil
	}
	c.send(map[string]any{"t": "ready", "platform": runtime.GOOS, "browser": b.version})
	b.sendTabs()
	b.request(first, nil)
	b.mu.Unlock()
	if previous != nil {
		previous.send(map[string]any{"t": "closed", "reason": "replaced"})
		previous.finish()
	}
	for {
		var request request
		body, err := readRecord(c.conn, &request)
		if err != nil {
			break
		}
		b.mu.Lock()
		if b.client != c {
			// Replaced or reset: its last message is on the way out.
			b.mu.Unlock()
			continue
		}
		b.request(request, body)
		b.mu.Unlock()
	}
	c.close()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client != c {
		return
	}
	b.client = nil
	b.upload.reset()
	b.stopCast()
	b.idle = time.AfterFunc(idleTimeout, func() {
		b.mu.Lock()
		unused := b.client == nil
		b.mu.Unlock()
		if unused {
			b.shutdown()
		}
	})
}

// The methods below run with b.mu held unless they say otherwise.

func (b *Browser) notify(message map[string]any) {
	if b.client != nil {
		b.client.send(message)
	}
}

func (b *Browser) sendTabs() {
	tabs := make([]map[string]any, 0, len(b.order))
	for _, id := range b.order {
		t := b.tabs[id]
		tabs = append(tabs, map[string]any{
			"id": t.id, "title": t.title, "url": displayURL(t.url), "loading": t.loading,
			"back": t.canBack, "forward": t.canNext, "crashed": t.crashed,
		})
	}
	b.notify(map[string]any{"t": "tabs", "tabs": tabs, "active": b.active})
}

// displayURL hides credentials and the blank page's address.
func displayURL(raw string) string {
	if raw == "about:blank" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User == nil {
		return raw
	}
	parsed.User = nil
	return parsed.String()
}

// allowedURL keeps navigation on the web: file: and chrome: pages would reach
// around the permissions an app holds.
func allowedURL(raw string) bool {
	if raw == "about:blank" {
		return true
	}
	parsed, err := url.Parse(raw)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

func (b *Browser) activeTab() *tab { return b.tabs[b.active] }

func (b *Browser) applyView(t *tab) {
	b.cdp.send(t.session, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width": b.view.Width, "height": b.view.Height, "deviceScaleFactor": b.view.Scale, "mobile": false,
	})
}

func (b *Browser) activate(id string) {
	t := b.tabs[id]
	if t == nil {
		return
	}
	if b.active != id {
		b.stopCast()
		b.active = id
	}
	b.cdp.send("", "Target.activateTarget", map[string]any{"targetId": id})
	b.applyView(t)
	b.startCast()
	b.sendTabs()
}

func (b *Browser) removeTab(id string) {
	t := b.tabs[id]
	if t == nil {
		return
	}
	delete(b.tabs, id)
	index := 0
	for i, entry := range b.order {
		if entry == id {
			index = i
			b.order = append(b.order[:i], b.order[i+1:]...)
			break
		}
	}
	if b.active != id {
		b.sendTabs()
		return
	}
	b.cast = screencast{}
	b.active = ""
	if len(b.order) == 0 {
		// Closing the last tab leaves a fresh one, which attaches as active.
		b.cdp.send("", "Target.createTarget", map[string]any{"url": "about:blank"})
		b.sendTabs()
		return
	}
	next := b.order[min(index, len(b.order)-1)]
	if b.tabs[t.openerTab] != nil {
		next = t.openerTab
	}
	b.activate(next)
}

func (b *Browser) refreshHistory(id, session string) {
	entries, current, err := b.history(session)
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if t := b.tabs[id]; t != nil && len(entries) > current {
		if title := entries[current].Title; title != "" {
			t.title = title
		}
		t.canBack, t.canNext = current > 0, current < len(entries)-1
		b.sendTabs()
	}
}

type historyEntry struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
}

// history does not need b.mu.
func (b *Browser) history(session string) ([]historyEntry, int, error) {
	var result struct {
		CurrentIndex int            `json:"currentIndex"`
		Entries      []historyEntry `json:"entries"`
	}
	if err := b.cdp.call(session, "Page.getNavigationHistory", nil, &result, callTimeout); err != nil {
		return nil, 0, err
	}
	return result.Entries, result.CurrentIndex, nil
}

func (b *Browser) step(t *tab, by int) {
	session := t.session
	go func() {
		entries, current, err := b.history(session)
		if err == nil && current+by >= 0 && current+by < len(entries) {
			b.cdp.send(session, "Page.navigateToHistoryEntry", map[string]any{"entryId": entries[current+by].ID})
		}
	}()
}

func (b *Browser) navigate(t *tab, raw string) {
	if !allowedURL(raw) {
		b.notify(map[string]any{"t": "notice", "level": "error", "message": "Only http and https addresses can be opened."})
		return
	}
	t.crashed = false
	if !t.answering {
		t.next = raw
		return
	}
	b.cdp.send(t.session, "Page.navigate", map[string]any{"url": raw})
}

// setup prepares a page or a cross-origin frame before its scripts run.
func (b *Browser) setup(session string, page bool) {
	send := func(method string, params any) { b.cdp.send(session, method, params) }
	send("Page.enable", nil)
	send("Runtime.enable", nil)
	// Only status codes are needed, so keep no response bodies.
	send("Network.enable", map[string]any{"maxTotalBufferSize": 1, "maxResourceBufferSize": 1})
	send("Emulation.setUserAgentOverride", map[string]any{"userAgent": b.userAgent})
	send("Runtime.addBinding", map[string]any{"name": helperReport, "executionContextName": helperWorld})
	send("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": helperSource, "worldName": helperWorld, "runImmediately": true})
	send("Page.setInterceptFileChooserDialog", map[string]any{"enabled": true})
	send("Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true, "filter": []map[string]any{{"type": "iframe"}}})
	if page {
		send("Security.enable", nil)
		send("Security.setOverrideCertificateErrors", map[string]any{"override": true})
		send("Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
	}
	reply := make(chan cdpReply, 1)
	id, err := b.cdp.post(session, "Runtime.runIfWaitingForDebugger", nil, reply)
	if !page || err != nil {
		b.cdp.forget(id)
		return
	}
	go func() {
		select {
		case <-reply:
		case <-b.cdp.done:
			return
		case <-time.After(startTimeout):
			b.cdp.forget(id)
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		t := b.tabs[b.sessions[session]]
		if t == nil {
			return
		}
		t.answering = true
		if next := t.next; next != "" {
			t.next = ""
			b.navigate(t, next)
		}
	}()
}

// handle processes one DevTools event, without b.mu held.
func (b *Browser) handle(event cdpEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var p struct {
		SessionID  string `json:"sessionId"`
		TargetID   string `json:"targetId"`
		TargetInfo struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			Title    string `json:"title"`
			URL      string `json:"url"`
			OpenerID string `json:"openerId"`
		} `json:"targetInfo"`
		FrameID string `json:"frameId"`
		Frame   struct {
			ID       string `json:"id"`
			ParentID string `json:"parentId"`
			URL      string `json:"url"`
		} `json:"frame"`
		URL     string `json:"url"`
		Context struct {
			ID      int64  `json:"id"`
			Name    string `json:"name"`
			AuxData struct {
				FrameID string `json:"frameId"`
			} `json:"auxData"`
		} `json:"context"`
		Name               string `json:"name"`
		Payload            string `json:"payload"`
		ExecutionContextID int64  `json:"executionContextId"`
		Type               string `json:"type"`
		Message            string `json:"message"`
		DefaultPrompt      string `json:"defaultPrompt"`
		DocumentURL        string `json:"documentURL"`
		Response           struct {
			URL     string            `json:"url"`
			Status  int               `json:"status"`
			Headers map[string]string `json:"headers"`
		} `json:"response"`
		EventID       int    `json:"eventId"`
		ErrorType     string `json:"errorType"`
		RequestURL    string `json:"requestURL"`
		Mode          string `json:"mode"`
		BackendNodeID int64  `json:"backendNodeId"`
		GUID          string `json:"guid"`
		SuggestedName string `json:"suggestedFilename"`
		State         string `json:"state"`
	}
	if event.Method == "Page.screencastFrame" {
		b.frame(event)
		return
	}
	// A page can send header values or ids of an unexpected type; a field that
	// does not fit stays empty.
	_ = json.Unmarshal(event.Params, &p)
	id := b.sessions[event.SessionID]
	t := b.tabs[id]
	main := t != nil && event.SessionID == t.session

	switch event.Method {
	case "Target.attachedToTarget":
		if p.TargetInfo.Type == "iframe" {
			if t != nil {
				b.sessions[p.SessionID] = id
				b.setup(p.SessionID, false)
			}
			return
		}
		if p.TargetInfo.Type != "page" {
			return
		}
		added := &tab{id: p.TargetInfo.TargetID, session: p.SessionID, title: p.TargetInfo.Title, url: p.TargetInfo.URL, openerTab: p.TargetInfo.OpenerID}
		b.tabs[added.id] = added
		b.sessions[p.SessionID] = added.id
		b.order = append(b.order, added.id)
		b.setup(p.SessionID, true)
		if len(b.order) > maxTabs {
			b.cdp.send("", "Target.closeTarget", map[string]any{"targetId": added.id})
			return
		}
		b.activate(added.id)
		select {
		case <-b.attached:
		default:
			close(b.attached)
		}
	case "Target.detachedFromTarget":
		detached := b.sessions[p.SessionID]
		delete(b.sessions, p.SessionID)
		delete(b.dialogs, p.SessionID)
		if gone := b.tabs[detached]; gone != nil && gone.session == p.SessionID {
			b.removeTab(detached)
		}
	case "Target.targetInfoChanged":
		if changed := b.tabs[p.TargetInfo.TargetID]; changed != nil && (changed.title != p.TargetInfo.Title || changed.url != p.TargetInfo.URL) {
			changed.title, changed.url = p.TargetInfo.Title, p.TargetInfo.URL
			b.sendTabs()
		}
	case "Inspector.targetCrashed":
		if main {
			t.crashed, t.loading = true, false
			b.sendTabs()
		}
	case "Page.frameStartedLoading", "Page.frameStoppedLoading":
		if loading := event.Method == "Page.frameStartedLoading"; main && p.FrameID == t.id && t.loading != loading {
			t.loading = loading
			if !loading {
				go b.refreshHistory(id, t.session)
			}
			b.sendTabs()
		}
	case "Page.frameNavigated":
		if main && p.Frame.ParentID == "" {
			t.url, t.crashed = p.Frame.URL, false
			go b.refreshHistory(id, t.session)
			if id == b.active {
				b.notify(map[string]any{"t": "focus", "editable": false})
			}
		}
	case "Page.navigatedWithinDocument":
		if main && p.FrameID == t.id {
			t.url = p.URL
			go b.refreshHistory(id, t.session)
		}
	case "Runtime.executionContextCreated":
		if main && p.Context.Name == helperWorld && p.Context.AuxData.FrameID == t.id {
			t.context = p.Context.ID
		}
	case "Runtime.bindingCalled":
		if t != nil && p.Name == helperReport {
			b.report(t, event.SessionID, p.ExecutionContextID, p.Payload)
		}
	case "Page.javascriptDialogOpening":
		if t == nil {
			return
		}
		if b.client == nil {
			// Nobody can answer, and an open dialog blocks the page.
			b.cdp.send(event.SessionID, "Page.handleJavaScriptDialog", map[string]any{"accept": p.Type == "beforeunload"})
			return
		}
		b.dialogs[event.SessionID] = true
		if b.active != id {
			b.activate(id)
		}
		b.notify(map[string]any{"t": "dialog", "id": event.SessionID, "kind": p.Type, "message": clip(p.Message, 4000), "value": clip(p.DefaultPrompt, 4000), "url": displayURL(p.URL)})
	case "Page.javascriptDialogClosed":
		if b.dialogs[event.SessionID] {
			delete(b.dialogs, event.SessionID)
			b.notify(map[string]any{"t": "dialog.closed", "id": event.SessionID})
		}
	case "Network.requestWillBeSent":
		if main && p.Type == "Document" && p.FrameID == t.id {
			t.document = p.DocumentURL
		}
	case "Network.responseReceived":
		if main && p.Type == "Document" && p.FrameID == t.id && p.Response.Status == 401 {
			for name, value := range p.Response.Headers {
				scheme := strings.ToLower(value)
				if strings.EqualFold(name, "www-authenticate") && (strings.HasPrefix(scheme, "basic") || strings.HasPrefix(scheme, "digest")) {
					t.authURL = p.Response.URL
					b.notify(map[string]any{"t": "auth", "tab": id, "url": displayURL(p.Response.URL)})
				}
			}
		}
	case "Security.certificateError":
		target, err := url.Parse(p.RequestURL)
		accepted := err == nil && b.certs[target.Host]
		action := "cancel"
		if accepted {
			action = "continue"
		}
		b.cdp.send(event.SessionID, "Security.handleCertificateError", map[string]any{"eventId": p.EventID, "action": action})
		if !accepted && err == nil && main && t.document == p.RequestURL {
			// Ask once this load has failed: accepting earlier would race it.
			t.refused = map[string]any{"t": "certificate", "tab": id, "host": target.Host, "url": displayURL(p.RequestURL), "error": p.ErrorType}
		}
	case "Network.loadingFailed":
		if main && p.Type == "Document" && t.refused != nil {
			b.notify(t.refused)
			t.refused = nil
		}
	case "Page.fileChooserOpened":
		if t != nil && b.client != nil {
			b.upload.reset()
			b.upload = upload{session: event.SessionID, node: p.BackendNodeID}
			b.notify(map[string]any{"t": "chooser", "multiple": p.Mode == "selectMultiple"})
		}
	case "Browser.downloadWillBegin":
		b.saves[p.GUID] = p.SuggestedName
		b.notify(map[string]any{"t": "notice", "level": "info", "message": "Downloading " + clip(p.SuggestedName, 200)})
	case "Browser.downloadProgress":
		name, known := b.saves[p.GUID]
		if !known || p.State == "inProgress" {
			return
		}
		delete(b.saves, p.GUID)
		partial := filepath.Join(b.dir, "transfer", "downloads", filepath.Base(p.GUID))
		if p.State != "completed" {
			_ = os.Remove(partial)
			b.notify(map[string]any{"t": "notice", "level": "error", "message": "Download canceled: " + clip(name, 200)})
			return
		}
		go func() {
			saved, err := saveDownload(partial, name)
			message := map[string]any{"t": "download", "name": filepath.Base(saved), "path": saved}
			if err != nil {
				message = map[string]any{"t": "notice", "level": "error", "message": "The download could not be saved: " + err.Error()}
			}
			b.mu.Lock()
			b.notify(message)
			b.mu.Unlock()
		}()
	}
}

// report forwards what the page helper saw. Its world is isolated from page
// scripts, but the text inside still comes from the page.
func (b *Browser) report(t *tab, session string, context int64, payload string) {
	var message struct {
		Kind      string `json:"kind"`
		Title     string `json:"title"`
		Cursor    string `json:"cursor"`
		Editable  bool   `json:"editable"`
		InputMode string `json:"inputMode"`
		Selected  int    `json:"selected"`
		Place     *struct {
			Left   float64 `json:"left"`
			Top    float64 `json:"top"`
			Bottom float64 `json:"bottom"`
		} `json:"place"`
		Options []struct {
			Label    string `json:"label"`
			Group    string `json:"group"`
			Disabled bool   `json:"disabled"`
			Hidden   bool   `json:"hidden"`
		} `json:"options"`
	}
	if json.Unmarshal([]byte(payload), &message) != nil {
		return
	}
	if message.Kind == "title" {
		if session == t.session && message.Title != "" && message.Title != t.title {
			t.title = clip(message.Title, 500)
			b.sendTabs()
		}
		return
	}
	if t.id != b.active {
		return
	}
	switch message.Kind {
	case "cursor":
		b.notify(map[string]any{"t": "cursor", "cursor": clip(message.Cursor, 40)})
	case "focus":
		b.notify(map[string]any{"t": "focus", "editable": message.Editable, "inputMode": clip(message.InputMode, 40)})
	case "select":
		b.menu = menuRef{session: session, context: context}
		b.notify(map[string]any{"t": "select", "options": message.Options, "selected": message.Selected, "place": message.Place})
	}
}

func clip(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "") + "…"
}

// tail keeps the end of the browser's stderr for start failures.
type tail struct {
	mu   sync.Mutex
	data []byte
}

func (t *tail) Write(data []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.data = append(t.data, data...)
	if extra := len(t.data) - 4096; extra > 0 {
		t.data = append([]byte(nil), t.data[extra:]...)
	}
	return len(data), nil
}

func (t *tail) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(string(t.data)), "\n")
	return clip(strings.TrimSpace(lines[len(lines)-1]), 400)
}

func evaluateHelper(expression string, context int64) map[string]any {
	return map[string]any{"expression": "globalThis.dynappHelper?." + expression, "contextId": context, "returnByValue": true}
}

func pickExpression(index int) string { return "pick(" + strconv.Itoa(index) + ")" }
