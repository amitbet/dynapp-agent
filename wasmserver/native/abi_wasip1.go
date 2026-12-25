//go:build wasip1

package native

import "unsafe"

// DynApp native operations; see docs/hosted-servers.md.

//go:wasmimport dynapp native_hash
//go:noescape
func nativeHash(alg uint32, in unsafe.Pointer, inLen uint32, out unsafe.Pointer, outCap uint32) int32

//go:wasmimport dynapp native_hash_start
//go:noescape
func nativeHashStart(alg uint32, state unsafe.Pointer, stateCap uint32) int32

//go:wasmimport dynapp native_hash_write
//go:noescape
func nativeHashWrite(alg uint32, state unsafe.Pointer, stateLen uint32, in unsafe.Pointer, inLen uint32) int32

//go:wasmimport dynapp native_hash_sum
//go:noescape
func nativeHashSum(alg uint32, state unsafe.Pointer, stateLen uint32, out unsafe.Pointer, outCap uint32) int32

//go:wasmimport dynapp native_hmac
//go:noescape
func nativeHMAC(alg uint32, key unsafe.Pointer, keyLen uint32, in unsafe.Pointer, inLen uint32, out unsafe.Pointer, outCap uint32) int32

//go:wasmimport dynapp native_crc32
//go:noescape
func nativeCRC32(polynomial uint32, crc unsafe.Pointer, in unsafe.Pointer, inLen uint32) int32

//go:wasmimport dynapp native_aead_seal
//go:noescape
func nativeAEADSeal(alg uint32, key unsafe.Pointer, keyLen uint32, nonce unsafe.Pointer, nonceLen uint32, aad unsafe.Pointer, aadLen uint32, in unsafe.Pointer, inLen uint32, out unsafe.Pointer, outCap uint32) int32

//go:wasmimport dynapp native_aead_open
//go:noescape
func nativeAEADOpen(alg uint32, key unsafe.Pointer, keyLen uint32, nonce unsafe.Pointer, nonceLen uint32, aad unsafe.Pointer, aadLen uint32, in unsafe.Pointer, inLen uint32, out unsafe.Pointer, outCap uint32) int32

//go:wasmimport dynapp native_verify
//go:noescape
func nativeVerify(alg uint32, key unsafe.Pointer, keyLen uint32, message unsafe.Pointer, messageLen uint32, sig unsafe.Pointer, sigLen uint32) int32

//go:wasmimport dynapp native_compress
//go:noescape
func nativeCompress(format uint32, level int32, in unsafe.Pointer, inLen uint32, out unsafe.Pointer, outCap uint32) int32

//go:wasmimport dynapp native_decompress
//go:noescape
func nativeDecompress(format uint32, in unsafe.Pointer, inLen uint32, out unsafe.Pointer, outCap uint32) int32

const aeadAESGCM = 1

func ptr(b []byte) unsafe.Pointer { return unsafe.Pointer(unsafe.SliceData(b)) }
func size(b []byte) uint32        { return uint32(len(b)) }

// result splits a reply into a length and an error.
func result(n int32) (int, error) {
	switch {
	case n >= 0:
		return int(n), nil
	case n == -2:
		return 0, errShort
	case n == -3:
		return 0, ErrUnsupported
	}
	return 0, ErrInvalid
}

func hashSum(h Hash, data, out []byte) (int, error) {
	return result(nativeHash(uint32(h), ptr(data), size(data), ptr(out), size(out)))
}

func hashStart(h Hash, state []byte) (int, error) {
	return result(nativeHashStart(uint32(h), ptr(state), size(state)))
}

func hashWrite(h Hash, state, data []byte) (int, error) {
	return result(nativeHashWrite(uint32(h), ptr(state), size(state), ptr(data), size(data)))
}

func hashFinish(h Hash, state, out []byte) (int, error) {
	return result(nativeHashSum(uint32(h), ptr(state), size(state), ptr(out), size(out)))
}

func hmacSum(h Hash, key, data, out []byte) (int, error) {
	return result(nativeHMAC(uint32(h), ptr(key), size(key), ptr(data), size(data), ptr(out), size(out)))
}

func crcUpdate(polynomial, crc uint32, data []byte) uint32 {
	must(result(nativeCRC32(polynomial, unsafe.Pointer(&crc), ptr(data), size(data))))
	return crc
}

func aeadSeal(key, nonce, aad, in, out []byte) (int, error) {
	return result(nativeAEADSeal(aeadAESGCM, ptr(key), size(key), ptr(nonce), size(nonce), ptr(aad), size(aad), ptr(in), size(in), ptr(out), size(out)))
}

func aeadOpen(key, nonce, aad, in, out []byte) (int, error) {
	return result(nativeAEADOpen(aeadAESGCM, ptr(key), size(key), ptr(nonce), size(nonce), ptr(aad), size(aad), ptr(in), size(in), ptr(out), size(out)))
}

func verify(s Signature, key, message, sig []byte) (bool, error) {
	n, err := result(nativeVerify(uint32(s), ptr(key), size(key), ptr(message), size(message), ptr(sig), size(sig)))
	return n == 1, err
}

func compress(f Format, level int, data, out []byte) (int, error) {
	return result(nativeCompress(uint32(f), int32(level), ptr(data), size(data), ptr(out), size(out)))
}

func decompress(f Format, data, out []byte) (int, error) {
	return result(nativeDecompress(uint32(f), ptr(data), size(data), ptr(out), size(out)))
}
