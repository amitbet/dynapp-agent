package hosted

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// filesHost is a hostAPI with server.files over root (and server.blobs).
func filesHost(t *testing.T, roots ...string) *hostAPI {
	t.Helper()
	spec, err := ParseSpec(map[string]any{
		"entry": "server.js", "provides": []any{map[string]any{"api": "acme/media", "v": float64(1)}},
		"permissions": []any{
			map[string]any{"permission": "server.files", "reason": "Reads the folders you choose for this test.", "configKey": "folders"},
			map[string]any{"permission": "server.blobs", "reason": "Stores test blobs for this test server."},
		},
		"config": []any{map[string]any{"key": "folders", "type": "paths", "label": "Folders"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	list := make([]any, 0, len(roots))
	for _, root := range roots {
		list = append(list, root)
	}
	values := effectiveConfig(spec.Config, map[string]any{"folders": list})
	log := newServerLog(filepath.Join(t.TempDir(), "log"))
	t.Cleanup(log.Close)
	return &hostAPI{spec: spec, dataDir: t.TempDir(), log: log, config: func() map[string]any { return values }}
}

func hostCall(t *testing.T, h *hostAPI, op string, args any) (map[string]any, *hostError) {
	t.Helper()
	payload, _ := json.Marshal(args)
	var reply struct {
		Result json.RawMessage `json:"result"`
		Error  *hostError      `json:"error"`
	}
	if err := json.Unmarshal([]byte(h.dispatch(t.Context(), op, string(payload))), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Error != nil {
		return nil, reply.Error
	}
	var result map[string]any
	_ = json.Unmarshal(reply.Result, &result)
	if result == nil && string(reply.Result) != "null" {
		result = map[string]any{"value": json.RawMessage(reply.Result)}
	}
	return result, nil
}

func TestFilesConfinement(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "media")
	outside := filepath.Join(base, "private")
	for _, dir := range []string{filepath.Join(root, "Movies"), outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(root, "Movies", "a.txt"), []byte("hello world"), 0o600)
	_ = os.WriteFile(filepath.Join(root, ".hidden"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600)
	symlinks := runtime.GOOS != "windows"
	if symlinks {
		_ = os.Symlink(outside, filepath.Join(root, "escape"))
		_ = os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "secret-link"))
		_ = os.Symlink(filepath.Join(root, "Movies"), filepath.Join(root, "inside-link"))
	}
	h := filesHost(t, root, filepath.Join(base, "missing"))

	roots, herr := hostCall(t, h, "fs.roots", map[string]any{})
	if herr != nil {
		t.Fatal(herr)
	}
	var rootList []fileRoot
	data, _ := json.Marshal(roots["value"])
	_ = json.Unmarshal(data, &rootList)
	if len(rootList) != 1 || rootList[0].Path != root || rootList[0].Name != "media" {
		t.Fatalf("roots = %s", data)
	}

	listing, herr := hostCall(t, h, "fs.list", map[string]any{"path": root})
	if herr != nil {
		t.Fatal(herr)
	}
	var names []string
	for _, entry := range listing["entries"].([]any) {
		names = append(names, entry.(map[string]any)["name"].(string))
	}
	if !slices.Contains(names, ".hidden") || !slices.Contains(names, "Movies") {
		t.Fatalf("names = %v", names)
	}

	read, herr := hostCall(t, h, "fs.read", map[string]any{"path": filepath.Join(root, "Movies", "a.txt"), "offset": 6, "length": 3})
	if herr != nil {
		t.Fatal(herr)
	}
	if decoded, _ := base64.StdEncoding.DecodeString(read["base64"].(string)); string(decoded) != "wor" || read["size"].(float64) != 11 {
		t.Fatalf("read = %v", read)
	}
	// raw: the same bytes without JSON; errors stay JSON.
	rawRead := func(name string, offset int) string {
		payload, _ := json.Marshal(map[string]any{"path": filepath.Join(root, "Movies", name), "offset": offset, "length": 3, "raw": true})
		return h.dispatch(t.Context(), "fs.read", string(payload))
	}
	if got := rawRead("a.txt", 6); got != "\x00\x0b\x00\x00\x00\x00\x00\x00\x00wor" {
		t.Fatalf("raw read = %q", got)
	}
	if got := rawRead("a.txt", 99); got != "\x00\x0b\x00\x00\x00\x00\x00\x00\x00" {
		t.Fatalf("raw read past the end = %q", got)
	}
	if got := rawRead("missing.txt", 0); !strings.HasPrefix(got, `{"error":`) {
		t.Fatalf("raw read of a missing file = %q", got)
	}
	stat, herr := hostCall(t, h, "fs.stat", map[string]any{"path": filepath.Join(root, "Movies")})
	if herr != nil || stat["isDir"] != true {
		t.Fatalf("stat = %v %v", stat, herr)
	}
	if missing, herr := hostCall(t, h, "fs.stat", map[string]any{"path": filepath.Join(root, "nope")}); herr != nil || missing != nil {
		t.Fatalf("missing stat = %v %v", missing, herr)
	}

	denied := []string{
		outside,
		filepath.Join(outside, "secret.txt"),
		root + string(filepath.Separator) + ".." + string(filepath.Separator) + "private" + string(filepath.Separator) + "secret.txt",
		filepath.Join(base, "media-other"),
		"relative/path",
	}
	if symlinks {
		denied = append(denied, filepath.Join(root, "escape", "secret.txt"), filepath.Join(root, "secret-link"), filepath.Join(root, "escape"))
	}
	for _, p := range denied {
		for _, op := range []string{"fs.read", "fs.list", "fs.stat"} {
			if _, herr := hostCall(t, h, op, map[string]any{"path": p}); herr == nil || herr.Code != "PermissionDenied" && herr.Code != "InvalidArgument" {
				t.Errorf("%s %s: %v", op, p, herr)
			}
		}
	}
	if symlinks {
		if _, herr := hostCall(t, h, "fs.read", map[string]any{"path": filepath.Join(root, "inside-link", "a.txt")}); herr != nil {
			t.Errorf("a link that stays inside the root was refused: %v", herr)
		}
	}
	if _, herr := hostCall(t, h, "fs.read", map[string]any{"path": filepath.Join(root, "Movies", "a.txt"), "length": 2 << 20}); herr == nil {
		t.Error("a read larger than 1 MiB was accepted")
	}

	plain := &hostAPI{spec: &Spec{}}
	if _, herr := hostCall(t, plain, "fs.roots", map[string]any{}); herr == nil || herr.Code != "PermissionDenied" {
		t.Errorf("fs without server.files: %v", herr)
	}
	if _, herr := hostCall(t, plain, "media.probe", map[string]any{"path": root}); herr == nil || herr.Code != "PermissionDenied" {
		t.Errorf("media without server.media: %v", herr)
	}
	if _, herr := hostCall(t, plain, "ws.list", map[string]any{}); herr == nil || herr.Code != "PermissionDenied" {
		t.Errorf("ws without server.http: %v", herr)
	}
}

func testPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.NRGBA{uint8(x), uint8(y), 128, 200})
		}
	}
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, img); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestImageOps(t *testing.T) {
	root := t.TempDir()
	data := testPNG(t, 400, 200)
	_ = os.WriteFile(filepath.Join(root, "poster.png"), data, 0o600)
	h := filesHost(t, root)

	info, herr := hostCall(t, h, "image.info", map[string]any{"source": map[string]any{"path": filepath.Join(root, "poster.png")}})
	if herr != nil || info["width"].(float64) != 400 || info["height"].(float64) != 200 || info["mime"] != "image/png" {
		t.Fatalf("info = %v %v", info, herr)
	}
	for format, mime := range map[string]string{"jpeg": "image/jpeg", "png": "image/png", "webp": "image/jpeg"} {
		out, herr := hostCall(t, h, "image.resize", map[string]any{"source": map[string]any{"base64": base64.StdEncoding.EncodeToString(data)},
			"maxWidth": 100, "maxHeight": 100, "quality": 80, "format": format})
		if herr != nil {
			t.Fatal(herr)
		}
		if out["width"].(float64) != 100 || out["height"].(float64) != 50 || out["mime"] != mime {
			t.Fatalf("%s: %v %v %v", format, out["width"], out["height"], out["mime"])
		}
		decoded, _ := base64.StdEncoding.DecodeString(out["base64"].(string))
		if config, _, err := image.DecodeConfig(bytes.NewReader(decoded)); err != nil || config.Width != 100 {
			t.Fatalf("%s output does not decode: %v", format, err)
		}
	}
	if _, herr := hostCall(t, h, "blobs.put", map[string]any{"key": "p.png", "base64": base64.StdEncoding.EncodeToString(data), "mime": "image/png"}); herr != nil {
		t.Fatal(herr)
	}
	if out, herr := hostCall(t, h, "image.resize", map[string]any{"source": map[string]any{"blob": "p.png"}, "maxWidth": 1000}); herr != nil || out["width"].(float64) != 400 {
		t.Fatalf("no upscaling expected: %v %v", out, herr)
	}
	if out, herr := hostCall(t, h, "image.resize", map[string]any{"source": map[string]any{"blob": "p.png"}, "crop": map[string]any{"x": 10, "y": 10, "width": 100, "height": 60},
		"maxWidth": 40, "maxHeight": 40, "fill": true}); herr != nil || out["width"].(float64) != 40 || out["height"].(float64) != 40 {
		t.Fatalf("crop+fill: %v %v", out, herr)
	}
	for _, bad := range []map[string]any{{"crop": map[string]any{"x": -1, "y": 0, "width": 10, "height": 10}}, {"fill": true, "maxWidth": 10}, {"crop": map[string]any{"x": 5000, "y": 0, "width": 10, "height": 10}}} {
		bad["source"] = map[string]any{"blob": "p.png"}
		if _, herr := hostCall(t, h, "image.resize", bad); herr == nil || herr.Code != "InvalidArgument" {
			t.Errorf("%v: %v", bad, herr)
		}
	}
	// image.info applies the same pixel cap as image.resize.
	ihdr := []byte("IHDR\x00\x00\x27\x10\x00\x00\x13\x88\x08\x02\x00\x00\x00") // 10000 x 5000
	header := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0d"), ihdr...)
	header = binary.BigEndian.AppendUint32(header, crc32.ChecksumIEEE(ihdr))
	if _, herr := hostCall(t, h, "image.info", map[string]any{"source": map[string]any{"base64": base64.StdEncoding.EncodeToString(header)}}); herr == nil || herr.Code != "InvalidArgument" {
		t.Errorf("50 MP image.info: %v", herr)
	}
	huge := strings.Repeat("A", base64.StdEncoding.EncodedLen(maxImageSourceBytes)+4)
	if _, herr := hostCall(t, h, "image.info", map[string]any{"source": map[string]any{"base64": huge}}); herr == nil || herr.Code != "InvalidArgument" {
		t.Errorf("oversized base64: %v", herr)
	}
	for _, bad := range []map[string]any{
		{"source": map[string]any{}},
		{"source": map[string]any{"path": "/etc/hosts"}},
		{"source": map[string]any{"base64": "bm90IGFuIGltYWdl"}},
		{"source": map[string]any{"blob": "p.png", "base64": "eA=="}},
	} {
		if _, herr := hostCall(t, h, "image.info", bad); herr == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
