package hosted

import (
	"github.com/amitbet/dynapp-agent/shellagent/proc"

	"context"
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
	sceneTimeout       = 2 * time.Minute
	maxSceneOutput     = 1 << 20
	maxSceneChanges    = 1000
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
	// Homebrew (Apple silicon, Intel), a Linux distribution package that
	// installs its own ffmpeg build under /usr/lib, the system and snaps.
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
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0
}

// findMediaTool locates ffmpeg or ffprobe on PATH or in the well-known
// install folders. The owner's ffmpegPath is handled by configuredTools.
func findMediaTool(name string) string {
	exe := executableName(name)
	if found, err := exec.LookPath(name); err == nil {
		if abs, err := filepath.Abs(found); err == nil && isExecutable(abs) {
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

// validToolPath accepts an owner-set ffmpegPath: an absolute local path
// (no UNC, device or alternate-stream names) to a regular, executable
// file named ffmpeg; ffprobe must sit beside it.
func validToolPath(configured string) (mediaToolPaths, error) {
	configured = strings.TrimSpace(configured)
	if configured == "" || !filepath.IsAbs(configured) {
		return mediaToolPaths{}, errors.New("ffmpegPath must be an absolute path to the ffmpeg executable")
	}
	if err := validateNamespace(configured, nil, runtime.GOOS); err != nil {
		return mediaToolPaths{}, err
	}
	if !strings.EqualFold(filepath.Base(configured), executableName("ffmpeg")) {
		return mediaToolPaths{}, errors.New("ffmpegPath must name the ffmpeg executable")
	}
	paths := mediaToolPaths{FFmpeg: filepath.Clean(configured), FFprobe: filepath.Join(filepath.Dir(filepath.Clean(configured)), executableName("ffprobe"))}
	for _, tool := range []string{paths.FFmpeg, paths.FFprobe} {
		if !isExecutable(tool) {
			return mediaToolPaths{}, fmt.Errorf("%s is not an executable file", tool)
		}
	}
	return paths, nil
}

// locateMediaTools finds both tools: an owner-set ffmpegPath when it is
// valid, else discovery (cached briefly).
func locateMediaTools(configured string) mediaToolPaths {
	if strings.TrimSpace(configured) != "" {
		if paths, err := validToolPath(configured); err == nil {
			return paths
		}
	}
	mediaToolCache.Lock()
	defer mediaToolCache.Unlock()
	if time.Since(mediaToolCache.at) < mediaToolsCacheTTL {
		return mediaToolCache.paths
	}
	mediaToolCache.paths = mediaToolPaths{FFmpeg: findMediaTool("ffmpeg"), FFprobe: findMediaTool("ffprobe")}
	mediaToolCache.at = time.Now()
	return mediaToolCache.paths
}

// mediaToolsFound reports whether discovery finds both tools.
func mediaToolsFound() bool {
	paths := locateMediaTools("")
	return paths.FFmpeg != "" && paths.FFprobe != ""
}

// tools returns the tool paths for this server. ffmpegPath is honored only
// as the owner stored it (packages cannot give it a default) and only when
// it names a valid local executable; otherwise discovery applies.
func (h *hostAPI) tools() mediaToolPaths {
	configured := ""
	for _, field := range h.spec.Config {
		if field.Key == FFmpegPathConfigKey && field.Type == "string" && h.config != nil {
			configured, _ = h.config()[FFmpegPathConfigKey].(string)
		}
	}
	if configured != "" {
		if _, err := validToolPath(configured); err != nil {
			h.log.Addf("warn", "ignoring ffmpegPath: %v", err)
		}
	}
	return locateMediaTools(configured)
}

// demuxerAllowlist lists the only demuxers ffmpeg and ffprobe may use on
// guest-named files: media containers and subtitle formats. Anything that
// opens other files or URLs by reference (concat, hls, dash, image2
// patterns, vobsub, …) is absent, so a crafted file cannot pull in data
// from outside the roots.
var demuxerAllowlist = strings.Join([]string{
	"mov", "mp4", "m4a", "3gp", "matroska", "webm", "avi", "mpegts", "mpeg", "mpegvideo", "flv", "ogg", "wav", "w64",
	"mp3", "flac", "aac", "ac3", "eac3", "dts", "truehd", "mlp", "asf", "wtv", "nut", "mxf", "dv", "rm", "ivf", "caf",
	"aiff", "ape", "wv", "tta", "dsf", "mpc", "mpc8", "amr", "au", "h264", "hevc", "m4v", "obu",
	"srt", "ass", "webvtt", "subviewer", "subviewer1", "microdvd", "mpl2", "sami", "realtext", "vplayer", "pjs",
	"jacosub", "stl", "lrc", "mpsub", "scc", "sup",
}, ",")

// inputGuard goes before every -i: local files and pipes only, allowed
// demuxers only.
var inputGuard = []string{"-protocol_whitelist", "file,pipe", "-format_whitelist", demuxerAllowlist}

// fdInputs reports whether ffmpeg gets the already-opened file as an
// inherited descriptor (/dev/fd/N). Windows cannot pass descriptors, so
// there the path is re-checked with os.SameFile right before launch.
var fdInputs = runtime.GOOS != "windows"

// mediaInput is a confined media file handed to ffmpeg.
type mediaInput struct {
	// arg is the ffmpeg input name.
	arg string
	// subtitle names a second, independent handle for the subtitles
	// filter ("" when not opened).
	subtitle string
	// files are inherited as fds 3, 4, … (Unix) or just held open.
	files []*os.File
	// real is the resolved path ffmpeg opens on Windows.
	real string
}

func (in *mediaInput) close() {
	if in == nil {
		return
	}
	for _, file := range in.files {
		file.Close()
	}
	in.files = nil
}

// extraFiles returns the descriptors to inherit (none on Windows).
// rewind moves the inherited descriptors back to the start, so a second
// tool run on the same input reads the whole file (a child shares the
// file offset).
func (in *mediaInput) rewind() error {
	for _, file := range in.files {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return &hostError{Code: "IOError", Message: err.Error()}
		}
	}
	return nil
}

func (in *mediaInput) extraFiles() []*os.File {
	if !fdInputs || in == nil {
		return nil
	}
	return in.files
}

// openMediaInput opens a confined regular file for ffmpeg. With
// subtitle, a second handle is opened for the subtitles filter so it does
// not share a file offset with the demuxer.
func (h *hostAPI) openMediaInput(p string, subtitle bool) (*mediaInput, error) {
	path, err := h.resolveFile(p)
	if err != nil {
		return nil, notFoundHostError(err)
	}
	file, info, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	in := &mediaInput{files: []*os.File{file}}
	if fdInputs {
		in.arg = "file:/dev/fd/3"
		if subtitle {
			second, _, err := openRegular(path)
			if err != nil {
				in.close()
				return nil, err
			}
			in.files = append(in.files, second)
			in.subtitle = "/dev/fd/4"
		}
		return in, nil
	}
	real := filepath.Join(path.root.real, path.rel)
	check, err := os.Stat(real)
	if err != nil || !os.SameFile(check, info) {
		in.close()
		return nil, errOutsideRoots
	}
	in.real, in.arg = real, "file:"+real
	if subtitle {
		in.subtitle = "subtitle-source"
	}
	return in, nil
}

// mediaProcesses bounds concurrent ffmpeg/ffprobe processes across every
// hosted server.
var mediaProcesses = make(chan struct{}, 8)

func acquireMediaProcess(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case mediaProcesses <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return &hostError{Code: "TooManyJobs", Message: "too many media tools are running"}
	}
}

func releaseMediaProcess() { <-mediaProcesses }

// runTool runs a media tool with a deadline and returns stdout (at most
// limit bytes). Stderr's tail becomes the error message.
func runTool(ctx context.Context, timeout time.Duration, limit int64, tool string, files []*os.File, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := acquireMediaProcess(ctx, timeout); err != nil {
		return nil, err
	}
	defer releaseMediaProcess()
	command := exec.CommandContext(ctx, tool, args...)
	command.ExtraFiles = files
	var stderr tailBuffer
	command.Stderr = &stderr
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, &hostError{Code: "Error", Message: err.Error()}
	}
	stop, err := proc.StartChild(command)
	if err != nil {
		return nil, &hostError{Code: "Unavailable", Message: err.Error()}
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	if int64(len(data)) > limit {
		stop()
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
		MaxHeight json.Number `json:"maxHeight"`
		Format    string      `json:"format"`
		JobID     string      `json:"jobId"`
		// media.sceneChanges
		Threshold     json.Number `json:"threshold"`
		Limit         json.Number `json:"limit"`
		KeyframesOnly bool        `json:"keyframesOnly"`
		// media.extractImage: a still image (HEIF/AVIF) whose tile grid
		// should be assembled.
		Still bool `json:"still"`
		// Raw asks extractImage and extractSubtitle for the bytes (dataReply).
		Raw bool `json:"raw"`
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
	input, err := h.openMediaInput(args.Path, false)
	if err != nil {
		return nil, err
	}
	defer input.close()
	tools := h.tools()
	if op == "media.probe" && tools.FFprobe == "" {
		return nil, errMediaUnavailable("ffprobe")
	}
	if op != "media.probe" && tools.FFmpeg == "" {
		return nil, errMediaUnavailable("ffmpeg")
	}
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
		data, err := runTool(ctx, probeTimeout, maxProbeOutput, tools.FFprobe, input.extraFiles(), probeArgs(input.arg, "-show_format", "-show_streams", "-show_chapters")...)
		if err != nil {
			return nil, err
		}
		if !json.Valid(data) {
			return nil, &hostError{Code: "MediaError", Message: "ffprobe returned invalid JSON"}
		}
		return json.RawMessage(data), nil
	case "media.extractImage":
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
		maxHeight, err := optionalInt(args.MaxHeight, 0, 7680)
		if err != nil {
			return nil, invalid("maxHeight must be 0 to 7680")
		}
		var data []byte
		if args.Still && stream < 0 {
			// HEIF and AVIF photos are usually a grid of tiles in stream
			// group 0; the first video stream is only one tile. A file
			// without a group fails at once and is read the usual way.
			data, err = runTool(ctx, extractTimeout, maxExtractedImage, tools.FFmpeg, input.extraFiles(), extractGridArgs(input.arg, maxWidth, maxHeight)...)
		}
		if data == nil {
			if err = input.rewind(); err != nil {
				return nil, err
			}
			data, err = runTool(ctx, extractTimeout, maxExtractedImage, tools.FFmpeg, input.extraFiles(), extractImageArgs(input.arg, at, stream, maxWidth, maxHeight)...)
		}
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			return nil, &hostError{Code: "MediaError", Message: "no image at that position"}
		}
		return dataReply(args.Raw, data, nil), nil
	case "media.sceneChanges":
		threshold := 0.35
		if args.Threshold != "" {
			if threshold, err = args.Threshold.Float64(); err != nil || threshold <= 0 || threshold >= 1 {
				return nil, invalid("threshold must be between 0 and 1")
			}
		}
		limit, err := optionalInt(args.Limit, 0, maxSceneChanges)
		if err != nil {
			return nil, invalid("limit must be 1 to %d", maxSceneChanges)
		}
		if limit == 0 {
			limit = 120
		}
		data, err := runTool(ctx, sceneTimeout, maxSceneOutput, tools.FFmpeg, input.extraFiles(), sceneChangeArgs(input.arg, threshold, limit, args.KeyframesOnly)...)
		if err != nil {
			return nil, err
		}
		return map[string]any{"seconds": parseSceneTimes(data, limit)}, nil
	case "media.extractSubtitle":
		subtitleArgs, err := extractSubtitleArgs(input.arg, stream, args.Format)
		if err != nil {
			return nil, err
		}
		data, err := runTool(ctx, subtitleTimeout, maxSubtitleOutput, tools.FFmpeg, input.extraFiles(), subtitleArgs...)
		if err != nil {
			return nil, err
		}
		return dataReply(args.Raw, data, nil), nil
	}
	return nil, invalid("unknown host function %q", op)
}

var baseToolArgs = []string{"-nostdin", "-hide_banner", "-loglevel", "error"}

// probeArgs is an ffprobe command line for input with the input guard.
func probeArgs(input string, show ...string) []string {
	args := append([]string{"-v", "error", "-print_format", "json"}, inputGuard...)
	args = append(args, show...)
	return append(args, input)
}

// sceneChangeArgs prints the timestamps of the first limit frames whose
// scene score exceeds threshold, measured on a 160-pixel-wide copy. With
// keyframesOnly the decoder skips every non-key frame, which bounds the
// work on long or high-resolution recordings.
func sceneChangeArgs(input string, threshold float64, limit int, keyframesOnly bool) []string {
	args := append([]string{}, baseToolArgs...)
	if keyframesOnly {
		args = append(args, "-skip_frame", "nokey")
	}
	args = append(args, "-threads", "1")
	args = append(append(args, inputGuard...), "-i", input)
	return append(args, "-an", "-sn", "-dn", "-map", "0:v:0",
		"-vf", "scale=160:-2,select=gt(scene\\,"+strconv.FormatFloat(threshold, 'f', 4, 64)+"),metadata=print:file=-",
		"-frames:v", strconv.Itoa(limit), "-f", "null", "-")
}

// parseSceneTimes reads pts_time values from ffmpeg's metadata=print output.
func parseSceneTimes(data []byte, limit int) []float64 {
	times := []float64{}
	for _, line := range strings.Split(string(data), "\n") {
		_, rest, ok := strings.Cut(line, "pts_time:")
		if !ok {
			continue
		}
		if fields := strings.Fields(rest); len(fields) > 0 {
			if at, err := strconv.ParseFloat(fields[0], 64); err == nil && at >= 0 {
				times = append(times, at)
				if len(times) == limit {
					break
				}
			}
		}
	}
	return times
}

// fitFilter scales into maxWidth x maxHeight (0 = no limit), keeping the
// aspect ratio; "" when neither is set.
func fitFilter(maxWidth, maxHeight int) string {
	switch {
	case maxHeight > 0:
		w, h := "iw", "min(ih,"+strconv.Itoa(maxHeight)+")"
		if maxWidth > 0 {
			w = "min(iw," + strconv.Itoa(maxWidth) + ")"
		}
		return "scale=w='" + w + "':h='" + h + "':force_original_aspect_ratio=decrease"
	case maxWidth > 0:
		return "scale=w='min(iw," + strconv.Itoa(maxWidth) + ")':h=-2"
	}
	return ""
}

// extractGridArgs assembles stream group 0 (a HEIF/AVIF tile grid) into
// one JPEG.
func extractGridArgs(input string, maxWidth, maxHeight int) []string {
	args := append([]string{}, baseToolArgs...)
	args = append(append(args, inputGuard...), "-i", input)
	filter := fitFilter(maxWidth, maxHeight)
	if filter == "" {
		filter = "null"
	}
	args = append(args, "-filter_complex", "[0:g:0]"+filter+"[still]", "-map", "[still]", "-frames:v", "1")
	return append(args, "-c:v", "mjpeg", "-q:v", "3", "-f", "image2", "-update", "1", "-protocol_whitelist", "pipe", "pipe:1")
}

// extractImageArgs grabs one JPEG frame at seconds, or an attached picture
// when stream >= 0. With maxHeight the frame fits inside maxWidth x
// maxHeight (either may be 0 for no limit), keeping its aspect ratio.
func extractImageArgs(input string, seconds float64, stream, maxWidth, maxHeight int) []string {
	args := append([]string{}, baseToolArgs...)
	if stream < 0 && seconds > 0 {
		args = append(args, "-ss", formatSeconds(seconds))
	}
	args = append(append(args, inputGuard...), "-i", input)
	if stream >= 0 {
		args = append(args, "-map", "0:"+strconv.Itoa(stream))
	} else {
		args = append(args, "-map", "0:v:0")
	}
	args = append(args, "-frames:v", "1", "-an", "-sn", "-dn")
	if filter := fitFilter(maxWidth, maxHeight); filter != "" {
		args = append(args, "-vf", filter)
	}
	return append(args, "-c:v", "mjpeg", "-q:v", "3", "-f", "image2", "-update", "1", "-protocol_whitelist", "pipe", "pipe:1")
}

var subtitleMuxers = map[string]string{"vtt": "webvtt", "srt": "srt", "ass": "ass"}

// extractSubtitleArgs converts subtitle stream (or the whole external file
// when stream < 0) to format.
func extractSubtitleArgs(input string, stream int, format string) ([]string, error) {
	muxer, ok := subtitleMuxers[format]
	if !ok {
		return nil, invalid(`format must be "vtt", "srt" or "ass"`)
	}
	args := append([]string{}, baseToolArgs...)
	args = append(append(args, inputGuard...), "-i", input)
	if stream >= 0 {
		args = append(args, "-map", "0:"+strconv.Itoa(stream))
	} else {
		args = append(args, "-map", "0:s:0")
	}
	return append(args, "-an", "-vn", "-dn", "-f", muxer, "-protocol_whitelist", "pipe", "pipe:1"), nil
}

// probeStreams returns each stream's codec type and name by absolute index.
func probeStreams(ctx context.Context, ffprobe string, input *mediaInput) (map[int][2]string, error) {
	data, err := runTool(ctx, probeTimeout, maxProbeOutput, ffprobe, input.extraFiles(), probeArgs(input.arg, "-show_entries", "stream=index,codec_type,codec_name")...)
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
