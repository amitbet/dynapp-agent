package hosted

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPersistentKeyframeFile(t *testing.T) {
	path := os.Getenv("DYNAPP_TEST_INDEX_FILE")
	if path == "" {
		t.Skip("set DYNAPP_TEST_INDEX_FILE to a local MKV to measure indexing")
	}
	measureKeyframes(t, path, false)
}

func TestPersistentKeyframes(t *testing.T) {
	if _, e := exec.LookPath("ffmpeg"); e != nil {
		t.Skip("ffmpeg unavailable")
	}
	path := filepath.Join(t.TempDir(), "sample.mkv")
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=9", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=9", "-map", "0:v", "-map", "1:a", "-c:v", "libx264", "-g", "48", "-sc_threshold", "0", "-c:a", "aac", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("missing fixture codec: %s", out)
	}
	measureKeyframes(t, path, true)
}

func measureKeyframes(t *testing.T, path string, synthetic bool) {
	t.Helper()
	ctx := context.Background()
	d := &indexStore{dir: t.TempDir(), log: newServerLog("")}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal("open input failed")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal("stat input failed")
	}
	start := time.Now()
	status, err := d.build(ctx, path, f)
	if err != nil {
		t.Fatal(status)
	}
	idx, err := os.Stat(d.name(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cold %v %s bytes=%d", time.Since(start), status, idx.Size())
	d = &indexStore{dir: d.dir, log: newServerLog("")}
	start = time.Now()
	for i := 0; i < 20; i++ {
		status, err = d.build(ctx, path, f)
		if err != nil || status != "unchanged" {
			t.Fatal(status, err)
		}
	}
	now, err := os.Stat(d.name(path))
	if err != nil || !os.SameFile(idx, now) || !idx.ModTime().Equal(now.ModTime()) {
		t.Fatal("rewrote an unchanged index")
	}
	t.Logf("repeat mean (20 calls, includes file stat and disk index header) %v", time.Since(start)/20)
	v, a := 0, 1
	spec := transcodeSpec{Path: path, VideoStream: &v, AudioStream: &a, Output: "hls-audio", SegmentSeconds: 6}
	cache := remuxCache{disk: d}
	start = time.Now()
	plan, saved, err := d.lookup(ctx, path, f, info, remuxKey{video: v, audio: a})
	if !saved || err != nil {
		t.Fatalf("persistent audio plan saved=%v error=%v", saved, err)
	}
	t.Logf("audio-only disk lookup %v segments=%d", time.Since(start), len(plan.durations))
	live, err := cache.get(ctx, f, &spec)
	if err != nil || !slices.Equal(plan.durations, live.durations) {
		t.Fatal("playback failed", err)
	}
	start = time.Now()
	native, saved, err := d.lookup(ctx, path, f, info, remuxKey{video: v, audio: a, seconds: 6})
	if !saved || err != nil {
		if synthetic {
			t.Fatal("native plan missing", err)
		}
		t.Logf("native saved=%v fallback=%v", saved, err)
	} else {
		t.Logf("native disk lookup %v segments=%d", time.Since(start), len(native.durations))
	}
	if !synthetic {
		if pos := os.Getenv("DYNAPP_TEST_INDEX_SEEK"); pos != "" {
			seconds, err := strconv.ParseFloat(pos, 64)
			if err != nil || seconds < 0 || seconds >= plan.boundaries[len(plan.boundaries)-1] {
				t.Fatal("invalid seek")
			}
			seg := 0
			for plan.boundaries[seg+1] <= seconds {
				seg++
			}
			dir := t.TempDir()
			if native != nil && native.mkv != nil {
				var at float64
				for i, duration := range native.durations {
					if at+duration <= seconds {
						at += duration
						continue
					}
					init, e := native.mkv.Fragment(ctx, f, -1)
					if e != nil {
						t.Fatal(e)
					}
					part, e := native.mkv.Fragment(ctx, f, i)
					if e != nil {
						t.Fatal(e)
					}
					file := filepath.Join(dir, "native.mp4")
					if e = os.WriteFile(file, append(init, part...), 0600); e != nil {
						t.Fatal(e)
					}
					vp, ap := firstPTS(t, "ffprobe", file)
					t.Logf("native seek segment %d start %.3fs length %.3fs video %.3fs audio %.3fs longest %.3fs", i, at, duration, vp, ap, slices.Max(native.durations))
					if math.Abs(vp-at) > .15 || math.Abs(vp-ap) > .15 {
						t.Fatal("native seek drift")
					}
					if out, e := exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", file, "-f", "null", "-").CombinedOutput(); e != nil || len(out) > 0 {
						t.Fatalf("native decode %v %s", e, out)
					}
					break
				}
			}
			spec.AudioCodec = "aac"
			spec.VideoCodec = "copy"
			spec.AudioBitrate = 256000
			spec.AudioChannels = 2
			spec.SegmentFormat = "mp4"
			spec.Container = "mp4"
			spec.audioBoundaries = plan.boundaries
			spec.copyHEVC = plan.copyHEVC
			encode := func(folder string, index int) {
				args := buildTranscodeArgs(&spec, path, nil, index)
				args = slices.Insert(args, slices.Index(args, "-map"), "-frames:v", "400")
				cmd := exec.Command("ffmpeg", args...)
				cmd.Dir = folder
				if err := cmd.Run(); err != nil {
					t.Fatal("test segment failed", err)
				}
			}
			// A Web client keeps the original init when the encoder seeks.
			initial := t.TempDir()
			encode(initial, 0)
			init, err := os.ReadFile(filepath.Join(initial, "init.mp4"))
			if err != nil {
				t.Fatal(err)
			}
			encode(dir, seg)
			part, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("seg%d.m4s", seg)))
			if err != nil {
				t.Fatal(err)
			}
			sample := filepath.Join(dir, "check.mp4")
			if err = os.WriteFile(sample, append(init, part...), 0600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,channels,profile,codec_tag_string", "-of", "csv=p=0", sample).Output()
			if err != nil || !strings.Contains(string(out), "aac,LC,mp4a,2") || (plan.copyHEVC && !strings.Contains(string(out), "hvc1")) {
				t.Fatalf("unexpected streams %s %v", out, err)
			}
			// Preserve sub-frame timestamp differences. Rounding to the nominal
			// frame rate can give the null muxer duplicate DTS on CRA seeks.
			if out, e := exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", sample, "-fps_mode", "passthrough", "-enc_time_base:v", "1:90000", "-f", "null", "-").CombinedOutput(); e != nil || len(out) > 0 {
				t.Fatalf("resumed decode %v %s", e, out)
			}
			vp, ap := firstPTS(t, "ffprobe", sample)
			t.Logf("seek segment %d expected %.3fs video %.3fs audio %.3fs codecs %s", seg, plan.boundaries[seg], vp, ap, out)
			if math.Abs(vp-plan.boundaries[seg]) > .15 || math.Abs(vp-ap) > .15 {
				t.Fatal("seek drift")
			}
		}
		return
	}
	orig, err := indexRemux(ctx, f, info.Size(), remuxKey{video: v, audio: a, seconds: 6})
	if err != nil {
		t.Fatal(err)
	}
	for i := -1; i < len(orig.durations); i++ {
		first, e := orig.mkv.Fragment(ctx, f, i)
		if e != nil {
			t.Fatal(e)
		}
		second, e := native.mkv.Fragment(ctx, f, i)
		if e != nil || !bytes.Equal(first, second) {
			t.Fatal("fragment changed", i, e)
		}
	}
	if _, hit, _ := d.lookup(ctx, path, f, info, remuxKey{audio: 2}); hit {
		t.Fatal("wrong stream hit")
	}
	raw, err := os.ReadFile(d.name(path))
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if err = os.WriteFile(d.name(path), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, hit, _ := d.lookup(ctx, path, f, info, remuxKey{audio: 1}); hit {
		t.Fatal("corrupt hit")
	}
	if status, err = d.build(ctx, path, f); err != nil || status == "unchanged" {
		t.Fatal("corruption not repaired")
	}
	changed := info.ModTime().Add(time.Minute)
	if err = os.Chtimes(path, changed, changed); err != nil {
		t.Fatal(err)
	}
	if status, err = d.build(ctx, path, f); err != nil || status == "unchanged" {
		t.Fatal("mtime did not invalidate")
	}
}

func TestIndexQueueDedup(t *testing.T) {
	d := &indexStore{work: make(chan indexRequest, 5), seen: map[string]indexRequest{}}
	batch := []indexRequest{{Path: filepath.Join(t.TempDir(), "movie.mkv"), Size: 10, Modified: 1}}
	if d.enqueue(batch) != 1 || d.enqueue(batch) != 0 {
		t.Fatal("unchanged input scheduled twice")
	}
	batch[0].Size++
	if d.enqueue(batch) != 1 {
		t.Fatal("size change skipped")
	}
	batch[0].Modified++
	if d.enqueue(batch) != 1 {
		t.Fatal("time change skipped")
	}
}
