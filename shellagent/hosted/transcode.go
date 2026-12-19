package hosted

import (
	"github.com/amitbet/dynapp-agent/shellagent/proc"

	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Host transcoding (server.media with "transcode": true). The guest returns
// a typed transcode body; every ffmpeg argument is built here from validated
// fields, never from guest strings.

const (
	maxTranscodeJobs    = 2
	segmentWait         = 30 * time.Second
	defaultSegmentSecs  = 6.0
	transcodeTickPeriod = time.Second
	// The encoder is restarted when a client asks for a segment more than
	// this many seconds beyond what it has produced.
	restartAheadSeconds = 24.0
	// A running HLS encoder pauses when it is this far ahead of the last
	// requested segment, and keeps this much behind it on disk.
	pauseAheadSeconds = 180.0
	keepBehindSeconds = 300.0
)

// transcodeIdle stops an HLS job nobody asked for in this long (a var
// for tests).
var transcodeIdle = 60 * time.Second

var jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// transcodeSpec is the guest's {transcode:{…}} body.
type transcodeSpec struct {
	copyHEVC        bool      // host-derived, never supplied by guest
	audioBoundaries []float64 // host-derived keyframe times only
	JobID           string    `json:"jobId"`
	Path            string    `json:"path"`
	Output          string    `json:"output"`
	Container       string    `json:"container"`
	StartSeconds    float64   `json:"startSeconds"`
	VideoCodec      string    `json:"videoCodec"`
	AudioCodec      string    `json:"audioCodec"`
	VideoBitrate    int64     `json:"videoBitrate"`
	AudioBitrate    int64     `json:"audioBitrate"`
	AudioChannels   int       `json:"audioChannels"`
	MaxWidth        int       `json:"maxWidth"`
	MaxHeight       int       `json:"maxHeight"`
	MaxFramerate    float64   `json:"maxFramerate"`
	VideoStream     *int      `json:"videoStream"`
	AudioStream     *int      `json:"audioStream"`
	BurnSubtitle    *int      `json:"burnSubtitle"`
	SegmentSeconds  float64   `json:"segmentSeconds"`
	SegmentIndex    int       `json:"segmentIndex"`
	SegmentFormat   string    `json:"segmentFormat"`
}

var (
	videoEncoders = map[string][]string{
		"copy": {"-c:v", "copy"},
		"h264": {"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p"},
		"hevc": {"-c:v", "libx265", "-preset", "veryfast", "-pix_fmt", "yuv420p"},
		"vp9":  {"-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-row-mt", "1", "-pix_fmt", "yuv420p"},
		"av1":  {"-c:v", "libsvtav1", "-preset", "10", "-pix_fmt", "yuv420p"},
	}
	audioEncoders = map[string]string{"copy": "copy", "aac": "aac", "mp3": "libmp3lame", "opus": "libopus", "flac": "flac", "ac3": "ac3"}
	// containers maps a container to its ffmpeg muxer, MIME type and the
	// codecs it may carry ("" = no stream of that kind).
	containers = map[string]struct {
		muxer, mime  string
		video, audio []string
	}{
		"mp4":  {"mp4", "video/mp4", []string{"", "copy", "h264", "hevc", "av1", "vp9"}, []string{"", "copy", "aac", "mp3", "opus", "flac", "ac3"}},
		"mkv":  {"matroska", "video/x-matroska", []string{"", "copy", "h264", "hevc", "av1", "vp9"}, []string{"", "copy", "aac", "mp3", "opus", "flac", "ac3"}},
		"webm": {"webm", "video/webm", []string{"", "copy", "vp9", "av1"}, []string{"", "copy", "opus"}},
		"ts":   {"mpegts", "video/mp2t", []string{"", "copy", "h264", "hevc"}, []string{"", "copy", "aac", "mp3", "ac3"}},
		"mp3":  {"mp3", "audio/mpeg", []string{""}, []string{"copy", "mp3"}},
		"aac":  {"adts", "audio/aac", []string{""}, []string{"copy", "aac"}},
		"flac": {"flac", "audio/flac", []string{""}, []string{"copy", "flac"}},
		"ogg":  {"ogg", "audio/ogg", []string{""}, []string{"copy", "opus", "flac"}},
		"opus": {"opus", "audio/ogg", []string{""}, []string{"copy", "opus"}},
	}
)

func checkStream(name string, value *int) error {
	if value != nil && (*value < 0 || *value > 10000) {
		return invalid("%s must be 0 to 10000", name)
	}
	return nil
}

// validate checks every field and fills defaults.
func (t *transcodeSpec) validate() error {
	if !jobIDPattern.MatchString(t.JobID) {
		return invalid("transcode.jobId must match [A-Za-z0-9._-]{1,128}")
	}
	if t.Path == "" {
		return invalid("transcode.path is required")
	}
	if t.Output == "hls-remux" || t.Output == "hls-audio" {
		wantAudio := "copy"
		if t.Output == "hls-audio" {
			wantAudio = "aac"
		}
		if t.VideoCodec != "copy" || t.AudioCodec != wantAudio || t.SegmentFormat != "mp4" ||
			t.VideoStream == nil || t.AudioStream == nil || *t.VideoStream == *t.AudioStream {
			return invalid("%s requires fMP4, copied video, %s audio and distinct stream indexes", t.Output, wantAudio)
		}
	}
	if t.Output != "progressive" && t.Output != "hls" && t.Output != "hls-remux" && t.Output != "hls-audio" {
		return invalid(`transcode.output must be "progressive", "hls", "hls-remux" or "hls-audio"`)
	}
	if t.Output == "hls" || t.Output == "hls-remux" || t.Output == "hls-audio" {
		if t.SegmentFormat == "" {
			t.SegmentFormat = t.Container
		}
		if t.SegmentFormat == "" {
			t.SegmentFormat = "ts"
		}
		if t.SegmentFormat != "ts" && t.SegmentFormat != "mp4" {
			return invalid(`transcode.segmentFormat must be "ts" or "mp4"`)
		}
		if t.Container != "" && t.Container != t.SegmentFormat {
			return invalid("transcode.container must match segmentFormat for hls")
		}
		t.Container = t.SegmentFormat
		if t.SegmentSeconds == 0 {
			t.SegmentSeconds = defaultSegmentSecs
		}
		if math.IsNaN(t.SegmentSeconds) || t.SegmentSeconds < 1 || t.SegmentSeconds > 30 {
			return invalid("transcode.segmentSeconds must be 1 to 30")
		}
		if t.SegmentIndex < -1 || t.SegmentIndex > 1_000_000 {
			return invalid("transcode.segmentIndex must be -1 to 1000000")
		}
		if t.SegmentIndex == -1 && t.SegmentFormat != "mp4" {
			return invalid("segmentIndex -1 (the init segment) needs segmentFormat mp4")
		}
		if t.StartSeconds != 0 {
			return invalid("hls jobs start at segmentIndex x segmentSeconds; leave startSeconds unset")
		}
	} else if t.SegmentFormat != "" || t.SegmentSeconds != 0 || t.SegmentIndex != 0 {
		return invalid("segment fields apply only to hls output")
	}
	box, ok := containers[t.Container]
	if !ok {
		return invalid("transcode.container must be one of mp4, mkv, webm, ts, mp3, aac, flac, ogg, opus")
	}
	if _, ok := videoEncoders[t.VideoCodec]; !ok && t.VideoCodec != "" {
		return invalid("transcode.videoCodec must be copy, h264, hevc, vp9 or av1")
	}
	if _, ok := audioEncoders[t.AudioCodec]; !ok && t.AudioCodec != "" {
		return invalid("transcode.audioCodec must be copy, aac, mp3, opus, flac or ac3")
	}
	if t.VideoCodec == "" && t.AudioCodec == "" {
		return invalid("transcode needs a videoCodec, an audioCodec or both")
	}
	if !slices.Contains(box.video, t.VideoCodec) || !slices.Contains(box.audio, t.AudioCodec) {
		return invalid("container %s cannot carry video %q with audio %q", t.Container, t.VideoCodec, t.AudioCodec)
	}
	switch {
	case math.IsNaN(t.StartSeconds) || t.StartSeconds < 0 || t.StartSeconds > 1e7:
		return invalid("transcode.startSeconds must be 0 to 10000000")
	case t.VideoBitrate != 0 && (t.VideoBitrate < 64_000 || t.VideoBitrate > 400_000_000):
		return invalid("transcode.videoBitrate must be 64000 to 400000000")
	case t.AudioBitrate != 0 && (t.AudioBitrate < 8_000 || t.AudioBitrate > 1_536_000):
		return invalid("transcode.audioBitrate must be 8000 to 1536000")
	case t.AudioChannels < 0 || t.AudioChannels > 8:
		return invalid("transcode.audioChannels must be 0 to 8")
	case t.MaxWidth < 0 || t.MaxWidth > 7680 || t.MaxHeight < 0 || t.MaxHeight > 4320:
		return invalid("transcode.maxWidth/maxHeight must be within 7680x4320")
	case math.IsNaN(t.MaxFramerate) || t.MaxFramerate < 0 || t.MaxFramerate > 240:
		return invalid("transcode.maxFramerate must be 0 to 240")
	}
	for name, value := range map[string]*int{"videoStream": t.VideoStream, "audioStream": t.AudioStream, "burnSubtitle": t.BurnSubtitle} {
		if err := checkStream("transcode."+name, value); err != nil {
			return err
		}
	}
	encodesVideo := t.VideoCodec != "" && t.VideoCodec != "copy"
	if !encodesVideo && (t.MaxWidth != 0 || t.MaxHeight != 0 || t.MaxFramerate != 0 || t.BurnSubtitle != nil || t.VideoBitrate != 0) {
		return invalid("scaling, frame rate, bitrate and burned subtitles need an encoded videoCodec")
	}
	encodesAudio := t.AudioCodec != "" && t.AudioCodec != "copy"
	if !encodesAudio && (t.AudioBitrate != 0 || t.AudioChannels != 0) {
		return invalid("audio bitrate and channels need an encoded audioCodec")
	}
	return nil
}

// key identifies a job's encoder settings; a request with another key
// restarts the job.
func (t transcodeSpec) key(real string) string {
	t.SegmentIndex = 0
	t.Path = real
	data, _ := json.Marshal(t)
	return string(data)
}

// mime is the response type of a progressive stream or one HLS segment.
func (t transcodeSpec) mime() string {
	if t.Output == "hls" {
		if t.SegmentFormat == "mp4" {
			return "video/mp4"
		}
		return "video/mp2t"
	}
	if t.Container == "mp4" && t.VideoCodec == "" {
		return "audio/mp4"
	}
	return containers[t.Container].mime
}

// subtitleBurn says how to burn a subtitle stream: overlay for bitmap
// subtitles, the subtitles filter for text ones. Link is the name the
// filter opens: an inherited descriptor (/dev/fd/4) or, on Windows, a
// link in the job folder; never a guest-influenced path.
type subtitleBurn struct {
	Index    int
	Bitmap   bool
	Relative int
	Link     string
}

var bitmapSubtitleCodecs = map[string]bool{"hdmv_pgs_subtitle": true, "dvd_subtitle": true, "dvb_subtitle": true, "xsub": true}

// planBurn finds the subtitle stream's kind and its index among subtitles.
func planBurn(streams map[int][2]string, index int) (*subtitleBurn, error) {
	info, ok := streams[index]
	if !ok || info[0] != "subtitle" {
		return nil, invalid("burnSubtitle %d is not a subtitle stream", index)
	}
	relative := 0
	for i := 0; i < index; i++ {
		if other, ok := streams[i]; ok && other[0] == "subtitle" {
			relative++
		}
	}
	return &subtitleBurn{Index: index, Bitmap: bitmapSubtitleCodecs[info[1]], Relative: relative}, nil
}

// buildTranscodeArgs builds the ffmpeg command line. input is the ffmpeg
// input name; startSegment is used for hls (the job writes into its
// working directory, so every output name is relative).
func buildTranscodeArgs(t *transcodeSpec, input string, burn *subtitleBurn, startSegment int) []string {
	args := append([]string{}, baseToolArgs...)
	hls := t.Output == "hls" || t.Output == "hls-audio"
	start := t.StartSeconds
	if hls {
		start = float64(startSegment) * t.SegmentSeconds
		if t.Output == "hls-audio" {
			start = t.audioBoundaries[startSegment]
		}
	}
	if start > 0 {
		seek := start
		if hls && t.VideoCodec == "copy" {
			// Input seeking lands on the keyframe before the target; half a
			// second more lands on the target's own keyframe on most files
			// (as Jellyfin does for HLS remuxing).
			if t.Output == "hls-audio" {
				seek += min(0.5, (t.audioBoundaries[startSegment+1]-start)/2)
			} else {
				seek += 0.5
			}
		}
		args = append(args, "-ss", formatSeconds(seek))
		if hls && t.SegmentFormat == "mp4" && t.VideoCodec != "" {
			// fMP4 needs it to keep audio in sync with video after a seek;
			// MPEG-TS clients mishandle the resulting timestamps.
			args = append(args, "-noaccurate_seek")
		}
	}
	args = append(append(args, inputGuard...), "-i", input)

	videoRef := "0:v:0"
	if t.VideoStream != nil {
		videoRef = "0:" + strconv.Itoa(*t.VideoStream)
	}
	switch t.VideoCodec {
	case "":
		args = append(args, "-vn")
	case "copy":
		args = append(args, "-map", videoRef)
		if t.Output == "hls-audio" && t.copyHEVC {
			// FFmpeg defaults to hev1 for copied Matroska video. Match
			// the hvc1 sample entry used by the playlist and native muxer.
			args = append(args, "-tag:v", "hvc1")
		}
	default:
		var chain []string
		if burn != nil && !burn.Bitmap {
			subtitles := "subtitles=f=" + burn.Link + ":si=" + strconv.Itoa(burn.Relative)
			if hls {
				// HLS keeps source timestamps (-copyts), so cues line up.
				chain = append(chain, subtitles)
			} else {
				// Progressive input seeking restarts timestamps at zero;
				// shift them back for the cues, then restart them.
				shift := formatSeconds(start)
				chain = append(chain, "setpts=PTS+"+shift+"/TB", subtitles, "setpts=PTS-STARTPTS")
			}
		}
		if t.MaxWidth > 0 || t.MaxHeight > 0 {
			width, height := t.MaxWidth, t.MaxHeight
			if width == 0 {
				width = 7680
			}
			if height == 0 {
				height = 4320
			}
			chain = append(chain, fmt.Sprintf("scale=w='min(iw,%d)':h='min(ih,%d)':force_original_aspect_ratio=decrease:force_divisible_by=2", width, height))
		}
		if burn != nil && burn.Bitmap {
			graph := "[" + videoRef + "][0:" + strconv.Itoa(burn.Index) + "]overlay"
			if len(chain) > 0 {
				graph += "," + strings.Join(chain, ",")
			}
			args = append(args, "-filter_complex", graph+"[vout]", "-map", "[vout]")
		} else {
			args = append(args, "-map", videoRef)
			if len(chain) > 0 {
				args = append(args, "-vf", strings.Join(chain, ","))
			}
		}
	}
	if t.VideoCodec != "" {
		args = append(args, videoEncoders[t.VideoCodec]...)
	}
	if t.VideoCodec == "h264" || t.VideoCodec == "hevc" || t.VideoCodec == "av1" || t.VideoCodec == "vp9" {
		if t.VideoBitrate > 0 {
			rate := strconv.FormatInt(t.VideoBitrate, 10)
			args = append(args, "-b:v", rate, "-maxrate", rate, "-bufsize", strconv.FormatInt(t.VideoBitrate*2, 10))
		} else if t.VideoCodec == "h264" || t.VideoCodec == "hevc" {
			args = append(args, "-crf", "23")
		}
		if t.MaxFramerate > 0 {
			args = append(args, "-fpsmax", strconv.FormatFloat(t.MaxFramerate, 'f', -1, 64))
		}
		if hls {
			// With -copyts, t is source time, so key frames land on
			// multiples of segmentSeconds whatever the start segment.
			args = append(args, "-force_key_frames:0", "expr:gte(t,n_forced*"+strconv.FormatFloat(t.SegmentSeconds, 'f', -1, 64)+")")
			if t.VideoCodec == "h264" {
				// Keep x264 from adding scene-cut key frames that split
				// segments early.
				args = append(args, "-sc_threshold:v:0", "0")
			}
		}
		if t.VideoCodec == "hevc" && t.Container == "mp4" {
			args = append(args, "-tag:v", "hvc1")
		}
	}

	if t.AudioCodec == "" {
		args = append(args, "-an")
	} else {
		if t.AudioStream != nil {
			args = append(args, "-map", "0:"+strconv.Itoa(*t.AudioStream))
		} else {
			args = append(args, "-map", "0:a:0?")
		}
		args = append(args, "-c:a", audioEncoders[t.AudioCodec])
		if t.Output == "hls-audio" && start > 0 {
			// Drop decoder preroll before the requested keyframe, keeping source timestamps.
			args = append(args, "-af", "atrim=start="+formatSeconds(start))
		}
		if t.AudioBitrate > 0 {
			args = append(args, "-b:a", strconv.FormatInt(t.AudioBitrate, 10))
		}
		if t.AudioChannels > 0 {
			args = append(args, "-ac", strconv.Itoa(t.AudioChannels))
		}
	}
	args = append(args, "-sn", "-dn", "-map_chapters", "-1")

	if hls {
		// Like Jellyfin's HLS: keep source timestamps so a job restarted at
		// segment N writes segment N at N x segmentSeconds; -start_at_zero
		// (remuxing, burned subtitles) removes only the file's own start
		// offset.
		segment := strconv.FormatFloat(t.SegmentSeconds, 'f', -1, 64)
		if t.Output == "hls-audio" {
			// FFmpeg only cuts at video keyframes. A millisecond target makes every
			// keyframe a boundary even when the source GOP length changes.
			segment = "0.001"
		}
		args = append(args, "-copyts", "-avoid_negative_ts", "disabled")
		if t.VideoCodec == "copy" || burn != nil {
			args = append(args, "-start_at_zero")
		}
		args = append(args, "-max_muxing_queue_size", "128", "-f", "hls", "-max_delay", "5000000", "-hls_time", segment,
			"-hls_list_size", "0", "-hls_playlist_type", "vod", "-start_number", strconv.Itoa(startSegment),
			"-hls_flags", "temp_file+independent_segments")
		if t.SegmentFormat == "mp4" {
			args = append(args, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", "init.mp4", "-hls_segment_filename", "seg%d.m4s")
			if t.VideoCodec != "" {
				// Write each fragment's real decode time (tfdt), so a
				// fragment from a restarted job plays at its own time
				// with any init segment.
				args = append(args, "-hls_segment_options", "movflags=+frag_discont")
			}
		} else {
			args = append(args, "-hls_segment_type", "mpegts", "-hls_segment_filename", "seg%d.ts")
		}
		return append(args, "-protocol_whitelist", "file", "index.m3u8")
	}
	args = append(args, "-f", containers[t.Container].muxer)
	if t.Container == "mp4" {
		args = append(args, "-movflags", "frag_keyframe+empty_moov+default_base_moof")
	}
	return append(args, "-protocol_whitelist", "pipe", "pipe:1")
}

// ---- jobs ----

type mediaJob struct {
	id, kind, key string
	dir           string
	ext           string
	cmd           *exec.Cmd
	stopProcess   func()
	done          chan struct{}
	doneOnce      sync.Once
	slot          bool
	stderr        *tailBuffer
	start         int
	// earliest is the pruning cursor: segments below it were deleted.
	earliest    int
	lastRequest time.Time
	waiters     int
	lastSegment int
	segmentSecs float64
	paused      bool
	// input is the opened source (guarded by inputMu with killed); burn is
	// the cached subtitle plan.
	inputMu sync.Mutex
	input   *mediaInput
	killed  bool
	burn    *subtitleBurn
	planned bool
}

// setInput attaches the opened source unless the job was already killed.
func (j *mediaJob) setInput(in *mediaInput) bool {
	j.inputMu.Lock()
	defer j.inputMu.Unlock()
	if j.killed {
		in.close()
		return false
	}
	j.input.close()
	j.input = in
	return true
}

func (j *mediaJob) finish() { j.doneOnce.Do(func() { close(j.done) }) }

func (j *mediaJob) releaseSlot() {
	j.inputMu.Lock()
	held := j.slot
	j.slot = false
	j.inputMu.Unlock()
	if held {
		releaseMediaProcess()
	}
}

// mediaJobs owns one server's transcode processes.
type mediaJobs struct {
	remux  remuxCache
	mu     sync.Mutex
	root   string
	jobs   map[string]*mediaJob
	log    *serverLog
	closed bool
	stopCh chan struct{}
	done   chan struct{}
}

func newMediaJobs(root string, log *serverLog) *mediaJobs {
	_ = os.RemoveAll(root)
	m := &mediaJobs{root: root, jobs: map[string]*mediaJob{}, log: log, stopCh: make(chan struct{}), done: make(chan struct{})}
	go m.loop()
	return m
}

func (m *mediaJobs) loop() {
	defer close(m.done)
	ticker := time.NewTicker(transcodeTickPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.tick()
		}
	}
}

// tick stops idle jobs, throttles HLS encoders that run far ahead and
// removes old segments. Folder scans, kills and deletes happen outside
// the lock.
func (m *mediaJobs) tick() {
	m.mu.Lock()
	var jobs []*mediaJob
	for _, job := range m.jobs {
		if job.kind == "hls" && job.cmd != nil {
			jobs = append(jobs, job)
		}
	}
	m.mu.Unlock()
	highest := make(map[*mediaJob]int, len(jobs))
	for _, job := range jobs {
		highest[job] = job.highestSegment()
	}
	var stale []*mediaJob
	var prune []string
	m.mu.Lock()
	for _, job := range jobs {
		if m.jobs[job.id] != job {
			continue
		}
		if time.Since(job.lastRequest) > transcodeIdle {
			m.log.Addf("info", "transcode %s stopped after %v idle", job.id, transcodeIdle)
			stale = append(stale, m.detachLocked(job.id))
			continue
		}
		ahead := float64(highest[job]-job.lastSegment) * job.segmentSecs
		if ahead > pauseAheadSeconds && !job.paused {
			pauseProcess(job.cmd)
			job.paused = true
		} else if ahead < pauseAheadSeconds/2 && job.paused {
			resumeProcess(job.cmd)
			job.paused = false
		}
		keepFrom := job.lastSegment - int(keepBehindSeconds/job.segmentSecs)
		for n := job.earliest; n < keepFrom; n++ {
			prune = append(prune, job.segmentPath(n))
		}
		job.earliest = max(job.earliest, keepFrom)
	}
	m.mu.Unlock()
	for _, job := range stale {
		killJob(job)
	}
	for _, path := range prune {
		_ = os.Remove(path)
	}
}

func (j *mediaJob) exited() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

func (j *mediaJob) segmentPath(index int) string {
	if index < 0 {
		return filepath.Join(j.dir, "init.mp4")
	}
	return filepath.Join(j.dir, "seg"+strconv.Itoa(index)+j.ext)
}

// ready reports whether segment index (-1 = the fMP4 init segment) is
// complete. Media segments appear by rename (temp_file), but ffmpeg
// creates init.mp4 empty when it starts and fills it only when it cuts
// the first media segment, so init is ready once that segment exists (or
// the encoder exited with a non-empty init).
func (j *mediaJob) ready(index int) bool {
	info, err := os.Stat(j.segmentPath(index))
	if err != nil {
		return false
	}
	if index >= 0 {
		return true
	}
	if info.Size() == 0 {
		return false
	}
	if j.exited() {
		return true
	}
	_, err = os.Stat(j.segmentPath(j.start))
	return err == nil
}

// highestSegment is the highest finished segment index (start-1 if none).
func (j *mediaJob) highestSegment() int {
	highest := j.start - 1
	entries, _ := os.ReadDir(j.dir)
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry.Name(), "seg")
		if !ok {
			continue
		}
		name, ok = strings.CutSuffix(name, j.ext)
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(name); err == nil && n > highest {
			highest = n
		}
	}
	return highest
}

// stop ends a job (media.stopTranscode).
func (m *mediaJobs) stop(id string) {
	m.mu.Lock()
	job := m.detachLocked(id)
	m.mu.Unlock()
	killJob(job)
}

// detachLocked removes a job from the table; the caller kills it after
// unlocking.
func (m *mediaJobs) detachLocked(id string) *mediaJob {
	job := m.jobs[id]
	delete(m.jobs, id)
	return job
}

func killJob(job *mediaJob) {
	if job == nil {
		return
	}
	if job.cmd != nil && job.cmd.Process != nil {
		if !job.exited() {
			job.stopProcess()
			<-job.done
		}
	} else {
		job.finish()
	}
	job.inputMu.Lock()
	job.killed = true
	job.input.close()
	job.inputMu.Unlock()
	job.releaseSlot()
	_ = os.RemoveAll(job.dir)
}

// reset stops every job; the runtime restarted, so nobody owns them.
func (m *mediaJobs) reset() {
	m.mu.Lock()
	var jobs []*mediaJob
	for id := range m.jobs {
		jobs = append(jobs, m.detachLocked(id))
	}
	m.mu.Unlock()
	for _, job := range jobs {
		killJob(job)
	}
}

func (m *mediaJobs) close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.mu.Unlock()
	m.remux.disk.close()
	m.reset()
	close(m.stopCh)
	<-m.done
	_ = os.RemoveAll(m.root)
}

var errTooManyJobs = &hostError{Code: "TooManyJobs", Message: fmt.Sprintf("at most %d transcodes may run at once", maxTranscodeJobs)}

// newJobLocked reserves a job slot and its private folder before anything
// expensive (probing, opening) runs. A job with the same id is detached
// and returned in old for the caller to kill.
func (m *mediaJobs) newJobLocked(t *transcodeSpec, kind, key string) (job, old *mediaJob, err error) {
	if m.closed {
		return nil, nil, errSandboxStopped
	}
	old = m.detachLocked(t.JobID)
	if len(m.jobs) >= maxTranscodeJobs {
		return nil, old, errTooManyJobs
	}
	if err := os.MkdirAll(m.root, 0o700); err != nil {
		return nil, old, err
	}
	dir, err := os.MkdirTemp(m.root, "job-")
	if err != nil {
		return nil, old, err
	}
	job = &mediaJob{id: t.JobID, kind: kind, key: key, dir: dir, ext: ".ts", lastRequest: time.Now(), segmentSecs: t.SegmentSeconds, done: make(chan struct{})}
	if t.SegmentFormat == "mp4" {
		job.ext = ".m4s"
	}
	m.jobs[t.JobID] = job
	return job, old, nil
}

// jobSource opens a job's input and plans subtitle burning. It runs after
// the job slot is reserved and outside the jobs lock.
type jobSource func(ctx context.Context, job *mediaJob) error

// prepare opens the input (unless already open), plans burning once per
// job and claims a global media process slot.
func (job *mediaJob) prepare(ctx context.Context, source jobSource) error {
	if err := source(ctx, job); err != nil {
		return err
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := acquireMediaProcess(waitCtx, 5*time.Second); err != nil {
		if ctx.Err() == nil {
			return errTooManyJobs
		}
		return err
	}
	job.inputMu.Lock()
	defer job.inputMu.Unlock()
	if job.killed {
		releaseMediaProcess()
		return &hostError{Code: "MediaError", Message: "the transcode was stopped"}
	}
	job.slot = true
	return nil
}

// command builds ffmpeg for job. Text subtitles on Windows are read through
// a link in the job folder so no host path appears inside a filter graph.
func (job *mediaJob) command(ffmpeg string, t *transcodeSpec, startSegment int) (*exec.Cmd, error) {
	burn := job.burn
	if burn != nil && !burn.Bitmap {
		copied := *burn
		copied.Link = job.input.subtitle
		burn = &copied
		if !fdInputs {
			link := filepath.Join(job.dir, copied.Link)
			_ = os.Remove(link)
			if err := os.Symlink(job.input.real, link); err != nil {
				if err := os.Link(job.input.real, link); err != nil {
					return nil, &hostError{Code: "Unavailable", Message: "could not prepare the subtitle source: " + err.Error()}
				}
			}
		}
	}
	job.start, job.lastSegment, job.earliest = startSegment, startSegment, startSegment
	cmd := exec.Command(ffmpeg, buildTranscodeArgs(t, job.input.arg, burn, startSegment)...)
	cmd.Dir = job.dir
	cmd.ExtraFiles = job.input.extraFiles()
	job.stderr = &tailBuffer{}
	cmd.Stderr = job.stderr
	return cmd, nil
}

func (job *mediaJob) startProcess(cmd *exec.Cmd) error {
	stop, err := proc.StartChild(cmd)
	if err != nil {
		return &hostError{Code: "Unavailable", Message: err.Error()}
	}
	job.stopProcess = stop
	job.cmd = cmd
	go func() {
		_ = cmd.Wait()
		job.releaseSlot()
		job.finish()
	}()
	return nil
}

// segment returns the path of HLS segment t.SegmentIndex, starting or
// restarting the job as needed and waiting up to 30 s for the encoder.
func (m *mediaJobs) segment(ctx context.Context, ffmpeg string, key string, t *transcodeSpec, source jobSource) (string, error) {
	want := t.SegmentIndex
	m.mu.Lock()
	job := m.jobs[t.JobID]
	var retired *mediaJob
	if job != nil && (job.key != key || job.kind != "hls") {
		retired = m.detachLocked(t.JobID)
		job = nil
	}
	var carried *mediaJob
	if job != nil && job.cmd != nil {
		job.lastRequest = time.Now()
		if want >= 0 {
			job.lastSegment = want
		}
		target := job.segmentPath(want)
		m.mu.Unlock()
		if job.ready(want) {
			return target, nil
		}
		highest := job.highestSegment()
		m.mu.Lock()
		if m.jobs[t.JobID] != job {
			// A stop or a newer request won while the lock was released.
			// This stale request must not resurrect or replace its encoder.
			m.mu.Unlock()
			return "", &hostError{Code: "MediaError", Message: "the transcode was stopped or replaced"}
		} else {
			far := int(math.Ceil(restartAheadSeconds / t.SegmentSeconds))
			evicted := want >= 0 && (want < job.earliest || want <= highest)
			if want >= 0 && (want < job.start || evicted || want > highest+1+far || job.exited() && want > highest) {
				m.log.Addf("info", "transcode %s restarts at segment %d (encoder at %d)", t.JobID, want, highest+1)
				carried = job
				retired = m.detachLocked(t.JobID)
				job = nil
			} else if job.paused {
				resumeProcess(job.cmd)
				job.paused = false
			}
		}
	}
	if job == nil {
		created, _, err := m.newJobLocked(t, "hls", key)
		if err == nil && carried != nil {
			created.burn, created.planned = carried.burn, carried.planned
		}
		m.mu.Unlock()
		// Reap before claiming another process slot. Waiting until the
		// replacement segment is served leaves the old encoder unreachable
		// by stop() during a seek and can exhaust the process pool.
		killJob(retired)
		if err != nil {
			return "", err
		}
		job = created
		err = job.prepare(ctx, source)
		var cmd *exec.Cmd
		if err == nil {
			cmd, err = job.command(ffmpeg, t, max(want, 0))
		}
		m.mu.Lock()
		if err == nil && m.jobs[t.JobID] != job {
			err = &hostError{Code: "MediaError", Message: "the transcode was replaced"}
		}
		if err == nil {
			err = job.startProcess(cmd)
		}
		if err != nil {
			if m.jobs[t.JobID] == job {
				m.detachLocked(t.JobID)
			}
			m.mu.Unlock()
			killJob(job)
			return "", err
		}
	}
	// A job another request is still preparing is waited on like a running
	// one.
	target, done := job.segmentPath(want), job.done
	job.waiters++
	abandoned := false
	defer func() {
		m.mu.Lock()
		job.waiters--
		// A disconnected player may never send a separate stop request.
		// Never tear down a replacement or another pending segment request.
		stop := abandoned && job.cmd != nil && job.waiters == 0 && m.jobs[job.id] == job
		if stop {
			m.detachLocked(job.id)
		}
		m.mu.Unlock()
		if stop {
			killJob(job)
		}
	}()
	m.mu.Unlock()

	deadline := time.NewTimer(segmentWait)
	defer deadline.Stop()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		if job.ready(want) {
			return target, nil
		}
		select {
		case <-ctx.Done():
			abandoned = true
			return "", ctx.Err()
		case <-deadline.C:
			abandoned = true
			return "", &hostError{Code: "Timeout", Message: "the transcoder did not produce the segment in time"}
		case <-done:
			if job.ready(want) {
				return target, nil
			}
			message := "the transcoder stopped before the segment"
			if job.stderr != nil && strings.TrimSpace(job.stderr.String()) != "" {
				message += ": " + strings.TrimSpace(job.stderr.String())
			}
			return "", &hostError{Code: "MediaError", Message: message}
		case <-poll.C:
		}
	}
}

// progressive runs a request-bound ffmpeg that writes to stdout and calls
// copyOut with the stream. The job ends with the request.
func (m *mediaJobs) progressive(ctx context.Context, ffmpeg, key string, t *transcodeSpec, source jobSource, copyOut func(*os.File) error) error {
	m.mu.Lock()
	job, old, err := m.newJobLocked(t, "progressive", key)
	m.mu.Unlock()
	killJob(old)
	if err != nil {
		return err
	}
	cleanup := func() {
		m.mu.Lock()
		if m.jobs[t.JobID] == job {
			m.detachLocked(t.JobID)
		}
		m.mu.Unlock()
		killJob(job)
	}
	defer cleanup()
	if err := job.prepare(ctx, source); err != nil {
		return err
	}
	cmd, err := job.command(ffmpeg, t, 0)
	if err != nil {
		return err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	cmd.Stdout = writer
	m.mu.Lock()
	if m.jobs[t.JobID] != job {
		m.mu.Unlock()
		writer.Close()
		return &hostError{Code: "MediaError", Message: "the transcode was stopped"}
	}
	err = job.startProcess(cmd)
	m.mu.Unlock()
	writer.Close()
	if err != nil {
		return err
	}
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			job.stopProcess()
		case <-stopped:
		}
	}()
	return copyOut(reader)
}
