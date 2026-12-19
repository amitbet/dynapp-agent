// Package mkvremux indexes a conservative subset of Matroska for independent
// HLS fMP4 requests. Unsupported files stay on the host's transcoder.
package mkvremux

import (
	"context"
	"encoding/binary"
	"errors"
	"math/bits"
	"os"
)

var unsupported = errors.New("unsupported Matroska stream")

const (
	maxPackets      = 600_000
	maxElements     = 2_000_000
	maxDurationMS   = 12 * 60 * 60 * 1000
	maxSegmentBytes = 24 << 20
)

type element struct {
	id          uint32
	offset, end int64
}

type indexer struct {
	ctx        context.Context
	file       *os.File
	size       int64
	count      int
	window     [4096]byte
	start, end int64
}

func (r *indexer) read(offset, n int64) ([]byte, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if offset < 0 || n < 0 || n > int64(len(r.window)) || offset > r.size-n {
		return nil, unsupported
	}
	if offset < r.start || offset+n > r.end {
		r.start = offset
		r.end = min(r.size, offset+int64(len(r.window)))
		if _, err := r.file.ReadAt(r.window[:r.end-offset], offset); err != nil {
			return nil, err
		}
	}
	return r.window[offset-r.start : offset-r.start+n], nil
}

// Each call site below descends one known Matroska level. Unknown elements
// are skipped by size. Unknown-length and out-of-parent elements are rejected.
func (r *indexer) walk(parent element, visit func(element) error) error {
	for offset := parent.offset; offset < parent.end; {
		r.count++
		if r.count > maxElements {
			return unsupported
		}
		header, err := r.read(offset, min(12, parent.end-offset))
		if err != nil {
			return err
		}
		idLen := bits.LeadingZeros8(header[0]) + 1
		if idLen > 4 || idLen >= len(header) {
			return unsupported
		}
		sizeLen := bits.LeadingZeros8(header[idLen]) + 1
		if sizeLen > 8 || idLen+sizeLen > len(header) {
			return unsupported
		}
		var id uint32
		for _, b := range header[:idLen] {
			id = id<<8 | uint32(b)
		}
		size := int64(header[idLen] & (0xff >> sizeLen))
		for _, b := range header[idLen+1 : idLen+sizeLen] {
			size = size<<8 | int64(b)
		}
		data := offset + int64(idLen+sizeLen)
		if size == (1<<(7*sizeLen))-1 || size > parent.end-data {
			return unsupported
		}
		offset = data + size
		if err := visit(element{id, data, offset}); err != nil {
			return err
		}
	}
	return nil
}

func (r *indexer) integer(e element) (int64, error) {
	if e.end-e.offset > 8 {
		return 0, unsupported
	}
	data, err := r.read(e.offset, e.end-e.offset)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, b := range data {
		n = n<<8 | int64(b)
	}
	if n < 0 {
		return 0, unsupported
	}
	return n, nil
}

const (
	avcCodec  = "V_MPEG4/ISO/AVC"
	hevcCodec = "V_MPEGH/ISO/HEVC"
)

type track struct {
	number, kind, defaultNS, delayNS int64
	codec                            string
	config                           []byte
}

type packet struct {
	offset  int64
	size    uint32
	pts     uint32
	sync    bool
	leading bool // derived from the CRA presentation window, never persisted
	cra     bool // HEVC clean random access picture
	laced   bool // continuation AAC packet with no independent timestamp
}

type source struct {
	tracks       []track
	video, audio []packet
	paddingNS    int64
	paddedAt     int
}

// Stream indexes are TrackEntry ordinals; block headers use unrelated
// TrackNumbers. Resolve once, skipping private data on unselected tracks.
func (r *indexer) tracks(e element, s *source, video, audio int, audioOnly bool) error {
	if video < 0 || audio < 0 || video == audio || len(s.tracks) != 0 {
		return unsupported
	}
	s.tracks = make([]track, 2)
	numbers := make(map[int64]bool)
	index := -1
	err := r.walk(e, func(field element) error {
		if field.id != 0xae {
			return nil
		}
		index++
		if index > 10000 {
			return unsupported
		}
		selected := index == video || index == audio
		var t track
		err := r.walk(field, func(child element) error {
			if child.id != 0xd7 && child.id != 0x83 && (!selected || (audioOnly && index == audio)) {
				return nil
			}
			var err error
			switch child.id {
			case 0xd7:
				t.number, err = r.integer(child)
			case 0x83:
				t.kind, err = r.integer(child)
			case 0x23e383:
				t.defaultNS, err = r.integer(child)
			case 0x56aa:
				t.delayNS, err = r.integer(child)
			case 0x86, 0x63a2:
				if audioOnly && child.id == 0x63a2 {
					return nil
				}
				data, readErr := r.read(child.offset, child.end-child.offset)
				if readErr != nil {
					return readErr
				}
				if child.id == 0x86 {
					t.codec = string(data)
				} else {
					t.config = append([]byte(nil), data...)
				}
			case 0x6d80, 0x23314f, 0x537f, 0x56bb: // ContentEncodings, timestamp scale/offset, preroll
				return unsupported
			}
			return err
		})
		if err != nil {
			return err
		}
		if t.number < 1 || numbers[t.number] || (t.kind != 1 && t.kind != 2 && t.kind != 17) {
			return unsupported
		}
		numbers[t.number] = true
		if !selected {
			return nil
		}
		if (!audioOnly && len(t.config) == 0) || t.defaultNS > 1e9 || t.delayNS > 1e9 {
			return unsupported
		}
		if index == video {
			s.tracks[0] = t
		} else {
			s.tracks[1] = t
		}
		return nil
	})
	if err != nil {
		return err
	}
	v, a := s.tracks[0], s.tracks[1]
	if v.kind != 1 || (v.codec != avcCodec && v.codec != hevcCodec) || v.delayNS != 0 ||
		a.kind != 2 || (!audioOnly && a.codec != "A_AAC") {
		return unsupported
	}
	return nil
}

// blockHeader decodes the variable-width TrackNumber and leaves the
// timestamp, flags and payload in the returned element.
func (r *indexer) blockHeader(e element) (int64, element, error) {
	if e.end-e.offset < 4 {
		return 0, element{}, unsupported
	}
	b, err := r.read(e.offset, min(8, e.end-e.offset))
	if err != nil {
		return 0, element{}, err
	}
	n := bits.LeadingZeros8(b[0]) + 1
	if n > 8 || int64(n+3) > e.end-e.offset {
		return 0, element{}, unsupported
	}
	number := int64(b[0] & (0xff >> n))
	for _, value := range b[1:n] {
		number = number<<8 | int64(value)
	}
	e.offset += int64(n)
	return number, e, nil
}

func (r *indexer) block(e element, base int64, key bool, s *source) error {
	number, body, err := r.blockHeader(e)
	if err != nil {
		return err
	}
	if number != s.tracks[0].number && number != s.tracks[1].number {
		return nil
	}
	if base < 0 || body.end-body.offset < 4 || body.end-body.offset > maxSegmentBytes || len(s.video)+len(s.audio) >= maxPackets {
		return unsupported
	}
	b, err := r.read(body.offset, 3)
	if err != nil {
		return err
	}
	if b[2]&0x78 != 0 || (number == s.tracks[0].number && b[2]&6 != 0) {
		return unsupported
	}
	pts := base + int64(int16(binary.BigEndian.Uint16(b[:2])))
	if pts < 0 || pts > maxDurationMS {
		return unsupported
	}
	p := packet{offset: body.offset + 3, size: uint32(body.end - body.offset - 3), pts: uint32(pts), sync: key || b[2]&0x80 != 0}
	if number == s.tracks[0].number {
		if err := r.checkVideo(&p, s.tracks[0].codec == hevcCodec); err != nil {
			return err
		}
		s.video = append(s.video, p)
	} else if lace := b[2] & 6; lace != 0 {
		return r.lacedAudio(s, p, lace)
	} else {
		s.audio = append(s.audio, p)
	}
	return nil
}

// A cue or SimpleBlock flag alone does not establish independent decoding.
// Require random access pictures, stable out-of-band parameters and complete lengths.
func (r *indexer) checkVideo(p *packet, hevc bool) error {
	end := p.offset + int64(p.size)
	slice := false
	header := int64(5)
	if hevc {
		header = 6
	}
	for pos, n := p.offset, 0; pos < end; n++ {
		if n >= 128 || end-pos < header {
			return unsupported
		}
		data, err := r.read(pos, header)
		if err != nil {
			return err
		}
		size := int64(binary.BigEndian.Uint32(data))
		if size < header-4 || size > end-pos-4 || data[4]&0x80 != 0 {
			return unsupported
		}
		if hevc {
			// Single-layer HEVC only. Reject in-band parameter sets because
			// the hvc1 sample entry promises complete out-of-band sets.
			if data[4]&1 != 0 || data[5]&0xf8 != 0 || data[5]&7 == 0 {
				return unsupported
			}
			kind := (data[4] >> 1) & 63
			switch {
			case kind <= 9 || (kind >= 19 && kind <= 21):
				if (kind >= 19) != p.sync || (slice && p.cra != (kind == 21)) {
					return unsupported
				}
				p.cra = kind == 21
				slice = true
			case kind == 35 || kind == 38 || kind == 39 || kind == 40: // AUD, filler, SEI
			default:
				return unsupported
			}
		} else {
			switch data[4] & 31 {
			case 1, 5:
				if (data[4]&31 == 5) != p.sync {
					return unsupported
				}
				slice = true
			case 6, 9, 12: // SEI, access unit delimiter, filler
			default:
				return unsupported
			}
		}
		pos += size + 4
	}
	if !slice {
		return unsupported
	}
	return nil
}

func (r *indexer) cluster(e element, s *source) error {
	base := int64(-1)
	return r.walk(e, func(child element) error {
		switch child.id {
		case 0xe7:
			if base >= 0 {
				return unsupported
			}
			value, err := r.integer(child)
			if err != nil {
				return err
			}
			if value > maxDurationMS {
				return unsupported
			}
			base = value
		case 0xa3:
			return r.block(child, base, false, s)
		case 0xa0:
			var block element
			var discard element
			var extra bool
			key := true
			err := r.walk(child, func(field element) error {
				switch field.id {
				case 0xa1:
					if block.id != 0 {
						return unsupported
					}
					block = field
				case 0xfb:
					key = false
				case 0x75a2: // DiscardPadding, supported only on the final AAC packet.
					if discard.id != 0 {
						extra = true
					}
					discard = field
				case 0x9b, 0xbf, 0xec: // BlockDuration, CRC, Void
				default:
					extra = true
				}
				return nil
			})
			if err != nil {
				return err
			}
			before, videoBefore := len(s.audio), len(s.video)
			if err := r.block(block, base, key, s); err != nil {
				return err
			}
			if len(s.audio) == before && len(s.video) == videoBefore {
				return nil
			}
			if extra {
				return unsupported
			}
			if discard.id != 0 {
				padding, err := r.integer(discard)
				if err != nil || padding > 50_000_000 || s.paddingNS != 0 || len(s.audio) == before {
					return unsupported
				}
				s.paddingNS, s.paddedAt = padding, len(s.audio)
			}
		}
		return nil
	})
}

func (r *indexer) parse(s *source, video, audio int) error {
	found := false
	err := r.walk(element{end: r.size}, func(e element) error {
		if e.id != 0x18538067 {
			return nil
		}
		if found {
			return unsupported
		}
		found = true
		return r.walk(e, func(child element) error {
			switch child.id {
			case 0x1549a966:
				return r.walk(child, func(field element) error {
					if field.id == 0x2ad7b1 {
						scale, err := r.integer(field)
						if err != nil || scale != 1_000_000 {
							return unsupported
						}
					}
					return nil
				})
			case 0x1654ae6b:
				return r.tracks(child, s, video, audio, false)
			case 0x1f43b675:
				if len(s.tracks) != 2 {
					return unsupported
				}
				return r.cluster(child, s)
			}
			return nil
		})
	})
	if err != nil {
		return err
	}
	if len(s.video) < 2 || len(s.audio) == 0 || !s.video[0].sync {
		return unsupported
	}
	return nil
}
