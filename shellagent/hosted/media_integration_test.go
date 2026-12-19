package hosted

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const mediaSource = `
globalThis.server = {
  handle(req, ctx) {
    const p = req.query.p;
    if (req.path === "/native") {
      const spec = { jobId: "native", path: p, output: "hls-remux", container:"mp4", segmentFormat:"mp4",
        videoCodec:"copy", audioCodec:"copy", videoStream:0, audioStream:1, segmentSeconds:6, segmentIndex:Number(req.query.i || 0) };
      if (req.query.audio) Object.assign(spec,{output:"hls-audio",jobId:req.query.job,audioCodec:"aac",audioChannels:2,audioBitrate:128000});
      return req.query.plan ? { json: host.media.remuxPlan(spec) } : { transcode: spec };
    }
    if (req.path === "/probe") return { json: host.media.probe(p) };
    if (req.path === "/thumb") return { json: host.media.extractImage({ path: p, atSeconds: 1, stream: -1, maxWidth: 80 }) };
    if (req.path === "/subs") return { json: host.media.extractSubtitle({ path: p, stream: -1, format: "vtt" }) };
    if (req.path === "/progressive") return { transcode: { jobId: "p1", path: p, output: "progressive", container: "mp4", videoCodec: "h264", audioCodec: "aac", maxWidth: 96 } };
    if (req.path === "/audio") return { transcode: { jobId: "a1", path: p, output: "progressive", container: "mp3", audioCodec: "mp3", audioBitrate: 64000 } };
    if (req.path === "/hls") return { headers: { "Cache-Control": "max-age=5" }, transcode: { jobId: req.query.job || "h1", path: p, output: "hls", segmentFormat: req.query.f || "ts",
      videoCodec: "h264", audioCodec: "aac", segmentSeconds: 2, segmentIndex: Number(req.query.i) } };
    if (req.path === "/burn") return { transcode: { jobId: "b1", path: p, output: "progressive", container: "mkv", videoCodec: "h264", burnSubtitle: 0 } };
    if (req.path === "/stop") { host.media.stopTranscode(req.query.job || "h1"); return { json: {} }; }
    return { status: 404, json: {} };
  },
};`

func mediaManifest() map[string]any {
	manifest := publicManifest(0)
	server := manifest["server"].(map[string]any)
	server["assets"] = []any{}
	return manifest
}

// TestMediaToolsWithFFmpeg runs ffprobe/ffmpeg end to end. It is skipped
// when ffmpeg is not installed.
func TestMediaToolsWithFFmpeg(t *testing.T) {
	tools := locateMediaTools("")
	if tools.FFmpeg == "" || tools.FFprobe == "" {
		t.Skip("ffmpeg and ffprobe are not installed")
	}
	if testing.Short() {
		t.Skip("runs ffmpeg")
	}
	media := t.TempDir()
	movie := filepath.Join(media, "movie.mkv")
	generate := exec.Command(tools.FFmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=25:duration=20",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=20", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-shortest", movie)
	if out, err := generate.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot generate test media (needs libx264): %v %s", err, out)
	}
	subtitle := filepath.Join(media, "movie.en.srt")
	_ = os.WriteFile(subtitle, []byte("1\n00:00:01,000 --> 00:00:02,000\nHello there\n"), 0o600)

	old := transcodeIdle
	transcodeIdle = 3 * time.Second
	defer func() { transcodeIdle = old }()

	dyner := newFakeDyner(t, mediaManifest(), mediaSource)
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) { o.CallBudget = 5 * time.Second })
	if _, err := m.Install(context.Background(), "acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{media}}); err != nil {
		t.Fatal(err)
	}
	entry, _ := m.Status("acme/notes-server")
	public := fmt.Sprintf("http://127.0.0.1:%d", entry.PublicPort)
	q := "?p=" + movie

	// Files that make ffmpeg open other files are refused (finding 4).
	outsideDir := t.TempDir()
	secret := filepath.Join(outsideDir, "secret.mkv")
	if out, err := exec.Command(tools.FFmpeg, "-nostdin", "-v", "error", "-i", movie, "-c", "copy", secret).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	crafted := map[string]string{
		"concat.mkv":   "ffconcat version 1.0\nfile 'file:" + secret + "'\n",
		"playlist.mkv": "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nfile:" + secret + "\n#EXT-X-ENDLIST\n",
	}
	for name, content := range crafted {
		path := filepath.Join(media, name)
		_ = os.WriteFile(path, []byte(content), 0o600)
		if response, body := get(t, public+"/probe?p="+path, nil); response.StatusCode == 200 && strings.Contains(string(body), "streams") && strings.Contains(string(body), "codec_type") {
			t.Fatalf("%s was followed: %s", name, body)
		}
		if response, body := get(t, public+"/progressive?p="+path, nil); response.StatusCode == 200 {
			t.Fatalf("%s transcoded: %d bytes", name, len(body))
		}
	}

	response, body := get(t, public+"/probe"+q, nil)
	var probe struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(body, &probe); response.StatusCode != 200 || err != nil || len(probe.Streams) != 2 || !strings.HasPrefix(probe.Format.Duration, "20") {
		t.Fatalf("probe %d %s", response.StatusCode, body)
	}

	_, body = get(t, public+"/thumb"+q, nil)
	var thumb struct{ Base64 string }
	_ = json.Unmarshal(body, &thumb)
	jpeg, _ := base64.StdEncoding.DecodeString(thumb.Base64)
	if config, format, err := image.DecodeConfig(bytes.NewReader(jpeg)); err != nil || format != "jpeg" || config.Width != 80 {
		t.Fatalf("thumbnail %v %s %v", config, format, err)
	}

	_, body = get(t, public+"/subs?p="+subtitle, nil)
	var subs struct{ Base64 string }
	_ = json.Unmarshal(body, &subs)
	if vtt, _ := base64.StdEncoding.DecodeString(subs.Base64); !strings.HasPrefix(string(vtt), "WEBVTT") || !strings.Contains(string(vtt), "Hello there") {
		t.Fatalf("subtitle %q", vtt)
	}

	response, body = get(t, public+"/progressive"+q, map[string]string{"Range": "bytes=0-10"})
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "video/mp4" || len(body) < 1000 || string(body[4:8]) != "ftyp" {
		t.Fatalf("progressive %d %s %d bytes %s", response.StatusCode, response.Header.Get("Content-Type"), len(body), body[:min(len(body), 300)])
	}
	response, body = get(t, public+"/audio"+q, nil)
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "audio/mpeg" || len(body) < 1000 {
		t.Fatalf("audio %d %d bytes", response.StatusCode, len(body))
	}

	host := func() *mediaJobs {
		s, err := m.get("acme/notes-server")
		if err != nil {
			t.Fatal(err)
		}
		return s.currentHost().media
	}
	jobStart := func(id string) int {
		jobs := host()
		jobs.mu.Lock()
		defer jobs.mu.Unlock()
		if job := jobs.jobs[id]; job != nil {
			return job.start
		}
		return -1
	}

	// HLS (MPEG-TS): segment 0, then a later one.
	response, body = get(t, public+"/hls"+q+"&i=0", nil)
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "video/mp2t" || len(body) == 0 || body[0] != 0x47 || response.Header.Get("Cache-Control") != "max-age=5" {
		t.Fatalf("hls 0: %d %s %d bytes", response.StatusCode, response.Header.Get("Content-Type"), len(body))
	}
	segmentDir := t.TempDir()
	zero := filepath.Join(segmentDir, "seg0.ts")
	_ = os.WriteFile(zero, body, 0o600)
	segment := filepath.Join(segmentDir, "seg3.ts")
	response, body = get(t, public+"/hls"+q+"&i=3", nil)
	if response.StatusCode != 200 {
		t.Fatalf("hls 3: %d %s", response.StatusCode, body)
	}
	_ = os.WriteFile(segment, body, 0o600)
	start, _ := exec.Command(tools.FFprobe, "-v", "error", "-show_entries", "format=start_time,duration", "-of", "default=nw=1:nk=1", segment).Output()
	fields := strings.Fields(string(start))
	if len(fields) != 2 {
		t.Fatalf("segment probe %q", start)
	}
	var startTime, duration float64
	fmt.Sscan(fields[0], &startTime)
	fmt.Sscan(fields[1], &duration)
	// MPEG-TS adds a constant muxing delay; measure from segment 0.
	zeroStart, _ := exec.Command(tools.FFprobe, "-v", "error", "-show_entries", "format=start_time", "-of", "default=nw=1:nk=1", zero).Output()
	var offset float64
	fmt.Sscan(strings.TrimSpace(string(zeroStart)), &offset)
	if startTime-offset < 5.9 || startTime-offset > 6.1 || duration < 1.8 || duration > 2.2 {
		t.Fatalf("segment 3 starts %v after segment 0 and lasts %v; want about 6 and 2", startTime-offset, duration)
	}
	// Asking far behind the job's start restarts it there.
	if _, err := m.get("acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	host().stop("h1")
	if response, _ := get(t, public+"/hls"+q+"&i=7", nil); response.StatusCode != 200 || jobStart("h1") != 7 {
		t.Fatalf("fresh job at 7: %d start %d", response.StatusCode, jobStart("h1"))
	}
	if response, _ := get(t, public+"/hls"+q+"&i=1", nil); response.StatusCode != 200 || jobStart("h1") != 1 {
		t.Fatalf("restart at 1: %d start %d", response.StatusCode, jobStart("h1"))
	}

	// fMP4 with an init segment; a third concurrent job is refused.
	response, body = get(t, public+"/hls"+q+"&f=mp4&job=h2&i=-1", nil)
	if response.StatusCode != 200 || !bytes.Contains(body, []byte("ftyp")) {
		t.Fatalf("init %d %q", response.StatusCode, body)
	}
	if response, body := get(t, public+"/hls"+q+"&f=mp4&job=h2&i=0", nil); response.StatusCode != 200 || !bytes.Contains(body, []byte("moof")) {
		t.Fatalf("fmp4 0 %d %d bytes", response.StatusCode, len(body))
	}
	if response, _ := get(t, public+"/hls"+q+"&job=h3&i=0", nil); response.StatusCode != 503 {
		t.Fatalf("third job = %d, want 503", response.StatusCode)
	}
	// The job slot is reserved before a subtitle burn probes the file: a
	// third job is refused without running ffprobe (stream 0 is video, so
	// a probe would have answered 400).
	if response, body := get(t, public+"/burn"+q, nil); response.StatusCode != 503 || !strings.Contains(string(body), "TooManyJobs") {
		t.Fatalf("burn with no free slot = %d %s", response.StatusCode, body)
	}
	// stopTranscode ends a job and removes its folder.
	jobs := host()
	jobs.mu.Lock()
	dir := jobs.jobs["h2"].dir
	jobs.mu.Unlock()
	get(t, public+"/stop?job=h2", nil)
	if _, err := os.Stat(dir); !os.IsNotExist(err) || jobStart("h2") != -1 {
		t.Fatalf("h2 still exists: %v", err)
	}
	// Idle jobs stop on their own.
	deadline := time.Now().Add(10 * time.Second)
	for jobStart("h1") != -1 && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	if jobStart("h1") != -1 {
		t.Fatal("the idle job was not stopped")
	}
	// Server stop removes every job folder.
	get(t, public+"/hls"+q+"&i=0", nil)
	root := host().root
	if _, err := m.StopServer("acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("transcode folder survived stop: %v", err)
	}
}

func TestFFmpegPathIsOwnerOnly(t *testing.T) {
	if got := findMediaTool("ffmpeg-does-not-exist"); got != "" {
		t.Fatalf("found %q", got)
	}
	dir := t.TempDir()
	ffmpeg := filepath.Join(dir, executableName("ffmpeg"))
	ffprobe := filepath.Join(dir, executableName("ffprobe"))
	_ = os.WriteFile(ffmpeg, []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(ffprobe, []byte("#!/bin/sh\n"), 0o644)
	if _, err := validToolPath(ffmpeg); err == nil && runtime.GOOS != "windows" {
		t.Fatal("a non-executable ffprobe was accepted")
	}
	_ = os.Chmod(ffprobe, 0o755)
	if paths, err := validToolPath(ffmpeg); err != nil || paths.FFmpeg != ffmpeg || paths.FFprobe != ffprobe {
		t.Fatalf("valid ffmpegPath: %+v %v", paths, err)
	}
	for _, bad := range []string{dir, "ffmpeg", filepath.Join(dir, "other"), filepath.Join(dir, "missing", executableName("ffmpeg"))} {
		if _, err := validToolPath(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	// The owner's value is used; an invalid one falls back to discovery.
	h := filesHost(t, dir)
	h.spec.Config = append(h.spec.Config, ConfigField{Key: FFmpegPathConfigKey, Type: "string", Label: "ffmpeg"})
	values := h.config()
	values[FFmpegPathConfigKey] = ffmpeg
	if paths := h.tools(); paths.FFmpeg != ffmpeg {
		t.Fatalf("owner ffmpegPath ignored: %+v", paths)
	}
	values[FFmpegPathConfigKey] = dir
	if paths := h.tools(); paths.FFmpeg == ffmpeg {
		t.Fatal("a folder must not be accepted as ffmpegPath")
	}
	// Packages may declare the key but never default it.
	for name, field := range map[string]map[string]any{
		"default": {"key": "ffmpegPath", "type": "string", "label": "ffmpeg", "default": ffmpeg},
		"type":    {"key": "ffmpegPath", "type": "number", "label": "ffmpeg"},
	} {
		if _, err := parseConfigField(field); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := parseConfigField(map[string]any{"key": "ffmpegPath", "type": "string", "label": "ffmpeg", "default": ""}); err != nil {
		t.Fatal(err)
	}
	// Even a default smuggled past validation (an old install record) is ignored.
	smuggled := []ConfigField{{Key: FFmpegPathConfigKey, Type: "string", Label: "x", Default: ffmpeg}, {Key: "dirs", Type: "paths", Label: "x", Default: []string{"/"}}}
	effective := effectiveConfig(smuggled, map[string]any{})
	if effective[FFmpegPathConfigKey] != "" || len(effective["dirs"].([]string)) != 0 {
		t.Fatalf("defaults applied: %v", effective)
	}
}

// firstPTS returns the first video and audio packet times of a file.
func firstPTS(t *testing.T, ffprobe, path string) (video, audio float64) {
	t.Helper()
	read := func(stream string) float64 {
		out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", stream, "-show_entries", "packet=pts_time",
			"-read_intervals", "%+#1", "-of", "csv=p=0", path).Output()
		if err != nil {
			t.Fatalf("ffprobe %s: %v", path, err)
		}
		var value float64
		if _, err := fmt.Sscan(strings.TrimSpace(strings.Split(string(out), "\n")[0]), &value); err != nil {
			t.Fatalf("pts %q: %v", out, err)
		}
		return value
	}
	return read("v:0"), read("a:0")
}

// TestHLSRestartTimestamps starts jobs at segment 5 (a seek) and checks that
// segment 5 plays at 5 x segmentSeconds: fMP4 decoded with its init
// segment, and MPEG-TS on its own.
func TestHLSRestartTimestamps(t *testing.T) {
	tools := locateMediaTools("")
	if tools.FFmpeg == "" || tools.FFprobe == "" || testing.Short() {
		t.Skip("ffmpeg and ffprobe are not installed")
	}
	media := t.TempDir()
	movie := filepath.Join(media, "movie.mkv")
	generate := exec.Command(tools.FFmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=25:duration=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=24", "-c:v", "libx264", "-preset", "ultrafast", "-g", "250", "-c:a", "aac", "-shortest", movie)
	if out, err := generate.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot generate test media: %v %s", err, out)
	}
	dyner := newFakeDyner(t, mediaManifest(), mediaSource)
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) { o.CallBudget = 5 * time.Second })
	if _, err := m.Install(context.Background(), "acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{media}}); err != nil {
		t.Fatal(err)
	}
	entry, _ := m.Status("acme/notes-server")
	base := fmt.Sprintf("http://127.0.0.1:%d/hls?p=%s", entry.PublicPort, movie)
	fetch := func(query string) []byte {
		t.Helper()
		response, body := get(t, base+query, nil)
		if response.StatusCode != 200 {
			t.Fatalf("%s: %d %s", query, response.StatusCode, body)
		}
		return body
	}
	const want = 5 * 2.0 // segment 5, segmentSeconds 2
	near := func(label string, got float64) {
		t.Helper()
		if got < want-0.15 || got > want+0.15 {
			t.Errorf("%s first pts %.3f, want about %.1f", label, got, want)
		}
	}
	dir := t.TempDir()

	// fMP4: the job starts at segment 5; init + segment 5 decode at 10 s.
	segment := fetch("&f=mp4&job=f&i=5")
	init := fetch("&f=mp4&job=f&i=-1")
	joined := filepath.Join(dir, "joined.mp4")
	_ = os.WriteFile(joined, append(append([]byte{}, init...), segment...), 0o600)
	video, audio := firstPTS(t, tools.FFprobe, joined)
	near("fMP4 video", video)
	near("fMP4 audio", audio)
	// A later segment of the same job keeps counting from there.
	next := filepath.Join(dir, "next.mp4")
	_ = os.WriteFile(next, append(append([]byte{}, init...), fetch("&f=mp4&job=f&i=6")...), 0o600)
	if video, _ := firstPTS(t, tools.FFprobe, next); video < 11.85 || video > 12.15 {
		t.Errorf("fMP4 segment 6 first pts %.3f, want about 12", video)
	}
	get(t, fmt.Sprintf("http://127.0.0.1:%d/stop?job=f", entry.PublicPort), nil)

	// MPEG-TS: the muxer adds the same constant delay to every segment of
	// every job (-max_delay, as upstream), so segment 5 of a job restarted
	// there must sit 5 x segmentSeconds after segment 0 of a fresh job.
	first := filepath.Join(dir, "seg0.ts")
	_ = os.WriteFile(first, fetch("&f=ts&job=t0&i=0"), 0o600)
	get(t, fmt.Sprintf("http://127.0.0.1:%d/stop?job=t0", entry.PublicPort), nil)
	ts := filepath.Join(dir, "seg5.ts")
	_ = os.WriteFile(ts, fetch("&f=ts&job=t&i=5"), 0o600)
	video0, audio0 := firstPTS(t, tools.FFprobe, first)
	video, audio = firstPTS(t, tools.FFprobe, ts)
	near("TS video (relative to segment 0)", video-video0)
	near("TS audio (relative to segment 0)", audio-audio0)
}

func TestNativeRemux(t *testing.T) {
	tools := locateMediaTools("")
	if tools.FFmpeg == "" || testing.Short() {
		t.Skip("needs ffmpeg for fixtures")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "test.mp4")
	if out, err := exec.Command(tools.FFmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=30:duration=30", "-f", "lavfi", "-i", "sine=duration=30", "-c:v", "libx264", "-g", "250", "-sc_threshold", "0", "-c:a", "aac", path).CombinedOutput(); err != nil {
		t.Skipf("fixture: %s", out)
	}
	m := newTestManager(t, newFakeDyner(t, mediaManifest(), mediaSource), t.TempDir(), nil)
	if _, err := m.Install(context.Background(), "acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{dir}}); err != nil {
		t.Fatal(err)
	}
	entry, _ := m.Status("acme/notes-server")
	url := fmt.Sprintf("http://127.0.0.1:%d/native?p=%s", entry.PublicPort, path)
	_, data := get(t, url+"&plan=1", nil)
	var durations []float64
	if json.Unmarshal(data, &durations) != nil || len(durations) != 4 || durations[0] != 250.0/30 || durations[3] != 5 {
		t.Fatalf("unexpected plan %s", data)
	}
	_, init := get(t, url+"&i=-1", nil)
	var joined bytes.Buffer
	joined.Write(init)
	for requestIndex, i := range []int{3, 0, 1, 2, 3} {
		resp, part := get(t, fmt.Sprintf("%s&i=%d", url, i), nil)
		if resp.StatusCode != 200 {
			t.Fatalf("segment %d: %s", i, part)
		}
		cmd := exec.Command(tools.FFmpeg, "-v", "error", "-xerror", "-i", "pipe:0", "-f", "null", "-")
		cmd.Stdin = io.MultiReader(bytes.NewReader(init), bytes.NewReader(part))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("segment %d: %s", i, out)
		}
		if requestIndex > 0 {
			joined.Write(part)
		}
	}
	if resp, _ := get(t, url+"&i=4", nil); resp.StatusCode == 200 {
		t.Fatal("extra segment")
	}
	if tools.FFprobe != "" {
		combined := filepath.Join(dir, "remux.mp4")
		if err := os.WriteFile(combined, joined.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		for _, stream := range []string{"v", "a"} {
			packets := func(file string) string {
				out, err := exec.Command(tools.FFprobe, "-v", "error", "-select_streams", stream, "-show_packets", "-show_data_hash", "sha256", "-show_entries", "packet=pts,dts,data_hash", "-of", "json", file).Output()
				if err != nil {
					t.Fatal(err)
				}
				var result struct {
					Packets []struct {
						PTS, DTS int64
						Hash     string `json:"data_hash"`
					}
				}
				if err := json.Unmarshal(out, &result); err != nil || len(result.Packets) == 0 || result.Packets[0].Hash == "" {
					t.Fatal("missing packet data")
				}
				return fmt.Sprint(result.Packets)
			}
			if packets(path) != packets(combined) {
				t.Errorf("changed %s packet timestamps or payload", stream)
			}
		}
	}
}

func TestAudioOnlyHLS(t *testing.T) {
	tools := locateMediaTools("")
	if tools.FFmpeg == "" || tools.FFprobe == "" || testing.Short() {
		t.Skip("requires ffmpeg")
	}
	dir := t.TempDir()
	m := newTestManager(t, newFakeDyner(t, mediaManifest(), mediaSource), t.TempDir(), nil)
	if _, err := m.Install(context.Background(), "acme/notes-server"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetConfig("acme/notes-server", map[string]any{"mediaFolders": []any{dir}}); err != nil {
		t.Fatal(err)
	}
	entry, _ := m.Status("acme/notes-server")
	for _, ext := range []string{"mkv", "mp4"} {
		path := filepath.Join(dir, "audio."+ext)
		if out, err := exec.Command(tools.FFmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=30:duration=30", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=30", "-c:v", "libx264", "-g", "250", "-sc_threshold", "0", "-c:a", "ac3", "-ac", "6", path).CombinedOutput(); err != nil {
			t.Skipf("fixture: %s", out)
		}
		url := fmt.Sprintf("http://127.0.0.1:%d/native?p=%s&audio=1&job=%s", entry.PublicPort, path, ext)
		_, data := get(t, url+"&plan=1", nil)
		var durations []float64
		if json.Unmarshal(data, &durations) != nil || len(durations) != 4 || math.Abs(durations[0]-8.333) > .002 {
			t.Fatalf("unexpected plan %s", data)
		}
		_, init := get(t, url+"&i=-1", nil)
		var joined bytes.Buffer
		joined.Write(init)
		for i := range durations {
			resp, part := get(t, fmt.Sprintf("%s&i=%d", url, i), nil)
			if resp.StatusCode != 200 {
				t.Fatalf("segment %d: %s", i, part)
			}
			joined.Write(part)
		}
		file := filepath.Join(dir, "joined-"+ext+".mp4")
		if err := os.WriteFile(file, joined.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		hash := func(name string) string {
			out, err := exec.Command(tools.FFprobe, "-v", "error", "-select_streams", "v", "-show_packets", "-show_data_hash", "sha256", "-show_entries", "packet=data_hash", "-of", "csv=p=0", name).Output()
			if err != nil || len(out) == 0 {
				t.Fatal("missing video packets")
			}
			return string(out)
		}
		if hash(file) != hash(path) {
			t.Errorf("%s video payload changed", ext)
		}
		out, err := exec.Command(tools.FFprobe, "-v", "error", "-select_streams", "a", "-show_entries", "stream=codec_name,channels", "-of", "csv=p=0", file).Output()
		if err != nil || !strings.Contains(string(out), "aac,2") {
			t.Fatalf("audio: %s", out)
		}
		// A separate job forces a seek restart, using the original initialization segment.
		_, part := get(t, url+"seek&i=2", nil)
		if err := os.WriteFile(file, append(init, part...), 0600); err != nil {
			t.Fatal(err)
		}
		v, a := firstPTS(t, tools.FFprobe, file)
		for _, job := range []string{ext, ext + "seek"} {
			get(t, fmt.Sprintf("http://127.0.0.1:%d/stop?job=%s", entry.PublicPort, job), nil)
		}
		t.Log(ext, v, a)
		if math.Abs(v-16.667) > .05 || math.Abs(v-a) > .05 {
			t.Fatalf("%s seek drift: %v %v", ext, v, a)
		}
	}
}
