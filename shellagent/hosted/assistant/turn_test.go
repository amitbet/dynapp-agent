package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestScopedTurn(t *testing.T) {
	h := newHarness(t, harnessOpts{provider: "codex"})
	s := h.svc
	s.opts.Skills = []Skill{{ID: "read", Tools: []string{"echo_notes"}, Instructions: "Use the index"}, {ID: "quiet"}}
	s.opts.Prepare = func(ctx context.Context, user Identity, turn Turn) (Plan, error) {
		if user.Sub != "alice" || turn.Purpose != "read" || turn.RunID == "" || turn.SessionID == "" || string(turn.Context) != `{"draft":1}` {
			t.Errorf("wrong turn %+v", turn)
		}
		return Plan{Instructions: "Verified", Model: "model-1", Effort: "low", Images: []string{"owned"}}, nil
	}
	s.opts.Image = func(key string) ([]byte, error) {
		if key != "owned" {
			t.Error(key)
		}
		return []byte("\x89PNG\r\n\x1a\n"), nil
	}
	s.opts.Complete = func(_ context.Context, id Identity, turn Turn, reply string) (string, error) {
		if id.Sub != "alice" || turn.RunID == "" || reply == "" {
			t.Error("completion lost its turn")
		}
		return "validated", nil
	}
	sid := h.newSession("alice", map[string]any{"purpose": "read"})
	path := "/v1/assistant/sessions/" + sid + "/messages"
	code, out := h.do("alice", "POST", path, map[string]any{"requestId": "a", "text": "hello", "skills": []string{"other"}})
	if code != 400 {
		t.Fatal(code, out)
	}
	code, out = h.do("alice", "POST", path, map[string]any{"requestId": "b", "text": "hello", "context": map[string]int{"draft": 1}, "imageId": "public-id"})
	if code != 202 {
		t.Fatal(code, out)
	}
	end, _ := h.waitRun("alice", sid, out["runId"].(string))
	if end.Type != "completed" || end.Data["reply"] != "validated" {
		t.Fatal(end)
	}
	call := h.calls()[0]
	if !strings.Contains(call.Stdin, "draft") || !strings.Contains(strings.Join(call.Args, " "), "Use the index") || argValue(call.Args, "--model") != "model-1" {
		t.Fatal(call)
	}
	image := argValue(call.Args, "--image")
	if _, err := os.Stat(image); image == "" || !os.IsNotExist(err) {
		t.Fatal("image cleanup", image)
	}
	r := s.newRun("codex", Identity{Sub: "alice"})
	defer r.stop()
	r.turn = Turn{Skills: []string{"quiet"}, SessionID: sid}
	if len(s.toolsFor(r)) != 0 || s.dispatch(context.Background(), r, rpcRequest{Method: "tools/call", Params: json.RawMessage(`{"name":"echo_notes"}`)}).Error == nil {
		t.Fatal("tool outside skill")
	}
	s.mu.Lock()
	sess := s.sessions[sid]
	sess.active = r
	s.mu.Unlock()
	result := s.toolResult(r, json.RawMessage(`{"$result":42,"$events":[{"name":"proposal","data":{"id":1}}]}`))
	s.mu.Lock()
	sess.active = nil
	last := sess.events[len(sess.events)-1]
	s.mu.Unlock()
	if string(result) != "42" || last.Type != "server.proposal" || last.RunID != r.id {
		t.Fatal(last)
	}
}

func TestProviderTurnOptions(t *testing.T) {
	s := &Service{opts: Options{Image: func(string) ([]byte, error) { return []byte("\x89PNG\r\n\x1a\n"), nil }}}
	r := &run{provider: ProviderClaude, plan: Plan{Images: []string{"key"}, Schema: json.RawMessage(`{"type":"object"}`), Ephemeral: true}}
	args, prompt, err := s.turnArgs(r, t.TempDir(), "request")
	if err != nil || !strings.Contains(prompt, `"media_type":"image/png"`) || !hasArg(args, "--no-session-persistence") || !hasArg(args, "--json-schema") {
		t.Fatal(args, prompt, err)
	}
	r.provider = ProviderCodex
	args, _, err = s.turnArgs(r, t.TempDir(), "request")
	if err != nil || !hasArg(args, "--ephemeral") {
		t.Fatal(args, err)
	}
	b, err := os.ReadFile(argValue(args, "--output-schema"))
	if err != nil || string(b) != string(r.plan.Schema) {
		t.Fatal(string(b), err)
	}
	r.plan.Model = "--other"
	if s.prepare(r) == nil {
		t.Fatal("invalid model accepted")
	}
}

func TestCustomAssistantLifecycle(t *testing.T) {
	h := newHarness(t, harnessOpts{provider: "codex"})
	h.svc.opts.StructuredCompletion = true
	h.svc.opts.Complete = func(_ context.Context, id Identity, turn Turn, _ string) (string, error) {
		if turn.Text != "hello" || id.Sub != "alice" {
			t.Error(turn)
		}
		return `{"reply":"done","extra":true,"provider":"forged"}`, nil
	}
	h.svc.opts.Fallback = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 201, map[string]any{"custom": true}) })
	if status, _ := h.do("alice", "POST", "/v1/assistant/custom", nil); status != 201 {
		t.Fatal(status)
	}
	sid := h.newSession("alice", nil)
	_, out := h.send("alice", sid, "one", "hello")
	end, _ := h.waitRun("alice", sid, out["runId"].(string))
	if end.Data["reply"] != "done" || end.Data["extra"] != true || end.Data["provider"] != "codex" {
		t.Fatal(end)
	}
	deleted := make(chan string, 2)
	h.svc.opts.DeleteSession = func(user Identity, id string) error { deleted <- user.Sub + id; return nil }
	if code, _ := h.do("bob", "DELETE", "/v1/assistant/sessions/"+sid, nil); code != 404 || len(deleted) != 0 {
		t.Fatal(code)
	}
	if code, _ := h.do("alice", "DELETE", "/v1/assistant/sessions/"+sid, nil); code != 200 || len(deleted) != 1 || <-deleted != "alice"+sid {
		t.Fatal(code)
	}
}
