package shellagent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/amitbet/dynapp-agent/shellagent/hosted"
	"github.com/amitbet/dynapp-agent/shellagent/hosted/assistant"
	"github.com/amitbet/dynapp-agent/shellagent/hosted/secretscan"
)

// builtinSecretScanner adapts the rule-based scanner (plus the optional
// Ollama model named in a server's config) to the hosted runtime.
type builtinSecretScanner struct{ scanner *secretscan.Scanner }

func newBuiltinSecretScanner(logf func(level, msg string)) hosted.SecretScanner {
	return builtinSecretScanner{scanner: secretscan.New(secretscan.Options{Logf: logf})}
}

func (b builtinSecretScanner) Scan(ctx context.Context, text string, cfg map[string]any) []hosted.SecretSpan {
	spans := b.scanner.ScanWithConfig(ctx, text, cfg)
	out := make([]hosted.SecretSpan, 0, len(spans))
	for _, span := range spans {
		out = append(out, hosted.SecretSpan{Start: span.Start, End: span.End, Kind: span.Kind, Source: span.Source})
	}
	return out
}

func (builtinSecretScanner) Redact(text string, spans []hosted.SecretSpan) string {
	return hosted.RedactSpans(text, spans)
}

// builtinAssistantFactory runs Codex or Claude Code with only the hosted
// server's MCP tools (see shellagent/hosted/assistant).
func builtinAssistantFactory(opts hosted.AssistantOptions) (http.Handler, io.Closer, error) {
	service, err := assistant.New(assistant.Options{
		Fallback: opts.Fallback, DeleteSession: opts.DeleteSession, StructuredCompletion: opts.StructuredCompletion,
		DataDir: opts.DataDir, Skills: opts.Skills, Prepare: opts.Prepare, Complete: opts.Complete, Image: opts.Image,
		Name:         opts.Name,
		Instructions: opts.Instructions,
		Providers:    opts.Providers,
		Provider:     opts.Provider,
		Runner:       assistantRunner{opts.Runner},
		Redact:       opts.Redact,
		BaseURL:      opts.BaseURL,
		Logf:         opts.Logf,
	})
	if err != nil {
		return nil, nil, err
	}
	inner := service.Handler()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := hosted.AssistantIdentityFrom(r.Context()); ok {
			r = r.WithContext(assistant.WithIdentity(r.Context(), assistant.Identity{Sub: id.Sub, Email: id.Email, Name: id.Name, Role: id.Role}))
		}
		inner.ServeHTTP(w, r)
	})
	return handler, service, nil
}

type assistantRunner struct{ runner hosted.AssistantToolRunner }

func (a assistantRunner) Tools() []assistant.Tool {
	if a.runner == nil {
		return nil
	}
	tools := a.runner.Tools()
	out := make([]assistant.Tool, 0, len(tools))
	for _, tool := range tools {
		out = append(out, assistant.Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	return out
}

func (a assistantRunner) Call(ctx context.Context, user assistant.Identity, name string, args json.RawMessage) (json.RawMessage, error) {
	return a.runner.Call(ctx, hosted.AssistantIdentity{Sub: user.Sub, Email: user.Email, Name: user.Name, Role: user.Role}, name, args)
}
