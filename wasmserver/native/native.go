// Package native runs CPU-heavy work in the DynApp agent instead of in
// WebAssembly: hashing, AES-GCM, signature checks and (de)compression,
// which take 3 to 170 times longer inside the sandbox. A call passes the
// buffers themselves, without JSON, and costs well under a microsecond, so
// it also pays off for short inputs.
//
// The calls need no permission. A server that uses this package must list
// "native.v1" in server.requires, because the agent provides the functions
// as WebAssembly imports. Outside wasip1 the package uses the standard
// library, so tests run natively.
//
// The time counts towards the call's CPU budget, and in service mode a call
// blocks the guest: split work on tens of megabytes, or call
// wasmserver.Yield between steps.
package native

import (
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"hash"
)

var (
	// ErrInvalid reports corrupt data, a bad key or failed authentication.
	ErrInvalid = errors.New("native: invalid data")
	// ErrTooLarge reports output beyond the caller's limit.
	ErrTooLarge = errors.New("native: output exceeds the limit")
	// ErrUnsupported reports an unknown algorithm, format or level.
	ErrUnsupported = errors.New("native: unsupported algorithm")

	errShort = errors.New("native: output buffer too small")
)

// Hash is a hash algorithm.
type Hash uint32

const (
	MD5    Hash = 1
	SHA1   Hash = 2
	SHA256 Hash = 3
	SHA512 Hash = 4
)

// Size returns the digest length in bytes.
func (h Hash) Size() int {
	switch h {
	case MD5:
		return 16
	case SHA1:
		return 20
	case SHA256:
		return 32
	case SHA512:
		return 64
	}
	panic(ErrUnsupported)
}

// BlockSize returns the algorithm's block length in bytes.
func (h Hash) BlockSize() int {
	if h == SHA512 {
		return 128
	}
	return 64
}

// Sum returns the digest of data.
func (h Hash) Sum(data []byte) []byte {
	out := make([]byte, h.Size())
	must(hashSum(h, data, out))
	return out
}

// Sum256 returns the SHA-256 digest of data, like sha256.Sum256.
func Sum256(data []byte) (out [32]byte) {
	must(hashSum(SHA256, data, out[:]))
	return out
}

// SumMD5 returns the MD5 digest of data, like md5.Sum.
func SumMD5(data []byte) (out [16]byte) {
	must(hashSum(MD5, data, out[:]))
	return out
}

// HMAC returns the MAC of data.
func (h Hash) HMAC(key, data []byte) []byte {
	out := make([]byte, h.Size())
	must(hmacSum(h, key, data, out))
	return out
}

func must(_ int, err error) {
	if err != nil {
		panic(err)
	}
}

const (
	hashBuffer = 4 << 10
	// maxHashState holds any algorithm's saved state (SHA-512's is 204
	// bytes today).
	maxHashState = 512
)

// New returns a running hash for data that arrives in pieces. Small writes
// are gathered before they cross to the agent.
func (h Hash) New() hash.Hash {
	h.Size() // reject an unknown algorithm here
	return &digest{alg: h}
}

type digest struct {
	alg      Hash
	pending  []byte
	state    []byte // nil until the first flush
	stateBuf [maxHashState]byte
}

func (d *digest) Size() int      { return d.alg.Size() }
func (d *digest) BlockSize() int { return d.alg.BlockSize() }
func (d *digest) Reset()         { d.pending, d.state = d.pending[:0], nil }

func (d *digest) Write(data []byte) (int, error) {
	if len(d.pending)+len(data) <= hashBuffer {
		d.pending = append(d.pending, data...)
		return len(data), nil
	}
	d.flush(d.pending)
	d.pending = d.pending[:0]
	if len(data) < hashBuffer {
		d.pending = append(d.pending, data...)
	} else {
		d.flush(data)
	}
	return len(data), nil
}

func (d *digest) flush(data []byte) {
	if len(data) == 0 {
		return
	}
	if d.state == nil {
		n, err := hashStart(d.alg, d.stateBuf[:])
		must(n, err)
		d.state = d.stateBuf[:n]
	}
	must(hashWrite(d.alg, d.state, data))
}

func (d *digest) Sum(prefix []byte) []byte {
	if d.state == nil {
		return append(prefix, d.alg.Sum(d.pending)...)
	}
	d.flush(d.pending)
	d.pending = d.pending[:0]
	out := make([]byte, d.Size())
	must(hashFinish(d.alg, d.state, out))
	return append(prefix, out...)
}

// CRC32 continues an IEEE CRC-32 over data; start with 0. It equals
// crc32.Update(crc, crc32.IEEETable, data).
func CRC32(crc uint32, data []byte) uint32 { return crcUpdate(1, crc, data) }

// CRC32C is CRC32 with the Castagnoli polynomial.
func CRC32C(crc uint32, data []byte) uint32 { return crcUpdate(2, crc, data) }

// NewCRC32 returns a running IEEE CRC-32, like crc32.NewIEEE.
func NewCRC32() hash.Hash32 { return new(crc) }

type crc uint32

func (c *crc) Write(data []byte) (int, error) {
	*c = crc(CRC32(uint32(*c), data))
	return len(data), nil
}
func (c *crc) Sum32() uint32         { return uint32(*c) }
func (c *crc) Sum(out []byte) []byte { return binary.BigEndian.AppendUint32(out, uint32(*c)) }
func (c *crc) Reset()                { *c = 0 }
func (c *crc) Size() int             { return 4 }
func (c *crc) BlockSize() int        { return 1 }

// NewAESGCM returns AES-GCM with a 16, 24 or 32-byte key and 12-byte
// nonces, compatible with cipher.NewGCM. Never reuse a nonce with a key.
func NewAESGCM(key []byte) (cipher.AEAD, error) {
	switch len(key) {
	case 16, 24, 32:
		return &aesGCM{key: append([]byte(nil), key...)}, nil
	}
	return nil, ErrInvalid
}

type aesGCM struct{ key []byte }

func (*aesGCM) NonceSize() int { return 12 }
func (*aesGCM) Overhead() int  { return 16 }

func (a *aesGCM) Seal(dst, nonce, plaintext, aad []byte) []byte {
	if len(nonce) != a.NonceSize() {
		panic("native: incorrect nonce length given to GCM")
	}
	out, tail := grow(dst, len(plaintext)+a.Overhead())
	must(aeadSeal(a.key, nonce, aad, plaintext, tail))
	return out
}

func (a *aesGCM) Open(dst, nonce, ciphertext, aad []byte) ([]byte, error) {
	if len(nonce) != a.NonceSize() {
		panic("native: incorrect nonce length given to GCM")
	}
	if len(ciphertext) < a.Overhead() {
		return nil, ErrInvalid
	}
	out, tail := grow(dst, len(ciphertext)-a.Overhead())
	if _, err := aeadOpen(a.key, nonce, aad, ciphertext, tail); err != nil {
		return nil, err
	}
	return out, nil
}

// grow extends dst by n bytes and also returns those n bytes.
func grow(dst []byte, n int) (all, tail []byte) {
	if total := len(dst) + n; cap(dst) >= total {
		all = dst[:total]
	} else {
		all = make([]byte, total)
		copy(all, dst)
	}
	return all, all[len(dst):]
}

// Signature is a signature algorithm, with JOSE's signature encoding.
type Signature uint32

const (
	ES256   Signature = 1 // P-256 and SHA-256, 64-byte r||s
	RS256   Signature = 2 // RSA PKCS #1 v1.5 and SHA-256
	Ed25519 Signature = 3
)

// Verify reports whether sig is message's signature. key is the public key
// in PKIX DER form (x509.MarshalPKIXPublicKey, a "PUBLIC KEY" PEM block).
// The error is non-nil only when the key does not suit the algorithm.
func (s Signature) Verify(key, message, sig []byte) (bool, error) {
	return verify(s, key, message, sig)
}

// Format is a compression format.
type Format uint32

const (
	Deflate Format = 1 // raw, as in zip files
	Zlib    Format = 2
	Gzip    Format = 3
)

// DefaultLevel is the usual trade-off; 0 stores and 9 compresses most.
const DefaultLevel = -1

// Compress returns data compressed at level.
func Compress(format Format, level int, data []byte) ([]byte, error) {
	// Incompressible data is stored in blocks with small headers; this
	// covers them and the format's own header.
	out := make([]byte, len(data)+len(data)/1000+256)
	for {
		n, err := compress(format, level, data, out)
		if err != errShort {
			return out[:n:n], err
		}
		out = make([]byte, 2*len(out))
	}
}

// Decompress returns the data that was compressed into data and checks its
// checksum. Output beyond max bytes fails with ErrTooLarge.
func Decompress(format Format, data []byte, max int) ([]byte, error) {
	return DecompressHint(format, data, min(6*len(data), len(data)+8<<20)+512, max)
}

// DecompressHint is Decompress for a caller that knows, or can guess, the
// decompressed size. A good hint avoids a retry; a wrong one is harmless.
func DecompressHint(format Format, data []byte, size, max int) ([]byte, error) {
	if max < 0 {
		return nil, ErrTooLarge
	}
	size = min(size, max)
	for {
		out := make([]byte, size)
		n, err := decompress(format, data, out)
		if err != errShort {
			return out[:n:n], err
		}
		if size == max {
			return nil, ErrTooLarge
		}
		size = min(4*size+512, max)
	}
}
