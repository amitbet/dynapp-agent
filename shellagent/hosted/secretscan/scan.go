// Package secretscan finds secret values (passwords, PINs, API keys, tokens,
// private keys, card numbers, seed phrases, backup codes, connection-string
// passwords) in free-form personal notes.
//
// Detection is rule based and runs in a few megabytes of memory: provider key
// prefixes, PEM private keys, URL credentials, Authorization headers, Luhn
// card numbers, BIP-39 seed phrases, keyword-anchored passwords and PINs
// (English and Hebrew), email/password pairs, KEY=value assignments, backup
// code lists and a context-gated high-entropy rule. Placeholders and common
// look-alikes (UUIDs, git SHAs, hashes, digests, URL path ids, wallet
// addresses, Twilio account SIDs) are excluded.
//
// An optional local Ollama model can be unioned in for better recall on prose.
// Model failures never fail a scan: the rule results are returned instead.
//
// Span offsets are UTF-16 code-unit indices (JavaScript string indices),
// because results are consumed by JS sandboxes and browsers.
package secretscan

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Kinds reported in Span.Kind.
const (
	KindAPIKey             = "api_key"
	KindToken              = "token"
	KindPrivateKey         = "private_key"
	KindPassword           = "password"
	KindPIN                = "pin"
	KindCard               = "card"
	KindSeedPhrase         = "seed_phrase"
	KindBackupCode         = "backup_code"
	KindConnectionPassword = "connection_password"
)

// Sources reported in Span.Source.
const (
	SourceRules = "rules"
	SourceModel = "model"
)

// Span is one detected secret. Start and End are UTF-16 code-unit offsets
// (JavaScript string indices), End exclusive.
type Span struct {
	Start  int    `json:"start"`
	End    int    `json:"end"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
}

// DefaultOllamaURL is used when a model is configured without an address.
const DefaultOllamaURL = "http://127.0.0.1:11434"

// DefaultModelTimeout bounds one model call.
const DefaultModelTimeout = 60 * time.Second

// Options configures a Scanner. The zero value scans with rules only.
type Options struct {
	// OllamaURL is the Ollama base address (default DefaultOllamaURL).
	OllamaURL string
	// Model is an Ollama model name such as "gemma4:e2b". Empty = rules only.
	Model string
	// Timeout bounds each model call (default DefaultModelTimeout).
	Timeout time.Duration
	// HTTPClient is used for Ollama requests (default: a plain client).
	HTTPClient *http.Client
	// Logf receives diagnostics; level is debug|info|warn|error.
	Logf func(level, msg string)
}

// Scanner detects secrets. It is safe for concurrent use.
type Scanner struct {
	opts Options
}

// New returns a Scanner.
func New(opts Options) *Scanner {
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultModelTimeout
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{}
	}
	return &Scanner{opts: opts}
}

// WithModel returns a copy of s that also asks the given Ollama model.
// An empty model disables the model tier; an empty url keeps the current one.
func (s *Scanner) WithModel(url, model string) *Scanner {
	o := s.opts
	if url != "" {
		o.OllamaURL = url
	}
	o.Model = model
	return &Scanner{opts: o}
}

// Scan returns the secrets in text, sorted and non-overlapping.
func (s *Scanner) Scan(ctx context.Context, text string) []Span {
	raw := detectRules(text)
	if s.opts.Model != "" && text != "" {
		model, err := s.modelSpans(ctx, text)
		if err != nil {
			s.logf("warn", "secret model "+s.opts.Model+" unavailable, using rules only: "+err.Error())
		} else {
			raw = append(raw, model...)
		}
	}
	return toUTF16(text, mergeSpans(raw))
}

// ScanWithConfig scans with per-call settings taken from a hosted server's
// config values: "secretModel" (Ollama model name; empty = rules only) and
// "ollamaUrl". Unknown keys are ignored.
func (s *Scanner) ScanWithConfig(ctx context.Context, text string, cfg map[string]any) []Span {
	model, _ := cfg["secretModel"].(string)
	url, _ := cfg["ollamaUrl"].(string)
	return s.WithModel(strings.TrimSpace(url), strings.TrimSpace(model)).Scan(ctx, text)
}

// Rules scans with the built-in rules only (no model, no I/O).
func Rules(text string) []Span {
	return toUTF16(text, mergeSpans(detectRules(text)))
}

// Redact replaces every span of text with "[secret:<kind>]". Spans use
// UTF-16 offsets as returned by Scan; out-of-range or overlapping spans are
// clamped/merged. A nil spans slice redacts nothing.
func Redact(text string, spans []Span) string {
	if len(spans) == 0 {
		return text
	}
	sorted := append([]Span(nil), spans...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Start < sorted[j].Start })
	offsets := make([]int, 0, 2*len(sorted))
	for _, sp := range sorted {
		offsets = append(offsets, sp.Start, sp.End)
	}
	bytePos := utf16ToBytes(text, offsets)
	var b strings.Builder
	last := 0
	for i, sp := range sorted {
		a, e := bytePos[2*i], bytePos[2*i+1]
		if e <= a || e <= last {
			continue
		}
		if a < last {
			a = last
		}
		b.WriteString(text[last:a])
		kind := sp.Kind
		if kind == "" {
			kind = "secret"
		}
		b.WriteString("[secret:" + kind + "]")
		last = e
	}
	b.WriteString(text[last:])
	return b.String()
}

// RedactText scans and redacts in one step.
func (s *Scanner) RedactText(ctx context.Context, text string) string {
	return Redact(text, s.Scan(ctx, text))
}

func (s *Scanner) logf(level, msg string) {
	if s.opts.Logf != nil {
		s.opts.Logf(level, msg)
	}
}

// rawSpan is a byte-offset span used internally.
type rawSpan struct {
	a, b   int
	kind   string
	source string
}

func mergeSpans(spans []rawSpan) []rawSpan {
	if len(spans) == 0 {
		return nil
	}
	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].a != spans[j].a {
			return spans[i].a < spans[j].a
		}
		return spans[i].b > spans[j].b
	})
	out := []rawSpan{spans[0]}
	for _, s := range spans[1:] {
		last := &out[len(out)-1]
		if s.a <= last.b {
			if s.b > last.b {
				last.b = s.b
			}
			if last.source != s.source {
				last.source = SourceRules // rules confirmed or extended it
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

// toUTF16 converts byte-offset spans to UTF-16 code-unit spans.
func toUTF16(text string, spans []rawSpan) []Span {
	if len(spans) == 0 {
		return []Span{}
	}
	out := make([]Span, len(spans))
	bi, ui := 0, 0
	advance := func(target int) int {
		for bi < target && bi < len(text) {
			r, size := utf8.DecodeRuneInString(text[bi:])
			if r >= 0x10000 {
				ui += 2
			} else {
				ui++
			}
			bi += size
		}
		return ui
	}
	// spans are sorted and non-overlapping after mergeSpans.
	for i, s := range spans {
		out[i] = Span{Start: advance(s.a), End: advance(s.b), Kind: s.kind, Source: s.source}
	}
	return out
}

// utf16ToBytes maps UTF-16 offsets (any order) to byte offsets in text.
func utf16ToBytes(text string, offsets []int) []int {
	type pair struct{ idx, off int }
	ps := make([]pair, len(offsets))
	for i, o := range offsets {
		ps[i] = pair{i, o}
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].off < ps[j].off })
	out := make([]int, len(offsets))
	bi, ui := 0, 0
	for _, p := range ps {
		for ui < p.off && bi < len(text) {
			r, size := utf8.DecodeRuneInString(text[bi:])
			if r >= 0x10000 {
				ui += 2
			} else {
				ui++
			}
			bi += size
		}
		if p.off <= 0 {
			out[p.idx] = 0
		} else {
			out[p.idx] = bi
		}
	}
	return out
}
