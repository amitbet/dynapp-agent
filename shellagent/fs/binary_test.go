package fs

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestBinaryReadCompatibility(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bytes")
	if err := os.WriteFile(path, []byte{0, 255, 128, 1}, 0600); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"readChunk", "readChunkBinary", "readBase64"} {
		args := []any{path, float64(2), float64(2)}
		value, err := CallForTransport(method, args, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		raw := value.(BinaryRead)
		expected := []byte{128, 1}
		if method == "readBase64" {
			expected = []byte{0, 255}
		}
		if string(raw.Data) != string(expected) || raw.Metadata["base64"] != nil {
			t.Fatalf("%s: %+v", method, raw)
		}
		legacy, err := Call(method, args, nil)
		if err != nil || legacy.(map[string]any)["base64"] != base64.StdEncoding.EncodeToString(expected) {
			t.Fatalf("%s: %v %v", method, legacy, err)
		}
	}
}
