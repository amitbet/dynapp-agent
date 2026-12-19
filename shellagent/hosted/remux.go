package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/hosted/internal/mkvremux"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"
)

var errRemux = errors.New("unsupported input for native HLS")

// Cache two indexes per server, including unsupported results. Reopen the
// authorized file even on cache hits. Never retain file handles or payloads.
type remuxCache struct {
	disk    *indexStore
	mu      sync.Mutex
	entries [2]remuxEntry
}

type remuxKey struct {
	seconds      float64 // zero for the FFmpeg audio conversion path
	video, audio int
}

type remuxEntry struct {
	path    string
	info    os.FileInfo
	key     remuxKey
	plan    *remuxPlan
	failure error
}

type remuxPlan struct {
	copyHEVC   bool
	mkv        *mkvremux.Plan
	init       bytes.Buffer
	tracks     [2]*mp4.TrakBox
	starts     [][2]uint32 // one-based video and audio samples, plus end sentinel
	durations  []float64
	boundaries []float64
}

func (h *hostAPI) remuxDurations(ctx context.Context, payload json.RawMessage) (any, error) {
	if !h.spec.Has(PermMedia) || !h.spec.MediaTranscode() || h.media == nil {
		return nil, denied(PermMedia)
	}
	var spec transcodeSpec
	if err := decodeArgs(payload, &spec); err != nil {
		return nil, err
	}
	if spec.Output != "hls-remux" && spec.Output != "hls-audio" {
		return nil, invalid("expected hls-remux or hls-audio")
	}
	if err := spec.validate(); err != nil {
		return nil, err
	}
	input, err := h.openMediaInput(spec.Path, false)
	if err != nil {
		return nil, err
	}
	defer input.close()
	plan, err := h.media.remux.get(ctx, input.files[0], &spec)
	if err != nil {
		return nil, &hostError{Code: "MediaError", Message: errRemux.Error()}
	}
	return plan.durations, nil
}

func (c *remuxCache) get(ctx context.Context, file *os.File, spec *transcodeSpec) (plan *remuxPlan, err error) {
	key := remuxKey{seconds: spec.SegmentSeconds, video: *spec.VideoStream, audio: *spec.AudioStream}
	if spec.Output == "hls-audio" {
		key.seconds = 0
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i, entry := range c.entries {
		if entry.info == nil || entry.key != key || !os.SameFile(info, entry.info) || info.Size() != entry.info.Size() || !info.ModTime().Equal(entry.info.ModTime()) {
			continue
		}
		c.entries[0], c.entries[i] = entry, c.entries[0]
		if entry.plan == nil {
			return nil, entry.failure
		}
		return entry.plan, nil
	}
	// Reject malformed sample tables without taking down the agent.
	defer func() {
		if recover() != nil {
			plan, err = nil, errRemux
		}
	}()
	start := time.Now()
	var saved bool
	plan, saved, err = c.disk.lookup(ctx, spec.Path, file, info, key)
	if !saved {
		plan, err = indexRemux(ctx, file, info.Size(), key)
	}
	if c.disk != nil {
		source := "live"
		if saved {
			source = "persistent"
		}
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && c.disk.work != nil {
				c.disk.enqueue([]indexRequest{{Path: spec.Path, Size: info.Size(), Modified: info.ModTime().UnixMilli()}})
			}
			var pe *os.PathError
			reason := err
			if errors.As(err, &pe) {
				reason = pe.Err
			}
			c.disk.log.Addf("warn", "HLS index %s %s video=%d audio=%d source=%s elapsed=%v fallback=%v", indexName(spec.Path)[:12], spec.Output, key.video, key.audio, source, time.Since(start), reason)
		} else {
			c.disk.log.Addf("info", "HLS index %s %s video=%d audio=%d source=%s elapsed=%v segments=%d", indexName(spec.Path)[:12], spec.Output, key.video, key.audio, source, time.Since(start), len(plan.durations))
		}
	}
	if ctx.Err() == nil {
		c.entries[1] = c.entries[0]
		c.entries[0] = remuxEntry{path: spec.Path, info: info, key: key, plan: plan, failure: err}
	}
	return plan, err
}

func indexRemux(ctx context.Context, file *os.File, size int64, key remuxKey) (*remuxPlan, error) {
	var magic [4]byte
	if _, err := file.ReadAt(magic[:], 0); err != nil {
		return nil, err
	}
	matroska := magic == [4]byte{0x1a, 0x45, 0xdf, 0xa3}
	// MP4 indexing currently assumes the first movie track is video and
	// the second is AAC for native remux. Never substitute another track.
	if !matroska && (key.video != 0 || (key.seconds != 0 && key.audio != 1)) {
		return nil, errRemux
	}
	if key.seconds == 0 {
		scan, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		plan, err := audioPlan(scan, file, size, matroska, key)
		if scan.Err() != nil {
			return nil, fmt.Errorf("audio keyframe scan: %w", scan.Err())
		}
		return plan, err
	}
	if matroska {
		// A scan on slow storage must leave time for the guest to fall back.
		scan, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		mkv, err := mkvremux.Open(scan, file, key.seconds, key.video, key.audio)
		if scan.Err() != nil {
			return nil, fmt.Errorf("native MKV scan: %w", scan.Err())
		}
		if err != nil {
			return nil, err
		}
		return &remuxPlan{mkv: mkv, durations: mkv.Durations}, nil
	}
	movie, err := readMovie(file, size)
	if err != nil {
		return nil, err
	}
	return planRemux(ctx, movie, key.seconds)
}

// Skip media payloads. Only parse a bounded movie box, never follow data references.
func readMovie(file *os.File, size int64) (*mp4.MoovBox, error) {
	var movie *mp4.MoovBox
	var offset int64
	for boxes := 0; offset < size; boxes++ {
		if boxes >= 256 {
			return nil, errRemux
		}
		section := io.NewSectionReader(file, offset, size-offset)
		hdr, err := mp4.DecodeHeader(section)
		if err != nil || hdr.Size < 8 || hdr.Size > uint64(size-offset) {
			return nil, errRemux
		}
		switch hdr.Name {
		case "moof":
			return nil, errRemux
		case "moov":
			if movie != nil || hdr.Size > 16<<20 {
				return nil, errRemux
			}
			data := make([]byte, hdr.Size)
			if _, err = file.ReadAt(data, offset); err != nil {
				return nil, err
			}
			box, err := mp4.DecodeBoxSR(uint64(offset), bits.NewFixedSliceReader(data))
			if err != nil {
				return nil, err
			}
			movie = box.(*mp4.MoovBox)
		}
		offset += int64(hdr.Size)
	}
	if movie == nil || movie.Mvex != nil || len(movie.Traks) == 0 || movie.Mvhd == nil || movie.Mvhd.Timescale == 0 {
		return nil, errRemux
	}
	return movie, nil
}

func planRemux(ctx context.Context, movie *mp4.MoovBox, seconds float64) (*remuxPlan, error) {
	if len(movie.Traks) != 2 {
		return nil, errRemux
	}
	p := &remuxPlan{}
	init := mp4.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = movie.Mvhd.Timescale
	var end [2]uint32
	var mediaStart [2]int64
	for i, tr := range movie.Traks {
		p.tracks[i] = tr
		md := tr.Mdia
		table := md.Minf.Stbl
		if md.Mdhd.Timescale == 0 || tr.GetNrSamples() == 0 || tr.GetNrSamples() > 5_000_000 ||
			table.Stsd.SampleCount != 1 || table.Stts == nil || len(table.Stts.SampleCount) > 4096 ||
			table.Stsc == nil || (table.Stco == nil && table.Co64 == nil) {
			return nil, errRemux
		}
		end[i] = tr.GetNrSamples() + 1
		kind := "video"
		if i == 0 {
			if md.Hdlr.HandlerType != "vide" || table.Stsd.AvcX == nil || table.Stsd.AvcX.Type() != "avc1" || table.Stsd.AvcX.AvcC == nil || table.Stss == nil {
				return nil, errRemux
			}
		} else {
			kind = "audio"
			if md.Hdlr.HandlerType != "soun" || table.Stsd.Mp4a == nil || table.Stsd.Mp4a.Esds == nil {
				return nil, errRemux
			}
		}
		out := init.AddEmptyTrack(md.Mdhd.Timescale, kind, md.Mdhd.GetLanguage())
		out.Mdia.Minf.Stbl.Stsd.AddChild(table.Stsd.Children[0])
		out.Tkhd.Matrix = tr.Tkhd.Matrix
		out.Tkhd.Width, out.Tkhd.Height = tr.Tkhd.Width, tr.Tkhd.Height
		if tr.Edts != nil {
			if len(tr.Edts.Elst) != 1 || len(tr.Edts.Elst[0].Entries) != 1 {
				return nil, errRemux
			}
			edit := tr.Edts.Elst[0].Entries[0]
			if edit.MediaTime < 0 || edit.MediaRateFixed32() != 65536 {
				return nil, errRemux
			}
			mediaStart[i] = edit.MediaTime
			out.AddChild(tr.Edts)
		}
	}
	video, audio := p.tracks[0].Mdia, p.tracks[1].Mdia
	table := video.Minf.Stbl
	syncSamples := table.Stss.SampleNumber
	if len(syncSamples) == 0 || syncSamples[0] != 1 || len(syncSamples) > 100_000 ||
		len(syncSamples)*max(len(table.Stts.SampleCount), len(audio.Minf.Stbl.Stts.SampleCount)) > 5_000_000 {
		return nil, errRemux
	}
	p.starts = append(p.starts, [2]uint32{1, 1})
	last := 0.0
	// Keyframe cuts use presentation time. Keep the original decode time
	// and composition offset on each sample, including reordered VFR video.
	for i, nr := range syncSamples[1:] {
		if nr <= syncSamples[i] {
			return nil, errRemux
		}
		if ctx.Err() != nil || nr >= end[0] {
			return nil, errRemux
		}
		dts, _, err := table.Stts.GetDecodeTime(nr)
		if err != nil {
			return nil, err
		}
		pts := int64(dts) - mediaStart[0]
		if table.Ctts != nil {
			pts += int64(table.Ctts.GetCompositionTimeOffset(nr))
		}
		boundary := float64(pts) / float64(video.Mdhd.Timescale)
		if boundary < seconds*float64(len(p.starts)) {
			continue
		}
		audioNr, err := audio.Minf.Stbl.Stts.GetSampleNrAtTime(uint64(boundary*float64(audio.Mdhd.Timescale)+0.5) + uint64(mediaStart[1]))
		if err != nil || audioNr >= end[1] {
			return nil, errRemux
		}
		p.starts = append(p.starts, [2]uint32{nr, audioNr})
		p.durations = append(p.durations, boundary-last)
		last = boundary
	}
	p.starts = append(p.starts, end)
	duration := float64(p.tracks[0].Tkhd.Duration) / float64(movie.Mvhd.Timescale)
	p.durations = append(p.durations, duration-last)
	for i, d := range p.durations {
		if d <= 0 || d > 60 {
			return nil, errRemux
		}
		for k, start := range p.starts[i] {
			next := p.starts[i+1][k]
			if next <= start || next-start > 12000 {
				return nil, errRemux
			}
		}
	}
	ftyp, err := init.GenerateFtyp(mp4.FtypOptions{})
	if err != nil {
		return nil, err
	}
	init.SetFtyp(ftyp)
	if err = init.Encode(&p.init); err != nil {
		return nil, err
	}
	return p, nil
}

// Encode just moof and the mdat header. Stream compressed samples straight
// from the confined file in track order, without buffering an entire segment.
func (p *remuxPlan) fragment(index int, size int64) (header []byte, ranges []mp4.DataRange, err error) {
	defer func() {
		if recover() != nil {
			header, ranges, err = nil, nil, errRemux
		}
	}()
	if index == -1 {
		return p.init.Bytes(), nil, nil
	}
	if index < 0 || index >= len(p.durations) {
		return nil, nil, errRemux
	}
	frag, err := mp4.CreateMultiTrackFragment(uint32(index+1), []uint32{1, 2})
	if err != nil {
		return nil, nil, err
	}
	var total uint64
	for i, tr := range p.tracks {
		first, last := p.starts[index][i], p.starts[index+1][i]-1
		samples, err := tr.GetSampleData(first, last)
		if err != nil {
			return nil, nil, err
		}
		dts, _, err := tr.Mdia.Minf.Stbl.Stts.GetDecodeTime(first)
		if err != nil {
			return nil, nil, err
		}
		for _, sample := range samples {
			if err := frag.AddSampleToTrack(sample, uint32(i+1), dts); err != nil {
				return nil, nil, err
			}
		}
		chunks, err := tr.GetRangesForSampleInterval(first, last)
		if err != nil {
			return nil, nil, err
		}
		for _, chunk := range chunks {
			if chunk.Offset > uint64(size) || chunk.Size > uint64(size)-chunk.Offset || chunk.Size > 512<<20-total {
				return nil, nil, errRemux
			}
			total += chunk.Size
		}
		ranges = append(ranges, chunks...)
	}
	if total != frag.Mdat.GetLazyDataSize() {
		return nil, nil, errRemux
	}
	var buf bytes.Buffer
	if err := frag.Encode(&buf); err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), ranges, nil
}

// Bound outstanding Matroska fragment buffers across hosted servers.
var mkvFragments = make(chan struct{}, 3)

func (h *hostAPI) serveRemux(w http.ResponseWriter, r *http.Request, status int, spec *transcodeSpec) error {
	input, err := h.openMediaInput(spec.Path, false)
	if err != nil {
		return writeHostError(w, err)
	}
	defer input.close()
	file := input.files[0]
	plan, err := h.media.remux.get(r.Context(), file, spec)
	if err != nil {
		return writeHostError(w, &hostError{Code: "MediaError", Message: errRemux.Error()})
	}
	if plan.mkv != nil {
		select {
		case mkvFragments <- struct{}{}:
			defer func() { <-mkvFragments }()
		case <-r.Context().Done():
			return r.Context().Err()
		}
		data, err := plan.mkv.Fragment(r.Context(), file, spec.SegmentIndex)
		if err != nil {
			return writeHostError(w, &hostError{Code: "NotFound", Message: "unavailable media segment"})
		}
		w.Header().Set("Content-Type", "video/mp4")
		serveContent(w, r, status, "video/mp4", "", time.Time{}, int64(len(data)), bytes.NewReader(data))
		return nil
	}
	info, err := file.Stat()
	if err != nil {
		return writeHostError(w, err)
	}
	header, ranges, err := plan.fragment(spec.SegmentIndex, info.Size())
	if err != nil {
		return writeHostError(w, &hostError{Code: "NotFound", Message: "unavailable media segment"})
	}
	length := int64(len(header))
	for _, chunk := range ranges {
		length += int64(chunk.Size)
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Length", fmt.Sprint(length))
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return nil
	}
	if _, err = w.Write(header); err != nil {
		return err
	}
	buf := make([]byte, 32<<10)
	for _, chunk := range ranges {
		if err := r.Context().Err(); err != nil {
			return err
		}
		if _, err := io.CopyBuffer(w, io.NewSectionReader(file, int64(chunk.Offset), int64(chunk.Size)), buf); err != nil {
			return err
		}
	}
	return nil
}

// The audio encoder writes one fMP4 segment for every video keyframe.
// Use the same timestamps for playlist lengths and seek restarts.
func audioPlan(ctx context.Context, file *os.File, size int64, matroska bool, key remuxKey) (*remuxPlan, error) {
	var boundaries []float64
	var err error
	if matroska {
		boundaries, err = mkvremux.VideoBoundaries(ctx, file, size, key.video, key.audio)
	} else {
		boundaries, err = mp4VideoBoundaries(file, size)
	}
	if err != nil {
		return nil, fmt.Errorf("keyframe scan: %w", err)
	}
	plan, err := planAudioBoundaries(boundaries)
	if err == nil && matroska {
		plan.copyHEVC = mkvremux.IsHEVC(ctx, file, size, key.video, key.audio)
	}
	return plan, err
}
func planAudioBoundaries(boundaries []float64) (*remuxPlan, error) {
	if len(boundaries) < 2 || boundaries[0] != 0 {
		return nil, errRemux
	}
	plan := &remuxPlan{boundaries: boundaries}
	for i, start := range boundaries[:len(boundaries)-1] {
		duration := boundaries[i+1] - start
		if !(duration > 0 && duration <= 60) || (duration < 0.75 && i < len(boundaries)-2) {
			return nil, fmt.Errorf("unsafe keyframe interval %d: %.3fs", i, duration)
		}
		plan.durations = append(plan.durations, duration)
	}
	return plan, nil
}

func mp4VideoBoundaries(file *os.File, size int64) ([]float64, error) {
	movie, err := readMovie(file, size)
	if err != nil {
		return nil, err
	}
	tr := movie.Traks[0]
	table := tr.Mdia.Minf.Stbl
	if tr.Mdia.Hdlr.HandlerType != "vide" || tr.Mdia.Mdhd.Timescale == 0 || table.Stss == nil || table.Stsd.SampleCount != 1 || (table.Stsd.AvcX == nil && table.Stsd.HvcX == nil) {
		return nil, errRemux
	}
	if tr.Edts != nil && (len(tr.Edts.Elst) != 1 || len(tr.Edts.Elst[0].Entries) != 1 || tr.Edts.Elst[0].Entries[0].MediaRateFixed32() != 65536) {
		return nil, errRemux
	}
	keys := table.Stss.SampleNumber
	if len(keys) == 0 || keys[0] != 1 || len(keys) > 20000 || len(keys)*len(table.Stts.SampleCount) > 5_000_000 {
		return nil, errRemux
	}
	var first int64
	times := make([]float64, 0, len(keys)+1)
	for i, nr := range keys {
		dts, _, err := table.Stts.GetDecodeTime(nr)
		if err != nil {
			return nil, err
		}
		pts := int64(dts)
		if table.Ctts != nil {
			pts += int64(table.Ctts.GetCompositionTimeOffset(nr))
		}
		if i == 0 {
			first = pts
		}
		times = append(times, float64(pts-first)/float64(tr.Mdia.Mdhd.Timescale))
	}
	return append(times, float64(tr.Tkhd.Duration)/float64(movie.Mvhd.Timescale)), nil
}
