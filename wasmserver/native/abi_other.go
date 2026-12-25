//go:build !wasip1

package native

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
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
	"hash"
	"hash/crc32"
	"io"
	"math/big"
)

// Outside the agent the standard library does the work, so servers can be
// tested with plain `go test`.

func (h Hash) std() hash.Hash {
	switch h {
	case MD5:
		return md5.New()
	case SHA1:
		return sha1.New()
	case SHA256:
		return sha256.New()
	case SHA512:
		return sha512.New()
	}
	panic(ErrUnsupported)
}

func hashSum(h Hash, data, out []byte) (int, error) {
	s := h.std()
	s.Write(data)
	return copy(out, s.Sum(nil)), nil
}

func hashStart(h Hash, state []byte) (int, error) {
	saved, err := h.std().(encoding.BinaryMarshaler).MarshalBinary()
	return copy(state, saved), err
}

func hashWrite(h Hash, state, data []byte) (int, error) {
	s := h.std()
	if err := s.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
		return 0, ErrInvalid
	}
	s.Write(data)
	saved, err := s.(encoding.BinaryMarshaler).MarshalBinary()
	return copy(state, saved), err
}

func hashFinish(h Hash, state, out []byte) (int, error) {
	s := h.std()
	if err := s.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
		return 0, ErrInvalid
	}
	return copy(out, s.Sum(nil)), nil
}

func hmacSum(h Hash, key, data, out []byte) (int, error) {
	mac := hmac.New(h.std, key)
	mac.Write(data)
	return copy(out, mac.Sum(nil)), nil
}

func crcUpdate(polynomial, crc uint32, data []byte) uint32 {
	table := crc32.IEEETable
	if polynomial == 2 {
		table = crc32.MakeTable(crc32.Castagnoli)
	}
	return crc32.Update(crc, table, data)
}

func gcm(key []byte) cipher.AEAD {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // NewAESGCM checked the size
	}
	mode, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return mode
}

func aeadSeal(key, nonce, aad, in, out []byte) (int, error) {
	return len(gcm(key).Seal(out[:0], nonce, in, aad)), nil
}

func aeadOpen(key, nonce, aad, in, out []byte) (int, error) {
	plain, err := gcm(key).Open(out[:0], nonce, in, aad)
	if err != nil {
		return 0, ErrInvalid
	}
	return len(plain), nil
}

func verify(s Signature, keyDER, message, sig []byte) (bool, error) {
	if s < ES256 || s > Ed25519 {
		return false, ErrUnsupported
	}
	parsed, err := x509.ParsePKIXPublicKey(keyDER)
	if err != nil {
		return false, ErrInvalid
	}
	digest := sha256.Sum256(message)
	switch key := parsed.(type) {
	case *ecdsa.PublicKey:
		if s == ES256 && key.Curve == elliptic.P256() {
			return len(sig) == 64 && ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])), nil
		}
	case *rsa.PublicKey:
		if s == RS256 {
			return rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) == nil, nil
		}
	case ed25519.PublicKey:
		if s == Ed25519 {
			return ed25519.Verify(key, message, sig), nil
		}
	}
	return false, ErrInvalid
}

func compress(f Format, level int, data, out []byte) (int, error) {
	var buf bytes.Buffer
	var w io.WriteCloser
	var err error
	switch f {
	case Deflate:
		w, err = flate.NewWriter(&buf, level)
	case Zlib:
		w, err = zlib.NewWriterLevel(&buf, level)
	case Gzip:
		w, err = gzip.NewWriterLevel(&buf, level)
	default:
		return 0, ErrUnsupported
	}
	if err != nil || level < DefaultLevel {
		return 0, ErrUnsupported
	}
	if _, err := w.Write(data); err != nil {
		return 0, err
	}
	if err := w.Close(); err != nil {
		return 0, err
	}
	if buf.Len() > len(out) {
		return 0, errShort
	}
	return copy(out, buf.Bytes()), nil
}

func decompress(f Format, data, out []byte) (int, error) {
	var r io.Reader
	var err error
	switch in := bytes.NewReader(data); f {
	case Deflate:
		r = flate.NewReader(in)
	case Zlib:
		r, err = zlib.NewReader(in)
	case Gzip:
		r, err = gzip.NewReader(in)
	default:
		return 0, ErrUnsupported
	}
	if err != nil {
		return 0, ErrInvalid
	}
	n, err := io.ReadFull(r, out)
	if err == io.EOF || err == io.ErrUnexpectedEOF && ended(r) {
		return n, nil
	}
	if err != nil {
		return 0, ErrInvalid
	}
	var extra [1]byte
	if n, err := io.ReadFull(r, extra[:]); n > 0 {
		return 0, errShort
	} else if err != io.EOF {
		return 0, ErrInvalid
	}
	return n, nil
}

// ended tells the end of a stream from a truncated one, which
// io.ReadFull reports alike: a decompressor repeats its last error.
func ended(r io.Reader) bool {
	_, err := r.Read(make([]byte, 1))
	return err == io.EOF
}
