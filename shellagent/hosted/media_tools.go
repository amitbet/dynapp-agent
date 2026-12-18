package hosted

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Host media tools (server.media, section 4c): ffprobe and ffmpeg run on
// files under server.files roots. The guest never passes command-line
// arguments; the host builds them from typed, validated fields.

const (
	probeTimeout       = 60 * time.Second
	extractTimeout     = 60 * time.Second
	subtitleTimeout    = 150 * time.Second
	maxProbeOutput     = 16 << 20
	maxExtractedImage  = 4 << 20
	maxSubtitleOutput  = 16 << 20
	mediaToolsCacheTTL = time.Minute
	// FFmpegPathConfigKey is the optional config key that points at an
	// ffmpeg binary or the folder that holds ffmpeg and ffprobe.
	FFmpegPathConfigKey = "ffmpegPath"
)

func errMediaUnavailable(tool string) error {
	return &hostError{Code: "Unavailable", Message: tool + " is not installed on this computer"}
}

type mediaToolPaths struct {
	FFmpeg  string
	FFprobe string
}

var mediaToolCache struct {
	sync.Mutex
	at    time.Time
	paths mediaToolPaths
}

// mediaToolDirs lists the well-known install folders searched after PATH.
func mediaToolDirs() []string {
	if runtime.GOOS == "windows" {
		var dirs []string
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramW6432"} {
			if base := os.Getenv(env); base != "" {
				dirs = append(dirs, filepath.Join(base, "ffmpeg", "bin"), filepath.Join(base, "Jellyfin", "Server"), filepath.Join(base, "FFmpeg", "bin"))
			}
		}
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			dirs = append(dirs, filepath.Join(local, "Microsoft", "WinGet", "Links"))
		}
		if data := os.Getenv("ProgramData"); data != "" {
			dirs = append(dirs, filepath.Join(data, "chocolatey", "bin"))
		}
		if home := os.Getenv("USERPROFILE"); home != "" {
			dirs = append(dirs, filepath.Join(home, "scoop", "shims"))
		}
		return append(dirs, `C:\ffmpeg\bin`)
	}
	return []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/lib/jellyfin-ffmpeg", "/usr/bin", "/snap/bin"}
}

func executableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0
}

// findMediaTool locates ffmpeg or ffprobe: the configured path (a binary or
// a folder), then PATH, then the well-known folders.
func findMediaTool(name, configured string) string {
	exe := executableName(name)
	if configured = strings.TrimSpace(configured); configured != "" && filepath.IsAbs(configured) {
		dir := configured
		if info, err := os.Stat(configured); err != nil || !info.IsDir() {
			// A binary (or a missing path): look next to it.
			dir = filepath.Dir(configured)
			if strings.EqualFold(filepath.Base(configured), exe) && isExecutable(configured) {
				return configured
			}
		}
		if candidate := filepath.Join(dir, exe); isExecutable(candidate) {
			return candidate
		}
	}
	if found, err := exec.LookPath(name); err == nil {
		if abs, err := filepath.Abs(found); err == nil {
			return abs
		}
	}
	for _, dir := range mediaToolDirs() {
		if candidate := filepath.Join(dir, exe); isExecutable(candidate) {
			return candidate
		}
	}
	return ""
}

// locateMediaTools finds both tools; the default search is cached briefly.
func locateMediaTools(configured string) mediaToolPaths {
	if strings.TrimSpace(configured) != "" {
		return mediaToolPaths{FFmpeg: findMediaTool("ffmpeg", configured), FFprobe: findMediaTool("ffprobe", configured)}
	}
	mediaToolCache.Lock()
	defer mediaToolCache.Unlock()
	if time.Since(mediaToolCache.at) < mediaToolsCacheTTL {
		return mediaToolCache.paths
	}
	mediaToolCache.paths = mediaToolPaths{FFmpeg: findMediaTool("ffmpeg", ""), FFprobe: findMediaTool("ffprobe", "")}
	mediaToolCache.at = time.Now()
	return mediaToolCache.paths
}

// mediaToolsFound reports whether the default search finds both tools.
func mediaToolsFound(config map[string]any) bool {
	configured, _ := config[FFmpegPathConfigKey].(string)
	paths := locateMediaTools(configured)
	return paths.FFmpeg != "" && paths.FFprobe != ""
}

// tools returns the tool paths for this server, honoring its ffmpegPath
// config key when the package declares one.
func (h *hostAPI) tools() mediaToolPaths {
	configured := ""
	for _, field := range h.spec.Config {
		if field.Key == FFmpegPathConfigKey && field.Type == "string" && h.config != nil {
			configured, _ = h.config()[FFmpegPathConfigKey].(string)
		}
	}
	return locateMediaTools(configured)
}

// ffmpegInput names a resolved local file for ffmpeg. The file: protocol
// keeps ffmpeg from reading a protocol prefix out of the name.
func ffmpegInput(real string) string { return "file:" + real }

// runTool runs a media tool with a deadline and returns stdout (at most
// limit bytes). Stderr's tail becomes the error message.
func runTool(ctx context.Context, timeout time.Duration, limit int64, tool string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(ctx, tool, args...)
	command.Stdin = nil
	hideToolWindow(command)
	var stderr tailBuffer
	command.Stderr = &stderr
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, &hostError{Code: "Error", Message: err.Error()}
	}
	if err := command.Start(); err != nil {
		return nil, &hostError{Code: "Unavailable", Message: err.Error()}
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	if int64(len(data)) > limit {
		_ = command.Process.Kill()
		_ = command.Wait()
		return nil, &hostError{Code: "TooLarge", Message: fmt.Sprintf("%s output is larger than %d MiB", filepath.Base(tool), limit>>20)}
	}
	waitErr := command.Wait()
	if ctx.Err() != nil {
		return nil, &hostError{Code: "Timeout", Message: filepath.Base(tool) + " took too long"}
	}
	if waitErr != nil || readErr != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" && waitErr != nil {
			message = waitErr.Error()
		}
		return nil, &hostError{Code: "MediaError", Message: message}
	}
	return data, nil
}

// tailBuffer keeps the last 4 KiB written.
type tailBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.data = append(t.data, p...)
	if len(t.data) > 4096 {
		t.data = append([]byte(nil), t.data[len(t.data)-4096:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.data)
}

func formatSeconds(value float64) string { return strconv.FormatFloat(value, 'f', 3, 64) }

func (h *hostAPI) mediaOp(ctx context.Context, op string, payload json.RawMessage) (any, error) {
	if !h.spec.Has(PermMedia) {
		return nil, denied(PermMedia)
	}
	var args struct {
		Path      string      `json:"path"`
		AtSeconds json.Number `json:"atSeconds"`
		Stream    json.Number `json:"stream"`
		MaxWidth  json.Number `json:"maxWidth"`
		Format    string      `json:"format"`
		JobID     string      `json:"jobId"`
	}
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	if op == "media.stopTranscode" {
		if !h.spec.MediaTranscode() {
			return nil, &hostError{Code: "PermissionDenied", Message: "server.media does not allow transcode"}
		}
		if !jobIDPattern.MatchString(args.JobID) {
			return nil, invalid("jobId must match [A-Za-z0-9._-]{1,128}")
		}
		if h.media != nil {
			h.media.stop(args.JobID)
		}
		return nil, nil
	}
	_, real, err := h.resolveFile(args.Path)
	if err != nil {
		return nil, notFoundHostError(err)
	}
	tools := h.tools()
	stream := -1
	if args.Stream != "" {
		value, err := optionalInt(args.Stream, -1, 10000)
		if err != nil {
			return nil, invalid("stream must be -1 to 10000")
		}
		stream = value
	}
	switch op {
	case "media.probe":
		if tools.FFprobe == "" {
			return nil, errMediaUnavailable("ffprobe")
		}
		data, err := runTool(ctx, probeTimeout, maxProbeOutput, tools.FFprobe, "-v", "error", "-print_format", "json",
			"-show_format", "-show_streams", "-show_chapters", ffmpegInput(real))
		if err != nil {
			return nil, err
		}
		if !json.Valid(data) {
			return nil, &hostError{Code: "MediaError", Message: "ffprobe returned invalid JSON"}
		}
		return json.RawMessage(data), nil
	case "media.extractImage":
		if tools.FFmpeg == "" {
			return nil, errMediaUnavailable("ffmpeg")
		}
		at := 0.0
		if args.AtSeconds != "" {
			if at, err = args.AtSeconds.Float64(); err != nil || at < 0 || at > 1e7 {
				return nil, invalid("atSeconds must be 0 to 10000000")
			}
		}
		maxWidth, err := optionalInt(args.MaxWidth, 0, 7680)
		if err != nil {
			return nil, invalid("maxWidth must be 0 to 7680")
		}
		data, err := runTool(ctx, extractTimeout, maxExtractedImage, tools.FFmpeg, extractImageArgs(real, at, stream, maxWidth)...)
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			return nil, &hostError{Code: "MediaError", Message: "no image at that position"}
		}
		return map[string]any{"base64": base64.StdEncoding.EncodeToString(data)}, nil
	case "media.extractSubtitle":
		if tools.FFmpeg == "" {
			return nil, errMediaUnavailable("ffmpeg")
		}
		subtitleArgs, err := extractSubtitleArgs(real, stream, args.Format)
		if err != nil {
			return nil, err
		}
		data, err := runTool(ctx, subtitleTimeout, maxSubtitleOutput, tools.FFmpeg, subtitleArgs...)
		if err != nil {
			return nil, err
		}
		return map[string]any{"base64": base64.StdEncoding.EncodeToString(data)}, nil
	}
	return nil, invalid("unknown host function %q", op)
}

var baseToolArgs = []string{"-nostdin", "-hide_banner", "-loglevel", "error"}

// extractImageArgs grabs one JPEG frame at seconds, or an attached picture
// when stream >= 0.
func extractImageArgs(real string, seconds float64, stream, maxWidth int) []string {
	args := append([]string{}, baseToolArgs...)
	if stream < 0 && seconds > 0 {
		args = append(args, "-ss", formatSeconds(seconds))
	}
	args = append(args, "-i", ffmpegInput(real))
	if stream >= 0 {
		args = append(args, "-map", "0:"+strconv.Itoa(stream))
	} else {
		args = append(args, "-map", "0:v:0")
	}
	args = append(args, "-frames:v", "1", "-an", "-sn", "-dn")
	if maxWidth > 0 {
		args = append(args, "-vf", "scale=w='min(iw,"+strconv.Itoa(maxWidth)+")':h=-2")
	}
	return append(args, "-c:v", "mjpeg", "-q:v", "3", "-f", "image2", "-update", "1", "pipe:1")
}

var subtitleMuxers = map[string]string{"vtt": "webvtt", "srt": "srt", "ass": "ass"}

// extractSubtitleArgs converts subtitle stream (or the whole external file
// when stream < 0) to format.
func extractSubtitleArgs(real string, stream int, format string) ([]string, error) {
	muxer, ok := subtitleMuxers[format]
	if !ok {
		return nil, invalid(`format must be "vtt", "srt" or "ass"`)
	}
	args := append([]string{}, baseToolArgs...)
	args = append(args, "-i", ffmpegInput(real))
	if stream >= 0 {
		args = append(args, "-map", "0:"+strconv.Itoa(stream))
	} else {
		args = append(args, "-map", "0:s:0")
	}
	return append(args, "-an", "-vn", "-dn", "-f", muxer, "pipe:1"), nil
}

// probeStreams returns each stream's codec type and name by absolute index.
func probeStreams(ctx context.Context, ffprobe, real string) (map[int][2]string, error) {
	data, err := runTool(ctx, probeTimeout, maxProbeOutput, ffprobe, "-v", "error", "-print_format", "json",
		"-show_entries", "stream=index,codec_type,codec_name", ffmpegInput(real))
	if err != nil {
		return nil, err
	}
	var result struct {
		Streams []struct {
			Index     int    `json:"index"`
			CodecType string `json:"codec_type"`
			CodecName string `json:"codec_name"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, errors.New("ffprobe returned invalid JSON")
	}
	streams := map[int][2]string{}
	for _, s := range result.Streams {
		streams[s.Index] = [2]string{s.CodecType, s.CodecName}
	}
	return streams, nil
}
