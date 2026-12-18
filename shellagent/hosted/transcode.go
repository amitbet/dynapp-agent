package hosted

import (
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
	JobID          string  `json:"jobId"`
	Path           string  `json:"path"`
	Output         string  `json:"output"`
	Container      string  `json:"container"`
	StartSeconds   float64 `json:"startSeconds"`
	VideoCodec     string  `json:"videoCodec"`
	AudioCodec     string  `json:"audioCodec"`
	VideoBitrate   int64   `json:"videoBitrate"`
	AudioBitrate   int64   `json:"audioBitrate"`
	AudioChannels  int     `json:"audioChannels"`
	MaxWidth       int     `json:"maxWidth"`
	MaxHeight      int     `json:"maxHeight"`
	MaxFramerate   float64 `json:"maxFramerate"`
	VideoStream    *int    `json:"videoStream"`
	AudioStream    *int    `json:"audioStream"`
	BurnSubtitle   *int    `json:"burnSubtitle"`
	SegmentSeconds float64 `json:"segmentSeconds"`
	SegmentIndex   int     `json:"segmentIndex"`
	SegmentFormat  string  `json:"segmentFormat"`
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
	if t.Output != "progressive" && t.Output != "hls" {
		return invalid(`transcode.output must be "progressive" or "hls"`)
	}
	if t.Output == "hls" {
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
// subtitles, the subtitles filter (reading a link named link in the job
// folder) for text ones.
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
	return &subtitleBurn{Index: index, Bitmap: bitmapSubtitleCodecs[info[1]], Relative: relative, Link: "subtitle-source"}, nil
}

// buildTranscodeArgs builds the ffmpeg command line. input is the ffmpeg
// input name; startSegment is used for hls (the job writes into its
// working directory, so every output name is relative).
func buildTranscodeArgs(t *transcodeSpec, input string, burn *subtitleBurn, startSegment int) []string {
	args := append([]string{}, baseToolArgs...)
	start := t.StartSeconds
	if t.Output == "hls" {
		start = float64(startSegment) * t.SegmentSeconds
	}
	if start > 0 {
		args = append(args, "-ss", formatSeconds(start))
	}
	args = append(args, "-i", input)

	videoRef := "0:v:0"
	if t.VideoStream != nil {
		videoRef = "0:" + strconv.Itoa(*t.VideoStream)
	}
	switch t.VideoCodec {
	case "":
		args = append(args, "-vn")
	case "copy":
		args = append(args, "-map", videoRef)
	default:
		var chain []string
		if burn != nil && !burn.Bitmap {
			// Input seeking restarts timestamps at zero; shift them back so
			// the subtitle cues line up, then restart them.
			shift := formatSeconds(start)
			chain = append(chain, "setpts=PTS+"+shift+"/TB", "subtitles=f="+burn.Link+":si="+strconv.Itoa(burn.Relative), "setpts=PTS-STARTPTS")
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
		if t.Output == "hls" {
			args = append(args, "-force_key_frames", "expr:gte(t,n_forced*"+strconv.FormatFloat(t.SegmentSeconds, 'f', -1, 64)+")")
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
		if t.AudioBitrate > 0 {
			args = append(args, "-b:a", strconv.FormatInt(t.AudioBitrate, 10))
		}
		if t.AudioChannels > 0 {
			args = append(args, "-ac", strconv.Itoa(t.AudioChannels))
		}
	}
	args = append(args, "-sn", "-dn", "-map_chapters", "-1")

	if t.Output == "hls" {
		segment := strconv.FormatFloat(t.SegmentSeconds, 'f', -1, 64)
		if start > 0 {
			args = append(args, "-output_ts_offset", formatSeconds(start))
		}
		args = append(args, "-f", "hls", "-hls_time", segment, "-hls_list_size", "0", "-start_number", strconv.Itoa(startSegment),
			"-hls_flags", "temp_file+independent_segments")
		if t.SegmentFormat == "mp4" {
			args = append(args, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", "init.mp4", "-hls_segment_filename", "seg%d.m4s")
		} else {
			args = append(args, "-hls_segment_type", "mpegts", "-hls_segment_filename", "seg%d.ts")
		}
		return append(args, "index.m3u8")
	}
	args = append(args, "-f", containers[t.Container].muxer)
	if t.Container == "mp4" {
		args = append(args, "-movflags", "frag_keyframe+empty_moov+default_base_moof")
	}
	return append(args, "pipe:1")
}

// ---- jobs ----

type mediaJob struct {
	id, kind, key string
	dir           string
	ext           string
	cmd           *exec.Cmd
	done          chan struct{}
	stderr        *tailBuffer
	start         int
	lastRequest   time.Time
	lastSegment   int
	segmentSecs   float64
	paused        bool
}

// mediaJobs owns one server's transcode processes.
type mediaJobs struct {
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
// removes old segments.
func (m *mediaJobs) tick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, job := range m.jobs {
		if job.kind != "hls" {
			continue
		}
		if time.Since(job.lastRequest) > transcodeIdle {
			m.log.Addf("info", "transcode %s stopped after %v idle", id, transcodeIdle)
			m.stopLocked(id)
			continue
		}
		highest := job.highestSegment()
		ahead := float64(highest-job.lastSegment) * job.segmentSecs
		if ahead > pauseAheadSeconds && !job.paused {
			pauseProcess(job.cmd)
			job.paused = true
		} else if ahead < pauseAheadSeconds/2 && job.paused {
			resumeProcess(job.cmd)
			job.paused = false
		}
		behind := int(keepBehindSeconds / job.segmentSecs)
		for n := job.start; n < job.lastSegment-behind; n++ {
			_ = os.Remove(filepath.Join(job.dir, "seg"+strconv.Itoa(n)+job.ext))
		}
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

func (m *mediaJobs) stop(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked(id)
}

func (m *mediaJobs) stopLocked(id string) {
	job := m.jobs[id]
	if job == nil {
		return
	}
	delete(m.jobs, id)
	killJob(job)
}

func killJob(job *mediaJob) {
	if job.cmd != nil && job.cmd.Process != nil && !job.exited() {
		resumeProcess(job.cmd)
		_ = job.cmd.Process.Kill()
		<-job.done
	}
	_ = os.RemoveAll(job.dir)
}

func (m *mediaJobs) close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	for id := range m.jobs {
		m.stopLocked(id)
	}
	m.mu.Unlock()
	close(m.stopCh)
	<-m.done
	_ = os.RemoveAll(m.root)
}

var errTooManyJobs = &hostError{Code: "TooManyJobs", Message: fmt.Sprintf("at most %d transcodes may run at once", maxTranscodeJobs)}

// newJobLocked reserves a job slot and its private folder.
func (m *mediaJobs) newJobLocked(t *transcodeSpec, kind, key string) (*mediaJob, error) {
	if m.closed {
		return nil, errSandboxStopped
	}
	if old := m.jobs[t.JobID]; old != nil {
		m.stopLocked(t.JobID)
	}
	if len(m.jobs) >= maxTranscodeJobs {
		return nil, errTooManyJobs
	}
	if err := os.MkdirAll(m.root, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(m.root, "job-")
	if err != nil {
		return nil, err
	}
	job := &mediaJob{id: t.JobID, kind: kind, key: key, dir: dir, ext: ".ts", lastRequest: time.Now(), segmentSecs: t.SegmentSeconds, done: make(chan struct{})}
	if t.SegmentFormat == "mp4" {
		job.ext = ".m4s"
	}
	m.jobs[t.JobID] = job
	return job, nil
}

// launch starts ffmpeg for job. Text subtitles are read through a link in
// the job folder so no host path appears inside a filter graph.
func (job *mediaJob) launch(ffmpeg, real string, t *transcodeSpec, burn *subtitleBurn, startSegment int, stdout bool) error {
	if burn != nil && !burn.Bitmap {
		link := filepath.Join(job.dir, burn.Link)
		_ = os.Remove(link)
		if err := os.Symlink(real, link); err != nil {
			if err := os.Link(real, link); err != nil {
				return &hostError{Code: "Unavailable", Message: "could not prepare the subtitle source: " + err.Error()}
			}
		}
	}
	job.start, job.lastSegment = startSegment, startSegment
	job.cmd = exec.Command(ffmpeg, buildTranscodeArgs(t, ffmpegInput(real), burn, startSegment)...)
	job.cmd.Dir = job.dir
	hideToolWindow(job.cmd)
	job.stderr = &tailBuffer{}
	job.cmd.Stderr = job.stderr
	job.done = make(chan struct{})
	if !stdout {
		if err := job.cmd.Start(); err != nil {
			return &hostError{Code: "Unavailable", Message: err.Error()}
		}
		go func(cmd *exec.Cmd, done chan struct{}) {
			_ = cmd.Wait()
			close(done)
		}(job.cmd, job.done)
	}
	return nil
}

// segment returns the path of HLS segment t.SegmentIndex, starting or
// restarting the job as needed and waiting up to 30 s for the encoder.
func (m *mediaJobs) segment(ctx context.Context, ffmpeg, real string, t *transcodeSpec, burn *subtitleBurn) (string, error) {
	key := t.key(real)
	want := t.SegmentIndex
	m.mu.Lock()
	job := m.jobs[t.JobID]
	if job != nil && (job.key != key || job.kind != "hls") {
		m.stopLocked(t.JobID)
		job = nil
	}
	if job != nil {
		job.lastRequest = time.Now()
		if want >= 0 {
			job.lastSegment = want
		}
		if _, err := os.Stat(job.segmentPath(want)); err == nil {
			m.mu.Unlock()
			return job.segmentPath(want), nil
		}
		next := job.highestSegment() + 1
		far := int(math.Ceil(restartAheadSeconds / t.SegmentSeconds))
		if want >= 0 && (want < job.start || want > next+far || job.exited() && want >= next) {
			m.log.Addf("info", "transcode %s restarts at segment %d (encoder at %d)", t.JobID, want, next)
			m.stopLocked(t.JobID)
			job = nil
		} else if job.paused {
			resumeProcess(job.cmd)
			job.paused = false
		}
	}
	if job == nil {
		var err error
		if job, err = m.newJobLocked(t, "hls", key); err != nil {
			m.mu.Unlock()
			return "", err
		}
		if err := job.launch(ffmpeg, real, t, burn, max(want, 0), false); err != nil {
			m.stopLocked(t.JobID)
			m.mu.Unlock()
			return "", err
		}
	}
	target, done := job.segmentPath(want), job.done
	m.mu.Unlock()

	deadline := time.NewTimer(segmentWait)
	defer deadline.Stop()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		if _, err := os.Stat(target); err == nil {
			return target, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-deadline.C:
			return "", &hostError{Code: "Timeout", Message: "the transcoder did not produce the segment in time"}
		case <-done:
			if _, err := os.Stat(target); err == nil {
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
// copy with the stream. The job ends with the request.
func (m *mediaJobs) progressive(ctx context.Context, ffmpeg, real string, t *transcodeSpec, burn *subtitleBurn, copyOut func(*os.File, *exec.Cmd) error) error {
	m.mu.Lock()
	job, err := m.newJobLocked(t, "progressive", t.key(real))
	if err == nil {
		err = job.launch(ffmpeg, real, t, burn, 0, true)
	}
	if err != nil {
		if job != nil {
			m.stopLocked(t.JobID)
		}
		m.mu.Unlock()
		return err
	}
	cmd := job.cmd
	reader, writer, err := os.Pipe()
	if err != nil {
		m.stopLocked(t.JobID)
		m.mu.Unlock()
		return err
	}
	cmd.Stdout = writer
	if err := cmd.Start(); err != nil {
		reader.Close()
		writer.Close()
		m.stopLocked(t.JobID)
		m.mu.Unlock()
		return &hostError{Code: "Unavailable", Message: err.Error()}
	}
	writer.Close()
	go func() {
		_ = cmd.Wait()
		close(job.done)
	}()
	m.mu.Unlock()
	defer func() {
		reader.Close()
		m.mu.Lock()
		if m.jobs[t.JobID] == job {
			m.stopLocked(t.JobID)
		} else {
			killJob(job)
		}
		m.mu.Unlock()
	}()
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		case <-stopped:
		}
	}()
	return copyOut(reader, cmd)
}
