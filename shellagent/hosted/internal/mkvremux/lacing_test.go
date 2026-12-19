package mkvremux

import (
	"context"
	"testing"
)

func TestLacedAAC(t *testing.T) {
	for _, tc := range []struct {
		mode   byte
		header []byte
		sizes  []uint32
	}{
		{2, []byte{2, 255, 3, 1}, []uint32{258, 1, 12}},
		{4, []byte{2}, []uint32{4, 4, 4}},
		{6, []byte{3, 0x41, 0x00, 0xbd, 0xc2}, []uint32{256, 254, 257, 22}},
		{2, []byte{2, 255}, nil},
		{4, []byte{1, 1, 2, 3}, nil},
		{6, []byte{2, 0x81, 0xbd, 2, 3, 4}, nil},
		{6, []byte{1, 0x40}, nil},
		{6, []byte{1, 0}, nil},
		{6, []byte{1, 0x82, 2, 3}, nil},
	} {
		n := len(tc.header)
		for _, size := range tc.sizes {
			n += int(size)
		}
		r := indexer{ctx: context.Background(), size: int64(n), end: int64(n)}
		copy(r.window[:], tc.header)
		var s source
		err := r.lacedAudio(&s, packet{size: uint32(n), pts: 37}, tc.mode)
		if tc.sizes == nil {
			if err == nil {
				t.Errorf("accepted malformed lace %x", tc.header)
			}
			continue
		}
		if err != nil || len(s.audio) != len(tc.sizes) {
			t.Fatalf("%x: %v", tc.header, err)
		}
		offset := int64(len(tc.header))
		for i, b := range s.audio {
			if b.offset != offset || b.size != tc.sizes[i] || b.laced != (i > 0) || b.pts != 37 {
				t.Fatalf("packet %d: %+v", i, b)
			}
			offset += int64(b.size)
		}
	}
}
