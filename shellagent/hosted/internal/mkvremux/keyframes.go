package mkvremux

import (
	"context"
	"encoding/binary"
	"os"
)

// VideoBoundaries reads video block timestamps only. FFmpeg handles all
// audio and subtitle tracks, including lacing and codec-specific delays.
func VideoBoundaries(ctx context.Context, file *os.File, size int64) ([]float64, error) {
	r := indexer{ctx: ctx, file: file, size: size}
	var trackNumber, frameNS, last, first int64
	var starts []float64
	var frames int
	readTrack := func(field element) error {
		if field.id != 0xae || trackNumber != 0 {
			return nil
		}
		var codec string
		var kind int64
		err := r.walk(field, func(child element) error {
			var err error
			switch child.id {
			case 0xd7:
				trackNumber, err = r.integer(child)
			case 0x83:
				kind, err = r.integer(child)
			case 0x23e383:
				frameNS, err = r.integer(child)
			case 0x86:
				data, e := r.read(child.offset, child.end-child.offset)
				codec, err = string(data), e
			case 0x6d80, 0x23314f, 0x537f:
				return unsupported
			}
			return err
		})
		if err != nil || kind != 1 || trackNumber < 1 || trackNumber > 126 || frameNS <= 0 || frameNS > 1e9 || (codec != "V_MPEG4/ISO/AVC" && codec != "V_MPEGH/ISO/HEVC") {
			return unsupported
		}
		return nil
	}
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
					b, err := r.read(child.offset, 1)
					if err != nil || b[0]&128 == 0 || int64(b[0]&127) == trackNumber {
						return unsupported
					}
					return nil
				})
			case 0xa3:
				if base < 0 || e.end-e.offset < 5 {
					return unsupported
				}
				b, err := r.read(e.offset, 4)
				if err != nil || b[0]&128 == 0 {
					return unsupported
				}
				if int64(b[0]&127) != trackNumber {
					return nil
				}
				pts := base + int64(int16(binary.BigEndian.Uint16(b[1:3])))
				if pts < 0 || pts > maxDurationMS || b[3]&0x7e != 0 {
					return unsupported
				}
				if frames == 0 {
					if b[3]&128 == 0 || pts > 500 {
						return unsupported
					}
					first = pts
				}
				frames++
				last = max(last, pts)
				if b[3]&128 != 0 {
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
				return r.walk(child, readTrack)
			case 0x1f43b675:
				if trackNumber == 0 {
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
	return append(starts, float64(last-first)/1000+float64(frameNS)/1e9), nil
}
