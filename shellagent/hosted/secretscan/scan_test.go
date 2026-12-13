package secretscan

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
)

func jsSlice(text string, sp Span) string {
	u := utf16.Encode([]rune(text))
	return string(utf16.Decode(u[sp.Start:sp.End]))
}

func TestUTF16OffsetsHebrewAndEmoji(t *testing.T) {
	text := "🔐🔐 הסיסמה לוויפי היא Hatul2020! 😀\nקוד לשער 1948# 👍 card 4580 9749 7113 0444"
	spans := Rules(text)
	var got []string
	for _, sp := range spans {
		got = append(got, jsSlice(text, sp)+"|"+sp.Kind)
	}
	want := []string{"Hatul2020!|password", "1948#|pin", "4580 9749 7113 0444|card"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}
	// 🔐 is a surrogate pair: 2 code units each.
	if want := u16len("🔐🔐 הסיסמה לוויפי היא "); spans[0].Start != want || want != 23 { // 2 surrogate pairs + 19 BMP chars
		t.Fatalf("start %d want %d", spans[0].Start, want)
	}
}

func TestKinds(t *testing.T) {
	cases := map[string]string{
		"-----BEGIN OPENSSH " + "PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQ\n-----END OPENSSH " + "PRIVATE KEY-----": KindPrivateKey,
		"gh" + "p_OhbVrpoiVgRV5IfLBcbfnoGMbJmTPSIAoCLr":                          KindToken,
		"AKI" + "AFPTOMJBCP6E52MY7":                                              KindAPIKey,
		"db: mongodb+srv://admin:ZpTefrjyTYOjVy@cluster0.abcde.mongodb.net/prod": KindConnectionPassword,
		"PIN for the new card: 628094":                                           KindPIN,
		"wifi password is MyDogRex2015":                                          KindPassword,
		"company visa 4659657569245932":                                          KindCard,
		"ledger words:\nactor acquire affair age affair among across absurd actor alone afford allow": KindSeedPhrase,
		"GitHub recovery codes\n9143b-98771\n9af5c-24c1b":                                             KindBackupCode,
	}
	for text, kind := range cases {
		spans := Rules(text)
		if len(spans) == 0 || spans[0].Kind != kind || spans[0].Source != SourceRules {
			t.Errorf("%q: got %+v want kind %s", text, spans, kind)
		}
	}
}

func TestPlaceholdersAndLookalikes(t *testing.T) {
	for _, text := range []string{
		"OPENAI_API_KEY=<your-key-here>",
		"STRIPE_SECRET_KEY=sk_live_xxxxxxxxxxxxxxxxxxxx",
		"DATABASE_URL=postgres://user:password@localhost:5432/app",
		"request id fbe0e6b8-ee0f-65a8-2a13-1c1fccd015c1 failed",
		"reverted commit c55dc06edc0668235ba6e38facc3bbe5924a3793",
		"docker pull postgres@sha256:b96206a41d18a71b0333565cd6b75e3f6a7b49fcac6a04e4cf9d56a7093c9554",
		"BTC bc1qvnfl8w8e5gv64tphg33206r4f04544xrupz4u7 ETH 0xb8327ae3b09573d6057c001337ff0231594389ae",
		"twilio account sid A" + "C3e7bbf0be6a76b8485722ac4c4338d03",
		"https://drive.google.com/file/d/1aB3cD4eF5gH6iJ7kL8mN9oP0qR1sT2uV/view?usp=sharing",
		"the PIN pad at the lobby is broken, call 03-555-0199",
		"api_key = os.environ[\"OPENAI_API_KEY\"]",
	} {
		if spans := Rules(text); len(spans) != 0 {
			t.Errorf("%q flagged: %+v", text, spans)
		}
	}
}

func TestRedact(t *testing.T) {
	text := "😀 netflix amit@x.com / Shmulik#88 and pin 7302"
	got := Redact(text, Rules(text))
	want := "😀 netflix amit@x.com / [secret:password] and pin [secret:pin]"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if Redact(text, nil) != text {
		t.Fatal("nil spans changed text")
	}
	// Out-of-range and overlapping spans are tolerated.
	got = Redact("abcdef", []Span{{Start: 1, End: 3, Kind: "pin"}, {Start: 2, End: 99, Kind: "token"}})
	if got != "a[secret:pin][secret:token]" {
		t.Fatalf("clamp: %q", got)
	}
}

func fakeOllama(t *testing.T, handler func(body map[string]any) (int, string)) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt32(&calls, 1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		status, resp := handler(body)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func chatReply(secrets ...string) string {
	content, _ := json.Marshal(map[string]any{"secrets": secrets})
	b, _ := json.Marshal(map[string]any{"message": map[string]any{"role": "assistant", "content": string(content)}})
	return string(b)
}

func TestModelUnion(t *testing.T) {
	var seen map[string]any
	srv, _ := fakeOllama(t, func(body map[string]any) (int, string) {
		seen = body
		// One exact, one needing case-insensitive mapping, one placeholder,
		// one not in the note, one lookalike.
		return 200, chatReply("kfar-saba1990", "Shmulik#88", "changeme", "nothere123", "123e4567-e89b-12d3-a456-426614174000")
	})
	text := "paswrod for the drive is Kfar-Saba1990 🙂\nnetflix a@b.co / Shmulik#88 uuid 123e4567-e89b-12d3-a456-426614174000"
	sc := New(Options{OllamaURL: srv.URL, Model: "gemma4:e2b"})
	spans := sc.Scan(context.Background(), text)
	var got []string
	for _, sp := range spans {
		got = append(got, jsSlice(text, sp)+"|"+sp.Source)
	}
	if strings.Join(got, ",") != "Kfar-Saba1990|model,Shmulik#88|rules" {
		t.Fatalf("got %v", got)
	}
	if seen["model"] != "gemma4:e2b" || seen["think"] != false || seen["stream"] != false || seen["format"] == nil {
		t.Fatalf("request body %v", seen)
	}
	opts := seen["options"].(map[string]any)
	if opts["temperature"].(float64) != 0 || opts["num_ctx"].(float64) != 2048 {
		t.Fatalf("options %v", opts)
	}
	msgs := seen["messages"].([]any)
	if msgs[0].(map[string]any)["content"] != ModelPrompt {
		t.Fatal("system prompt mismatch")
	}
}

func TestModelErrorsFallBackToRules(t *testing.T) {
	text := "wifi password is MyDogRex2015"
	var mu sync.Mutex
	var logs []string
	logf := func(level, msg string) { mu.Lock(); logs = append(logs, level+": "+msg); mu.Unlock() }

	srv500, _ := fakeOllama(t, func(map[string]any) (int, string) { return 500, `{"error":"model not found"}` })
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}))
	defer slow.Close()
	garbage, _ := fakeOllama(t, func(map[string]any) (int, string) { return 200, `{"message":{"content":"not json"}}` })

	for _, url := range []string{srv500.URL, slow.URL, garbage.URL, "http://127.0.0.1:1"} {
		sc := New(Options{OllamaURL: url, Model: "m", Timeout: 100 * time.Millisecond, Logf: logf})
		spans := sc.Scan(context.Background(), text)
		if len(spans) != 1 || jsSlice(text, spans[0]) != "MyDogRex2015" || spans[0].Source != SourceRules {
			t.Fatalf("%s: %+v", url, spans)
		}
	}
	if len(logs) != 4 || !strings.HasPrefix(logs[0], "warn: ") {
		t.Fatalf("logs %v", logs)
	}
}

func TestModelThinkFallback(t *testing.T) {
	srv, calls := fakeOllama(t, func(body map[string]any) (int, string) {
		if _, ok := body["think"]; ok {
			return 400, `{"error":"\"m\" does not support thinking"}`
		}
		return 200, chatReply("4471")
	})
	text := "lockbox 4471 near the door"
	spans := New(Options{OllamaURL: srv.URL, Model: "m"}).Scan(context.Background(), text)
	if len(spans) != 1 || jsSlice(text, spans[0]) != "4471" || spans[0].Kind != KindPIN || *calls != 2 {
		t.Fatalf("%+v calls=%d", spans, *calls)
	}
}

func TestScanWithConfig(t *testing.T) {
	srv, calls := fakeOllama(t, func(map[string]any) (int, string) { return 200, chatReply() })
	sc := New(Options{})
	sc.ScanWithConfig(context.Background(), "hello", map[string]any{"secretModel": "", "ollamaUrl": srv.URL})
	if *calls != 0 {
		t.Fatal("model called without secretModel")
	}
	sc.ScanWithConfig(context.Background(), "hello", map[string]any{"secretModel": "gemma4:e2b", "ollamaUrl": srv.URL})
	if *calls != 1 {
		t.Fatal("model not called")
	}
	if sc.opts.Model != "" {
		t.Fatal("ScanWithConfig mutated the scanner")
	}
}

func TestLongNoteChunking(t *testing.T) {
	var mu sync.Mutex
	var notes []string
	srv, _ := fakeOllama(t, func(body map[string]any) (int, string) {
		msgs := body["messages"].([]any)
		mu.Lock()
		notes = append(notes, msgs[1].(map[string]any)["content"].(string))
		mu.Unlock()
		return 200, chatReply("Zebra#Crossing9")
	})
	text := strings.Repeat("שורה רגילה בלי סודות בכלל\n", 300) + "at the end Zebra#Crossing9\n"
	spans := New(Options{OllamaURL: srv.URL, Model: "m"}).Scan(context.Background(), text)
	if len(notes) < 2 {
		t.Fatalf("expected chunked calls, got %d", len(notes))
	}
	if len(spans) != 1 || jsSlice(text, spans[0]) != "Zebra#Crossing9" {
		t.Fatalf("%+v", spans)
	}
}

func TestEmptyAndBinaryInput(t *testing.T) {
	if s := Rules(""); s == nil || len(s) != 0 {
		t.Fatalf("empty: %#v", s)
	}
	_ = Rules(string([]byte{0xff, 0xfe, 'p', 'i', 'n', ' ', '1', '2', '3', '4'}))
}

func TestLoginBlockUserThenP(t *testing.T) {
	text := "Amazon\nU: amit.bet@gmail.com\nOld P: 4CKRm7old!\nP: 4CKRmz9Q\n\nGitHub\nU: [amit.bet@gmail.com](mailto:amit.bet@gmail.com)\nP: Zx81spectrum"
	var got []string
	for _, sp := range Rules(text) {
		got = append(got, jsSlice(text, sp)+"|"+sp.Kind)
	}
	want := []string{"4CKRm7old!|password", "4CKRmz9Q|password", "Zx81spectrum|password"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}
	// Without a user line above, "P:" is just text.
	if spans := Rules("Plan\nP: buy milk tomorrow"); len(spans) != 0 {
		t.Fatalf("bare P: flagged: %v", spans)
	}
}
