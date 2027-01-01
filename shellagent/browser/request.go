package browser

import (
	"math"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// request is one message from the app.
type request struct {
	T        string   `json:"t"`
	ID       string   `json:"id"`
	URL      string   `json:"url"`
	Width    float64  `json:"width"`
	Height   float64  `json:"height"`
	Scale    float64  `json:"scale"`
	Kind     string   `json:"kind"`
	X        float64  `json:"x"`
	Y        float64  `json:"y"`
	DX       float64  `json:"dx"`
	DY       float64  `json:"dy"`
	Button   string   `json:"button"`
	Buttons  int      `json:"buttons"`
	Clicks   int      `json:"clicks"`
	Mods     int      `json:"mods"`
	Key      string   `json:"key"`
	Code     string   `json:"code"`
	KeyCode  int      `json:"keyCode"`
	Location int      `json:"location"`
	Repeat   bool     `json:"repeat"`
	Text     string   `json:"text"`
	Commands []string `json:"commands"`
	Seq      int64    `json:"seq"`
	Index    int      `json:"index"`
	Accept   bool     `json:"accept"`
	Value    string   `json:"value"`
	User     string   `json:"user"`
	Password string   `json:"password"`
	Host     string   `json:"host"`
	Name     string   `json:"name"`
	Start    bool     `json:"start"`
	Hard     bool     `json:"hard"`
}

// editCommands are the editing actions a key may carry. The app sends them
// because Ctrl or Cmd shortcuts differ between its device and this one.
var editCommands = map[string]bool{"selectAll": true, "undo": true, "redo": true, "deleteBackward": true}

var mouseKinds = map[string]string{"move": "mouseMoved", "down": "mousePressed", "up": "mouseReleased", "wheel": "mouseWheel"}
var mouseButtons = map[string]bool{"none": true, "left": true, "middle": true, "right": true, "back": true, "forward": true}

func clamp(value, low, high float64) float64 {
	if math.IsNaN(value) {
		return low
	}
	return math.Min(math.Max(value, low), high)
}

// request runs with b.mu held and never waits for the page.
func (b *Browser) request(r request, body []byte) {
	t := b.activeTab()
	switch r.T {
	case "view":
		b.view = view{Width: int(clamp(r.Width, 200, 3840)), Height: int(clamp(r.Height, 150, 2400)), Scale: clamp(r.Scale, 1, 2)}
		if t != nil {
			b.applyView(t)
			b.restartCast()
		}
	case "pause":
		b.paused = true
		b.stopCast()
	case "resume":
		b.paused = false
		b.restartCast()
	case "ack":
		b.ack(r.Seq)
	case "tab.new":
		target := r.URL
		if target == "" {
			target = "about:blank"
		}
		if allowedURL(target) && len(b.order) < maxTabs {
			b.cdp.send("", "Target.createTarget", map[string]any{"url": target})
		}
	case "tab.close":
		if b.tabs[r.ID] != nil {
			b.cdp.send("", "Target.closeTarget", map[string]any{"targetId": r.ID})
		}
	case "tab.select":
		b.activate(r.ID)
	case "dialog":
		if b.dialogs[r.ID] {
			b.cdp.send(r.ID, "Page.handleJavaScriptDialog", map[string]any{"accept": r.Accept, "promptText": r.Value})
		}
	case "certificate":
		if target := b.tabs[r.ID]; target != nil && r.Host != "" {
			if parsed, err := url.Parse(r.URL); err == nil && parsed.Host == r.Host {
				b.certs[r.Host] = true
				b.navigate(target, r.URL)
			}
		}
	case "auth":
		if target := b.tabs[r.ID]; target != nil && target.authURL != "" {
			if parsed, err := url.Parse(target.authURL); err == nil {
				parsed.User = url.UserPassword(r.User, r.Password)
				target.authURL = ""
				b.navigate(target, parsed.String())
			}
		}
	case "file":
		if err := b.upload.write(filepath.Join(b.dir, "transfer"), r.Name, r.Start, body); err != nil {
			b.upload.reset()
			b.notify(map[string]any{"t": "notice", "level": "error", "message": "The upload failed: " + err.Error()})
		}
	case "files.done":
		if files := b.upload.finish(); len(files) > 0 {
			b.cdp.send(b.upload.session, "DOM.setFileInputFiles", map[string]any{"files": files, "backendNodeId": b.upload.node})
		}
	case "files.cancel":
		b.upload.reset()
	case "reset":
		go b.reset()
	}
	if t == nil {
		// The last tab is being replaced; open the address in the new one.
		if r.T == "navigate" && allowedURL(r.URL) {
			b.cdp.send("", "Target.createTarget", map[string]any{"url": r.URL})
		}
		return
	}
	switch r.T {
	case "navigate":
		b.navigate(t, r.URL)
	case "back":
		b.step(t, -1)
	case "forward":
		b.step(t, 1)
	case "reload":
		t.crashed = false
		b.cdp.send(t.session, "Page.reload", map[string]any{"ignoreCache": r.Hard})
	case "stop":
		b.cdp.send(t.session, "Page.stopLoading", nil)
	case "mouse":
		kind := mouseKinds[r.Kind]
		if kind == "" {
			return
		}
		button := r.Button
		if !mouseButtons[button] {
			button = "none"
		}
		params := map[string]any{"type": kind, "x": r.X, "y": r.Y, "button": button, "buttons": r.Buttons & 31, "modifiers": r.Mods & 15, "clickCount": max(0, min(r.Clicks, 3))}
		if r.Kind == "wheel" {
			params["deltaX"], params["deltaY"] = r.DX, r.DY
		}
		b.cdp.send(t.session, "Input.dispatchMouseEvent", params)
	case "key":
		params := map[string]any{"key": r.Key, "code": r.Code, "windowsVirtualKeyCode": r.KeyCode, "modifiers": r.Mods & 15, "location": r.Location}
		switch {
		case r.Kind == "up":
			params["type"] = "keyUp"
		case r.Text != "":
			params["type"], params["text"] = "keyDown", r.Text
		default:
			params["type"] = "rawKeyDown"
		}
		if r.Kind != "up" {
			params["autoRepeat"] = r.Repeat
			commands := []string{}
			for _, command := range r.Commands {
				if editCommands[command] {
					commands = append(commands, command)
				}
			}
			params["commands"] = commands
		}
		b.typed(t, "Input.dispatchKeyEvent", params)
	case "text":
		b.typed(t, "Input.insertText", map[string]any{"text": r.Text})
	case "pick":
		if b.menu.session != "" {
			b.cdp.send(b.menu.session, "Runtime.evaluate", evaluateHelper(pickExpression(r.Index), b.menu.context))
			b.menu = menuRef{}
		}
	case "copy":
		session, context, typed := t.session, t.context, b.lastTyped.reply
		go func() {
			// A busy page may not have handled the typing that made the selection.
			if typed != nil {
				select {
				case <-typed:
				case <-b.cdp.done:
				case <-time.After(typedTimeout):
				}
			}
			var result struct {
				Result struct {
					Value string `json:"value"`
				} `json:"result"`
			}
			_ = b.cdp.call(session, "Runtime.evaluate", evaluateHelper("selection()", context), &result, callTimeout)
			b.mu.Lock()
			b.notify(map[string]any{"t": "copied", "text": clip(result.Result.Value, 512*1024)})
			b.mu.Unlock()
		}()
	}
}

// typed sends typing and remembers the latest, so a copy can wait for it.
func (b *Browser) typed(t *tab, method string, params any) {
	b.cdp.forget(b.lastTyped.id)
	reply := make(chan cdpReply, 1)
	id, err := b.cdp.post(t.session, method, params, reply)
	if err != nil {
		reply = nil
	}
	b.lastTyped = typing{id: id, reply: reply}
}

// reset forgets everything the browser stored: it ends the process and
// removes the profile. The app reconnects to a fresh one.
func (b *Browser) reset() {
	b.mu.Lock()
	c := b.client
	b.client = nil
	b.mu.Unlock()
	b.shutdown()
	err := os.RemoveAll(b.dir)
	for attempt := 0; err != nil && attempt < 20; attempt++ {
		// Windows releases a process's files a moment after it exits.
		time.Sleep(100 * time.Millisecond)
		err = os.RemoveAll(b.dir)
	}
	if c == nil {
		return
	}
	if err != nil {
		c.send(map[string]any{"t": "error", "message": "Browsing data could not be removed: " + err.Error()})
	} else {
		c.send(map[string]any{"t": "closed", "reason": "reset"})
	}
	c.finish()
}
