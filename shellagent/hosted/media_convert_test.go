package hosted

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiskRelative(t *testing.T) {
	for guest, want := range map[string]string{"/data/a.mp4": "a.mp4", "/data/v/x/y.mp4": "v/x/y.mp4"} {
		if got, err := diskRelative(guest); err != nil || got != want {
			t.Errorf("%s: %q %v", guest, got, err)
		}
	}
	for _, bad := range []string{"", "/data", "/data/", "/data/../x", "/data/a/../../x", "/datax/a", "data/a", "/data//a", "/data/a\x00"} {
		if got, err := diskRelative(bad); err == nil {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
}

func TestConvertArgs(t *testing.T) {
	spec := &transcodeSpec{JobID: "convert", Path: "/m.mkv", Output: "progressive", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac", MaxWidth: 7680, MaxHeight: 4320}
	if err := spec.validate(); err != nil {
		t.Fatal(err)
	}
	args := strings.Join(convertFFmpegArgs(spec, "file:/dev/fd/3", "/d/.convert/1.mp4", 1000), " ")
	for _, want := range []string{"-c:v libx264", "-c:a aac", "force_divisible_by=2", "-fs 1000 -f mp4 -movflags +faststart -y -protocol_whitelist file file:/d/.convert/1.mp4"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q in %s", want, args)
		}
	}
	if strings.Contains(args, "pipe:1") || strings.Contains(args, "empty_moov") {
		t.Errorf("streaming flags left in %s", args)
	}
}

// TestMediaConvertGuest converts a clip onto the private disk from a Wasm
// guest and streams the result with Range.
func TestMediaConvertGuest(t *testing.T) {
	tools := locateMediaTools("")
	if tools.FFmpeg == "" || testing.Short() {
		t.Skip("needs ffmpeg and builds a Wasm module")
	}
	media := t.TempDir()
	clip := filepath.Join(media, "clip.mkv")
	if out, err := exec.Command(tools.FFmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=161x121:rate=10:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "mpeg4", "-c:a", "mp2", "-shortest", clip).CombinedOutput(); err != nil {
		t.Skipf("cannot make test media: %v %s", err, out)
	}
	m, fetch := diskServer(t, func(server map[string]any) {
		server["requires"] = append(server["requires"].([]any), CapMediaConvert)
		for _, p := range server["permissions"].([]any) {
			if p := p.(map[string]any); p["permission"] == PermMedia {
				p["transcode"] = true
			}
		}
	})
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{media}}); err != nil {
		t.Fatal(err)
	}
	q := "/convert?p=" + url.QueryEscape(clip)
	if status, body, _ := fetch(q+"&to=/data/missing/x.mp4", nil); status != 200 || !strings.Contains(body, "NotFound") {
		t.Fatalf("missing folder: %d %s", status, body)
	}
	if status, body, _ := fetch(q+"&to=/data/../x.mp4", nil); status != 200 || !strings.Contains(body, "InvalidArgument") {
		t.Fatalf("escape: %d %s", status, body)
	}
	status, body, _ := fetch(q+"&mkdir=/data/v&to=/data/v/clip.mp4", nil)
	if status != 200 || !strings.Contains(body, `"err":""`) {
		t.Fatalf("convert: %d %s", status, body)
	}
	status, body, contentRange := fetch("/serve?g=/data/v/clip.mp4", map[string]string{"Range": "bytes=0-7"})
	if status != 206 || !strings.HasPrefix(contentRange, "bytes 0-7/") || !strings.Contains(body, "ftyp") {
		t.Fatalf("serve: %d %q %q", status, body, contentRange)
	}
	_, whole, _ := fetch("/serve?g=/data/v/clip.mp4", nil)
	converted := []byte(whole)
	// faststart: the index (moov) comes before the media data (mdat).
	if moov, mdat := bytes.Index(converted, []byte("moov")), bytes.Index(converted, []byte("mdat")); moov < 0 || mdat < 0 || moov > mdat {
		t.Fatalf("moov at %d, mdat at %d", moov, mdat)
	}
	copyPath := filepath.Join(t.TempDir(), "clip.mp4")
	_ = os.WriteFile(copyPath, converted, 0o600)
	probe, err := exec.Command(tools.FFprobe, "-v", "error", "-show_entries", "stream=codec_name,width,height", "-of", "csv=p=0", copyPath).Output()
	if err != nil || !strings.Contains(string(probe), "h264,160,120") || !strings.Contains(string(probe), "aac") {
		t.Fatalf("probe: %v %s", err, probe)
	}
	if status, body, _ := fetch("/usage", nil); status != 200 || strings.Contains(body, `"used":0`) {
		t.Fatalf("usage: %d %s", status, body)
	}
	// Near a full 8 MB quota, conversions either fit or fail with NoSpace;
	// usage never passes the quota.
	if _, body, _ := fetch("/fill?p=/data/fill", nil); !strings.Contains(body, "no space") && !strings.Contains(body, "No space") {
		t.Fatalf("fill: %s", body)
	}
	for i := 0; i < 4; i++ {
		status, body, _ := fetch(q+"&to=/data/v/again"+strings.Repeat("x", i)+".mp4", nil)
		if status != 200 || (!strings.Contains(body, `"err":""`) && !strings.Contains(body, "NoSpace")) {
			t.Fatalf("near full: %d %s", status, body)
		}
	}
	var usage struct{ Used, Quota int64 }
	_, body, _ = fetch("/usage", nil)
	if err := json.Unmarshal([]byte(body), &usage); err != nil || usage.Used > usage.Quota || usage.Quota != 8<<20 {
		t.Fatalf("usage %s", body)
	}
	// An output that reaches maxBytes fails with NoSpace naming the cap.
	if _, body, _ := fetch("/rm?p=/data/fill", nil); !strings.Contains(body, `"err":""`) {
		t.Fatalf("rm: %s", body)
	}
	if status, body, _ := fetch(q+"&to=/data/v/capped.mp4&max=2000", nil); status != 200 || !strings.Contains(body, "NoSpace") || !strings.Contains(body, "maxBytes") {
		t.Fatalf("capped: %d %s", status, body)
	}
	// ffmpeg's staging files never appear in /data and are gone afterwards.
	s, _ := m.get("acme/notes-server")
	server := s.dir
	if _, err := os.Stat(filepath.Join(server, "data", "disk", ".convert")); err == nil {
		t.Fatal("a staging folder in /data")
	}
	if entries, _ := os.ReadDir(filepath.Join(server, "data", diskStagingName)); len(entries) != 0 {
		t.Fatalf("staging leftovers: %v", entries)
	}
	if _, body, _ = fetch("/usage", nil); json.Unmarshal([]byte(body), &usage) != nil || usage.Used > usage.Quota {
		t.Fatalf("usage %s", body)
	}
}
