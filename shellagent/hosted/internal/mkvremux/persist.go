package mkvremux

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
)

// Primary returns TrackEntry ordinals. Read only the EBML header and Tracks,
// skipping clusters by declared length. Prefer the default audio track.
func Primary(ctx context.Context, f *os.File, size int64) (video, audio int, err error) {
	r := indexer{ctx: ctx, file: f, size: size}
	video, audio = -1, -1
	done := errors.New("tracks read")
	err = r.walk(element{end: size}, func(e element) error {
		if e.id != 0x18538067 {
			return nil
		}
		return r.walk(e, func(t element) error {
			if t.id != 0x1654ae6b {
				return nil
			}
			i := -1
			haveDefault := false
			if err := r.walk(t, func(entry element) error {
				if entry.id != 0xae {
					return nil
				}
				i++
				kind, def := int64(0), int64(1)
				if err := r.walk(entry, func(c element) error {
					var e error
					switch c.id {
					case 0x83:
						kind, e = r.integer(c)
					case 0x88:
						def, e = r.integer(c)
					}
					return e
				}); err != nil {
					return err
				}
				if kind == 1 && video < 0 {
					video = i
				}
				if kind == 2 && (audio < 0 || (!haveDefault && def != 0)) {
					audio = i
					haveDefault = def != 0
				}
				return nil
			}); err != nil {
				return err
			}
			return done
		})
	})
	if err != done || video < 0 || audio < 0 {
		return 0, 0, unsupported
	}
	return video, audio, nil
}

// BuildIndex saves the packet table before choosing segment lengths. CRA
// pictures may be valid FFmpeg boundaries but unsafe native fragment cuts.
func BuildIndex(ctx context.Context, f *os.File, size int64, video, audio int) ([]float64, []byte, error) {
	r := indexer{ctx: ctx, file: f, size: size}
	var s source
	if err := r.parse(&s, video, audio); err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		b, e := VideoBoundaries(ctx, f, size, video, audio)
		return b, nil, e
	}
	var starts []float64
	first := s.video[0].pts
	var last uint32
	for _, p := range s.video {
		last = max(last, p.pts)
		if p.sync {
			starts = append(starts, (float64(p.pts)-float64(first))/1000)
		}
	}
	if first > 500 || s.tracks[0].defaultNS == 0 || len(starts) > 20000 {
		starts = nil
	} else {
		starts = append(starts, float64(last-first)/1000+float64(s.tracks[0].defaultNS)/1e9)
	}
	return starts, s.pack(), ctx.Err()
}

// Delta-coded sample metadata only. No packet payload or codec private data.
func (s *source) pack() []byte {
	b := binary.AppendVarint(nil, s.paddingNS)
	b = binary.AppendVarint(b, int64(s.paddedAt))
	for _, packets := range [][]packet{s.video, s.audio} {
		b = binary.AppendVarint(b, int64(len(packets)))
		var end, pts int64
		for _, p := range packets {
			b = binary.AppendVarint(b, p.offset-end)
			b = binary.AppendVarint(b, int64(p.size))
			flags := int64(0)
			if p.sync {
				flags |= 1
			}
			if p.cra {
				flags |= 2
			}
			if p.laced {
				flags |= 4
			}
			b = binary.AppendVarint(b, ((int64(p.pts)-pts)<<3)|flags)
			end = p.offset + int64(p.size)
			pts = int64(p.pts)
		}
	}
	return b
}

func (s *source) unpack(b []byte, size int64) error {
	bad := false
	next := func() int64 {
		v, n := binary.Varint(b)
		if n <= 0 {
			bad = true
			return 0
		}
		b = b[n:]
		return v
	}
	s.paddingNS = next()
	s.paddedAt = int(next())
	if s.paddingNS < 0 || s.paddingNS > 50_000_000 {
		return unsupported
	}
	for _, dst := range []*[]packet{&s.video, &s.audio} {
		count := next()
		if count <= 0 || count > maxPackets-int64(len(s.video)) || count > int64(len(b))/3 {
			return unsupported
		}
		*dst = make([]packet, count)
		var end, pts int64
		for i := range *dst {
			gap, n, delta := next(), next(), next()
			if bad || gap < 0 || gap > size-end || n <= 0 || n > maxSegmentBytes || n > size-end-gap {
				return unsupported
			}
			pts += delta >> 3
			if pts < 0 || pts > maxDurationMS {
				return unsupported
			}
			(*dst)[i] = packet{offset: end + gap, size: uint32(n), pts: uint32(pts), sync: delta&1 != 0, cra: delta&2 != 0, laced: delta&4 != 0}
			end += gap + n
		}
	}
	if len(b) != 0 || len(s.video) < 2 || !s.video[0].sync {
		return unsupported
	}
	return nil
}

// IsHEVC reads only the selected Matroska track headers. The audio
// conversion path must use the video sample entry advertised by HLS.
func IsHEVC(ctx context.Context, f *os.File, size int64, video, audio int) bool {
	var s source
	return s.loadTracks(ctx, f, size, video, audio, true) && s.tracks[0].codec == hevcCodec
}

func (s *source) loadTracks(ctx context.Context, f *os.File, size int64, video, audio int, audioOnly bool) bool {
	r := indexer{ctx: ctx, file: f, size: size}
	done := errors.New("tracks read")
	err := r.walk(element{end: size}, func(e element) error {
		if e.id != 0x18538067 {
			return nil
		}
		return r.walk(e, func(t element) error {
			if t.id != 0x1654ae6b {
				return nil
			}
			if err := r.tracks(t, s, video, audio, audioOnly); err != nil {
				return err
			}
			return done
		})
	})
	return err == done
}

// OpenIndex re-reads the selected codec configuration from the authorized
// file and applies the same clock, validation and segmentation as Open.
func OpenIndex(ctx context.Context, f *os.File, info os.FileInfo, seconds float64, video, audio int, data []byte) (*Plan, error) {
	var s source
	if !s.loadTracks(ctx, f, info.Size(), video, audio, false) || !(seconds >= 1 && seconds <= 30) {
		return nil, unsupported
	}
	if err := s.unpack(data, info.Size()); err != nil {
		return nil, err
	}
	return preparePlan(ctx, info, seconds, &s)
}
