//go:build wasip1

package main

//go:wasmimport dynapp native_hash
func hash(alg, in, inLen, out, outCap uint32) int32

//go:wasmimport dynapp native_decompress
func decompress(format, in, inLen, out, outCap uint32) int32

//go:wasmimport dynapp native_crc32
func crc32(polynomial, crc, in, inLen uint32) int32

// badPointer passes ranges that leave linear memory.
func badPointer(fn string) {
	const end = 0xffff_fff0
	switch fn {
	case "hash-in":
		hash(3, end, 64, 0, 32)
	case "hash-out":
		hash(3, 0, 1, end, 32)
	case "huge":
		hash(3, 0, 0xffff_ffff, 0, 32)
	case "decompress-out":
		decompress(1, 0, 1, 1<<20, 0xffff_ffff)
	case "crc":
		crc32(1, end+14, 0, 0)
	}
}
