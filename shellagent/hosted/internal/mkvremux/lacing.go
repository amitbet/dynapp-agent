package mkvremux

import "math/bits"

// lacedAudio splits one Matroska Block into compressed AAC access units.
// Bound the size table independently from payload bytes. The last packet
// consumes the remainder, and only the first carries the Block timestamp.
func (r *indexer) lacedAudio(s *source, p packet, mode byte) error {
	header, err := r.read(p.offset, min(int64(p.size), int64(len(r.window))))
	if err != nil {
		return err
	}
	if len(header) < 2 {
		return unsupported
	}
	count := int(header[0]) + 1
	if count < 2 || len(s.audio)+len(s.video)+count > maxPackets {
		return unsupported
	}
	header = header[1:]
	var sizes [256]int64
	remaining := int64(p.size) - 1
	for i := 0; i < count-1; i++ {
		var size int64
		before := len(header)
		switch mode {
		case 2: // Xiph lengths
			for {
				if len(header) == 0 {
					return unsupported
				}
				value := header[0]
				header = header[1:]
				size += int64(value)
				if value != 255 {
					break
				}
			}
		case 4: // Fixed-size lacing
			if remaining%int64(count-i) != 0 {
				return unsupported
			}
			size = remaining / int64(count-i)
		case 6: // EBML absolute length, then biased signed deltas
			if len(header) == 0 {
				return unsupported
			}
			n := bits.LeadingZeros8(header[0]) + 1
			if n > 8 || n > len(header) {
				return unsupported
			}
			size = int64(header[0] & (0xff >> n))
			for _, v := range header[1:n] {
				size = size<<8 | int64(v)
			}
			header = header[n:]
			if i != 0 {
				size += sizes[i-1] - ((1 << (7*n - 1)) - 1)
			}
		default:
			return unsupported
		}
		remaining -= int64(before-len(header)) + size
		if size <= 0 || remaining <= 0 {
			return unsupported
		}
		sizes[i] = size
	}
	sizes[count-1] = remaining
	offset := p.offset + int64(p.size)
	for _, size := range sizes[:count] {
		offset -= size
	}
	for i, size := range sizes[:count] {
		s.audio = append(s.audio, packet{offset: offset, size: uint32(size), pts: p.pts, laced: i > 0})
		offset += size
	}
	return nil
}
