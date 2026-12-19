package hosted

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	data, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func cryptoCall(t *testing.T, op string, args map[string]any) (any, error) {
	t.Helper()
	payload, _ := json.Marshal(args)
	return (&hostAPI{}).cryptoOp(context.Background(), op, payload)
}

func hostCode(err error) string {
	var he *hostError
	if errors.As(err, &he) {
		return he.Code
	}
	return ""
}

func TestCryptoKnownAnswers(t *testing.T) {
	// FIPS 180-2 "abc".
	got, err := cryptoCall(t, "crypto.sha256", map[string]any{"data": encB64([]byte("abc"))})
	if err != nil || got != encB64(unhex(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad")) {
		t.Fatalf("sha256 %v %v", got, err)
	}
	// RFC 4231 test case 2.
	got, err = cryptoCall(t, "crypto.hmacSha256", map[string]any{"key": encB64([]byte("Jefe")), "data": encB64([]byte("what do ya want for nothing?"))})
	if err != nil || got != encB64(unhex(t, "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843")) {
		t.Fatalf("hmac %v %v", got, err)
	}
	// RFC 7914 section 11 PBKDF2-HMAC-SHA256 vectors (below the host API's
	// iteration floor, so through the unbounded helper).
	vectors := []struct {
		password, salt string
		iterations     int
		want           string
	}{
		{"passwd", "salt", 1, "55ac046e56e3089fec1691c22544b605f94185216dde0465e68b9d57c20dacbc49ca9cccf179b645991664b39d77ef317c71b845b1e30bd509112041d3a19783"},
		{"Password", "NaCl", 80000, "4ddcd8f60b98be21830cee5ef22701f9641a4418d04c0414aeff08876b34ab56a1d425a1225833549adb841b51c9b3176a272bdebba1d078478f62b397f33c8d"},
	}
	for _, v := range vectors {
		key, err := pbkdf2SHA256(v.password, []byte(v.salt), v.iterations, 64)
		if err != nil || !bytes.Equal(key, unhex(t, v.want)) {
			t.Fatalf("pbkdf2 %s/%d = %x %v", v.password, v.iterations, key, err)
		}
	}
	// The host op matches the helper at an allowed count.
	salt := []byte("0123456789abcdef")
	got, err = cryptoCall(t, "crypto.pbkdf2", map[string]any{"password": "correct horse", "salt": encB64(salt), "iterations": 100000, "length": 32})
	want, _ := pbkdf2SHA256("correct horse", salt, 100000, 32)
	if err != nil || got != encB64(want) {
		t.Fatalf("pbkdf2 op %v %v", got, err)
	}
	// hash: "SHA-512" (Jellyfin-style $PBKDF2-SHA512$ hashes).
	got, err = cryptoCall(t, "crypto.pbkdf2", map[string]any{"password": "correct horse", "salt": encB64(salt), "iterations": 100000, "length": 64, "hash": "SHA-512"})
	want, _ = pbkdf2.Key(sha512.New, "correct horse", salt, 100000, 64)
	if err != nil || got != encB64(want) {
		t.Fatalf("pbkdf2 sha512 op %v %v", got, err)
	}
	if prf, err := pbkdf2Hash("sha512"); err != nil || prf().Size() != 64 {
		t.Fatal("sha512 alias")
	}
	if prf, err := pbkdf2Hash(""); err != nil || prf().Size() != 32 {
		t.Fatal("default hash")
	}
}

func TestCryptoValidation(t *testing.T) {
	salt := encB64([]byte("0123456789abcdef"))
	key := encB64(make([]byte, 32))
	cases := map[string]struct {
		op   string
		args map[string]any
	}{
		"few iterations":    {"crypto.pbkdf2", map[string]any{"password": "p", "salt": salt, "iterations": 99999, "length": 32}},
		"many iterations":   {"crypto.pbkdf2", map[string]any{"password": "p", "salt": salt, "iterations": 2000001, "length": 32}},
		"float iterations":  {"crypto.pbkdf2", map[string]any{"password": "p", "salt": salt, "iterations": 100000.5, "length": 32}},
		"short salt":        {"crypto.pbkdf2", map[string]any{"password": "p", "salt": encB64([]byte("1234567")), "iterations": 100000, "length": 32}},
		"long output":       {"crypto.pbkdf2", map[string]any{"password": "p", "salt": salt, "iterations": 100000, "length": 65}},
		"bad hash":          {"crypto.pbkdf2", map[string]any{"password": "p", "salt": salt, "iterations": 100000, "length": 32, "hash": "MD5"}},
		"no password":       {"crypto.pbkdf2", map[string]any{"salt": salt, "iterations": 100000, "length": 32}},
		"short aes key":     {"crypto.aesGcmEncrypt", map[string]any{"key": encB64(make([]byte, 16)), "plaintext": ""}},
		"bad base64":        {"crypto.sha256", map[string]any{"data": "not base64!"}},
		"too large":         {"crypto.sha256", map[string]any{"data": encB64(make([]byte, maxCryptoInput+1))}},
		"empty hmac key":    {"crypto.hmacSha256", map[string]any{"key": "", "data": ""}},
		"bad iv":            {"crypto.aesGcmDecrypt", map[string]any{"key": key, "iv": encB64(make([]byte, 8)), "ciphertext": encB64(make([]byte, 32))}},
		"bad public key":    {"crypto.seal", map[string]any{"publicKey": encB64(make([]byte, 65)), "plaintext": ""}},
		"bad private key":   {"crypto.open", map[string]any{"privateKey": encB64(make([]byte, 31)), "sealed": ""}},
		"zero private key":  {"crypto.open", map[string]any{"privateKey": encB64(make([]byte, 32)), "sealed": ""}},
		"invalid utf8":      {"crypto.base64ToUtf8", map[string]any{"data": encB64([]byte{0xff, 0xfe})}},
		"missing argument":  {"crypto.timingSafeEqual", map[string]any{"a": ""}},
		"unknown operation": {"crypto.md5", map[string]any{}},
	}
	for name, c := range cases {
		if _, err := cryptoCall(t, c.op, c.args); hostCode(err) != "InvalidArgument" {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Exactly the limit is fine.
	if _, err := cryptoCall(t, "crypto.sha256", map[string]any{"data": encB64(make([]byte, maxCryptoInput))}); err != nil {
		t.Fatal(err)
	}
}

func TestAESGCMRoundTripAndTamper(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	plaintext := []byte("wifi password: correct horse")
	aad := []byte("secret:42")
	iv, ciphertext := aesGCMEncrypt(key, plaintext, aad)
	if len(iv) != 12 || len(ciphertext) != len(plaintext)+16 {
		t.Fatalf("iv %d ciphertext %d", len(iv), len(ciphertext))
	}
	if got, err := aesGCMDecrypt(key, iv, ciphertext, aad); err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("%q %v", got, err)
	}
	iv2, _ := aesGCMEncrypt(key, plaintext, aad)
	if bytes.Equal(iv, iv2) {
		t.Fatal("nonces must be random")
	}
	tampered := append([]byte(nil), ciphertext...)
	tampered[0] ^= 1
	wrongKey := append([]byte(nil), key...)
	wrongKey[31] ^= 1
	for name, try := range map[string]func() error{
		"ciphertext": func() error { _, err := aesGCMDecrypt(key, iv, tampered, aad); return err },
		"wrong aad":  func() error { _, err := aesGCMDecrypt(key, iv, ciphertext, []byte("secret:43")); return err },
		"no aad":     func() error { _, err := aesGCMDecrypt(key, iv, ciphertext, nil); return err },
		"wrong key":  func() error { _, err := aesGCMDecrypt(wrongKey, iv, ciphertext, aad); return err },
		"truncated":  func() error { _, err := aesGCMDecrypt(key, iv, ciphertext[:10], aad); return err },
	} {
		if err := try(); hostCode(err) != "DecryptFailed" {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Empty plaintext round-trips to an empty (not null) result.
	iv, ciphertext = aesGCMEncrypt(key, nil, nil)
	if got, err := aesGCMDecrypt(key, iv, ciphertext, nil); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty %v %v", got, err)
	}
}

func TestSealOpen(t *testing.T) {
	pair, err := cryptoCall(t, "crypto.sealKeyPair", nil)
	if err != nil {
		t.Fatal(err)
	}
	keys := pair.(map[string]string)
	public, _ := base64.StdEncoding.DecodeString(keys["publicKey"])
	private, _ := base64.StdEncoding.DecodeString(keys["privateKey"])
	if len(public) != 65 || public[0] != 0x04 || len(private) != 32 {
		t.Fatalf("key sizes %d %d", len(public), len(private))
	}
	plaintext := []byte("sealed vault value")
	sealed, err := sealTo(public, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) != 1+65+12+len(plaintext)+16 || sealed[0] != 1 || sealed[1] != 0x04 {
		t.Fatalf("layout len %d", len(sealed))
	}
	if got, err := openSealed(private, sealed); err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("%q %v", got, err)
	}
	again, _ := sealTo(public, plaintext)
	if bytes.Equal(again[1:66], sealed[1:66]) {
		t.Fatal("each seal uses a fresh ephemeral key")
	}

	otherPair, _ := cryptoCall(t, "crypto.sealKeyPair", nil)
	otherPrivate, _ := base64.StdEncoding.DecodeString(otherPair.(map[string]string)["privateKey"])
	failures := map[string][]byte{}
	for _, at := range []int{0, 1, 40, 66, 70, 80, len(sealed) - 1} {
		tampered := append([]byte(nil), sealed...)
		tampered[at] ^= 0x01
		failures[fmt.Sprintf("byte %d", at)] = tampered
	}
	failures["truncated"] = sealed[:len(sealed)-1]
	failures["short"] = sealed[:20]
	for name, data := range failures {
		if _, err := openSealed(private, data); hostCode(err) != "DecryptFailed" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := openSealed(otherPrivate, sealed); hostCode(err) != "DecryptFailed" {
		t.Errorf("wrong key: %v", err)
	}
	// Through the op, with base64.
	got, err := cryptoCall(t, "crypto.open", map[string]any{"privateKey": keys["privateKey"], "sealed": encB64(sealed)})
	if err != nil || got != encB64(plaintext) {
		t.Fatalf("op open %v %v", got, err)
	}
}

func TestSandboxCrypto(t *testing.T) {
	sb := newTestSandbox(t, testSpec(t), `
function code(fn) { try { fn(); return "none"; } catch (e) { return e.code; } }
globalThis.server = { handle(req) {
  const c = host.crypto;
  const salt = host.randomBase64(16);
  const kek = c.pbkdf2("vault password", salt, 600000, 32);
  const pair = c.sealKeyPair();
  const wrapped = c.aesGcmEncrypt(kek, pair.privateKey, c.utf8ToBase64("vault-key"));
  const unwrapped = c.aesGcmDecrypt(kek, wrapped.iv, wrapped.ciphertext, c.utf8ToBase64("vault-key"));
  const sealed = c.seal(pair.publicKey, c.utf8ToBase64("hunter2 ✓"));
  const opened = c.base64ToUtf8(c.open(unwrapped, sealed));
  const other = c.sealKeyPair();
  // Flip one base64 character (inside the nonce/ciphertext) of the envelope.
  const flipped = sealed.slice(0, 100) + (sealed[100] === "A" ? "B" : "A") + sealed.slice(101);
  return {
    kek, salt, opened,
    unwrapOk: unwrapped === pair.privateKey,
    sha: c.sha256(c.utf8ToBase64("abc")),
    hmac: c.hmacSha256(c.utf8ToBase64("Jefe"), c.utf8ToBase64("what do ya want for nothing?")),
    eq: c.timingSafeEqual(kek, kek), ne: c.timingSafeEqual(kek, salt),
    wrongKey: code(() => c.open(other.privateKey, sealed)),
    tampered: code(() => c.open(pair.privateKey, flipped)),
    wrongAad: code(() => c.aesGcmDecrypt(kek, wrapped.iv, wrapped.ciphertext)),
    lowIterations: code(() => c.pbkdf2("p", salt, 1000, 32)),
    badKey: code(() => c.aesGcmEncrypt("AAAA", "")),
    frozen: Object.isFrozen(c),
  };
} };`)
	// The 600k-iteration PBKDF2 runs in a host op, so it does not count
	// against the JS budget.
	sb.budget = 100 * time.Millisecond
	out := callJSON(t, sb, "handle", map[string]any{"req": map[string]any{}})
	salt, _ := base64.StdEncoding.DecodeString(out["salt"].(string))
	wantKEK, _ := pbkdf2SHA256("vault password", salt, 600000, 32)
	if out["kek"] != encB64(wantKEK) || out["opened"] != "hunter2 ✓" || out["unwrapOk"] != true ||
		out["sha"] != encB64(unhex(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad")) ||
		out["hmac"] != encB64(unhex(t, "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843")) ||
		out["eq"] != true || out["ne"] != false || out["frozen"] != true {
		t.Fatalf("%v", out)
	}
	for field, want := range map[string]string{"wrongKey": "DecryptFailed", "tampered": "DecryptFailed", "wrongAad": "DecryptFailed",
		"lowIterations": "InvalidArgument", "badKey": "InvalidArgument"} {
		if out[field] != want {
			t.Errorf("%s = %v, want %s", field, out[field], want)
		}
	}
	if strings.Contains(out["opened"].(string), "�") {
		t.Fatal("utf8 round trip")
	}
}
