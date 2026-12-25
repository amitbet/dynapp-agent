package hosted

import (
	_ "embed"
	"errors"
)

// quickJSWasm is github.com/fastschema/qjs's qjs.wasm with its custom
// sections (DWARF debug info and names) removed. With debug info present
// wazero tracks source offsets in the generated code, which makes the
// JavaScript runtime about 10% slower, and qjs gives no option to turn that
// off. TestQuickJSModuleMatchesQJS keeps this file in sync with the qjs
// version in go.mod; regenerate it with
//
//	go test ./shellagent/hosted -run TestQuickJSModuleMatchesQJS -update-quickjs
//
//go:embed qjs-stripped.wasm
var quickJSWasm []byte

// stripWasmCustomSections returns module without its custom sections
// (section id 0), which hold only debug and tool data.
func stripWasmCustomSections(module []byte) ([]byte, error) {
	const headerSize = 8 // magic and version
	if len(module) < headerSize || string(module[:4]) != "\x00asm" {
		return nil, errors.New("not a WebAssembly module")
	}
	out := append([]byte(nil), module[:headerSize]...)
	for rest := module[headerSize:]; len(rest) > 0; {
		id := rest[0]
		size, n := uleb128(rest[1:])
		if n == 0 || uint64(len(rest)-1-n) < size {
			return nil, errors.New("truncated WebAssembly section")
		}
		end := 1 + n + int(size)
		if id != 0 {
			out = append(out, rest[:end]...)
		}
		rest = rest[end:]
	}
	return out, nil
}

// uleb128 decodes an unsigned LEB128 value of at most 32 bits, returning it
// and the bytes read (0 when malformed).
func uleb128(b []byte) (uint64, int) {
	var value uint64
	for i := 0; i < len(b) && i < 5; i++ {
		value |= uint64(b[i]&0x7f) << (7 * i)
		if b[i]&0x80 == 0 {
			return value, i + 1
		}
	}
	return 0, 0
}
