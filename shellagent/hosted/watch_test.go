package hosted

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func testHub(t *testing.T, quiet, maxDelay time.Duration, limit int, roots ...string) *watchHub {
	t.Helper()
	list := make([]fileRoot, 0, len(roots))
	for _, root := range roots {
		list = append(list, fileRoot{Path: root, real: root})
	}
	hub := newWatchHub(list, false)
	hub.quiet, hub.maxDelay, hub.limit = quiet, maxDelay, limit
	go hub.run()
	t.Cleanup(hub.close)
	return hub
}

func nextBatch(t *testing.T, hub *watchHub, within time.Duration) *WatchBatch {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	batch, err := hub.next(ctx)
	if err != nil {
		t.Fatalf("no batch within %v: %v", within, err)
	}
	return batch
}

func TestWatchHubCoalesces(t *testing.T) {
	a := filepath.Join(string(filepath.Separator), "data", "a")
	hub := testHub(t, 30*time.Millisecond, time.Second, 100, a)
	start := time.Now()
	hub.add(filepath.Join(a, "x.jpg"), watchCreate)
	hub.add(filepath.Join(a, "x.jpg"), watchWrite)
	hub.add(filepath.Join(a, "y.jpg"), watchWrite)
	hub.add(filepath.Join(a, "y.jpg"), watchRemove)
	hub.add(filepath.Join(string(filepath.Separator), "elsewhere", "z"), watchWrite)
	batch := nextBatch(t, hub, 2*time.Second)
	want := []FSChange{{filepath.Join(a, "x.jpg"), watchCreate}, {filepath.Join(a, "y.jpg"), watchRemove}}
	if !slices.Equal(batch.Changes, want) || batch.Overflow != nil {
		t.Fatalf("batch %+v", batch)
	}
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Fatalf("delivered before the quiet period: %v", elapsed)
	}
	// Nothing more is ready.
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	if batch, err := hub.next(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected batch %+v %v", batch, err)
	}
}

func TestWatchHubMaxDelay(t *testing.T) {
	a := filepath.Join(string(filepath.Separator), "data", "a")
	hub := testHub(t, 50*time.Millisecond, 150*time.Millisecond, 1000, a)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
				hub.add(filepath.Join(a, fmt.Sprintf("f%d", i)), watchCreate)
			}
		}
	}()
	start := time.Now()
	batch := nextBatch(t, hub, 2*time.Second)
	if elapsed := time.Since(start); elapsed > 600*time.Millisecond || len(batch.Changes) == 0 {
		t.Fatalf("a constant stream must still flush after maxDelay: %v, %d changes", elapsed, len(batch.Changes))
	}
}

func TestWatchHubOverflow(t *testing.T) {
	sep := string(filepath.Separator)
	a, b := filepath.Join(sep, "data", "a"), filepath.Join(sep, "data", "b")
	hub := testHub(t, 20*time.Millisecond, time.Second, 3, a, b)
	hub.add(filepath.Join(b, "keep"), watchCreate)
	for i := 0; i < 10; i++ {
		hub.add(filepath.Join(a, fmt.Sprintf("f%d", i)), watchCreate)
	}
	hub.add(filepath.Join(b, "keep"), watchWrite)
	batch := nextBatch(t, hub, 2*time.Second)
	if !slices.Equal(batch.Overflow, []string{a}) || !slices.Equal(batch.Changes, []FSChange{{filepath.Join(b, "keep"), watchCreate}}) {
		t.Fatalf("batch %+v", batch)
	}
	// The next batch starts clean.
	hub.add(filepath.Join(a, "again"), watchWrite)
	batch = nextBatch(t, hub, 2*time.Second)
	if batch.Overflow != nil || len(batch.Changes) != 1 {
		t.Fatalf("after overflow %+v", batch)
	}
	// A native overflow and a nested root (the deepest root wins).
	hub.overflow(filepath.Join(b, "deep", "dir"))
	batch = nextBatch(t, hub, 2*time.Second)
	if !slices.Equal(batch.Overflow, []string{b}) {
		t.Fatalf("native overflow %+v", batch)
	}
}

func TestWatchHubHostSpelling(t *testing.T) {
	// Events arrive as real paths and leave as the configured spelling.
	hub := newWatchHub([]fileRoot{{Path: filepath.Join(string(filepath.Separator), "link"), real: filepath.Join(string(filepath.Separator), "private", "real")}}, false)
	root, host, ok := hub.rootFor(filepath.Join(string(filepath.Separator), "private", "real", "x", "y.txt"))
	if !ok || root.Path != filepath.Join(string(filepath.Separator), "link") || host != filepath.Join(string(filepath.Separator), "link", "x", "y.txt") {
		t.Fatalf("rootFor: %v %q", ok, host)
	}
	if _, _, ok := hub.rootFor(filepath.Join(string(filepath.Separator), "private", "realx")); ok {
		t.Fatal("a sibling with the same prefix matched")
	}
}

func TestParseInotify(t *testing.T) {
	record := func(wd int32, mask uint32, cookie uint32, name string) []byte {
		padded := len(name) + 1
		padded += (16 - padded%16) % 16
		buf := make([]byte, 16+padded)
		binary.LittleEndian.PutUint32(buf[0:], uint32(wd))
		binary.LittleEndian.PutUint32(buf[4:], mask)
		binary.LittleEndian.PutUint32(buf[8:], cookie)
		binary.LittleEndian.PutUint32(buf[12:], uint32(padded))
		copy(buf[16:], name)
		return buf
	}
	buf := append(record(1, inCreate|inIsDir, 0, "new folder"), record(2, inMovedFrom, 7, "a.jpg")...)
	buf = append(buf, record(2, inQOverflow, 0, "")...)
	events := parseInotify(buf)
	if len(events) != 3 || events[0].name != "new folder" || events[0].wd != 1 || events[1].cookie != 7 || events[2].mask != inQOverflow {
		t.Fatalf("events %+v", events)
	}
	if parseInotify(buf[:20]) != nil {
		t.Fatal("a truncated record was decoded")
	}
	for mask, want := range map[uint32]string{inCreate: watchCreate, inMovedTo: watchRename, inMovedFrom: watchRename, inDelete: watchRemove,
		inModify: watchWrite, inCloseWrite: watchWrite, inAttrib: watchWrite, inIgnored: ""} {
		if got := inotifyOp(mask); got != want {
			t.Errorf("inotifyOp(%#x) = %q, want %q", mask, got, want)
		}
	}
}

func TestParseNotifyInformation(t *testing.T) {
	record := func(action uint32, name string, last bool) []byte {
		units := utf16.Encode([]rune(name))
		size := 12 + 2*len(units)
		size += (4 - size%4) % 4
		buf := make([]byte, size)
		if !last {
			binary.LittleEndian.PutUint32(buf[0:], uint32(size))
		}
		binary.LittleEndian.PutUint32(buf[4:], action)
		binary.LittleEndian.PutUint32(buf[8:], uint32(2*len(units)))
		for i, unit := range units {
			binary.LittleEndian.PutUint16(buf[12+2*i:], unit)
		}
		return buf
	}
	buf := append(record(fileActionAdded, `Photos\2024\ünïcode.jpg`, false), record(fileActionRenamedNewName, "b.txt", true)...)
	events := parseNotifyInformation(buf)
	if len(events) != 2 || events[0].name != `Photos\2024\ünïcode.jpg` || events[1].action != fileActionRenamedNewName {
		t.Fatalf("events %+v", events)
	}
	for action, want := range map[uint32]string{fileActionAdded: watchCreate, fileActionRemoved: watchRemove, fileActionModified: watchWrite,
		fileActionRenamedOldName: watchRename, fileActionRenamedNewName: watchRename, 99: ""} {
		if got := windowsOp(action); got != want {
			t.Errorf("windowsOp(%d) = %q, want %q", action, got, want)
		}
	}
}

func TestFSEventsOp(t *testing.T) {
	cases := []struct {
		flags  uint32
		exists bool
		want   string
	}{
		{fseItemCreated, true, watchCreate},
		{fseItemCreated | fseItemModified, true, watchCreate},
		{fseItemCreated, false, watchRemove},
		{fseItemRemoved, false, watchRemove},
		{fseItemCreated | fseItemRemoved, true, watchWrite},
		{fseItemRenamed, true, watchRename},
		{fseItemRenamed, false, watchRename},
		{fseItemRenamed | fseItemRemoved, false, watchRemove},
		{fseItemModified, true, watchWrite},
		{fseInodeMetaMod, true, watchWrite},
		{0, true, ""},
	}
	for _, c := range cases {
		if got := fseventsOp(c.flags, c.exists); got != c.want {
			t.Errorf("fseventsOp(%#x, %v) = %q, want %q", c.flags, c.exists, got, c.want)
		}
	}
	if !fseventsOverflow(fseMustScanSubDirs|fseUserDropped) || !fseventsOverflow(fseKernelDropped) || fseventsOverflow(fseItemCreated) {
		t.Fatal("fseventsOverflow")
	}
}

func TestWatchManifest(t *testing.T) {
	spec := filesSpec(t, "wasm", true)
	if !spec.FilesWatch() {
		t.Fatal("watch was not parsed")
	}
	plain := filesSpec(t, "wasm", false)
	if plain.covers(spec) || !spec.covers(plain) {
		t.Fatal("adding watch must pause automatic updates; removing it must not")
	}
	_, err := ParseSpec(map[string]any{"runtime": "wasm", "entry": "server.wasm", "provides": []any{map[string]any{"api": "acme/items", "v": float64(1)}},
		"permissions": []any{perm(PermStore, "watch", true)}})
	if err == nil || !strings.Contains(err.Error(), "watch") {
		t.Fatalf("watch on another permission: %v", err)
	}
}

func TestFSWatchOp(t *testing.T) {
	root := t.TempDir()
	newHost := func(watch bool) *hostAPI {
		return &hostAPI{spec: filesSpec(t, "wasm", watch), config: func() map[string]any { return map[string]any{"folders": []string{root}} }}
	}
	if _, err := newHost(false).run(context.Background(), "fs.watch", json.RawMessage(`{}`)); err == nil || err.(*hostError).Code != "PermissionDenied" {
		t.Fatalf("without watch: %v", err)
	}
	host := newHost(true)
	if _, err := host.run(context.Background(), "fs.watch", json.RawMessage(`{}`)); err == nil || err.(*hostError).Code != "Unavailable" {
		t.Fatalf("before the watcher starts: %v", err)
	}
	hub := newWatchHub(host.fileRoots(), true)
	host.watching.hub = hub
	if _, err := host.run(context.Background(), "fs.watch", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "onFsChange") {
		t.Fatalf("hook mode must refuse the long-poll: %v", err)
	}
	hub.byHook = false
	hub.quiet = 10 * time.Millisecond
	go hub.run()
	defer hub.close()
	if _, err := host.run(context.Background(), "fs.watch", json.RawMessage(`{"timeoutMs": 0}`)); err == nil {
		t.Fatal("timeoutMs 0 accepted")
	}
	result, err := host.run(context.Background(), "fs.watch", json.RawMessage(`{"timeoutMs": 30}`))
	if err != nil || len(result.(WatchBatch).Changes) != 0 {
		t.Fatalf("timeout: %+v %v", result, err)
	}
	real, _ := filepath.EvalSymlinks(root)
	go func() {
		time.Sleep(20 * time.Millisecond)
		hub.add(filepath.Join(real, "new.txt"), watchCreate)
	}()
	result, err = host.watchNext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(result)
	want, _ := json.Marshal(WatchBatch{Changes: []FSChange{{filepath.Join(root, "new.txt"), watchCreate}}})
	if string(data) != string(want) {
		t.Fatalf("got %s want %s", data, want)
	}
	// A worker host (parallel reads) forwards to its parent.
	worker := &hostAPI{parent: host, spec: host.spec, config: host.config}
	if worker.watcher() != hub {
		t.Fatal("worker does not see the parent's watcher")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := host.watchNext(ctx); err == nil || err.(*hostError).Code != "Cancelled" {
		t.Fatalf("cancelled: %v", err)
	}
}

// collector records hub batches until it sees what it waits for.
type collector struct {
	t   *testing.T
	hub *watchHub
	got []FSChange
}

func (c *collector) waitFor(path string, ops ...string) {
	c.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, change := range c.got {
			if change.Path == path && slices.Contains(ops, change.Op) {
				c.got = nil
				return
			}
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		batch, err := c.hub.next(ctx)
		cancel()
		if err != nil {
			c.t.Fatalf("no %v for %s (saw %+v): %v", ops, path, c.got, err)
		}
		c.got = append(c.got, batch.Changes...)
	}
}

// TestNativeWatcher runs the platform watcher on a temp root.
func TestNativeWatcher(t *testing.T) {
	if !watchSupported {
		t.Skip("no native watcher")
	}
	root := t.TempDir()
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	hub := newWatchHub([]fileRoot{{Path: root, real: real}}, false)
	hub.quiet = 50 * time.Millisecond
	go hub.run()
	defer hub.close()
	native, err := startNativeWatcher([]string{real}, hub, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	// FSEvents needs a moment before the stream reports anything.
	time.Sleep(200 * time.Millisecond)
	c := &collector{t: t, hub: hub}

	file := filepath.Join(root, "a.txt")
	if err := os.WriteFile(file, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.waitFor(file, watchCreate)
	time.Sleep(100 * time.Millisecond)
	if err := os.WriteFile(file, []byte("two two"), 0o600); err != nil {
		t.Fatal(err)
	}
	// FSEvents may keep reporting a recently created file as created.
	c.waitFor(file, watchWrite, watchCreate)

	dir := filepath.Join(root, "nested", "deeper")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	c.waitFor(dir, watchCreate)
	time.Sleep(100 * time.Millisecond)
	inner := filepath.Join(dir, "inner.txt")
	_ = os.WriteFile(inner, []byte("x"), 0o600)
	c.waitFor(inner, watchCreate)

	renamed := filepath.Join(root, "b.txt")
	if err := os.Rename(file, renamed); err != nil {
		t.Fatal(err)
	}
	c.waitFor(renamed, watchRename, watchCreate)
	time.Sleep(100 * time.Millisecond)
	if err := os.Remove(renamed); err != nil {
		t.Fatal(err)
	}
	c.waitFor(renamed, watchRemove)
	if err := native.Close(); err != nil {
		t.Fatal(err)
	}
}

const watchSource = `
let seen = [];
let calls = 0;
globalThis.server = {
  handle(req, ctx) {
    if (req.path === "/seen") return { json: { seen, calls } };
    return { status: 404, json: {} };
  },
  onFsChange(ctx) {
    calls++;
    for (const change of ctx.changes) seen.push(change.op + " " + change.path);
    for (const root of ctx.overflow || []) seen.push("overflow " + root);
    return null;
  },
};`

// TestWatchHookFollowsConfig runs onFsChange in a JavaScript server and
// moves the watch to another folder through the owner's config.
func TestWatchHookFollowsConfig(t *testing.T) {
	if !watchSupported {
		t.Skip("no native watcher")
	}
	manifest := publicManifest(0)
	server := manifest["server"].(map[string]any)
	server["assets"] = []any{}
	server["requires"] = append(server["requires"].([]any), CapFSWatch)
	for _, p := range server["permissions"].([]any) {
		if p := p.(map[string]any); p["permission"] == PermFiles {
			p["watch"] = true
		}
	}
	dyner := newFakeDyner(t, manifest, watchSource)
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) { o.CallBudget = 5 * time.Second })
	if _, err := m.Install(context.Background(), "acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	first, second := t.TempDir(), t.TempDir()
	seen := func() string {
		entry, _ := m.Status("acme/notes-server")
		_, body := get(t, fmt.Sprintf("http://127.0.0.1:%d/seen", entry.PublicPort), nil)
		return string(body)
	}
	expect := func(what string, change func()) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for attempt := 0; ; attempt++ {
			if attempt%10 == 0 {
				change()
			}
			body := seen()
			var events struct{ Seen []string }
			if err := json.Unmarshal([]byte(body), &events); err != nil {
				t.Fatalf("decode watch events: %v: %s", err, body)
			}
			for _, event := range events.Seen {
				_, name, _ := strings.Cut(event, " ")
				if name == what {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("waiting for %q: %s", what, body)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{first}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	n := 0
	expect(filepath.Join(first, "one"), func() { n++; _ = os.WriteFile(filepath.Join(first, "one"), []byte(fmt.Sprint(n)), 0o600) })
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{second}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(first, "ignored"), nil, 0o600)
	expect(filepath.Join(second, "two"), func() { n++; _ = os.WriteFile(filepath.Join(second, "two"), []byte(fmt.Sprint(n)), 0o600) })
	if body := seen(); strings.Contains(body, "ignored") {
		t.Fatalf("the old folder is still watched: %s", body)
	}
}
