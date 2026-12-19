package hosted

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func intPtr(v int) *int { return &v }

func TestTranscodeValidate(t *testing.T) {
	valid := []transcodeSpec{
		{JobID: "a", Path: "/m.mkv", Output: "progressive", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"},
		{JobID: "a", Path: "/m.mkv", Output: "progressive", Container: "mp3", AudioCodec: "mp3", AudioBitrate: 192000},
		{JobID: "a", Path: "/m.mkv", Output: "progressive", Container: "webm", VideoCodec: "vp9", AudioCodec: "opus"},
		{JobID: "a", Path: "/m.mkv", Output: "hls", VideoCodec: "h264", AudioCodec: "aac", SegmentIndex: 3},
		{JobID: "a", Path: "/m.mkv", Output: "hls", SegmentFormat: "mp4", VideoCodec: "hevc", AudioCodec: "copy", SegmentIndex: -1},
		{JobID: "a", Path: "/m.mkv", Output: "progressive", Container: "mkv", VideoCodec: "copy", AudioCodec: "copy", VideoStream: intPtr(0), AudioStream: intPtr(2)},
	}
	for i, spec := range valid {
		if err := spec.validate(); err != nil {
			t.Errorf("valid %d: %v", i, err)
		}
	}
	invalid := map[string]transcodeSpec{
		"bad job id":        {JobID: "a b", Path: "/m", Output: "progressive", Container: "mp4", VideoCodec: "h264"},
		"bad output":        {JobID: "a", Path: "/m", Output: "dash", Container: "mp4", VideoCodec: "h264"},
		"raw codec":         {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4", VideoCodec: "libx264 -y"},
		"raw container":     {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4 -f", VideoCodec: "h264"},
		"no streams":        {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4"},
		"vp9 in ts":         {JobID: "a", Path: "/m", Output: "progressive", Container: "ts", VideoCodec: "vp9"},
		"video in mp3":      {JobID: "a", Path: "/m", Output: "progressive", Container: "mp3", VideoCodec: "h264", AudioCodec: "mp3"},
		"aac in webm":       {JobID: "a", Path: "/m", Output: "progressive", Container: "webm", VideoCodec: "vp9", AudioCodec: "aac"},
		"huge bitrate":      {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4", VideoCodec: "h264", VideoBitrate: 1e12},
		"tiny bitrate":      {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4", VideoCodec: "h264", VideoBitrate: 10},
		"channels":          {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4", AudioCodec: "aac", AudioChannels: 9},
		"negative start":    {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4", VideoCodec: "h264", StartSeconds: -1},
		"scale with copy":   {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4", VideoCodec: "copy", MaxWidth: 640},
		"burn with copy":    {JobID: "a", Path: "/m", Output: "progressive", Container: "mkv", VideoCodec: "copy", BurnSubtitle: intPtr(3)},
		"negative stream":   {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4", VideoCodec: "h264", VideoStream: intPtr(-2)},
		"segment too long":  {JobID: "a", Path: "/m", Output: "hls", VideoCodec: "h264", SegmentSeconds: 120},
		"init for ts":       {JobID: "a", Path: "/m", Output: "hls", VideoCodec: "h264", SegmentIndex: -1},
		"bad segmentFormat": {JobID: "a", Path: "/m", Output: "hls", VideoCodec: "h264", SegmentFormat: "webm"},
		"hls start seconds": {JobID: "a", Path: "/m", Output: "hls", VideoCodec: "h264", StartSeconds: 10},
		"segment progress":  {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4", VideoCodec: "h264", SegmentIndex: 2},
		"framerate":         {JobID: "a", Path: "/m", Output: "progressive", Container: "mp4", VideoCodec: "h264", MaxFramerate: 1000},
	}
	for name, spec := range invalid {
		if err := spec.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBuildTranscodeArgs(t *testing.T) {
	cases := []struct {
		name  string
		spec  transcodeSpec
		burn  *subtitleBurn
		start int
		want  string
	}{
		{
			name: "progressive mp4",
			spec: transcodeSpec{JobID: "j", Path: "/m", Output: "progressive", Container: "mp4", StartSeconds: 12.5, VideoCodec: "h264", AudioCodec: "aac",
				VideoBitrate: 4_000_000, AudioBitrate: 128_000, AudioChannels: 2, MaxWidth: 1280, MaxFramerate: 30},
			want: "-nostdin -hide_banner -loglevel error -ss 12.500 -i file:/m.mkv -map 0:v:0 -vf scale=w='min(iw,1280)':h='min(ih,4320)':force_original_aspect_ratio=decrease:force_divisible_by=2 " +
				"-c:v libx264 -preset veryfast -pix_fmt yuv420p -b:v 4000000 -maxrate 4000000 -bufsize 8000000 -fpsmax 30 " +
				"-map 0:a:0? -c:a aac -b:a 128000 -ac 2 -sn -dn -map_chapters -1 -f mp4 -movflags frag_keyframe+empty_moov+default_base_moof pipe:1",
		},
		{
			name: "audio only",
			spec: transcodeSpec{JobID: "j", Path: "/m", Output: "progressive", Container: "mp3", AudioCodec: "mp3", AudioStream: intPtr(1)},
			want: "-nostdin -hide_banner -loglevel error -i file:/m.mkv -vn -map 0:1 -c:a libmp3lame -sn -dn -map_chapters -1 -f mp3 pipe:1",
		},
		{
			name:  "hls ts",
			spec:  transcodeSpec{JobID: "j", Path: "/m", Output: "hls", VideoCodec: "h264", AudioCodec: "aac", SegmentIndex: 5},
			start: 5,
			want: "-nostdin -hide_banner -loglevel error -ss 30.000 -i file:/m.mkv -map 0:v:0 -c:v libx264 -preset veryfast -pix_fmt yuv420p -crf 23 " +
				"-force_key_frames:0 expr:gte(t,n_forced*6) -sc_threshold:v:0 0 -map 0:a:0? -c:a aac -sn -dn -map_chapters -1 -copyts -avoid_negative_ts disabled " +
				"-max_muxing_queue_size 128 -f hls -max_delay 5000000 -hls_time 6 -hls_list_size 0 -hls_playlist_type vod -start_number 5 -hls_flags temp_file+independent_segments -hls_segment_type mpegts -hls_segment_filename seg%d.ts index.m3u8",
		},
		{
			name:  "hls fmp4 seek",
			spec:  transcodeSpec{JobID: "j", Path: "/m", Output: "hls", SegmentFormat: "mp4", SegmentSeconds: 4, VideoCodec: "h264", AudioCodec: "aac", SegmentIndex: 5},
			start: 5,
			want: "-nostdin -hide_banner -loglevel error -ss 20.000 -noaccurate_seek -i file:/m.mkv -map 0:v:0 -c:v libx264 -preset veryfast -pix_fmt yuv420p -crf 23 " +
				"-force_key_frames:0 expr:gte(t,n_forced*4) -sc_threshold:v:0 0 -map 0:a:0? -c:a aac -sn -dn -map_chapters -1 -copyts -avoid_negative_ts disabled " +
				"-max_muxing_queue_size 128 -f hls -max_delay 5000000 -hls_time 4 -hls_list_size 0 -hls_playlist_type vod -start_number 5 -hls_flags temp_file+independent_segments " +
				"-hls_segment_type fmp4 -hls_fmp4_init_filename init.mp4 -hls_segment_filename seg%d.m4s -hls_segment_options movflags=+frag_discont index.m3u8",
		},
		{
			name:  "hls fmp4 copy",
			spec:  transcodeSpec{JobID: "j", Path: "/m", Output: "hls", SegmentFormat: "mp4", SegmentSeconds: 4, VideoCodec: "copy", AudioCodec: "copy", SegmentIndex: 2},
			start: 2,
			want: "-nostdin -hide_banner -loglevel error -ss 8.500 -noaccurate_seek -i file:/m.mkv -map 0:v:0 -c:v copy -map 0:a:0? -c:a copy -sn -dn -map_chapters -1 -copyts -avoid_negative_ts disabled -start_at_zero " +
				"-max_muxing_queue_size 128 -f hls -max_delay 5000000 -hls_time 4 -hls_list_size 0 -hls_playlist_type vod -start_number 2 -hls_flags temp_file+independent_segments " +
				"-hls_segment_type fmp4 -hls_fmp4_init_filename init.mp4 -hls_segment_filename seg%d.m4s -hls_segment_options movflags=+frag_discont index.m3u8",
		},
		{
			name: "burn bitmap",
			spec: transcodeSpec{JobID: "j", Path: "/m", Output: "progressive", Container: "mkv", VideoCodec: "h264", VideoStream: intPtr(0), BurnSubtitle: intPtr(4)},
			burn: &subtitleBurn{Index: 4, Bitmap: true},
			want: "-nostdin -hide_banner -loglevel error -i file:/m.mkv -filter_complex [0:0][0:4]overlay[vout] -map [vout] -c:v libx264 -preset veryfast -pix_fmt yuv420p -crf 23 -an -sn -dn -map_chapters -1 -f matroska pipe:1",
		},
		{
			name: "burn text",
			spec: transcodeSpec{JobID: "j", Path: "/m", Output: "progressive", Container: "mkv", StartSeconds: 60, VideoCodec: "h264", BurnSubtitle: intPtr(3)},
			burn: &subtitleBurn{Index: 3, Relative: 1, Link: "subtitle-source"},
			want: "-nostdin -hide_banner -loglevel error -ss 60.000 -i file:/m.mkv -map 0:v:0 -vf setpts=PTS+60.000/TB,subtitles=f=subtitle-source:si=1,setpts=PTS-STARTPTS -c:v libx264 -preset veryfast -pix_fmt yuv420p -crf 23 -an -sn -dn -map_chapters -1 -f matroska pipe:1",
		},
	}
	for _, c := range cases {
		spec := c.spec
		if err := spec.validate(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := guardless(t, strings.Join(buildTranscodeArgs(&spec, "file:/m.mkv", c.burn, c.start), " "))
		if got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

// guardless checks that the input guard sits right before -i and the
// output whitelist right before the output, then removes both.
func guardless(t *testing.T, args string) string {
	t.Helper()
	guard := strings.Join(inputGuard, " ") + " -i "
	if strings.Count(args, " -i ") != 1 || !strings.Contains(args, guard) {
		t.Errorf("missing input guard: %s", args)
	}
	args = strings.Replace(args, guard, "-i ", 1)
	for _, output := range []string{" -protocol_whitelist pipe pipe:1", " -protocol_whitelist file index.m3u8"} {
		if strings.HasSuffix(args, output) {
			return strings.TrimSuffix(args, output) + output[strings.LastIndex(output, " "):]
		}
	}
	t.Errorf("missing output whitelist: %s", args)
	return args
}

func TestPlanBurn(t *testing.T) {
	streams := map[int][2]string{0: {"video", "h264"}, 1: {"audio", "aac"}, 2: {"subtitle", "subrip"}, 3: {"subtitle", "hdmv_pgs_subtitle"}}
	burn, err := planBurn(streams, 3)
	if err != nil || !burn.Bitmap || burn.Relative != 1 {
		t.Fatalf("burn = %+v %v", burn, err)
	}
	if burn, err := planBurn(streams, 2); err != nil || burn.Bitmap || burn.Relative != 0 {
		t.Fatalf("burn = %+v %v", burn, err)
	}
	if _, err := planBurn(streams, 1); err == nil {
		t.Fatal("an audio stream was accepted as a subtitle")
	}
}

func TestExtractArgs(t *testing.T) {
	if got := guardless(t, strings.Join(extractImageArgs("file:/m.mkv", 30, -1, 320), " ")); got != "-nostdin -hide_banner -loglevel error -ss 30.000 -i file:/m.mkv -map 0:v:0 -frames:v 1 -an -sn -dn -vf scale=w='min(iw,320)':h=-2 -c:v mjpeg -q:v 3 -f image2 -update 1 pipe:1" {
		t.Errorf("frame: %s", got)
	}
	if got := guardless(t, strings.Join(extractImageArgs("file:/m.mp3", 0, 1, 0), " ")); got != "-nostdin -hide_banner -loglevel error -i file:/m.mp3 -map 0:1 -frames:v 1 -an -sn -dn -c:v mjpeg -q:v 3 -f image2 -update 1 pipe:1" {
		t.Errorf("attached picture: %s", got)
	}
	if _, err := extractSubtitleArgs("/m", 2, "sup"); err == nil {
		t.Error("unknown subtitle format accepted")
	}
	if got, _ := extractSubtitleArgs("file:/m.srt", -1, "vtt"); guardless(t, strings.Join(got, " ")) != "-nostdin -hide_banner -loglevel error -i file:/m.srt -map 0:s:0 -an -vn -dn -f webvtt pipe:1" {
		t.Errorf("subtitle: %v", got)
	}
}

// TestInitSegmentReady: ffmpeg creates init.mp4 empty when it starts and
// fills it when it cuts the first media segment; serving it earlier gave
// hls.js an empty init and "Found no media in fragment" errors.
func TestInitSegmentReady(t *testing.T) {
	dir := t.TempDir()
	job := &mediaJob{dir: dir, ext: ".m4s", start: 4, done: make(chan struct{})}
	write := func(name string, data string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if job.ready(-1) {
		t.Fatal("missing init is ready")
	}
	write("init.mp4", "")
	if job.ready(-1) {
		t.Fatal("empty init is ready")
	}
	write("init.mp4", "ftyp")
	if job.ready(-1) {
		t.Fatal("init is ready before the first segment is cut")
	}
	write("seg4.m4s.tmp", "moof")
	if job.ready(-1) || job.ready(4) {
		t.Fatal("a temporary segment counts as cut")
	}
	write("seg4.m4s", "moof")
	if !job.ready(-1) || !job.ready(4) || job.ready(5) {
		t.Fatal("init and segment 4 should be ready, segment 5 not")
	}
	exited := &mediaJob{dir: t.TempDir(), ext: ".m4s", done: make(chan struct{})}
	exited.finish()
	_ = os.WriteFile(filepath.Join(exited.dir, "init.mp4"), []byte("ftyp"), 0o600)
	if !exited.ready(-1) {
		t.Fatal("a finished encoder's non-empty init is ready")
	}
}
