package secretscan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

// ModelPrompt is the system prompt sent to the Ollama model. It comes from
// the detector benchmark (gemma4:e2b + strict rules: 87% recall, 2 of 60
// negative notes flagged on the holdout set).
const ModelPrompt = "You find secrets in a personal note.\n" +
	"Secrets are ONLY: passwords, passcodes, PINs and door/alarm/lock codes, API keys, access tokens, private keys, wallet seed/recovery phrases, credit card numbers and CVV, 2FA backup codes, passwords inside URLs or connection strings.\n" +
	"NOT secrets: usernames, emails, phone numbers, addresses, names, IBAN or account numbers, ID numbers, order/tracking/booking numbers, UUIDs, hashes, commit SHAs, links, version numbers, placeholders, variable names.\n" +
	"Copy each secret value exactly as written in the note (only the value, without its label). If there are none, return an empty list.\n" +
	"Answer with JSON: {\"secrets\": [\"...\"]}"

var modelSchema = json.RawMessage(`{"type":"object","properties":{"secrets":{"type":"array","items":{"type":"string"}}},"required":["secrets"]}`)

// maxModelChunk bounds the bytes sent per model call; longer notes are split
// on line boundaries.
const maxModelChunk = 4000
const maxModelChunks = 8

func (s *Scanner) modelSpans(ctx context.Context, text string) ([]rawSpan, error) {
	var out []rawSpan
	for _, ch := range chunkLines(text, maxModelChunk, maxModelChunks) {
		secrets, err := s.askModel(ctx, ch.text)
		if err != nil {
			return nil, err
		}
		for _, sp := range mapStrings(ch.text, secrets) {
			sp.a += ch.offset
			sp.b += ch.offset
			out = append(out, sp)
		}
	}
	return out, nil
}

type chunk struct {
	text   string
	offset int
}

func chunkLines(text string, size, maxChunks int) []chunk {
	var out []chunk
	start := 0
	for start < len(text) && len(out) < maxChunks {
		end := start + size
		if end >= len(text) {
			end = len(text)
		} else if nl := strings.LastIndexByte(text[start:end], '\n'); nl > 0 {
			end = start + nl + 1
		} else {
			for end > start && !utf8.RuneStart(text[end]) {
				end--
			}
		}
		out = append(out, chunk{text[start:end], start})
		start = end
	}
	return out
}

func (s *Scanner) askModel(ctx context.Context, note string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()
	body := map[string]any{
		"model":  s.opts.Model,
		"stream": false,
		"think":  false,
		"format": modelSchema,
		"messages": []map[string]string{
			{"role": "system", "content": ModelPrompt},
			{"role": "user", "content": "Note:\n" + note},
		},
		"options":    map[string]any{"temperature": 0, "num_ctx": 2048, "num_predict": 512},
		"keep_alive": "10m",
	}
	content, err := s.chat(ctx, body)
	if err != nil && strings.Contains(err.Error(), "think") {
		// Older Ollama builds or models without a thinking switch.
		delete(body, "think")
		content, err = s.chat(ctx, body)
	}
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Secrets []any `json:"secrets"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(content)), &parsed); err != nil {
		return nil, fmt.Errorf("model answer is not JSON: %w", err)
	}
	var out []string
	for _, v := range parsed.Secrets {
		if str, ok := v.(string); ok {
			out = append(out, str)
		}
	}
	return out, nil
}

func (s *Scanner) chat(ctx context.Context, body map[string]any) (string, error) {
	base := strings.TrimRight(s.opts.OllamaURL, "/")
	if base == "" {
		base = DefaultOllamaURL
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/chat", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.opts.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var parsed struct {
		Error   string `json:"error"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	_ = json.Unmarshal(raw, &parsed)
	if parsed.Error != "" {
		return "", errors.New("ollama: " + parsed.Error)
	}
	if res.StatusCode/100 != 2 {
		return "", fmt.Errorf("ollama: HTTP %d", res.StatusCode)
	}
	return parsed.Message.Content, nil
}

// mapStrings maps model-returned values to byte spans: exact match first,
// then case-insensitive. Every occurrence is marked. Placeholders and
// values shorter than 3 characters are dropped.
func mapStrings(text string, secrets []string) []rawSpan {
	var out []rawSpan
	for _, sec := range secrets {
		sec = strings.TrimSpace(sec)
		if utf8.RuneCountInString(sec) < 3 || isFake(sec) || placeholderRE.MatchString(sec) || isLookalike(sec) {
			continue
		}
		kind := classifyValue(sec)
		found := false
		for i := 0; i <= len(text)-len(sec); {
			j := strings.Index(text[i:], sec)
			if j < 0 {
				break
			}
			out = append(out, rawSpan{a: i + j, b: i + j + len(sec), kind: kind, source: SourceModel})
			found = true
			i += j + len(sec)
		}
		if found {
			continue
		}
		for i := 0; i+len(sec) <= len(text); i++ {
			if !utf8.RuneStart(text[i]) {
				continue
			}
			end := i + len(sec)
			if end < len(text) && !utf8.RuneStart(text[end]) {
				continue
			}
			if strings.EqualFold(text[i:end], sec) {
				out = append(out, rawSpan{a: i, b: end, kind: kind, source: SourceModel})
				i = end - 1
			}
		}
	}
	return out
}

// classifyValue guesses a kind for a model-reported value.
func classifyValue(v string) string {
	if strings.Contains(v, "PRIVATE KEY") {
		return KindPrivateKey
	}
	digits := 0
	other := false
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r == ' ' || r == '-':
		default:
			other = true
		}
	}
	if !other && digits >= 13 && digits <= 19 {
		return KindCard
	}
	if !other && digits >= 3 && digits <= 8 {
		return KindPIN
	}
	if len(strings.Fields(v)) >= 12 {
		return KindSeedPhrase
	}
	if strings.Contains(v, "://") {
		return KindConnectionPassword
	}
	for _, pr := range prefixRules {
		if loc := pr.re.FindStringIndex(v); loc != nil && loc[0] == 0 {
			return pr.kind
		}
	}
	return KindPassword
}

// isLookalike reports values that resemble secrets but are identifiers:
// UUIDs, wallet addresses, Twilio account SIDs, emails, versions, dates.
func isLookalike(v string) bool {
	return uuidRE.MatchString(v) || lookalikeRE.MatchString(v) || emailRE.MatchString(v) ||
		versionRE.MatchString(v) || dateTimeRE.MatchString(v)
}
