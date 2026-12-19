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

type track struct {
	number, kind, defaultNS, delayNS int64
	codec                            string
	config                           []byte
}

type packet struct {
	offset int64
	size   uint32
	pts    uint32
	sync   bool
}

type source struct {
	tracks       []track
	video, audio []packet
	paddingNS    int64
	paddedAt     int
}

func (r *indexer) tracks(e element, s *source) error {
	return r.walk(e, func(field element) error {
		if field.id != 0xae {
			return nil
		}
		if len(s.tracks) >= 2 {
			return unsupported
		}
		var t track
		err := r.walk(field, func(child element) error {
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
		if t.number < 1 || t.number > 126 || len(t.config) == 0 || t.defaultNS > 1e9 || t.delayNS > 1e9 {
			return unsupported
		}
		s.tracks = append(s.tracks, t)
		return nil
	})
}

func (r *indexer) block(e element, base int64, key bool, s *source) error {
	if base < 0 || e.end-e.offset < 5 || e.end-e.offset > maxSegmentBytes || len(s.video)+len(s.audio) >= maxPackets {
		return unsupported
	}
	b, err := r.read(e.offset, 4)
	if err != nil {
		return err
	}
	// One-byte track number, no lacing or invisible frames.
	if b[0]&0x80 == 0 || b[3]&0x7e != 0 {
		return unsupported
	}
	pts := base + int64(int16(binary.BigEndian.Uint16(b[1:3])))
	if pts < 0 || pts > maxDurationMS {
		return unsupported
	}
	p := packet{offset: e.offset + 4, size: uint32(e.end - e.offset - 4), pts: uint32(pts), sync: key || b[3]&0x80 != 0}
	switch int64(b[0] & 0x7f) {
	case s.tracks[0].number:
		if err := r.checkAVC(p); err != nil {
			return err
		}
		s.video = append(s.video, p)
	case s.tracks[1].number:
		s.audio = append(s.audio, p)
	default:
		return unsupported
	}
	return nil
}

// A cue or SimpleBlock flag alone does not establish independent decoding.
// Require IDR starts, stable out-of-band AVC parameters and complete AVCC lengths.
func (r *indexer) checkAVC(p packet) error {
	end := p.offset + int64(p.size)
	slice := false
	for pos, n := p.offset, 0; pos < end; n++ {
		if n >= 128 || end-pos < 5 {
			return unsupported
		}
		data, err := r.read(pos, 5)
		if err != nil {
			return err
		}
		size := int64(binary.BigEndian.Uint32(data))
		if size == 0 || size > end-pos-4 || data[4]&0x80 != 0 {
			return unsupported
		}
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
			var padding int64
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
					value, err := r.integer(field)
					if err != nil || value > 50_000_000 || s.paddingNS != 0 || padding != 0 {
						return unsupported
					}
					padding = value
				case 0x9b, 0xbf, 0xec: // BlockDuration, CRC, Void
				default:
					return unsupported
				}
				return nil
			})
			if err != nil {
				return err
			}
			before := len(s.audio)
			if err := r.block(block, base, key, s); err != nil {
				return err
			}
			if padding > 0 {
				if len(s.audio) == before {
					return unsupported
				}
				s.paddingNS, s.paddedAt = padding, len(s.audio)
			}
		}
		return nil
	})
}

func (r *indexer) parse(s *source) error {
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
				if len(s.tracks) > 0 {
					return unsupported
				}
				if err := r.tracks(child, s); err != nil {
					return err
				}
				if len(s.tracks) != 2 {
					return unsupported
				}
				v, a := s.tracks[0], s.tracks[1]
				if v.kind != 1 || v.codec != "V_MPEG4/ISO/AVC" || v.delayNS != 0 || a.kind != 2 || a.codec != "A_AAC" || a.number == v.number {
					return unsupported
				}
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
