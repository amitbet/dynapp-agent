package wasmserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestFsChangeDispatch(t *testing.T) {
	defer Serve(nil)
	ctx := map[string]any{"storeId": "acme/photos", "now": 5, "changes": []any{map[string]any{"path": "/p/a.jpg", "op": "create"}},
		"overflow": []any{"/p"}}
	Serve(&Server{Handle: func(*Request, *Context) (*Response, error) { return nil, nil }})
	if got := string(Dispatch("hook", map[string]any{"name": "onFsChange", "ctx": ctx})); got != `{"ok":true,"result":null}` {
		t.Fatalf("without OnFsChange: %s", got)
	}
	var seen *FsChangeContext
	Serve(&Server{OnFsChange: func(ctx *FsChangeContext) error { seen = ctx; return nil }})
	if got := string(Dispatch("hook", map[string]any{"name": "onFsChange", "ctx": ctx})); got != `{"ok":true,"result":null}` {
		t.Fatal(got)
	}
	if seen == nil || seen.StoreID != "acme/photos" || len(seen.Changes) != 1 || seen.Changes[0] != (WatchChange{"/p/a.jpg", "create"}) ||
		len(seen.Overflow) != 1 {
		t.Fatalf("%+v", seen)
	}
	Serve(&Server{OnFsChange: func(*FsChangeContext) error { return &Error{Code: "Boom", Message: "no"} }})
	if got := string(Dispatch("hook", map[string]any{"name": "onFsChange", "ctx": ctx})); !strings.Contains(got, `"code":"Boom"`) {
		t.Fatal(got)
	}
}

func TestWatchLongPoll(t *testing.T) {
	defer func() { TestHost = nil }()
	calls := 0
	TestHost = func(op string, args []byte) []byte {
		if op != "fs.watch" || !strings.Contains(string(args), `"timeoutMs":30000`) {
			t.Errorf("unexpected %s %s", op, args)
		}
		calls++
		switch calls {
		case 1:
			return []byte(`{"result":{"changes":[]}}`) // a timeout
		case 2:
			data, _ := json.Marshal(map[string]any{"result": WatchBatch{Changes: []WatchChange{{"/p/x", "write"}}}})
			return data
		}
		return []byte(`{"error":{"code":"Unavailable","message":"stopped"}}`)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var batches []WatchBatch
	for batch := range FS.Watch(ctx) {
		batches = append(batches, batch)
	}
	if len(batches) != 1 || batches[0].Changes[0].Path != "/p/x" || calls != 3 {
		t.Fatalf("%d calls, batches %+v", calls, batches)
	}
}

func TestGuestPath(t *testing.T) {
	for host, want := range map[string]string{
		"/srv/photos/a.jpg":    "/srv/photos/a.jpg",
		`C:\Photos\2024\a.jpg`: "/c/Photos/2024/a.jpg",
		`d:\`:                  "/d",
		`\\nas\media\tv\x.mkv`: "/unc/nas/media/tv/x.mkv",
	} {
		if got := FS.GuestPath(host); got != want {
			t.Errorf("GuestPath(%q) = %q, want %q", host, got, want)
		}
	}
}
