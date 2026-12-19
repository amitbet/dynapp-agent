package mkvremux

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"
)

// Plan holds immutable sample offsets and clocks, never a file descriptor.
// Durations is in playback order and should be treated as read-only.
type Plan struct {
	Durations    []float64
	info         os.FileInfo
	init         []byte
	video, audio []packet
	decode       []uint32
	shift        uint32
	lastAudio    uint32
	audioBase    int64
	segments     []segment
}

type segment struct {
	videoStart, videoEnd, audioStart, audioEnd int
	bytes                                      int
}

// Open validates the complete packet layout before exposing any HLS boundary.
func Open(ctx context.Context, file *os.File, seconds float64, video, audio int) (*Plan, error) {
	if !(seconds >= 1 && seconds <= 30) {
		return nil, unsupported
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return nil, unsupported
	}
	reader := indexer{ctx: ctx, file: file, size: info.Size()}
	var s source
	if err := reader.parse(&s, video, audio); err != nil {
		return nil, err
	}
	return preparePlan(ctx, info, seconds, &s)
}

func preparePlan(ctx context.Context, info os.FileInfo, seconds float64, s *source) (*Plan, error) {
	p := &Plan{info: info, video: s.video, audio: s.audio, lastAudio: 1024}
	if err := p.videoClock(s.tracks[0]); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.prepare(s, seconds); err != nil {
		return nil, err
	}
	return p, ctx.Err()
}

// Matroska stores presentation timestamps in decode order. Assign increasing
// decode times using the actual presentation grid, including VFR gaps. A
// single edit offsets all composition times so B frames keep their PTS.
func (p *Plan) videoClock(t track) error {
	v := p.video
	d := make([]uint32, len(v)+1)
	for i, b := range v {
		d[i] = b.pts
	}
	slices.Sort(d[:len(v)])
	last := uint32((t.defaultNS + 500_000) / 1_000_000)
	if last == 0 {
		last = d[len(v)-1] - d[len(v)-2]
	}
	d[len(v)] = d[len(v)-1] + last
	for i, b := range v {
		if d[i+1] <= d[i] || d[i+1]-d[i] > 1000 || d[i] > b.pts+2000 || b.pts > d[i]+2000 {
			return unsupported
		}
		if b.sync && b.pts != d[i] {
			// HEVC decodes the CRA before the leading pictures that belong
			// just before it in presentation order. Require exactly that
			// contiguous group, with no pictures from an earlier GOP.
			if t.codec != hevcCodec || !b.cra || i == 0 || b.pts < d[i] {
				return unsupported
			}
			for j := i + 1; d[j-1] < b.pts; j++ {
				if j >= len(v) || v[j].sync || v[j].pts < d[i] || v[j].pts >= b.pts {
					return unsupported
				}
				v[j].leading = true
			}
		}
		if d[i] > b.pts {
			p.shift = max(p.shift, d[i]-b.pts)
		}
	}
	if d[0] > 1000 {
		return unsupported
	}
	p.decode = d
	return nil
}

func edit(t *mp4.TrakBox, trim int64) {
	if trim <= 0 {
		return
	}
	edits := &mp4.EdtsBox{}
	edits.AddChild(&mp4.ElstBox{Entries: []mp4.ElstEntry{{MediaTime: trim, MediaRateInteger: 1}}})
	t.AddChild(edits)
}

// hvc1 needs complete out-of-band parameter sets. Preserve the original
// profile, level, bit depth and SEI arrays from Matroska CodecPrivate.
func videoDescriptor(video *mp4.TrakBox, v track) error {
	if v.codec == avcCodec {
		avcc, err := avc.DecodeAVCDecConfRec(v.config)
		if err != nil || len(avcc.SPSnalus) != 1 || len(avcc.PPSnalus) != 1 || len(avcc.SPSnalus[0]) < 4 || len(avcc.PPSnalus[0]) < 2 {
			return unsupported
		}
		return video.SetAVCDescriptor("avc1", avcc.SPSnalus, avcc.PPSnalus, true)
	}
	conf, err := hevc.DecodeHEVCDecConfRec(v.config)
	if err != nil || conf.Size() != uint64(len(v.config)) || conf.GeneralProfileSpace != 0 ||
		(conf.GeneralProfileIDC != 1 && conf.GeneralProfileIDC != 2) || conf.ChromaFormatIDC != 1 ||
		conf.BitDepthChromaMinus8 != conf.BitDepthLumaMinus8 || (conf.BitDepthLumaMinus8 != 0 && (conf.GeneralProfileIDC != 2 || conf.BitDepthLumaMinus8 != 2)) {
		return unsupported
	}
	var seen [64]bool
	for i, arr := range conf.NaluArrays {
		typ := arr.NaluType()
		if seen[typ] || len(arr.Nalus) == 0 {
			return unsupported
		}
		seen[typ] = true
		for _, n := range arr.Nalus {
			if len(n) < 3 || n[0]&0x81 != 0 || n[1] != 1 || hevc.GetNaluType(n[0]) != typ {
				return unsupported
			}
		}
		switch typ {
		case hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS:
			if len(arr.Nalus) != 1 {
				return unsupported
			}
			conf.NaluArrays[i] = hevc.NewNaluArray(true, typ, arr.Nalus)
		case hevc.NALU_SEI_PREFIX, hevc.NALU_SEI_SUFFIX:
		default:
			return unsupported
		}
	}
	if !seen[hevc.NALU_VPS] || !seen[hevc.NALU_SPS] || !seen[hevc.NALU_PPS] {
		return unsupported
	}
	sps, err := hevc.ParseSPSNALUnit(conf.GetNalusForType(hevc.NALU_SPS)[0])
	if err != nil || sps.ProfileTierLevel.GeneralProfileIDC != conf.GeneralProfileIDC ||
		sps.BitDepthLumaMinus8 != conf.BitDepthLumaMinus8 || sps.BitDepthChromaMinus8 != conf.BitDepthChromaMinus8 || sps.ChromaFormatIDC != conf.ChromaFormatIDC {
		return unsupported
	}
	width, height := sps.ImageSize()
	if width == 0 || height == 0 || width > 7680 || height > 4320 {
		return unsupported
	}
	video.Tkhd.Width, video.Tkhd.Height = mp4.Fixed32(width<<16), mp4.Fixed32(height<<16)
	video.Mdia.Minf.Stbl.Stsd.AddChild(mp4.CreateVisualSampleEntryBox("hvc1", uint16(width), uint16(height), &mp4.HvcCBox{DecConfRec: conf}))
	return nil
}

func (p *Plan) prepare(s *source, seconds float64) error {
	v, a := s.tracks[0], s.tracks[1]
	if len(a.config) < 2 || a.config[0]>>3 != aac.AAClc {
		return unsupported
	}
	asc, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(a.config))
	if err != nil || asc.ObjectType != aac.AAClc || asc.ChannelConfiguration < 1 || asc.ChannelConfiguration > 7 || asc.FrameLengthFlag || asc.SBRPresentFlag || asc.DependsOnCoreCoder {
		return unsupported
	}
	rate := int64(asc.SamplingFrequency)
	if rate < 8000 || rate > 48000 {
		return unsupported
	}
	if p.audio[0].pts > 1000 {
		return unsupported
	}
	p.audioBase = int64(math.Round(float64(p.audio[0].pts) * float64(rate) / 1000))
	trim := (a.delayNS*rate + 500_000_000) / 1_000_000_000
	if trim > 1024 {
		return unsupported
	}
	for i, b := range p.audio {
		if b.laced {
			// Only the first packet in a lace has a timestamp. Remaining
			// durations follow the AAC-LC 1024-sample clock.
			continue
		}
		// Allow half-tick rounding at each end, but never mask a gap or discontinuity.
		delta := int64(b.pts)*rate - (p.audioBase+int64(i)*1024)*1000
		if delta > rate || delta < -rate {
			return unsupported
		}
	}
	if s.paddingNS > 0 {
		padding := (s.paddingNS*rate + 500_000_000) / 1_000_000_000
		if padding >= 1024 || s.paddedAt != len(p.audio) {
			return unsupported
		}
		p.lastAudio -= uint32(padding)
	}
	audioEnd := p.audioBase + int64(len(p.audio)-1)*1024 + int64(p.lastAudio) - trim
	end := p.decode[len(p.video)]
	if math.Abs(float64(audioEnd)/float64(rate)-float64(end)/1000) > 0.1 {
		return unsupported
	}
	init := mp4.CreateEmptyInit()
	video := init.AddEmptyTrack(1000, "video", "und")
	if err := videoDescriptor(video, v); err != nil {
		return err
	}
	audio := init.AddEmptyTrack(uint32(rate), "audio", "und")
	if err := audio.SetAACDescriptorFromConfig(asc); err != nil {
		return err
	}
	edit(video, int64(p.shift))
	edit(audio, trim)
	ftyp, err := init.GenerateFtyp(mp4.FtypOptions{})
	if err != nil {
		return err
	}
	init.SetFtyp(ftyp)
	var buf bytes.Buffer
	if err := init.Encode(&buf); err != nil {
		return err
	}
	p.init = buf.Bytes()
	return p.split(rate, trim, seconds)
}

func (p *Plan) split(rate, trim int64, seconds float64) error {
	vs, as := 0, 0
	for i := 1; i <= len(p.video); i++ {
		// EXTINF and AAC follow the presentation time of the first
		// displayable picture on a seek. Keep tfdt and all video samples
		// on the original decode grid for uninterrupted playback.
		end := p.decode[i]
		if i < len(p.video) {
			end = p.video[i].pts
			if !p.video[i].sync || float64(end) < float64(len(p.segments)+1)*seconds*1000 {
				continue
			}
		}
		start := p.video[vs].pts
		if vs == 0 {
			start = 0
		}
		if end <= start || end-start > 60_000 || len(p.segments) >= 20000 {
			return fmt.Errorf("%w: independent segment exceeds 60s or segment count limit", unsupported)
		}
		ae := len(p.audio)
		if i < len(p.video) {
			ae = sort.Search(len(p.audio), func(j int) bool { return (p.audioBase+int64(j)*1024-trim)*1000 >= int64(end)*rate })
		}
		if ae <= as {
			return unsupported
		}
		var n int64
		for _, b := range p.video[vs:i] {
			if b.pts < p.decode[vs] || b.pts >= p.decode[i] {
				return unsupported
			}
			n += int64(b.size)
		}
		for _, b := range p.audio[as:ae] {
			n += int64(b.size)
		}
		if n > maxSegmentBytes {
			return fmt.Errorf("%w: independent segment exceeds 24 MiB", unsupported)
		}
		p.segments = append(p.segments, segment{vs, i, as, ae, int(n)})
		p.Durations = append(p.Durations, float64(end-start)/1000)
		vs, as = i, ae
	}
	return nil
}

// Fragment uses only ReadAt, so simultaneous seeks can share a plan and file.
func (p *Plan) Fragment(ctx context.Context, file *os.File, index int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(p.info, info) || info.Size() != p.info.Size() || !info.ModTime().Equal(p.info.ModTime()) {
		return nil, unsupported
	}
	if index == -1 {
		return bytes.Clone(p.init), nil
	}
	if index < 0 || index >= len(p.segments) {
		return nil, unsupported
	}
	s := p.segments[index]
	f, err := mp4.CreateMultiTrackFragment(uint32(index+1), []uint32{1, 2})
	if err != nil {
		return nil, err
	}
	payload := make([]byte, s.bytes)
	pos := 0
	appendPacket := func(b packet, track, dur uint32, dts uint64, offset int32) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		next := pos + int(b.size)
		if _, err := file.ReadAt(payload[pos:next], b.offset); err != nil {
			return err
		}
		pos = next
		flags := uint32(0x02000000)
		if track == 1 && !b.sync {
			flags = 0x01010000
			if b.leading {
				// ISO BMFF is_leading=1. Keep these for continuous decode,
				// but a decoder entering at CRA may lack their references.
				flags |= 1 << 26
			}
		}
		return f.AddSampleToTrack(mp4.Sample{Flags: flags, Dur: dur, Size: b.size, CompositionTimeOffset: offset}, track, dts)
	}
	for i := s.videoStart; i < s.videoEnd; i++ {
		b := p.video[i]
		dts := p.decode[i]
		if err := appendPacket(b, 1, p.decode[i+1]-dts, uint64(dts), int32(b.pts+p.shift-dts)); err != nil {
			return nil, err
		}
	}
	for i := s.audioStart; i < s.audioEnd; i++ {
		dur := uint32(1024)
		if i == len(p.audio)-1 {
			dur = p.lastAudio
		}
		if err := appendPacket(p.audio[i], 2, dur, uint64(p.audioBase)+uint64(i)*1024, 0); err != nil {
			return nil, err
		}
	}
	f.Mdat.SetData(payload)
	var out bytes.Buffer
	out.Grow(int(f.Size()))
	if err := f.Encode(&out); err != nil {
		return nil, err
	}
	return out.Bytes(), ctx.Err()
}
