package mkvremux

import (
	"context"
	"encoding/binary"
	"os"
)

// VideoBoundaries reads video block timestamps only. FFmpeg handles all
// audio and subtitle tracks, including lacing and codec-specific delays.
func VideoBoundaries(ctx context.Context, file *os.File, size int64, video, audio int) ([]float64, error) {
	r := indexer{ctx: ctx, file: file, size: size}
	var s source
	var last, first int64
	var starts []float64
	var frames int
	readCluster := func(cluster element) error {
		base := int64(-1)
		return r.walk(cluster, func(e element) error {
			switch e.id {
			case 0xe7:
				value, err := r.integer(e)
				if err != nil || value > maxDurationMS {
					return unsupported
				}
				base = value
			case 0xa0:
				// An audio BlockGroup (e.g. discard padding) has no video timestamp.
				return r.walk(e, func(child element) error {
					if child.id != 0xa1 {
						return nil
					}
					number, _, err := r.blockHeader(child)
					if err != nil || number == s.tracks[0].number {
						return unsupported
					}
					return nil
				})
			case 0xa3:
				number, body, err := r.blockHeader(e)
				if err != nil {
					return err
				}
				if number != s.tracks[0].number {
					return nil
				}
				if base < 0 || body.end-body.offset < 4 {
					return unsupported
				}
				b, err := r.read(body.offset, 3)
				if err != nil {
					return err
				}
				pts := base + int64(int16(binary.BigEndian.Uint16(b[:2])))
				if pts < 0 || pts > maxDurationMS || b[2]&0x7e != 0 {
					return unsupported
				}
				if frames == 0 {
					if b[2]&128 == 0 || pts > 500 {
						return unsupported
					}
					first = pts
				}
				frames++
				last = max(last, pts)
				if b[2]&128 != 0 {
					if len(starts) >= 20000 {
						return unsupported
					}
					starts = append(starts, float64(pts-first)/1000)
				}
			}
			return nil
		})
	}
	err := r.walk(element{end: size}, func(e element) error {
		if e.id != 0x18538067 {
			return nil
		}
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
				return r.tracks(child, &s, video, audio, true)
			case 0x1f43b675:
				if len(s.tracks) != 2 || s.tracks[0].defaultNS == 0 {
					return unsupported
				}
				return readCluster(child)
			}
			return nil
		})
	})
	if err != nil || frames < 2 {
		return nil, unsupported
	}
	return append(starts, float64(last-first)/1000+float64(s.tracks[0].defaultNS)/1e9), nil
}
