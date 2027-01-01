package hosted

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
)

// CapEntryGzip: the published entry file may be gzip data. Its name and
// path do not change (server.wasm stays server.wasm); the agent looks at the
// first bytes. Hashes and the installed file are those of the published bytes.
const CapEntryGzip = "entry.gzip"

// maxUnpackedEntryBytes limits what a gzip entry may unpack to. The published
// file itself keeps the maxEntryBytes limit.
const maxUnpackedEntryBytes = 96 << 20

// unpackEntry returns the code in an entry file, unpacking gzip data.
func unpackEntry(data []byte) ([]byte, error) {
	if !bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		return data, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("could not unpack the server code: %w", err)
	}
	code, err := io.ReadAll(io.LimitReader(reader, maxUnpackedEntryBytes+1))
	if err != nil {
		return nil, fmt.Errorf("could not unpack the server code: %w", err)
	}
	if len(code) > maxUnpackedEntryBytes {
		return nil, fmt.Errorf("the server code is larger than %d MiB when unpacked", maxUnpackedEntryBytes>>20)
	}
	if len(code) == 0 {
		return nil, fmt.Errorf("the server entry file is empty")
	}
	return code, nil
}
