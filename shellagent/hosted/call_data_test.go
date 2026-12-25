package hosted

import (
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

// TestBinaryCallData runs testdata/nativeguest's comparison of binary and
// base64 blobs and images in the per-call and the service runtime.
func TestBinaryCallData(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	code := nativeGuest(t)
	blobs := map[string]any{"permission": PermBlobs, "quotaMB": float64(10), "reason": "Stores test blobs for the comparison"}
	for name, build := range map[string]func(t *testing.T) sandbox{
		"per-call": func(t *testing.T) sandbox {
			sb, _ := newTestWasmSandbox(t, wasmTestSpec(t, blobs), code)
			return sb
		},
		"service": func(t *testing.T) sandbox {
			sb, _ := newTestServiceSandbox(t, serviceTestSpec(t, true, blobs), code)
			return sb
		},
	} {
		t.Run(name, func(t *testing.T) {
			sb := build(t)
			if err := sb.Start(); err != nil {
				t.Fatal(err)
			}
			if response := mustCallPath(t, sb, "/blobs"); response["status"] != float64(200) {
				t.Fatal(response)
			}
			t.Log(mustCallPath(t, sb, "/blob-times")["body"])
		})
	}
}

func TestDataReply(t *testing.T) {
	reply := encodeReply(dataReply(true, []byte("bytes"), map[string]any{"size": 5}), nil)
	if size := binary.LittleEndian.Uint32([]byte(reply[1:])); reply[0] != 0 || reply[5:5+size] != `{"size":5}` || reply[5+size:] != "bytes" {
		t.Fatalf("raw reply %q", reply)
	}
	if reply := encodeReply(dataReply(true, nil, nil), nil); reply != "\x00\x02\x00\x00\x00{}" {
		t.Fatalf("empty raw reply %q", reply)
	}
	var plain struct{ Result map[string]any }
	if err := json.Unmarshal([]byte(encodeReply(dataReply(false, []byte("bytes"), map[string]any{"size": 5}), nil)), &plain); err != nil || plain.Result["base64"] != "Ynl0ZXM=" || plain.Result["size"] != 5.0 {
		t.Fatal(plain, err)
	}
	if !strings.Contains(prelude, "JSON.parse(raw(") {
		t.Fatal("JavaScript no longer parses every reply as JSON; check raw replies")
	}
}
