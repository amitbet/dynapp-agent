package hosted

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"sync"
	"unicode/utf16"

	"github.com/amitbet/dynapp-agent/shellagent/hosted/assistant"
)

// This file holds the extension points other packages plug into: secret
// scanning (host.secrets) and the agent-based assistant (/v1/assistant/*,
// /_mcp/*). The runtime works without them: scanning finds nothing and the
// assistant routes answer 501.
//
// Wiring is one line, either on a Manager (Options.SecretScanner,
// Options.AssistantFactory) or process-wide from an init function:
//
//	hosted.RegisterSecretScanner(myScanner)
//	hosted.RegisterAssistantFactory(myFactory)

// SecretSpan is one secret found in a text. Start and End are UTF-16 code
// unit offsets (JS string indices), End exclusive. Source is "rules" or
// "model".
type SecretSpan struct {
	Start  int    `json:"start"`
	End    int    `json:"end"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
}

// SecretScanner finds secrets in text. cfg is the server's config values
// (defaults applied, secrets included), e.g. secretModel and ollamaUrl.
type SecretScanner interface {
	Scan(ctx context.Context, text string, cfg map[string]any) []SecretSpan
	Redact(text string, spans []SecretSpan) string
}

// AssistantIdentity is the authenticated user of an /v1/assistant request or
// an assistant tool run.
type AssistantIdentity struct {
	Sub   string `json:"sub"`
	Email string `json:"email,omitempty"`
	Name  string `json:"name,omitempty"`
	Role  string `json:"role,omitempty"`
}

// AssistantTool describes one tool of server.assistant.tools.
type AssistantTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// AssistantToolRunner lists and runs the hosted server's assistant tools in
// its sandbox. Call returns the tool's JSON result (already passed through
// Redact when the server declares server.secrets).
type AssistantToolRunner interface {
	Tools() []AssistantTool
	Call(ctx context.Context, user AssistantIdentity, name string, args json.RawMessage) (json.RawMessage, error)
}

// AssistantOptions configures one hosted server's assistant.
type AssistantOptions struct {
	Fallback             http.Handler
	DeleteSession        func(assistant.Identity, string) error
	StructuredCompletion bool
	Skills               []assistant.Skill
	Prepare              func(context.Context, assistant.Identity, assistant.Turn) (assistant.Plan, error)
	Complete             func(context.Context, assistant.Identity, assistant.Turn, string) (string, error)
	Image                func(string) ([]byte, error)
	// DataDir is <install>/data/assistant (created), for sessions.
	DataDir string
	// Name is server.assistant.name (the MCP server name); Instructions is
	// server.assistant.instructions.
	Name         string
	Instructions string
	// Providers comes from the manifest's server.agent.providers.
	Providers []string
	// Provider returns the current agentProvider config value ("" if unset).
	Provider func() string
	Runner   AssistantToolRunner
	// Redact runs the secret scanner over a string (identity when the server
	// does not declare server.secrets).
	Redact func(string) string
	// BaseURL is http://127.0.0.1:<port> of the hosted server.
	BaseURL func() string
	// Logf writes to the server's log (level: debug, info, warn, error).
	Logf func(level, msg string)
}

// AssistantFactory builds the assistant for one running hosted server. The
// handler receives every request under /v1/assistant/ (already
// authenticated; AssistantIdentityFrom(r.Context()) names the user) and
// /_mcp/ (unauthenticated loopback; the handler checks its per-run token).
// The closer is called when the server stops.
type AssistantFactory func(AssistantOptions) (handler http.Handler, closer io.Closer, err error)

type assistantIdentityKey struct{}

// WithAssistantIdentity returns ctx carrying the assistant user.
func WithAssistantIdentity(ctx context.Context, id AssistantIdentity) context.Context {
	return context.WithValue(ctx, assistantIdentityKey{}, id)
}

// AssistantIdentityFrom returns the user the hosted server authenticated for
// an /v1/assistant request.
func AssistantIdentityFrom(ctx context.Context) (AssistantIdentity, bool) {
	id, ok := ctx.Value(assistantIdentityKey{}).(AssistantIdentity)
	return id, ok
}

var (
	extensionsMu            sync.RWMutex
	registeredScanner       SecretScanner
	registeredAssistantFunc AssistantFactory
)

// RegisterSecretScanner sets the process-wide scanner used by Managers whose
// Options.SecretScanner is nil.
func RegisterSecretScanner(scanner SecretScanner) {
	extensionsMu.Lock()
	registeredScanner = scanner
	extensionsMu.Unlock()
}

// RegisterAssistantFactory sets the process-wide assistant factory used by
// Managers whose Options.AssistantFactory is nil.
func RegisterAssistantFactory(factory AssistantFactory) {
	extensionsMu.Lock()
	registeredAssistantFunc = factory
	extensionsMu.Unlock()
}

func defaultScanner() SecretScanner {
	extensionsMu.RLock()
	defer extensionsMu.RUnlock()
	return registeredScanner
}

func defaultAssistantFactory() AssistantFactory {
	extensionsMu.RLock()
	defer extensionsMu.RUnlock()
	return registeredAssistantFunc
}

// noSecretScanner finds nothing; Redact still replaces the spans it is given.
type noSecretScanner struct{}

func (noSecretScanner) Scan(context.Context, string, map[string]any) []SecretSpan { return nil }
func (noSecretScanner) Redact(text string, spans []SecretSpan) string {
	return RedactSpans(text, spans)
}

// RedactSpans replaces every span (UTF-16 offsets) with "[secret:<kind>]".
// Overlapping spans are merged; out-of-range spans are clamped or skipped.
func RedactSpans(text string, spans []SecretSpan) string {
	if len(spans) == 0 {
		return text
	}
	units := utf16.Encode([]rune(text))
	sorted := make([]SecretSpan, 0, len(spans))
	for _, span := range spans {
		if span.Start < 0 {
			span.Start = 0
		}
		if span.End > len(units) {
			span.End = len(units)
		}
		if span.End > span.Start {
			sorted = append(sorted, span)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Start < sorted[j].Start })
	var out []uint16
	position := 0
	for i := 0; i < len(sorted); i++ {
		span := sorted[i]
		if span.Start < position {
			span.Start = position
		}
		end := span.End
		for i+1 < len(sorted) && sorted[i+1].Start < end {
			if sorted[i+1].End > end {
				end = sorted[i+1].End
			}
			i++
		}
		if end <= span.Start {
			continue
		}
		out = append(out, units[position:span.Start]...)
		kind := span.Kind
		if kind == "" {
			kind = "secret"
		}
		out = append(out, utf16.Encode([]rune("[secret:"+kind+"]"))...)
		position = end
	}
	out = append(out, units[position:]...)
	return string(utf16.Decode(out))
}
