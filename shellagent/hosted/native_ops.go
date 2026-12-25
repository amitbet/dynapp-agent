package hosted

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding"
	"errors"
	"hash"
	"hash/crc32"
	"io"
	"math/big"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// Native operations (capability "native.v1"): common CPU-heavy work that
// WebAssembly runs many times slower than the host. They are imports of
// module "dynapp" beside host_call, but take raw pointers into guest memory
// instead of JSON, so a call costs well under a microsecond. They keep no
// state between calls, touch nothing but the buffers they are given and
// need no permission. docs/hosted-servers.md ("Native operations") is the
// contract.
//
// Every function returns an i32: a length or answer when it is >= 0, else
// one of the codes below. A pointer outside linear memory traps.
//
// Unlike host_call, the time spent is charged to the call's CPU budget.
// Work that can take long runs in nativeChunk steps and stops when the
// call's context ends.
const (
	nativeInvalid     = -1 // malformed input, a bad key or failed authentication
	nativeShortOutput = -2 // the output buffer is too small
	nativeUnsupported = -3 // unknown algorithm, format or level

	nativeChunk = 1 << 20

	// maxNativeKey bounds public keys, and with them RSA's cost.
	maxNativeKey = 1100
)

// Hash algorithm numbers.
var nativeHashes = map[uint32]func() hash.Hash{
	1: md5.New,
	2: sha1.New,
	3: sha256.New,
	4: sha512.New,
}

// Compression format numbers.
const (
	formatDeflate = 1
	formatZlib    = 2
	formatGzip    = 3
)

var crc32Tables = map[uint32]*crc32.Table{
	1: crc32.IEEETable,
	2: crc32.MakeTable(crc32.Castagnoli),
}

// nativeStop aborts the guest call when its context has ended.
func nativeStop(ctx context.Context) {
	if err := ctx.Err(); err != nil {
		panic(err)
	}
}

// guestBytes returns a view of guest memory. The guest cannot run, so the
// view cannot move, until the host function returns.
func guestBytes(m api.Module, name string, ptr, length uint64) []byte {
	if uint32(length) == 0 {
		return nil
	}
	data, ok := m.Memory().Read(uint32(ptr), uint32(length))
	if !ok {
		panic(errors.New(name + ": pointer out of range"))
	}
	return data[:len(data):len(data)]
}

// exportNativeOps adds the native operations to the per-call and the
// service runtime.
func exportNativeOps(builder wazero.HostModuleBuilder) {
	export := func(name string, params int, run func(ctx context.Context, m api.Module, p []uint64) int) {
		types := make([]api.ValueType, params)
		for i := range types {
			types[i] = api.ValueTypeI32
		}
		builder.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, m api.Module, stack []uint64) {
			stack[0] = api.EncodeI32(int32(run(ctx, m, stack)))
		}), types, []api.ValueType{api.ValueTypeI32}).Export(name)
	}

	// native_hash(alg, in, inLen, out, outCap) -> digest length
	export("native_hash", 5, func(ctx context.Context, m api.Module, p []uint64) int {
		return nativeHash(ctx, uint32(p[0]), guestBytes(m, "native_hash", p[1], p[2]), guestBytes(m, "native_hash", p[3], p[4]))
	})
	// native_hash_start(alg, state, stateCap) -> state length
	export("native_hash_start", 3, func(ctx context.Context, m api.Module, p []uint64) int {
		newHash := nativeHashes[uint32(p[0])]
		if newHash == nil {
			return nativeUnsupported
		}
		return saveHash(newHash(), guestBytes(m, "native_hash_start", p[1], p[2]))
	})
	// native_hash_write(alg, state, stateLen, in, inLen) -> state length
	export("native_hash_write", 5, func(ctx context.Context, m api.Module, p []uint64) int {
		state := guestBytes(m, "native_hash_write", p[1], p[2])
		h, code := loadHash(uint32(p[0]), state)
		if h == nil {
			return code
		}
		writeHash(ctx, h, guestBytes(m, "native_hash_write", p[3], p[4]))
		return saveHash(h, state)
	})
	// native_hash_sum(alg, state, stateLen, out, outCap) -> digest length
	export("native_hash_sum", 5, func(ctx context.Context, m api.Module, p []uint64) int {
		h, code := loadHash(uint32(p[0]), guestBytes(m, "native_hash_sum", p[1], p[2]))
		if h == nil {
			return code
		}
		return sumHash(h, guestBytes(m, "native_hash_sum", p[3], p[4]))
	})
	// native_hmac(alg, key, keyLen, in, inLen, out, outCap) -> MAC length
	export("native_hmac", 7, func(ctx context.Context, m api.Module, p []uint64) int {
		newHash := nativeHashes[uint32(p[0])]
		if newHash == nil {
			return nativeUnsupported
		}
		mac := hmac.New(newHash, guestBytes(m, "native_hmac", p[1], p[2]))
		writeHash(ctx, mac, guestBytes(m, "native_hmac", p[3], p[4]))
		return sumHash(mac, guestBytes(m, "native_hmac", p[5], p[6]))
	})
	// native_crc32(polynomial, crcPtr, in, inLen) -> 0; updates the u32 at crcPtr
	export("native_crc32", 4, func(ctx context.Context, m api.Module, p []uint64) int {
		table := crc32Tables[uint32(p[0])]
		if table == nil {
			return nativeUnsupported
		}
		crc, ok := m.Memory().ReadUint32Le(uint32(p[1]))
		if !ok {
			panic(errors.New("native_crc32: pointer out of range"))
		}
		eachChunk(ctx, guestBytes(m, "native_crc32", p[2], p[3]), func(chunk []byte) {
			crc = crc32.Update(crc, table, chunk)
		})
		m.Memory().WriteUint32Le(uint32(p[1]), crc)
		return 0
	})
	// native_aead_seal and native_aead_open
	// (alg, key, keyLen, nonce, nonceLen, aad, aadLen, in, inLen, out, outCap) -> length
	for name, open := range map[string]bool{"native_aead_seal": false, "native_aead_open": true} {
		export(name, 11, func(ctx context.Context, m api.Module, p []uint64) int {
			return nativeAEAD(open, uint32(p[0]), guestBytes(m, name, p[1], p[2]), guestBytes(m, name, p[3], p[4]),
				guestBytes(m, name, p[5], p[6]), guestBytes(m, name, p[7], p[8]), guestBytes(m, name, p[9], p[10]))
		})
	}
	// native_verify(alg, key, keyLen, message, messageLen, sig, sigLen) -> 1 valid, 0 not
	export("native_verify", 7, func(ctx context.Context, m api.Module, p []uint64) int {
		return nativeVerify(ctx, uint32(p[0]), guestBytes(m, "native_verify", p[1], p[2]),
			guestBytes(m, "native_verify", p[3], p[4]), guestBytes(m, "native_verify", p[5], p[6]))
	})
	// native_compress(format, level, in, inLen, out, outCap) -> length
	export("native_compress", 6, func(ctx context.Context, m api.Module, p []uint64) int {
		return nativeCompress(ctx, uint32(p[0]), int(api.DecodeI32(p[1])), guestBytes(m, "native_compress", p[2], p[3]), guestBytes(m, "native_compress", p[4], p[5]))
	})
	// native_decompress(format, in, inLen, out, outCap) -> length
	export("native_decompress", 5, func(ctx context.Context, m api.Module, p []uint64) int {
		return nativeDecompress(ctx, uint32(p[0]), guestBytes(m, "native_decompress", p[1], p[2]), guestBytes(m, "native_decompress", p[3], p[4]))
	})
}

func eachChunk(ctx context.Context, data []byte, run func([]byte)) {
	for len(data) > nativeChunk {
		run(data[:nativeChunk])
		data = data[nativeChunk:]
		nativeStop(ctx)
	}
	run(data)
}

func writeHash(ctx context.Context, h hash.Hash, data []byte) {
	eachChunk(ctx, data, func(chunk []byte) { h.Write(chunk) })
}

func sumHash(h hash.Hash, out []byte) int {
	if len(out) < h.Size() {
		return nativeShortOutput
	}
	h.Sum(out[:0])
	return h.Size()
}

func nativeHash(ctx context.Context, alg uint32, in, out []byte) int {
	// The common small case needs no allocation.
	if alg == 3 && len(in) <= nativeChunk {
		if len(out) < sha256.Size {
			return nativeShortOutput
		}
		sum := sha256.Sum256(in)
		return copy(out, sum[:])
	}
	newHash := nativeHashes[alg]
	if newHash == nil {
		return nativeUnsupported
	}
	h := newHash()
	writeHash(ctx, h, in)
	return sumHash(h, out)
}

// A running hash lives in guest memory as the encoding the standard
// library gives it, which is validated on the way back in. It is opaque to
// guests and only meaningful to the agent process that made it.
func loadHash(alg uint32, state []byte) (hash.Hash, int) {
	newHash := nativeHashes[alg]
	if newHash == nil {
		return nil, nativeUnsupported
	}
	h := newHash()
	if h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state) != nil {
		return nil, nativeInvalid
	}
	return h, 0
}

func saveHash(h hash.Hash, state []byte) int {
	saved, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return nativeInvalid
	}
	if len(state) < len(saved) {
		return nativeShortOutput
	}
	return copy(state, saved)
}

// nativeAEAD runs AES-GCM (alg 1; 16, 24 or 32-byte keys, 12-byte nonces).
// The caller picks nonces.
func nativeAEAD(open bool, alg uint32, key, nonce, aad, in, out []byte) int {
	if alg != 1 {
		return nativeUnsupported
	}
	block, err := aes.NewCipher(key)
	if err != nil || len(nonce) != gcmNonceSize {
		return nativeInvalid
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nativeInvalid
	}
	if open {
		if len(in) < gcm.Overhead() {
			return nativeInvalid
		}
		size := len(in) - gcm.Overhead()
		if len(out) < size {
			return nativeShortOutput
		}
		if _, err := gcm.Open(out[:0:size], nonce, in, aad); err != nil {
			return nativeInvalid
		}
		return size
	}
	size := len(in) + gcm.Overhead()
	if len(out) < size {
		return nativeShortOutput
	}
	gcm.Seal(out[:0:size], nonce, in, aad)
	return size
}

// nativeVerify checks a signature over message with a PKIX (DER
// SubjectPublicKeyInfo) public key, using the JOSE signature encodings:
// 1 ES256 (64-byte r||s), 2 RS256 (PKCS #1 v1.5), 3 Ed25519.
func nativeVerify(ctx context.Context, alg uint32, keyDER, message, sig []byte) int {
	if alg < 1 || alg > 3 {
		return nativeUnsupported
	}
	if len(keyDER) > maxNativeKey {
		return nativeInvalid
	}
	parsed, err := x509.ParsePKIXPublicKey(keyDER)
	if err != nil {
		return nativeInvalid
	}
	digest := func() []byte {
		h := sha256.New()
		writeHash(ctx, h, message)
		return h.Sum(nil)
	}
	valid := false
	switch key := parsed.(type) {
	case *ecdsa.PublicKey:
		if alg != 1 || key.Curve != elliptic.P256() {
			return nativeInvalid
		}
		valid = len(sig) == 64 && ecdsa.Verify(key, digest(), new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
	case *rsa.PublicKey:
		if alg != 2 {
			return nativeInvalid
		}
		valid = rsa.VerifyPKCS1v15(key, crypto.SHA256, digest(), sig) == nil
	case ed25519.PublicKey:
		if alg != 3 {
			return nativeInvalid
		}
		valid = ed25519.Verify(key, message, sig)
	default:
		return nativeInvalid
	}
	if valid {
		return 1
	}
	return 0
}

var errShortOutput = errors.New("output buffer too small")

// boundedWriter writes into a fixed buffer.
type boundedWriter struct {
	buf []byte
	n   int
}

func (w *boundedWriter) Write(data []byte) (int, error) {
	n := copy(w.buf[w.n:], data)
	w.n += n
	if n < len(data) {
		return n, errShortOutput
	}
	return n, nil
}

type compressor interface {
	io.WriteCloser
	Reset(io.Writer)
}

type compressorKind struct {
	format uint32
	level  int
}

// Compressors and decompressors are large; idle ones are reused and hold no
// reference to guest memory.
var (
	compressors   sync.Map // compressorKind -> *sync.Pool
	decompressors = [formatGzip + 1]sync.Pool{}
)

func nativeCompress(ctx context.Context, format uint32, level int, in, out []byte) int {
	if format < formatDeflate || format > formatGzip || level < flate.DefaultCompression || level > flate.BestCompression {
		return nativeUnsupported
	}
	pooled, _ := compressors.LoadOrStore(compressorKind{format, level}, &sync.Pool{})
	pool := pooled.(*sync.Pool)
	target := &boundedWriter{buf: out}
	w, _ := pool.Get().(compressor)
	if w != nil {
		w.Reset(target)
	} else {
		switch format { // the level was checked above
		case formatDeflate:
			w, _ = flate.NewWriter(target, level)
		case formatZlib:
			w, _ = zlib.NewWriterLevel(target, level)
		case formatGzip:
			w, _ = gzip.NewWriterLevel(target, level)
		}
	}
	defer func() {
		w.Reset(io.Discard)
		pool.Put(w)
	}()
	var err error
	eachChunk(ctx, in, func(chunk []byte) {
		if err == nil {
			_, err = w.Write(chunk)
		}
	})
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		return nativeShortOutput
	}
	return target.n
}

type decompressor struct {
	in     bytes.Reader
	stream io.Reader
}

func (d *decompressor) open(format uint32, in []byte) error {
	d.in.Reset(in)
	var err error
	switch stream := d.stream.(type) {
	case nil:
		switch format {
		case formatDeflate:
			d.stream = flate.NewReader(&d.in)
		case formatZlib:
			var r io.ReadCloser
			if r, err = zlib.NewReader(&d.in); err == nil {
				d.stream = r
			}
		case formatGzip:
			var r *gzip.Reader
			if r, err = gzip.NewReader(&d.in); err == nil {
				d.stream = r
			}
		}
	case *gzip.Reader:
		err = stream.Reset(&d.in)
	case flate.Resetter: // flate and zlib
		err = stream.Reset(&d.in, nil)
	}
	return err
}

// nativeDecompress inflates all of in, checking the format's checksum. The
// output cannot exceed the buffer the guest already paid memory for.
func nativeDecompress(ctx context.Context, format uint32, in, out []byte) int {
	if format < formatDeflate || format > formatGzip {
		return nativeUnsupported
	}
	d, _ := decompressors[format].Get().(*decompressor)
	if d == nil {
		d = &decompressor{}
	}
	defer func() {
		d.in.Reset(nil)
		decompressors[format].Put(d)
	}()
	if d.open(format, in) != nil {
		return nativeInvalid
	}
	total := 0
	for total < len(out) {
		n, err := d.stream.Read(out[total:min(len(out), total+nativeChunk)])
		total += n
		if err == io.EOF {
			return total
		}
		if err != nil {
			return nativeInvalid
		}
		nativeStop(ctx)
	}
	// The buffer is full: only the end of the stream may follow.
	var extra [1]byte
	switch n, err := io.ReadFull(d.stream, extra[:]); {
	case n > 0:
		return nativeShortOutput
	case err != io.EOF:
		return nativeInvalid
	}
	return total
}
