// Package nativecheck compares package native with the Go standard
// library. The agent's tests run it inside the sandbox, and native's own
// tests outside.
package nativecheck

import (
	"archive/zip"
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
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	mrand "math/rand"

	"github.com/amitbet/dynapp-agent/wasmserver/native"
)

// Run returns the first difference it finds.
func Run() error {
	for name, check := range map[string]func() error{
		"hash": hashes, "crc32": crcs, "aes-gcm": aead, "verify": signatures,
		"compress": compression, "zip": zipFiles,
	} {
		if err := check(); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func sample(n int) []byte {
	r := mrand.New(mrand.NewSource(int64(n)))
	out := make([]byte, n)
	for i := range out {
		out[i] = byte('a' + r.Intn(16)) // compressible
	}
	return out
}

var sizes = []int{0, 1, 55, 56, 63, 64, 65, 127, 128, 129, 4095, 4096, 4097, 70001, 1<<20 + 7}

func hashes() error {
	algorithms := map[native.Hash]func() hash.Hash{native.MD5: md5.New, native.SHA1: sha1.New, native.SHA256: sha256.New, native.SHA512: sha512.New}
	for alg, std := range algorithms {
		for _, n := range sizes {
			data := sample(n)
			want := std()
			want.Write(data)
			if !bytes.Equal(alg.Sum(data), want.Sum(nil)) {
				return fmt.Errorf("algorithm %d, %d bytes", alg, n)
			}
			key := sample(n % 200)
			mac := hmac.New(std, key)
			mac.Write(data)
			if !bytes.Equal(alg.HMAC(key, data), mac.Sum(nil)) {
				return fmt.Errorf("HMAC %d, %d bytes", alg, n)
			}
			streamed := hmac.New(alg.New, key)
			streamed.Write(data)
			if !bytes.Equal(streamed.Sum(nil), mac.Sum(nil)) {
				return fmt.Errorf("streamed HMAC %d, %d bytes", alg, n)
			}
		}
		// Pieces of every size, sums in the middle, and reuse.
		r := mrand.New(mrand.NewSource(1))
		got, want := alg.New(), std()
		if got.Size() != want.Size() || got.BlockSize() != want.BlockSize() {
			return fmt.Errorf("algorithm %d sizes", alg)
		}
		for round := 0; round < 3; round++ {
			for i := 0; i < 60; i++ {
				piece := sample(r.Intn(9000))
				if i%3 == 0 {
					piece = piece[:len(piece)%50]
				}
				got.Write(piece)
				want.Write(piece)
				if i%7 == 0 && !bytes.Equal(got.Sum([]byte("x")), want.Sum([]byte("x"))) {
					return fmt.Errorf("algorithm %d, streamed", alg)
				}
			}
			got.Reset()
			want.Reset()
			if !bytes.Equal(got.Sum(nil), want.Sum(nil)) {
				return fmt.Errorf("algorithm %d, after reset", alg)
			}
		}
	}
	data := sample(1000)
	if native.Sum256(data) != sha256.Sum256(data) || native.SumMD5(data) != md5.Sum(data) {
		return errors.New("Sum256 or SumMD5")
	}
	return nil
}

func crcs() error {
	castagnoli := crc32.MakeTable(crc32.Castagnoli)
	var a, b, c, d uint32
	for _, n := range sizes {
		data := sample(n)
		a, b = native.CRC32(a, data), crc32.Update(b, crc32.IEEETable, data)
		c, d = native.CRC32C(c, data), crc32.Update(d, castagnoli, data)
		if a != b || c != d {
			return fmt.Errorf("%d bytes", n)
		}
		got, want := native.NewCRC32(), crc32.NewIEEE()
		for _, w := range []io.Writer{got, want} {
			w.Write(data)
			w.Write(data[n/2:])
		}
		if got.Sum32() != want.Sum32() || !bytes.Equal(got.Sum(nil), want.Sum(nil)) {
			return fmt.Errorf("running, %d bytes", n)
		}
	}
	return nil
}

func aead() error {
	for _, keySize := range []int{16, 24, 32} {
		key, nonce, aad := sample(keySize), sample(12), sample(33)
		block, _ := aes.NewCipher(key)
		std, _ := cipher.NewGCM(block)
		got, err := native.NewAESGCM(key)
		if err != nil {
			return err
		}
		for _, n := range sizes {
			data := sample(n)
			want := std.Seal([]byte("prefix"), nonce, data, aad)
			sealed := got.Seal([]byte("prefix"), nonce, data, aad)
			if !bytes.Equal(sealed, want) {
				return fmt.Errorf("seal, %d bytes", n)
			}
			sealed = sealed[len("prefix"):]
			opened, err := got.Open(nil, nonce, sealed, aad)
			if err != nil || !bytes.Equal(opened, data) {
				return fmt.Errorf("open, %d bytes: %v", n, err)
			}
			sealed[len(sealed)/2] ^= 1
			if _, err := got.Open(nil, nonce, sealed, aad); err != native.ErrInvalid {
				return fmt.Errorf("changed ciphertext, %d bytes: %v", n, err)
			}
			sealed[len(sealed)/2] ^= 1
			if _, err := got.Open(nil, nonce, sealed, nil); err != native.ErrInvalid {
				return fmt.Errorf("changed aad, %d bytes: %v", n, err)
			}
			// In place.
			if opened, err = got.Open(sealed[:0], nonce, sealed, aad); err != nil || !bytes.Equal(opened, data) {
				return fmt.Errorf("open in place, %d bytes: %v", n, err)
			}
		}
		if _, err := got.Open(nil, nonce, sample(15), nil); err != native.ErrInvalid {
			return fmt.Errorf("short ciphertext: %v", err)
		}
	}
	if _, err := native.NewAESGCM(sample(17)); err == nil {
		return errors.New("a 17-byte key was accepted")
	}
	return nil
}

func signatures() error {
	message := sample(5000)
	digest := sha256.Sum256(message)
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	r, s, err := ecdsa.Sign(rand.Reader, ec, digest[:])
	if err != nil {
		return err
	}
	ecSig := make([]byte, 64)
	r.FillBytes(ecSig[:32])
	s.FillBytes(ecSig[32:])
	edPublic, edPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		return err
	}
	rsaSig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		return err
	}
	keys := map[native.Signature][2]any{
		native.ES256: {&ec.PublicKey, ecSig}, native.RS256: {&rsaKey.PublicKey, rsaSig},
		native.Ed25519: {edPublic, ed25519.Sign(edPrivate, message)},
	}
	for alg, pair := range keys {
		der, err := x509.MarshalPKIXPublicKey(pair[0])
		if err != nil {
			return err
		}
		sig := bytes.Clone(pair[1].([]byte))
		if ok, err := alg.Verify(der, message, sig); !ok || err != nil {
			return fmt.Errorf("algorithm %d refused its signature: %v", alg, err)
		}
		if ok, _ := alg.Verify(der, message[1:], sig); ok {
			return fmt.Errorf("algorithm %d accepted another message", alg)
		}
		for _, bad := range [][]byte{nil, sig[1:], append(bytes.Clone(sig), 0)} {
			if ok, _ := alg.Verify(der, message, bad); ok {
				return fmt.Errorf("algorithm %d accepted a signature of the wrong length", alg)
			}
		}
		sig[7] ^= 1
		if ok, _ := alg.Verify(der, message, sig); ok {
			return fmt.Errorf("algorithm %d accepted a changed signature", alg)
		}
		if ok, err := (alg%3 + 1).Verify(der, message, pair[1].([]byte)); ok || err != native.ErrInvalid {
			return fmt.Errorf("algorithm %d accepted another algorithm's key: %v", alg%3+1, err)
		}
		if ok, err := alg.Verify(der[1:], message, sig); ok || err != native.ErrInvalid {
			return fmt.Errorf("algorithm %d accepted a broken key: %v", alg, err)
		}
	}
	if _, err := native.Signature(9).Verify(nil, nil, nil); err != native.ErrUnsupported {
		return fmt.Errorf("unknown algorithm: %v", err)
	}
	return nil
}

func compression() error {
	noise := make([]byte, 300000)
	mrand.New(mrand.NewSource(3)).Read(noise)
	inputs := [][]byte{noise, make([]byte, 5<<20)}
	for _, n := range sizes {
		inputs = append(inputs, sample(n))
	}
	const max = 8 << 20
	for _, format := range []native.Format{native.Deflate, native.Zlib, native.Gzip} {
		for i, data := range inputs {
			for _, level := range []int{native.DefaultLevel, 0, 1, 9} {
				packed, err := native.Compress(format, level, data)
				if err != nil {
					return fmt.Errorf("format %d, level %d, input %d: %v", format, level, i, err)
				}
				if plain, err := stdDecompress(format, packed); err != nil || !bytes.Equal(plain, data) {
					return fmt.Errorf("format %d, level %d, input %d: the standard library disagrees: %v", format, level, i, err)
				}
				if plain, err := native.Decompress(format, packed, max); err != nil || !bytes.Equal(plain, data) {
					return fmt.Errorf("format %d, level %d, input %d: round trip: %v", format, level, i, err)
				}
			}
			packed, _ := native.Compress(format, 6, data)
			if plain, err := native.DecompressHint(format, packed, len(data), len(data)); err != nil || !bytes.Equal(plain, data) {
				return fmt.Errorf("format %d, input %d: exact size: %v", format, i, err)
			}
			if len(data) == 0 {
				continue
			}
			if _, err := native.Decompress(format, packed, len(data)-1); err != native.ErrTooLarge {
				return fmt.Errorf("format %d, input %d: limit: %v", format, i, err)
			}
			if _, err := native.Decompress(format, packed[:len(packed)-1], max); err != native.ErrInvalid {
				return fmt.Errorf("format %d, input %d: truncated: %v", format, i, err)
			}
			if format != native.Deflate {
				packed[len(packed)-1] ^= 1 // the checksum or length
				for _, size := range []int{0, len(data), 2 * len(data)} {
					if _, err := native.DecompressHint(format, packed, size, max); err != native.ErrInvalid {
						return fmt.Errorf("format %d, input %d: checksum: %v", format, i, err)
					}
				}
			}
		}
	}
	if _, err := native.Compress(9, 6, nil); err != native.ErrUnsupported {
		return fmt.Errorf("unknown format: %v", err)
	}
	if _, err := native.Compress(native.Zlib, 10, nil); err != native.ErrUnsupported {
		return fmt.Errorf("unknown level: %v", err)
	}
	return nil
}

func stdDecompress(format native.Format, packed []byte) ([]byte, error) {
	in := bytes.NewReader(packed)
	var r io.Reader = flate.NewReader(in)
	var err error
	switch format {
	case native.Zlib:
		in.Seek(0, 0)
		r, err = zlib.NewReader(in)
	case native.Gzip:
		in.Seek(0, 0)
		r, err = gzip.NewReader(in)
	}
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func zipFiles() error {
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	contents := map[string][]byte{}
	for i, n := range sizes {
		for _, method := range []uint16{zip.Store, zip.Deflate} {
			name := fmt.Sprintf("%d-%d", i, method)
			contents[name] = sample(n)
			f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: method})
			if err != nil {
				return err
			}
			f.Write(contents[name])
		}
	}
	w.Close()
	r, err := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
	if err != nil {
		return err
	}
	for _, f := range r.File {
		want := contents[f.Name]
		if got, err := native.ReadZipFile(f, int64(len(want))); err != nil || !bytes.Equal(got, want) {
			return fmt.Errorf("%s: %v", f.Name, err)
		}
		if len(want) == 0 {
			continue
		}
		if _, err := native.ReadZipFile(f, int64(len(want))-1); err != native.ErrTooLarge {
			return fmt.Errorf("%s: limit: %v", f.Name, err)
		}
		lying := *f
		lying.CRC32 ^= 1
		if _, err := native.ReadZipFile(&lying, 1<<30); err != native.ErrInvalid {
			return fmt.Errorf("%s: wrong CRC: %v", f.Name, err)
		}
		lying = *f
		lying.UncompressedSize64--
		if _, err := native.ReadZipFile(&lying, 1<<30); err != native.ErrInvalid {
			return fmt.Errorf("%s: wrong size: %v", f.Name, err)
		}
	}
	return nil
}
