// Package assistant is the host-side AI assistant of a hosted DynApp server:
// the FormFuel-compatible `/v1/assistant/*` HTTP API (providers, sessions,
// messages, event polling, cancel, delete) plus a minimal MCP streamable-HTTP
// endpoint (`/_mcp/<runToken>`) that exposes the server's tools to a
// non-interactive Claude Code or Codex CLI run.
//
// Each run starts the provider CLI in an empty per-session directory with
// only the server's MCP tools enabled. The MCP token is random per run, valid
// only while that run lives, and bound to the identity of the session owner
// who sent the message, so tool calls always act as that user.
//
// The caller's auth middleware must put the user's identity in the request
// context with WithIdentity before Handler sees `/v1/assistant/*` requests.
// `/_mcp/` requests are authenticated by their run token instead and must not
// be behind the user auth middleware (mount MCPHandler, or Handler, there).
package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// Identity is the authenticated user of a request (a server-scoped token's
// claims).
type Identity struct {
	Sub   string `json:"sub"`
	Email string `json:"email,omitempty"`
	Name  string `json:"name,omitempty"`
	Role  string `json:"role,omitempty"`
}

// Tool describes one MCP tool.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// ToolRunner executes the hosted server's assistant tools (in the JS sandbox).
type ToolRunner interface {
	Tools() []Tool
	Call(ctx context.Context, user Identity, name string, args json.RawMessage) (json.RawMessage, error)
}

// Providers this package can drive.
const (
	ProviderClaude = "claude"
	ProviderCodex  = "codex"
)

// Options configures a Service.
type Options struct {
	Fallback             http.Handler
	DeleteSession        func(Identity, string) error
	StructuredCompletion bool
	Skills               []Skill
	Prepare              func(context.Context, Identity, Turn) (Plan, error)
	Complete             func(context.Context, Identity, Turn, string) (string, error)
	Image                func(string) ([]byte, error)
	// DataDir holds sessions, events and per-session working directories
	// (`<install>/data/assistant`). Created if missing.
	DataDir string
	// Name is the MCP server name; tools appear to Claude as mcp__<Name>__<tool>.
	Name string
	// Instructions are appended to the provider's system prompt on every run.
	Instructions string
	// Providers lists the allowed providers (subset of claude, codex).
	// Empty means both.
	Providers []string
	// Provider returns the configured default provider (config agentProvider).
	Provider func() string
	// Runner executes tools. Required.
	Runner ToolRunner
	// Redact is applied to every MCP tool result text (nil = no redaction).
	Redact func(string) string
	// BaseURL returns the hosted server's loopback origin, for example
	// http://127.0.0.1:9100. The MCP endpoint is BaseURL()+"/_mcp/<token>".
	BaseURL func() string
	// Logf receives diagnostics; level is debug|info|warn|error.
	Logf func(level, msg string)

	// RunTimeout bounds one run including queueing (default 10 minutes).
	RunTimeout time.Duration
	// MaxConcurrentRuns bounds simultaneous CLI processes (default 2).
	MaxConcurrentRuns int

	// Test seams.
	LookPath       func(file string) (string, error)
	CommandContext func(ctx context.Context, name string, args ...string) *exec.Cmd
	Now            func() time.Time
	// SearchDirs replaces the extra install locations searched after PATH.
	SearchDirs []string
}

// Service implements the assistant API. Create it with New.
type Service struct {
	opts     Options
	name     string
	allowed  []string
	mu       sync.Mutex
	sessions map[string]*session
	tokens   map[string]*run
	sem      chan struct{}
	wg       sync.WaitGroup
	closed   bool
	probes   probeCache
	mux      *http.ServeMux
}

var nameSanitizer = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// New creates the service, loads persisted sessions and marks runs that were
// interrupted by a restart as failed.
func New(opts Options) (*Service, error) {
	seen := map[string]bool{}
	for _, sk := range opts.Skills {
		if !modelID.MatchString(sk.ID) || seen[sk.ID] {
			return nil, errors.New("invalid or duplicate skill")
		}
		seen[sk.ID] = true
	}
	if opts.DataDir == "" {
		return nil, errors.New("assistant: DataDir is required")
	}
	if opts.Runner == nil {
		return nil, errors.New("assistant: Runner is required")
	}
	if opts.BaseURL == nil {
		return nil, errors.New("assistant: BaseURL is required")
	}
	if opts.RunTimeout <= 0 {
		opts.RunTimeout = 10 * time.Minute
	}
	if opts.MaxConcurrentRuns <= 0 {
		opts.MaxConcurrentRuns = 2
	}
	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}
	if opts.CommandContext == nil {
		opts.CommandContext = exec.CommandContext
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Provider == nil {
		opts.Provider = func() string { return "" }
	}
	name := nameSanitizer.ReplaceAllString(opts.Name, "_")
	if name == "" {
		name = "app"
	}
	if len(name) > 40 {
		name = name[:40]
	}
	var allowed []string
	for _, p := range []string{ProviderClaude, ProviderCodex} {
		if len(opts.Providers) == 0 || contains(opts.Providers, p) {
			allowed = append(allowed, p)
		}
	}
	if len(allowed) == 0 {
		return nil, errors.New("assistant: no supported provider in Providers (claude, codex)")
	}
	if err := os.MkdirAll(filepath.Join(opts.DataDir, "sessions"), 0o700); err != nil {
		return nil, err
	}
	_ = os.RemoveAll(filepath.Join(opts.DataDir, "runs")) // stale MCP configs
	s := &Service{
		opts:     opts,
		name:     name,
		allowed:  allowed,
		sessions: map[string]*session{},
		tokens:   map[string]*run{},
		sem:      make(chan struct{}, opts.MaxConcurrentRuns),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	s.routes()
	return s, nil
}

// Close cancels active runs, waits for their processes to exit and records
// them as failed.
func (s *Service) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	for _, sess := range s.sessions {
		if sess.active != nil {
			sess.active.cancel(errShutdown)
		}
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		s.logf("warn", "assistant: runs still stopping after 15s")
	}
	return nil
}

type identityKey struct{}

// WithIdentity returns ctx carrying the authenticated user.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}

// IdentityFrom returns the user stored by WithIdentity.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok && id.Sub != ""
}

// Active reports the number of runs that are queued or running.
func (s *Service) Active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, sess := range s.sessions {
		if sess.active != nil {
			n++
		}
	}
	return n
}

func (s *Service) logf(level, msg string) {
	if s.opts.Logf != nil {
		s.opts.Logf(level, msg)
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
