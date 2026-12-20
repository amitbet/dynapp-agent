package wasmserver

import (
	"net/http"
	"testing"
)

func TestServeGuestFileMarker(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/thumb", func(w http.ResponseWriter, r *http.Request) {
		ServeGuestFile(w, r, "/data/thumbs/x.jpg")
	})
	Serve(&Server{Handle: HTTPHandler(mux)})
	defer Serve(nil)
	got := handleWire(t, map[string]any{"path": "/thumb"}, nil)
	file := got["file"].(map[string]any)
	if file["guestPath"] != "/data/thumbs/x.jpg" || file["path"] != nil || got["body"] != nil {
		t.Fatalf("file %v", got)
	}
}

func TestDiskUsage(t *testing.T) {
	defer func() { TestHost = nil }()
	TestHost = func(op string, args []byte) []byte {
		if op != "disk.usage" {
			t.Errorf("op %s", op)
		}
		return []byte(`{"result":{"usedBytes":1536,"quotaBytes":1048576}}`)
	}
	used, quota, err := Disk.Usage()
	if err != nil || used != 1536 || quota != 1048576 {
		t.Fatal(used, quota, err)
	}
}
