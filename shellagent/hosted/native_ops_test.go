package hosted

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var nativeGuestWasm builtWasm

func nativeGuest(t testing.TB) []byte {
	return buildWasmOnce(t, &nativeGuestWasm, filepath.Join("..", "..", "wasmserver"), "./testdata/nativeguest")
}

// TestNativeOpsMatchStandardLibrary runs wasmserver/native/nativecheck in
// the sandbox: every native operation against Go's standard library, in
// the per-call and the service runtime.
func TestNativeOpsMatchStandardLibrary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	code := nativeGuest(t)
	sandboxes := map[string]func(t *testing.T) sandbox{
		"per-call": func(t *testing.T) sandbox {
			sb, _ := newTestWasmSandbox(t, wasmTestSpec(t), code)
			sb.budget = 2 * time.Minute // the standard library's half is slow
			return sb
		},
		"service": func(t *testing.T) sandbox {
			sb, _ := newTestServiceSandbox(t, serviceTestSpec(t, true), code)
			sb.budget = 2 * time.Minute
			return sb
		},
	}
	for name, build := range sandboxes {
		t.Run(name, func(t *testing.T) {
			sb := build(t)
			if err := sb.Start(); err != nil {
				t.Fatal(err)
			}
			if response := mustCallPath(t, sb, "/check"); response["status"] != float64(200) {
				t.Fatal(response)
			}
			for _, fn := range []string{"hash-in", "hash-out", "huge", "decompress-out", "crc"} {
				if response, err := callPath(sb, "/bad-pointer?fn="+fn); err == nil || !strings.Contains(err.Error(), "pointer out of range") {
					t.Fatalf("%s: %v %v", fn, response, err)
				}
				if err := sb.Start(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestNativeOpCodes(t *testing.T) {
	ctx := context.Background()
	buf := make([]byte, 1024)
	for name, c := range map[string]struct{ got, want int }{
		"hash algorithm":     {nativeHash(ctx, 9, nil, buf), nativeUnsupported},
		"hash output":        {nativeHash(ctx, 3, nil, buf[:31]), nativeShortOutput},
		"large hash output":  {nativeHash(ctx, 4, nil, buf[:63]), nativeShortOutput},
		"aead algorithm":     {nativeAEAD(false, 2, buf[:32], buf[:12], nil, nil, buf), nativeUnsupported},
		"aead key":           {nativeAEAD(false, 1, buf[:31], buf[:12], nil, nil, buf), nativeInvalid},
		"aead nonce":         {nativeAEAD(false, 1, buf[:32], buf[:16], nil, nil, buf), nativeInvalid},
		"aead no nonce":      {nativeAEAD(true, 1, buf[:32], nil, nil, buf[:20], buf), nativeInvalid},
		"aead output":        {nativeAEAD(false, 1, buf[:32], buf[:12], nil, buf[:10], make([]byte, 25)), nativeShortOutput},
		"aead no tag":        {nativeAEAD(true, 1, buf[:32], buf[:12], nil, buf[:15], buf), nativeInvalid},
		"verify large key":   {nativeVerify(ctx, 2, make([]byte, maxNativeKey+1), nil, nil), nativeInvalid},
		"compress output":    {nativeCompress(ctx, formatZlib, 0, buf, make([]byte, 100)), nativeShortOutput},
		"compress no output": {nativeCompress(ctx, formatGzip, 6, nil, nil), nativeShortOutput},
		"decompress nothing": {nativeDecompress(ctx, formatGzip, nil, buf), nativeInvalid},
		"decompress format":  {nativeDecompress(ctx, 0, nil, buf), nativeUnsupported},
	} {
		if c.got != c.want {
			t.Errorf("%s: %d, want %d", name, c.got, c.want)
		}
	}
	for _, state := range [][]byte{nil, buf[:10], buf[:108], append([]byte("sha\x03"), buf[:104]...)} {
		h, code := loadHash(3, state)
		if len(state) == 108 && string(state[:3]) == "sha" {
			if h == nil {
				t.Error("a well-formed state was refused")
			}
			continue
		}
		if h != nil || code != nativeInvalid {
			t.Errorf("state %q gave %v, %d", state, h, code)
		}
	}
}

// Reused decompressors must not leak one caller's data to the next: a
// stream may only refer back to its own output.
func TestNativeDecompressKeepsStreamsApart(t *testing.T) {
	ctx := context.Background()
	secret := bytes.Repeat([]byte("secret!!"), 5000)
	packed := make([]byte, 1<<16)
	n := nativeCompress(ctx, formatDeflate, 6, secret, packed)
	out := make([]byte, len(secret))
	// A stream made with a dictionary refers to data before its start.
	var evil bytes.Buffer
	w, _ := flate.NewWriterDict(&evil, 9, secret[:4096])
	w.Write(secret[:4096])
	w.Close()
	for i := 0; i < 50; i++ {
		if got := nativeDecompress(ctx, formatDeflate, packed[:n], out); got != len(secret) || !bytes.Equal(out, secret) {
			t.Fatal(got)
		}
		clean := make([]byte, 8192)
		if got := nativeDecompress(ctx, formatDeflate, evil.Bytes(), clean); got != nativeInvalid || bytes.Contains(clean, []byte("secret")) {
			t.Fatal(got)
		}
	}
}

func TestNativeOpsStopWithTheCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	data := make([]byte, 4*nativeChunk)
	packed := make([]byte, len(data))
	n := nativeCompress(context.Background(), formatDeflate, 1, data, packed)
	for name, run := range map[string]func(){
		"hash":       func() { nativeHash(ctx, 3, data, make([]byte, sha256.Size)) },
		"compress":   func() { nativeCompress(ctx, formatDeflate, 1, data, make([]byte, len(data))) },
		"decompress": func() { nativeDecompress(ctx, formatDeflate, packed[:n], make([]byte, len(data))) },
	} {
		func() {
			defer func() {
				if err, _ := recover().(error); !errors.Is(err, context.Canceled) {
					t.Errorf("%s went on after the call ended (%v)", name, err)
				}
			}()
			run()
		}()
	}
}

func BenchmarkNativeOps(b *testing.B) {
	ctx := context.Background()
	data := bytes.Repeat([]byte(`{"path":"/photos/2024/img.jpg"}`), 40)
	packed := make([]byte, 4096)
	n := nativeCompress(ctx, formatZlib, 6, data, packed)
	out := make([]byte, 4096)
	b.Run("inflate", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			nativeDecompress(ctx, formatZlib, packed[:n], out)
		}
	})
	b.Run("sha256", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			nativeHash(ctx, 3, data, out)
		}
	})
}
