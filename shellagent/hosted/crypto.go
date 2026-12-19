package hosted

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"hash"
	"strings"
	"unicode/utf8"
)

// host.crypto: hashing, key derivation, authenticated encryption and
// public-key sealing for hosted servers. It needs no permission. Every
// binary value crosses into and out of JavaScript as standard base64.
//
// Like every host API, time spent here is not charged to the call's
// JavaScript budget (the sandbox watchdog pauses while a host op runs), so
// a 600 000-iteration PBKDF2 does not time a request out. The call's
// wall-clock cap still applies.
//
// Sealed format (host.crypto.seal / open), version 1:
//
//	offset  size  field
//	0       1     version, 0x01
//	1       65    ephemeral P-256 public key, uncompressed (0x04 || X || Y)
//	66      12    AES-GCM nonce
//	78      n+16  AES-256-GCM ciphertext of the n-byte plaintext, then the 16-byte tag
//
// The AES key is HKDF-SHA256(ikm = ECDH(ephemeral, recipient) shared
// secret, salt = ephemeral public key || recipient public key,
// info = "dynapp-seal-v1", 32 bytes). The GCM additional data is bytes
// 0–65 (version and ephemeral public key).
//
// Key pairs (host.crypto.sealKeyPair): publicKey is the 65-byte uncompressed
// P-256 point; privateKey is the raw 32-byte big-endian scalar (not PKCS#8).

const (
	maxCryptoInput   = 1 << 20
	minPBKDF2Iter    = 100_000
	maxPBKDF2Iter    = 2_000_000
	minPBKDF2Length  = 16
	maxPBKDF2Length  = 64
	minPBKDF2Salt    = 8
	maxPBKDF2Salt    = 1024
	maxPasswordBytes = 4096

	aesKeySize   = 32
	gcmNonceSize = 12
	gcmTagSize   = 16

	sealVersion   = 0x01
	sealInfo      = "dynapp-seal-v1"
	p256PointSize = 65
	p256Scalar    = 32
	sealHeader    = 1 + p256PointSize
	sealOverhead  = sealHeader + gcmNonceSize + gcmTagSize
)

func decryptFailed() error {
	return &hostError{Code: "DecryptFailed", Message: "the data could not be decrypted (wrong key, or it was changed)"}
}

// decodeB64 decodes a standard base64 argument (padding optional) of at
// most maxCryptoInput bytes.
func decodeB64(name, value string) ([]byte, error) {
	if base64.StdEncoding.DecodedLen(len(value)) > maxCryptoInput+3 {
		return nil, invalid("%s may be at most %d bytes", name, maxCryptoInput)
	}
	data, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(value); err != nil {
			return nil, invalid("%s must be standard base64", name)
		}
	}
	if len(data) > maxCryptoInput {
		return nil, invalid("%s may be at most %d bytes", name, maxCryptoInput)
	}
	return data, nil
}

func encB64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

type cryptoArgs struct {
	Data       *string     `json:"data"`
	Key        *string     `json:"key"`
	Password   *string     `json:"password"`
	Salt       *string     `json:"salt"`
	Iterations json.Number `json:"iterations"`
	Length     json.Number `json:"length"`
	Plaintext  *string     `json:"plaintext"`
	IV         *string     `json:"iv"`
	Ciphertext *string     `json:"ciphertext"`
	AAD        *string     `json:"aad"`
	PublicKey  *string     `json:"publicKey"`
	PrivateKey *string     `json:"privateKey"`
	Sealed     *string     `json:"sealed"`
	A          *string     `json:"a"`
	B          *string     `json:"b"`
	Text       *string     `json:"text"`
	// Hash selects the PBKDF2 PRF: "SHA-256" (default) or "SHA-512".
	Hash string `json:"hash"`
}

// need decodes a required base64 argument.
func need(name string, value *string) ([]byte, error) {
	if value == nil {
		return nil, invalid("%s must be a base64 string", name)
	}
	return decodeB64(name, *value)
}

// optional decodes an optional base64 argument (null when absent).
func optional(name string, value *string) ([]byte, error) {
	if value == nil {
		return nil, nil
	}
	return decodeB64(name, *value)
}

func boundedInt(name string, value json.Number, lo, hi int64) (int, error) {
	n, err := value.Int64()
	if err != nil || n < lo || n > hi {
		return 0, invalid("%s must be an integer from %d to %d", name, lo, hi)
	}
	return int(n), nil
}

func (h *hostAPI) cryptoOp(ctx context.Context, op string, payload json.RawMessage) (any, error) {
	var args cryptoArgs
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch op {
	case "crypto.sha256":
		data, err := need("data", args.Data)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		return encB64(sum[:]), nil
	case "crypto.hmacSha256":
		key, err := need("key", args.Key)
		if err != nil {
			return nil, err
		}
		if len(key) == 0 {
			return nil, invalid("key must not be empty")
		}
		data, err := need("data", args.Data)
		if err != nil {
			return nil, err
		}
		return encB64(hmacSHA256(key, data)), nil
	case "crypto.pbkdf2":
		if args.Password == nil {
			return nil, invalid("password must be a string")
		}
		if len(*args.Password) > maxPasswordBytes {
			return nil, invalid("password may be at most %d bytes", maxPasswordBytes)
		}
		salt, err := need("salt", args.Salt)
		if err != nil {
			return nil, err
		}
		if len(salt) < minPBKDF2Salt || len(salt) > maxPBKDF2Salt {
			return nil, invalid("salt must be %d to %d bytes", minPBKDF2Salt, maxPBKDF2Salt)
		}
		iterations, err := boundedInt("iterations", args.Iterations, minPBKDF2Iter, maxPBKDF2Iter)
		if err != nil {
			return nil, err
		}
		length, err := boundedInt("length", args.Length, minPBKDF2Length, maxPBKDF2Length)
		if err != nil {
			return nil, err
		}
		prf, err := pbkdf2Hash(args.Hash)
		if err != nil {
			return nil, err
		}
		key, err := pbkdf2.Key(prf, *args.Password, salt, iterations, length)
		if err != nil {
			return nil, invalid("pbkdf2: %v", err)
		}
		return encB64(key), nil
	case "crypto.aesGcmEncrypt":
		key, err := aesKey(args.Key)
		if err != nil {
			return nil, err
		}
		plaintext, err := need("plaintext", args.Plaintext)
		if err != nil {
			return nil, err
		}
		aad, err := optional("aad", args.AAD)
		if err != nil {
			return nil, err
		}
		iv, ciphertext := aesGCMEncrypt(key, plaintext, aad)
		return map[string]string{"iv": encB64(iv), "ciphertext": encB64(ciphertext)}, nil
	case "crypto.aesGcmDecrypt":
		key, err := aesKey(args.Key)
		if err != nil {
			return nil, err
		}
		iv, err := need("iv", args.IV)
		if err != nil {
			return nil, err
		}
		if len(iv) != gcmNonceSize {
			return nil, invalid("iv must be %d bytes", gcmNonceSize)
		}
		ciphertext, err := need("ciphertext", args.Ciphertext)
		if err != nil {
			return nil, err
		}
		aad, err := optional("aad", args.AAD)
		if err != nil {
			return nil, err
		}
		plaintext, err := aesGCMDecrypt(key, iv, ciphertext, aad)
		if err != nil {
			return nil, err
		}
		return encB64(plaintext), nil
	case "crypto.sealKeyPair":
		private, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			return nil, &hostError{Code: "InternalError", Message: err.Error()}
		}
		return map[string]string{"publicKey": encB64(private.PublicKey().Bytes()), "privateKey": encB64(private.Bytes())}, nil
	case "crypto.seal":
		public, err := need("publicKey", args.PublicKey)
		if err != nil {
			return nil, err
		}
		plaintext, err := need("plaintext", args.Plaintext)
		if err != nil {
			return nil, err
		}
		sealed, err := sealTo(public, plaintext)
		if err != nil {
			return nil, err
		}
		return encB64(sealed), nil
	case "crypto.open":
		private, err := need("privateKey", args.PrivateKey)
		if err != nil {
			return nil, err
		}
		sealed, err := need("sealed", args.Sealed)
		if err != nil {
			return nil, err
		}
		plaintext, err := openSealed(private, sealed)
		if err != nil {
			return nil, err
		}
		return encB64(plaintext), nil
	case "crypto.timingSafeEqual":
		a, err := need("a", args.A)
		if err != nil {
			return nil, err
		}
		b, err := need("b", args.B)
		if err != nil {
			return nil, err
		}
		return subtle.ConstantTimeCompare(a, b) == 1, nil
	case "crypto.utf8ToBase64":
		if args.Text == nil {
			return nil, invalid("text must be a string")
		}
		if len(*args.Text) > maxCryptoInput {
			return nil, invalid("text may be at most %d bytes", maxCryptoInput)
		}
		return encB64([]byte(*args.Text)), nil
	case "crypto.base64ToUtf8":
		data, err := need("data", args.Data)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(data) {
			return nil, invalid("data is not UTF-8 text")
		}
		return string(data), nil
	}
	return nil, invalid("unknown host function %q", op)
}

func aesKey(value *string) ([]byte, error) {
	key, err := need("key", value)
	if err != nil {
		return nil, err
	}
	if len(key) != aesKeySize {
		return nil, invalid("key must be %d bytes (AES-256)", aesKeySize)
	}
	return key, nil
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

// pbkdf2SHA256 is PBKDF2-HMAC-SHA256 without the host API's bounds (tests
// use RFC vectors with small iteration counts).
// pbkdf2Hash maps crypto.pbkdf2's hash argument to its PRF. SHA-512 lets
// servers verify hashes other software made (Jellyfin stores
// PBKDF2-SHA512) at native speed instead of inside the sandbox.
func pbkdf2Hash(name string) (func() hash.Hash, error) {
	switch strings.ToUpper(strings.ReplaceAll(name, "-", "")) {
	case "", "SHA256":
		return sha256.New, nil
	case "SHA512":
		return sha512.New, nil
	}
	return nil, invalid("hash must be SHA-256 or SHA-512")
}

func pbkdf2SHA256(password string, salt []byte, iterations, length int) ([]byte, error) {
	return pbkdf2.Key(sha256.New, password, salt, iterations, length)
}

func newGCM(key []byte) cipher.AEAD {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // key sizes are checked by the callers
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return gcm
}

// aesGCMEncrypt returns a random 12-byte nonce and ciphertext||tag.
func aesGCMEncrypt(key, plaintext, aad []byte) ([]byte, []byte) {
	iv := make([]byte, gcmNonceSize)
	_, _ = rand.Read(iv)
	return iv, newGCM(key).Seal(nil, iv, plaintext, aad)
}

func aesGCMDecrypt(key, iv, ciphertext, aad []byte) ([]byte, error) {
	if len(ciphertext) < gcmTagSize {
		return nil, decryptFailed()
	}
	plaintext, err := newGCM(key).Open(nil, iv, ciphertext, aad)
	if err != nil {
		return nil, decryptFailed()
	}
	if plaintext == nil {
		plaintext = []byte{}
	}
	return plaintext, nil
}

func sealKey(shared, ephemeral, recipient []byte) ([]byte, error) {
	salt := make([]byte, 0, len(ephemeral)+len(recipient))
	salt = append(append(salt, ephemeral...), recipient...)
	return hkdf.Key(sha256.New, shared, salt, sealInfo, aesKeySize)
}

// sealTo encrypts plaintext to a P-256 public key (format above).
func sealTo(recipientBytes, plaintext []byte) ([]byte, error) {
	if len(recipientBytes) != p256PointSize {
		return nil, invalid("publicKey must be a %d-byte uncompressed P-256 point", p256PointSize)
	}
	recipient, err := ecdh.P256().NewPublicKey(recipientBytes)
	if err != nil {
		return nil, invalid("publicKey is not a valid P-256 point")
	}
	ephemeral, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, &hostError{Code: "InternalError", Message: err.Error()}
	}
	shared, err := ephemeral.ECDH(recipient)
	if err != nil {
		return nil, invalid("publicKey is not usable: %v", err)
	}
	ephemeralBytes := ephemeral.PublicKey().Bytes()
	key, err := sealKey(shared, ephemeralBytes, recipientBytes)
	if err != nil {
		return nil, &hostError{Code: "InternalError", Message: err.Error()}
	}
	out := make([]byte, 0, sealOverhead+len(plaintext))
	out = append(out, sealVersion)
	out = append(out, ephemeralBytes...)
	iv := make([]byte, gcmNonceSize)
	_, _ = rand.Read(iv)
	out = append(out, iv...)
	return newGCM(key).Seal(out, iv, plaintext, out[:sealHeader]), nil
}

// openSealed reverses sealTo. A malformed private key is InvalidArgument; anything
// wrong with the sealed data, or a key that does not match, is DecryptFailed.
func openSealed(privateBytes, sealed []byte) ([]byte, error) {
	if len(privateBytes) != p256Scalar {
		return nil, invalid("privateKey must be a %d-byte P-256 scalar", p256Scalar)
	}
	private, err := ecdh.P256().NewPrivateKey(privateBytes)
	if err != nil {
		return nil, invalid("privateKey is not a valid P-256 scalar")
	}
	if len(sealed) < sealOverhead || sealed[0] != sealVersion {
		return nil, decryptFailed()
	}
	ephemeralBytes := sealed[1:sealHeader]
	ephemeral, err := ecdh.P256().NewPublicKey(ephemeralBytes)
	if err != nil {
		return nil, decryptFailed()
	}
	shared, err := private.ECDH(ephemeral)
	if err != nil {
		return nil, decryptFailed()
	}
	key, err := sealKey(shared, ephemeralBytes, private.PublicKey().Bytes())
	if err != nil {
		return nil, decryptFailed()
	}
	iv := sealed[sealHeader : sealHeader+gcmNonceSize]
	plaintext, err := newGCM(key).Open(nil, iv, sealed[sealHeader+gcmNonceSize:], sealed[:sealHeader])
	if err != nil {
		return nil, decryptFailed()
	}
	if plaintext == nil {
		plaintext = []byte{}
	}
	return plaintext, nil
}
