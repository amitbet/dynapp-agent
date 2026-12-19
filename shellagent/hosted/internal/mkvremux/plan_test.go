package mkvremux

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
)

func fixture(t testing.TB, dir string, variable bool) string {
	t.Helper()
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(err)
		}
	}
	filter := "null"
	if variable {
		filter = "select='if(between(t,1,3),not(mod(n,2)),1)'"
	}
	movie := filepath.Join(dir, "source.mkv")
	args := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=10", "-f", "lavfi", "-i", "sine=sample_rate=44100:duration=10", "-vf", filter, "-fps_mode", "vfr", "-c:v", "libx264", "-preset", "veryfast", "-bf", "3", "-g", "250", "-sc_threshold", "0", "-c:a", "aac", movie}
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Skipf("fixture unavailable: %v %s", err, out)
	}
	return movie
}

type packetInfo struct {
	Index int     `json:"stream_index"`
	Hash  string  `json:"data_hash"`
	PTS   float64 `json:"pts_time,string"`
}

func probe(t *testing.T, path string) [2][]packetInfo {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_packets", "-show_data_hash", "sha256", "-show_entries", "packet=stream_index,pts_time,data_hash", "-of", "json", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Packets []packetInfo `json:"packets"`
	}
	if err := json.Unmarshal(out, &data); err != nil {
		t.Fatal(err)
	}
	var result [2][]packetInfo
	for _, p := range data.Packets {
		result[p.Index] = append(result[p.Index], p)
	}
	return result
}

func TestRemux(t *testing.T) {
	for _, variable := range []bool{false, true} {
		t.Run("VFR="+strconv.FormatBool(variable), func(t *testing.T) {
			dir := t.TempDir()
			input := fixture(t, dir, variable)
			file, err := os.Open(input)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			ctx := context.Background()
			p, err := Open(ctx, file, 6, 0, 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Log(p.Durations)
			if len(p.Durations) != 2 || p.Durations[0] < 8.3 || p.Durations[0] > 9.5 {
				t.Fatalf("incorrect keyframe cuts: %v", p.Durations)
			}
			if variable && slices.Equal(p.Durations, []float64{8.333, 1.667}) {
				t.Fatal("VFR timestamps ignored")
			}
			init, err := p.Fragment(ctx, file, -1)
			if err != nil {
				t.Fatal(err)
			}
			parts := make([][]byte, len(p.Durations))
			for i := len(parts) - 1; i >= 0; i-- {
				parts[i], err = p.Fragment(ctx, file, i)
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", "pipe:0", "-f", "null", "-")
				cmd.Stdin = bytes.NewReader(append(bytes.Clone(init), parts[i]...))
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("independent segment %d: %v %s", i, err, out)
				}
			}
			path := filepath.Join(dir, "out.mp4")
			if err := os.WriteFile(path, append(init, bytes.Join(parts, nil)...), 0600); err != nil {
				t.Fatal(err)
			}
			orig, got := probe(t, input), probe(t, path)
			for i, track := range orig {
				if len(track) == 0 || len(track) != len(got[i]) {
					t.Fatalf("track %d length %d vs %d", i, len(track), len(got[i]))
				}
				for n, p := range track {
					sample := got[i][n]
					if p.Hash != sample.Hash || math.Abs(p.PTS-sample.PTS) > 0.001001 {
						t.Fatalf("track %d packet %d: %+v vs %+v", i, n, p, sample)
					}
				}
			}
			var seeks sync.WaitGroup
			for i := range 8 {
				seeks.Go(func() {
					index := i % len(parts)
					part, err := p.Fragment(ctx, file, index)
					if err != nil || !bytes.Equal(part, parts[index]) {
						t.Errorf("concurrent seek %d: %v", index, err)
					}
				})
			}
			seeks.Wait()
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := Open(canceled, file, 6, 0, 1); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if _, err := p.Fragment(canceled, file, 0); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if _, err := p.Fragment(ctx, file, len(parts)); err == nil {
				t.Fatal("accepted missing segment")
			}
			if err := os.Truncate(input, 1024); err != nil {
				t.Fatal(err)
			}
			if _, err := p.Fragment(ctx, file, 0); err == nil {
				t.Fatal("accepted changed source")
			}
			if _, err := Open(ctx, file, 6, 0, 1); err == nil {
				t.Fatal("accepted truncated source")
			}
		})
	}
}

func BenchmarkRemux(b *testing.B) {
	dir := b.TempDir()
	path := fixture(b, dir, true)
	f, err := os.Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	ctx := context.Background()
	p, err := Open(ctx, f, 6, 0, 1)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("index", func(b *testing.B) {
		for b.Loop() {
			if _, err := Open(ctx, f, 6, 0, 1); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("fragment", func(b *testing.B) {
		for b.Loop() {
			if _, err := p.Fragment(ctx, f, 0); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("full_go", func(b *testing.B) {
		for b.Loop() {
			plan, err := Open(ctx, f, 6, 0, 1)
			if err != nil {
				b.Fatal(err)
			}
			for i := -1; i < len(plan.Durations); i++ {
				part, err := plan.Fragment(ctx, f, i)
				if err != nil {
					b.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "go"+strconv.Itoa(i)+".mp4"), part, 0600); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
	b.Run("full_ffmpeg", func(b *testing.B) {
		for b.Loop() {
			cmd := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y", "-i", path, "-c", "copy", "-f", "hls", "-hls_time", "6", "-hls_segment_type", "fmp4", filepath.Join(dir, "out.m3u8"))
			if out, err := cmd.CombinedOutput(); err != nil {
				b.Fatalf("%v: %s", err, out)
			}
		}
	})
}

func TestRejectUnsupported(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  []byte
	}{
		{"unknown size", []byte{0x18, 0x53, 0x80, 0x67, 0xff}},
		{"child outside parent", []byte{0x18, 0x53, 0x80, 0x67, 0x82, 0xec, 0x81, 0x00}},
		{"truncated ID", []byte{0x18, 0x53}},
		{"zero length marker", []byte{0x18, 0x53, 0x80, 0x67, 0}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bad.mkv")
			if err := os.WriteFile(path, test.raw, 0600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := Open(context.Background(), f, 6, 0, 1); !errors.Is(err, unsupported) {
				t.Fatal(err)
			}
		})
	}
}

func TestRejectAmbiguousVideoClock(t *testing.T) {
	for _, raw := range [][]uint32{{0, 0}, {0, 33, 33}, {0, 4000}, {0, 66, 33}} {
		v := make([]packet, len(raw))
		for i, pts := range raw {
			v[i] = packet{pts: pts, sync: true}
		}
		p := Plan{video: v}
		if err := p.videoClock(track{defaultNS: 33_333_333}); err == nil {
			t.Errorf("accepted malformed timestamps %v", raw)
		}
	}
}

func TestRejectInterleavedCRALeadingPictures(t *testing.T) {
	p := Plan{video: []packet{{sync: true}, {pts: 66, sync: true, cra: true}, {pts: 99}, {pts: 33}}}
	if err := p.videoClock(track{codec: hevcCodec, defaultNS: 33_333_333}); !errors.Is(err, unsupported) {
		t.Fatalf("accepted interleaved leading picture: %v", err)
	}
}

// Open GOPs must support both random access and lossless continuous playback.
func TestHEVCOpenGOP(t *testing.T) {
	if testing.Short() {
		t.Skip("requires ffmpeg")
	}
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(err)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "open.mkv")
	args := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=s=160x96:r=24:d=66", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=66", "-c:v", "libx265", "-pix_fmt", "yuv420p10le", "-preset", "ultrafast", "-x265-params", "open-gop=1:keyint=240:bframes=3:b-adapt=0:scenecut=0:log-level=error:pools=1", "-c:a", "aac", path}
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Skipf("fixture unavailable: %s", out)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx := context.Background()
	p, err := Open(ctx, f, 6, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	var leading int
	for i, b := range p.video {
		if b.cra && b.pts != p.decode[i] {
			leading++
			if !b.sync || !p.video[i+1].leading {
				t.Fatal("missing CRA or leading flag")
			}
		}
	}
	if leading == 0 {
		t.Fatal("fixture lacks reordered CRA")
	}
	t.Logf("segments %v, %d reordered CRA boundaries", p.Durations, leading)
	if len(p.Durations) != 7 {
		t.Fatal("expected seven bounded fragments")
	}
	var start float64
	for i, dur := range p.Durations {
		part, err := p.Fragment(ctx, f, i)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", "pipe:0", "-f", "null", "-")
		cmd.Stdin = bytes.NewReader(append(bytes.Clone(p.init), part...))
		if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
			t.Fatalf("seek %d %v %s", i, err, out)
		}
		// Check the actual presentation clock after the MP4 edit lists.
		seekPath := filepath.Join(dir, "seek.mp4")
		if err := os.WriteFile(seekPath, append(bytes.Clone(p.init), part...), 0600); err != nil {
			t.Fatal(err)
		}
		packets := probe(t, seekPath)
		if len(packets[0]) == 0 || len(packets[1]) == 0 {
			t.Fatal("missing seek samples")
		}
		vp, ap := packets[0][0].PTS, packets[1][0].PTS
		if math.Abs(vp-start) > .025 || math.Abs(vp-ap) > .025 {
			t.Fatal("seek drift", i, start, vp, ap)
		}
		start += dur
	}
	var joined bytes.Buffer
	for i := -1; i < len(p.Durations); i++ {
		data, err := p.Fragment(ctx, f, i)
		if err != nil {
			t.Fatal(err)
		}
		joined.Write(data)
	}
	result := filepath.Join(dir, "open.mp4")
	if err := os.WriteFile(result, joined.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", result, "-f", "null", "-").CombinedOutput(); err != nil {
		t.Fatalf("decode %v: %s", err, out)
	}
	src, dst := probe(t, path), probe(t, result)
	for i := range src {
		if len(src[i]) != len(dst[i]) {
			t.Fatalf("track %d lost packets", i)
		}
		for j, b := range src[i] {
			if b.Hash != dst[i][j].Hash || math.Abs(b.PTS-dst[i][j].PTS) > .001001 {
				t.Fatalf("track %d changed packet %d", i, j)
			}
		}
	}
}
