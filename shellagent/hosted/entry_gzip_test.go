package hosted

import (
	"bytes"
	"compress/gzip"
	"strings"
	"testing"
)

func gzipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestUnpackEntry(t *testing.T) {
	plain := []byte("\x00asm\x01\x00\x00\x00")
	for name, in := range map[string][]byte{"plain": plain, "gzip": gzipped(t, plain)} {
		if got, err := unpackEntry(in); err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("%s: %q, %v", name, got, err)
		}
	}
	packed := gzipped(t, plain)
	for name, tc := range map[string]struct {
		in   []byte
		want string
	}{
		"cut short": {packed[:len(packed)-6], "could not unpack"},
		"empty":     {gzipped(t, nil), "empty"},
		"too large": {gzipped(t, make([]byte, maxUnpackedEntryBytes+1)), "larger than 96 MiB"},
	} {
		if _, err := unpackEntry(tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}
