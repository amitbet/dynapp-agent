package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type liveRunner struct {
	mu    sync.Mutex
	calls []string
}

func (l *liveRunner) Tools() []Tool {
	return []Tool{{Name: "echo_notes", Description: "Returns the user's notes that match a query.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)}}
}

func (l *liveRunner) Call(_ context.Context, user Identity, name string, args json.RawMessage) (json.RawMessage, error) {
	l.mu.Lock()
	l.calls = append(l.calls, user.Sub+" "+name+" "+string(args))
	l.mu.Unlock()
	return json.RawMessage(`{"notes":[{"id":"n1","text":"Garden: the tomatoes are ripe, password [secret:password]"}]}`), nil
}

// TestLiveProvider runs the real CLI against the MCP endpoint.
//
//	DYNAPP_ASSISTANT_LIVE=1 [DYNAPP_ASSISTANT_LIVE_PROVIDER=codex] go test -run TestLiveProvider -v ./shellagent/hosted/assistant/
func TestLiveProvider(t *testing.T) {
	if os.Getenv("DYNAPP_ASSISTANT_LIVE") != "1" {
		t.Skip("set DYNAPP_ASSISTANT_LIVE=1 to run the real provider CLI")
	}
	provider := os.Getenv("DYNAPP_ASSISTANT_LIVE_PROVIDER")
	if provider == "" {
		provider = ProviderClaude
	}
	runner := &liveRunner{}
	var base string
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base = srv.URL
	svc, err := New(Options{
		DataDir: t.TempDir(), Name: "notes", Provider: func() string { return provider },
		Instructions: "You answer questions about the user's notes. Use the notes tools; never guess.",
		Runner:       runner, BaseURL: func() string { return base }, RunTimeout: 4 * time.Minute,
		Logf: func(level, msg string) { t.Logf("[%s] %s", level, msg) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	mux.Handle("/_mcp/", svc.Handler())
	mux.Handle("/v1/assistant/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.Handler().ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), Identity{Sub: "live-user"})))
	}))
	h := &harness{t: t, svc: svc, srv: srv}
	_, provs := h.do("x", "GET", "/v1/assistant/providers", nil)
	t.Logf("providers: %v", provs["providers"])
	sid := h.newSession("x", map[string]any{"provider": provider})

	start := time.Now()
	_, out := h.send("x", sid, "live-1", "Call the echo_notes tool with the query \"garden\" and tell me in one short sentence what the note says.")
	end, evs := h.waitRunLong(sid, out["runId"].(string), 4*time.Minute)
	for _, e := range evs {
		t.Logf("event %d %s %v", e.ID, e.Type, e.Data)
	}
	t.Logf("first turn took %s", time.Since(start).Round(time.Second))
	if end.Type != EventCompleted {
		t.Fatalf("run ended %s: %v", end.Type, end.Data)
	}
	if len(runner.calls) == 0 {
		t.Fatal("echo_notes was never called through MCP")
	}
	t.Logf("tool calls: %v", runner.calls)
	if !strings.Contains(strings.ToLower(end.Data["reply"].(string)), "tomato") {
		t.Errorf("reply does not use the tool result: %q", end.Data["reply"])
	}

	// Follow-up resumes the native session.
	native := svc.sessions[sid].meta.Native[provider]
	_, out = h.send("x", sid, "live-2", "Without calling any tool: which query did you use a moment ago? Answer with just the word.")
	end, _ = h.waitRunLong(sid, out["runId"].(string), 4*time.Minute)
	t.Logf("follow-up: %s %v (native %s -> %s)", end.Type, end.Data["reply"], native, svc.sessions[sid].meta.Native[provider])
	if end.Type != EventCompleted || !strings.Contains(strings.ToLower(end.Data["reply"].(string)), "garden") {
		t.Errorf("resume did not keep context: %v", end.Data)
	}
}

func (h *harness) waitRunLong(sid, runID string, d time.Duration) (Event, []Event) {
	deadline := time.Now().Add(d)
	var all []Event
	cursor := int64(0)
	for time.Now().Before(deadline) {
		_, out := h.do("x", "GET", "/v1/assistant/sessions/"+sid+"/events?after="+itoa(cursor), nil)
		b, _ := json.Marshal(out["events"])
		var evs []Event
		_ = json.Unmarshal(b, &evs)
		for _, e := range evs {
			all = append(all, e)
			cursor = e.ID
			if e.RunID == runID && isTerminal(e.Type) {
				return e, all
			}
		}
		time.Sleep(time.Second)
	}
	h.t.Fatalf("run did not finish: %+v", all)
	return Event{}, nil
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }
