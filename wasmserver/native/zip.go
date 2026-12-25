package native

import (
	"archive/zip"
	"io"
)

// ReadZipFile returns the contents of f, checked against the archive's
// size and CRC-32, for stored and deflated entries. A file larger than max
// bytes fails with ErrTooLarge before anything is decompressed.
func ReadZipFile(f *zip.File, max int64) ([]byte, error) {
	size := f.UncompressedSize64
	if max < 0 || size > uint64(max) {
		return nil, ErrTooLarge
	}
	// Deflate adds at most a few bytes per block; more is not real data.
	if f.CompressedSize64 > size+size/8+1024 {
		return nil, ErrInvalid
	}
	raw, err := f.OpenRaw()
	if err != nil {
		return nil, err
	}
	data := make([]byte, f.CompressedSize64)
	if _, err := io.ReadFull(raw, data); err != nil {
		return nil, err
	}
	switch f.Method {
	case zip.Store:
	case zip.Deflate:
		// Exactly the promised size: any other length is corrupt.
		out := make([]byte, size)
		n, err := decompress(Deflate, data, out)
		if err == errShort {
			return nil, ErrInvalid
		}
		if err != nil {
			return nil, err
		}
		data = out[:n]
	default:
		return nil, ErrUnsupported
	}
	// Like archive/zip, take a zero checksum for "not recorded".
	if uint64(len(data)) != size || f.CRC32 != 0 && CRC32(0, data) != f.CRC32 {
		return nil, ErrInvalid
	}
	return data, nil
}
