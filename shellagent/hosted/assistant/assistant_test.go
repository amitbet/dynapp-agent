package assistant

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeRunner struct {
	mu    sync.Mutex
	users []Identity
	args  []string
}

func (f *fakeRunner) Tools() []Tool {
	return []Tool{{Name: "echo_notes", Description: "Echo notes matching a query",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)}}
}

func (f *fakeRunner) Call(ctx context.Context, user Identity, name string, args json.RawMessage) (json.RawMessage, error) {
	f.mu.Lock()
	f.users = append(f.users, user)
	f.args = append(f.args, string(args))
	f.mu.Unlock()
	var a struct{ Query string }
	_ = json.Unmarshal(args, &a)
	if strings.Contains(a.Query, "TOOLERR") {
		return nil, errors.New("sandbox exploded")
	}
	b, _ := json.Marshal(map[string]any{"notes": []string{"wifi password hunter2 for " + user.Sub}})
	return b, nil
}

type harness struct {
	t      *testing.T
	svc    *Service
	srv    *httptest.Server
	runner *fakeRunner
	log    string
	dir    string
}

type harnessOpts struct {
	providers []string
	provider  string
	timeout   time.Duration
	found     map[string]bool
	dir       string
}

func newHarness(t *testing.T, ho harnessOpts) *harness {
	t.Helper()
	h := &harness{t: t, runner: &fakeRunner{}}
	h.dir = ho.dir
	if h.dir == "" {
		h.dir = t.TempDir()
	}
	h.log = filepath.Join(t.TempDir(), "calls.jsonl")
	t.Setenv("FAKE_CLI_LOG", h.log)
	found := ho.found
	if found == nil {
		found = map[string]bool{"claude": true, "codex": true}
	}
	var base string
	mux := http.NewServeMux()
	h.srv = httptest.NewServer(mux)
	base = h.srv.URL
	svc, err := New(Options{
		DataDir:      h.dir,
		Name:         "notes",
		Instructions: "You answer questions about the user's notes.",
		Providers:    ho.providers,
		Provider:     func() string { return ho.provider },
		Runner:       h.runner,
		Redact:       func(s string) string { return strings.ReplaceAll(s, "hunter2", "[secret:password]") },
		BaseURL:      func() string { return base },
		RunTimeout:   ho.timeout,
		LookPath: func(file string) (string, error) {
			if found[file] {
				return "/fake/bin/" + file, nil
			}
			return "", exec.ErrNotFound
		},
		SearchDirs: []string{},
		CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			return exec.CommandContext(ctx, os.Args[0], append([]string{"--fake-cli", filepath.Base(name)}, args...)...)
		},
		Logf: func(level, msg string) { t.Logf("[%s] %s", level, msg) },
	})
	if err != nil {
		t.Fatal(err)
	}
	h.svc = svc
	mux.Handle("/_mcp/", svc.Handler())
	mux.Handle("/v1/assistant/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sub := r.Header.Get("X-Test-User"); sub != "" {
			r = r.WithContext(WithIdentity(r.Context(), Identity{Sub: sub, Email: sub + "@example.com", Name: strings.ToUpper(sub), Role: "user"}))
		}
		svc.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(func() { _ = svc.Close(); h.srv.Close() })
	return h
}

func (h *harness) do(user, method, path string, body any) (int, map[string]any) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.srv.URL+path, rd)
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func (h *harness) newSession(user string, body map[string]any) string {
	h.t.Helper()
	code, out := h.do(user, "POST", "/v1/assistant/sessions", body)
	if code != 200 {
		h.t.Fatalf("create session: %d %v", code, out)
	}
	return out["id"].(string)
}

func (h *harness) send(user, sid, requestID, text string) (int, map[string]any) {
	return h.do(user, "POST", "/v1/assistant/sessions/"+sid+"/messages", map[string]any{"requestId": requestID, "text": text})
}

// waitRun polls events like FormFuel until the run ends.
func (h *harness) waitRun(user, sid, runID string) (Event, []Event) {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var all []Event
	cursor := int64(0)
	for time.Now().Before(deadline) {
		code, out := h.do(user, "GET", fmt.Sprintf("/v1/assistant/sessions/%s/events?after=%d", sid, cursor), nil)
		if code != 200 {
			h.t.Fatalf("events: %d %v", code, out)
		}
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
		if len(evs) < pageSize {
			time.Sleep(20 * time.Millisecond)
		}
	}
	h.t.Fatalf("run %s did not finish; events %+v", runID, all)
	return Event{}, nil
}

func (h *harness) calls() []fakeCall {
	h.t.Helper()
	f, err := os.Open(h.log)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []fakeCall
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var c fakeCall
		_ = json.Unmarshal(sc.Bytes(), &c)
		out = append(out, c)
	}
	return out
}

func eventTypes(evs []Event, runID string) []string {
	var out []string
	for _, e := range evs {
		if e.RunID == runID {
			out = append(out, e.Type)
		}
	}
	return out
}

func TestProvidersAndAuth(t *testing.T) {
	h := newHarness(t, harnessOpts{provider: "codex", found: map[string]bool{"claude": true}})
	if code, _ := h.do("", "GET", "/v1/assistant/providers", nil); code != 401 {
		t.Fatalf("no identity: %d", code)
	}
	code, out := h.do("amit", "GET", "/v1/assistant/providers", nil)
	if code != 200 {
		t.Fatal(code)
	}
	b, _ := json.Marshal(out)
	want := `{"providers":[{"available":true,"default":false,"id":"claude","label":"Claude Code","signedIn":true},{"available":false,"default":true,"id":"codex","label":"Codex","reason":"Not installed on this machine"}],"skills":[]}`
	if string(b) != want {
		t.Fatalf("providers\n got %s\nwant %s", b, want)
	}
	// Restricted to the manifest's providers; unknown default falls back.
	h2 := newHarness(t, harnessOpts{providers: []string{"claude"}, provider: "codex"})
	_, out = h2.do("amit", "GET", "/v1/assistant/providers", nil)
	ps := out["providers"].([]any)
	if len(ps) != 1 || ps[0].(map[string]any)["id"] != "claude" || ps[0].(map[string]any)["default"] != true {
		t.Fatalf("restricted providers: %v", ps)
	}
	if code, _ := h2.do("amit", "POST", "/v1/assistant/sessions", map[string]any{"provider": "codex"}); code != 400 {
		t.Fatalf("disallowed provider accepted: %d", code)
	}
}

func TestClaudeRunEndToEnd(t *testing.T) {
	h := newHarness(t, harnessOpts{provider: "claude"})
	sid := h.newSession("amit", map[string]any{"purpose": "general", "skills": []string{"notes"}})
	code, out := h.send("amit", sid, "req-1", "what is my wifi password?")
	if code != 202 || out["status"] != "queued" {
		t.Fatalf("send: %d %v", code, out)
	}
	runID := out["runId"].(string)
	// Same requestId -> same run, no duplicate.
	if code, again := h.send("amit", sid, "req-1", "what is my wifi password?"); code != 202 || again["runId"] != runID {
		t.Fatalf("idempotency: %d %v", code, again)
	}
	end, evs := h.waitRun("amit", sid, runID)
	if end.Type != EventCompleted {
		t.Fatalf("ended %s %v", end.Type, end.Data)
	}
	reply := end.Data["reply"].(string)
	if !strings.Contains(reply, "[secret:password]") || strings.Contains(reply, "hunter2") || !strings.Contains(reply, "for amit") {
		t.Fatalf("reply not redacted / wrong user: %q", reply)
	}
	if got := strings.Join(eventTypes(evs, runID), ","); got != "user,queued,running,progress,message,completed" {
		t.Fatalf("event types %s", got)
	}
	for _, e := range evs {
		if e.Type == EventProgress && e.Data["message"] != "Using echo_notes" {
			t.Fatalf("progress %v", e.Data)
		}
	}
	if u := h.runner.users[0]; u.Sub != "amit" || u.Email != "amit@example.com" {
		t.Fatalf("tool identity %+v", u)
	}
	calls := h.calls()
	if len(calls) != 1 {
		t.Fatalf("calls %d", len(calls))
	}
	args := calls[0].Args
	for _, flag := range [][2]string{
		{"--output-format", "stream-json"}, {"--permission-mode", "dontAsk"}, {"--tools", ""},
		{"--setting-sources", ""}, {"--allowedTools", "mcp__notes__echo_notes"},
		{"--disallowedTools", claudeDisallowed}, {"--append-system-prompt", "You answer questions about the user's notes."},
	} {
		if argValue(args, flag[0]) != flag[1] {
			t.Errorf("claude %s = %q want %q (%v)", flag[0], argValue(args, flag[0]), flag[1], args)
		}
	}
	for _, flag := range []string{"-p", "--verbose", "--strict-mcp-config", "--restricted"} {
		if !hasArg(args, flag) {
			t.Errorf("missing %s", flag)
		}
	}
	if hasArg(args, "--resume") || calls[0].Stdin != "what is my wifi password?" {
		t.Fatalf("first call: %v stdin %q", args, calls[0].Stdin)
	}
	if want := filepath.Join(h.dir, "sessions", sid, "work"); !sameDir(calls[0].Dir, want) {
		t.Fatalf("cwd %s want %s", calls[0].Dir, want)
	}
	entries, _ := os.ReadDir(filepath.Join(h.dir, "sessions", sid, "work"))
	if len(entries) != 0 {
		t.Fatalf("work dir not empty: %v", entries)
	}
	// MCP token dies with the run.
	if n := len(h.svc.tokens); n != 0 {
		t.Fatalf("%d live tokens after run", n)
	}

	// Follow-up resumes the native session.
	_, out = h.send("amit", sid, "req-2", "and the alarm code?")
	end, _ = h.waitRun("amit", sid, out["runId"].(string))
	if end.Type != EventCompleted {
		t.Fatalf("follow-up %v", end.Data)
	}
	calls = h.calls()
	if native := h.svc.sessions[sid].meta.Native["claude"]; native == "" || argValue(calls[1].Args, "--resume") != native {
		t.Fatalf("resume %q vs %v", native, calls[1].Args)
	}

	// Ownership on every route.
	for _, rq := range []struct{ method, path string }{
		{"GET", "/v1/assistant/sessions/" + sid},
		{"GET", "/v1/assistant/sessions/" + sid + "/events?after=0"},
		{"POST", "/v1/assistant/sessions/" + sid + "/messages"},
		{"DELETE", "/v1/assistant/sessions/" + sid + "/runs/" + runID},
		{"DELETE", "/v1/assistant/sessions/" + sid},
	} {
		if code, _ := h.do("mallory", rq.method, rq.path, map[string]any{"requestId": "x", "text": "hi"}); code != 404 {
			t.Errorf("%s %s as other user: %d", rq.method, rq.path, code)
		}
	}
	_, list := h.do("mallory", "GET", "/v1/assistant/sessions", nil)
	if len(list["sessions"].([]any)) != 0 {
		t.Fatal("other user sees sessions")
	}
	_, list = h.do("amit", "GET", "/v1/assistant/sessions", nil)
	s0 := list["sessions"].([]any)[0].(map[string]any)
	if s0["id"] != sid || s0["provider"] != "claude" || s0["purpose"] != "general" || s0["title"] != "what is my wifi password?" {
		t.Fatalf("session list %v", s0)
	}
	if code, _ := h.do("amit", "DELETE", "/v1/assistant/sessions/"+sid, nil); code != 200 {
		t.Fatal("delete failed")
	}
	if _, err := os.Stat(filepath.Join(h.dir, "sessions", sid)); !os.IsNotExist(err) {
		t.Fatal("session dir remains")
	}
}

func sameDir(a, b string) bool {
	ra, _ := filepath.EvalSymlinks(a)
	rb, _ := filepath.EvalSymlinks(b)
	return ra == rb
}

func TestCodexRunAndResume(t *testing.T) {
	h := newHarness(t, harnessOpts{provider: "codex"})
	sid := h.newSession("amit", nil)
	_, out := h.send("amit", sid, "r1", "find notes")
	end, evs := h.waitRun("amit", sid, out["runId"].(string))
	if end.Type != EventCompleted || !strings.Contains(end.Data["reply"].(string), "[secret:password]") {
		t.Fatalf("codex run %v", end.Data)
	}
	if got := strings.Join(eventTypes(evs, out["runId"].(string)), ","); got != "user,queued,running,progress,message,completed" {
		t.Fatalf("types %s", got)
	}
	_, out = h.send("amit", sid, "r2", "more")
	if end, _ = h.waitRun("amit", sid, out["runId"].(string)); end.Type != EventCompleted {
		t.Fatal(end.Data)
	}
	calls := h.calls()
	first, second := calls[0].Args, calls[1].Args
	if first[0] != "-a" || first[1] != "never" || first[2] != "exec" || first[3] == "resume" || argValue(first, "--sandbox") != "read-only" {
		t.Fatalf("codex args %v", first)
	}
	joined := strings.Join(first, " ")
	for _, want := range []string{"--json", "--skip-git-repo-check", "--ignore-user-config",
		"--disable apps", "--disable shell_tool", "--disable unified_exec", "--disable multi_agent", "--disable view_image",
		`mcp_servers.notes.default_tools_approval_mode="approve"`, `mcp_servers.notes.enabled_tools=["echo_notes"]`,
		`web_search="disabled"`, `developer_instructions="You answer questions about the user's notes."`} {
		if !strings.Contains(joined, want) {
			t.Errorf("codex args lack %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "js_repl") || strings.Contains(joined, "browser_use") {
		t.Errorf("disabled a feature the CLI does not list: %s", joined)
	}
	native := h.svc.sessions[sid].meta.Native["codex"]
	if second[2] != "exec" || second[3] != "resume" || second[len(second)-2] != native || second[len(second)-1] != "-" || hasArg(second, "--sandbox") {
		t.Fatalf("resume args %v (native %s)", second, native)
	}
}

func TestProviderFailureAndToolError(t *testing.T) {
	for _, p := range []string{"claude", "codex"} {
		h := newHarness(t, harnessOpts{provider: p})
		sid := h.newSession("amit", nil)
		_, out := h.send("amit", sid, "r1", "please FAIL")
		end, _ := h.waitRun("amit", sid, out["runId"].(string))
		if end.Type != EventFailed || !strings.Contains(end.Data["error"].(string), map[string]string{"claude": "model overloaded", "codex": "usage limit"}[p]) {
			t.Fatalf("%s: %s %v", p, end.Type, end.Data)
		}
		// A tool error becomes an isError tool result, not a failed run.
		_, out = h.send("amit", sid, "r2", "TOOLERR")
		end, _ = h.waitRun("amit", sid, out["runId"].(string))
		if end.Type != EventCompleted || !strings.Contains(end.Data["reply"].(string), "sandbox exploded") {
			t.Fatalf("%s tool error: %v", p, end.Data)
		}
	}
}

func TestConflictCancelAndProcessGroup(t *testing.T) {
	h := newHarness(t, harnessOpts{provider: "claude"})
	sid := h.newSession("amit", nil)
	_, out := h.send("amit", sid, "r1", "HANG please")
	runID := out["runId"].(string)
	waitFor(t, func() bool { _, err := os.Stat(h.log + ".pid"); return err == nil || runtime.GOOS == "windows" })
	if code, out := h.send("amit", sid, "r2", "another"); code != 409 {
		t.Fatalf("second message: %d %v", code, out)
	}
	if code, _ := h.do("amit", "DELETE", "/v1/assistant/sessions/"+sid, nil); code != 409 {
		t.Fatalf("delete during run: %d", code)
	}
	if code, out := h.do("amit", "GET", "/v1/assistant/sessions/"+sid, nil); code != 200 || out["activeRunId"] != runID {
		t.Fatalf("session view %v", out)
	}
	if code, _ := h.do("amit", "DELETE", "/v1/assistant/sessions/"+sid+"/runs/"+runID, nil); code != 200 {
		t.Fatal("cancel failed")
	}
	end, _ := h.waitRun("amit", sid, runID)
	if end.Type != EventCancelled || end.Data["error"] != "Stopped." {
		t.Fatalf("cancel: %s %v", end.Type, end.Data)
	}
	if runtime.GOOS != "windows" {
		raw, _ := os.ReadFile(h.log + ".pid")
		pid, _ := strconv.Atoi(string(raw))
		waitFor(t, func() bool { return processGone(pid) })
	}
	if code, _ := h.do("amit", "DELETE", "/v1/assistant/sessions/"+sid+"/runs/nope", nil); code != 404 {
		t.Fatal("unknown run cancel")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRedirect(t *testing.T) {
	h := newHarness(t, harnessOpts{provider: "claude"})
	sid := h.newSession("amit", nil)
	_, out := h.send("amit", sid, "r1", "HANG please")
	first := out["runId"].(string)
	waitFor(t, func() bool { return len(h.calls()) == 1 })
	code, out := h.do("amit", "POST", "/v1/assistant/sessions/"+sid+"/redirect", map[string]any{"requestId": "r2", "text": "actually this"})
	if code != 202 {
		t.Fatalf("redirect %d %v", code, out)
	}
	end, _ := h.waitRun("amit", sid, first)
	if end.Type != EventCancelled || end.Data["error"] != "redirect" {
		t.Fatalf("first run: %v", end)
	}
	end, _ = h.waitRun("amit", sid, out["runId"].(string))
	if end.Type != EventCompleted {
		t.Fatalf("redirected run %v", end.Data)
	}
}

func TestDeadline(t *testing.T) {
	h := newHarness(t, harnessOpts{provider: "codex", timeout: 500 * time.Millisecond})
	sid := h.newSession("amit", nil)
	_, out := h.send("amit", sid, "r1", "HANG")
	end, _ := h.waitRun("amit", sid, out["runId"].(string))
	if end.Type != EventFailed || !strings.Contains(end.Data["error"].(string), "did not finish within") {
		t.Fatalf("deadline: %v", end)
	}
}

func TestLostNativeSessionStartsFreshWithContext(t *testing.T) {
	for _, p := range []string{"claude", "codex"} {
		h := newHarness(t, harnessOpts{provider: p})
		sid := h.newSession("amit", nil)
		_, out := h.send("amit", sid, "r1", "first question")
		h.waitRun("amit", sid, out["runId"].(string))
		_, out = h.send("amit", sid, "r2", "LOSTSESSION follow-up")
		end, _ := h.waitRun("amit", sid, out["runId"].(string))
		if end.Type != EventCompleted {
			t.Fatalf("%s: %v", p, end.Data)
		}
		calls := h.calls()
		if len(calls) != 3 {
			t.Fatalf("%s calls %d", p, len(calls))
		}
		retry := calls[2]
		if hasArg(retry.Args, "--resume") || hasArg(retry.Args, "resume") || !strings.Contains(retry.Stdin, "Our conversation so far") || !strings.Contains(retry.Stdin, "first question") {
			t.Fatalf("%s retry %v stdin %q", p, retry.Args, retry.Stdin)
		}
	}
}

func TestRestartMarksInterruptedRunsFailed(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, harnessOpts{provider: "claude", dir: dir})
	sid := h.newSession("amit", nil)
	_, out := h.send("amit", sid, "r1", "first")
	h.waitRun("amit", sid, out["runId"].(string))
	// Simulate a crash mid-run: events recorded, process gone.
	h.svc.mu.Lock()
	sess := h.svc.sessions[sid]
	_, _ = h.svc.appendEvent(sess, "deadrun", EventUser, map[string]any{"text": "x"})
	_, _ = h.svc.appendEvent(sess, "deadrun", EventRunning, nil)
	h.svc.mu.Unlock()

	h2 := newHarness(t, harnessOpts{provider: "claude", dir: dir})
	sess2 := h2.svc.sessions[sid]
	if sess2 == nil || sess2.meta.Native["claude"] == "" {
		t.Fatal("session not reloaded")
	}
	last := sess2.events[len(sess2.events)-1]
	if last.RunID != "deadrun" || last.Type != EventFailed {
		t.Fatalf("last event %+v", last)
	}
	// Idempotency survives restarts.
	if code, again := h2.send("amit", sid, "r1", "first"); code != 202 || again["runId"] != out["runId"] || again["status"] != "completed" {
		t.Fatalf("idempotent after restart: %v", again)
	}
}

func TestEventsPaging(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	sid := h.newSession("amit", nil)
	h.svc.mu.Lock()
	for i := 0; i < 250; i++ {
		_, _ = h.svc.appendEvent(h.svc.sessions[sid], "r", EventProgress, map[string]any{"i": i})
	}
	h.svc.mu.Unlock()
	_, out := h.do("amit", "GET", "/v1/assistant/sessions/"+sid+"/events?after=0", nil)
	if n := len(out["events"].([]any)); n != 100 || out["next"].(float64) != 100 {
		t.Fatalf("page 1: %d next %v", n, out["next"])
	}
	_, out = h.do("amit", "GET", "/v1/assistant/sessions/"+sid+"/events?after=200", nil)
	if n := len(out["events"].([]any)); n != 50 || out["next"].(float64) != 250 {
		t.Fatalf("page 3: %d next %v", n, out["next"])
	}
	_, out = h.do("amit", "GET", "/v1/assistant/sessions/"+sid+"/events?after=250", nil)
	if n := len(out["events"].([]any)); n != 0 || out["next"].(float64) != 250 {
		t.Fatalf("empty page: %d next %v", n, out["next"])
	}
	if code, _ := h.do("amit", "GET", "/v1/assistant/sessions/"+sid+"/events?after=x", nil); code != 400 {
		t.Fatal("bad after accepted")
	}
}

func TestMCPEndpoint(t *testing.T) {
	h := newHarness(t, harnessOpts{provider: "claude"})
	sid := h.newSession("amit", nil)
	_, out := h.send("amit", sid, "r1", "HANG")
	runID := out["runId"].(string)
	var token string
	waitFor(t, func() bool {
		h.svc.mu.Lock()
		defer h.svc.mu.Unlock()
		for tk := range h.svc.tokens {
			token = tk
		}
		return token != ""
	})
	url := h.srv.URL + "/_mcp/" + token
	res, err := mcpCall(url, 1, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
	if err != nil || res["result"].(map[string]any)["protocolVersion"] != "2025-03-26" {
		t.Fatalf("initialize %v %v", res, err)
	}
	res, _ = mcpCall(url, 1, "initialize", map[string]any{"protocolVersion": "1999-01-01"})
	if res["result"].(map[string]any)["protocolVersion"] != mcpDefaultVersion {
		t.Fatalf("version fallback %v", res)
	}
	if _, err := mcpCall(url, 0, "notifications/initialized", nil); err != nil {
		t.Fatal(err)
	}
	if res, _ = mcpCall(url, 2, "ping", nil); res["result"] == nil {
		t.Fatalf("ping %v", res)
	}
	res, _ = mcpCall(url, 3, "tools/list", nil)
	tools := res["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["inputSchema"].(map[string]any)["type"] != "object" {
		t.Fatalf("tools %v", tools)
	}
	res, _ = mcpCall(url, 4, "tools/call", map[string]any{"name": "echo_notes", "arguments": map[string]any{"query": "x"}})
	content := res["result"].(map[string]any)["content"].([]any)[0].(map[string]any)
	if content["type"] != "text" || !strings.Contains(content["text"].(string), "[secret:password]") || res["result"].(map[string]any)["isError"] != false {
		t.Fatalf("tools/call %v", res)
	}
	if res, _ = mcpCall(url, 5, "tools/call", map[string]any{"name": "rm_rf"}); res["error"] == nil {
		t.Fatalf("unknown tool %v", res)
	}
	if res, _ = mcpCall(url, 6, "resources/list", nil); res["error"].(map[string]any)["code"].(float64) != -32601 {
		t.Fatalf("unknown method %v", res)
	}
	// Batch.
	rb, _ := http.Post(url, "application/json", strings.NewReader(`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/x"}]`))
	var batch []map[string]any
	_ = json.NewDecoder(rb.Body).Decode(&batch)
	rb.Body.Close()
	if len(batch) != 1 {
		t.Fatalf("batch %v", batch)
	}
	// Browser origin, GET, unknown token.
	req, _ := http.NewRequest("POST", url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Origin", "https://evil.example")
	if r, _ := http.DefaultClient.Do(req); r.StatusCode != 403 {
		t.Fatalf("origin: %d", r.StatusCode)
	}
	if r, _ := http.Get(url); r.StatusCode != 405 {
		t.Fatalf("GET: %d", r.StatusCode)
	}
	if _, err := mcpCall(h.srv.URL+"/_mcp/wrong", 1, "ping", nil); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("wrong token: %v", err)
	}
	// Identity of tool calls is the session owner who sent the message.
	if u := h.runner.users[len(h.runner.users)-1]; u.Sub != "amit" {
		t.Fatalf("identity %+v", u)
	}
	h.do("amit", "DELETE", "/v1/assistant/sessions/"+sid+"/runs/"+runID, nil)
	h.waitRun("amit", sid, runID)
	if _, err := mcpCall(url, 1, "ping", nil); err == nil {
		t.Fatal("token still valid after run")
	}
}

func TestValidation(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	sid := h.newSession("amit", nil)
	for _, body := range []map[string]any{{"text": "hi"}, {"requestId": "r"}, {"requestId": "r", "text": "hi", "provider": "gpt"}} {
		if code, _ := h.do("amit", "POST", "/v1/assistant/sessions/"+sid+"/messages", body); code != 400 {
			t.Errorf("%v accepted: %d", body, code)
		}
	}
	if code, _ := h.do("amit", "POST", "/v1/assistant/sessions/"+sid+"/messages", map[string]any{"requestId": "r", "text": strings.Repeat("x", maxTextRunes+1)}); code != 413 {
		t.Errorf("long text: %d", code)
	}
	if code, _ := h.do("amit", "GET", "/v1/assistant/nope", nil); code != 404 {
		t.Errorf("unknown route: %d", code)
	}
	if _, err := New(Options{}); err == nil {
		t.Error("New without DataDir")
	}
}

func TestCloseFailsActiveRuns(t *testing.T) {
	h := newHarness(t, harnessOpts{provider: "claude"})
	sid := h.newSession("amit", nil)
	_, out := h.send("amit", sid, "r1", "HANG")
	waitFor(t, func() bool { return len(h.calls()) == 1 })
	_ = h.svc.Close()
	sess := h.svc.sessions[sid]
	last := sess.events[len(sess.events)-1]
	if last.RunID != out["runId"] || last.Type != EventFailed {
		t.Fatalf("after close %+v", last)
	}
	if code, _ := h.send("amit", sid, "r2", "x"); code != 503 {
		t.Fatalf("send after close %d", code)
	}
}

func TestCarryOverBound(t *testing.T) {
	var hist []turn
	for i := 0; i < 50; i++ {
		hist = append(hist, turn{fmt.Sprintf("q%d %s", i, strings.Repeat("a", 500)), "reply"})
	}
	got := carryOver(hist, "new")
	if len(got) > 15500 || !strings.Contains(got, "q49") || strings.Contains(got, "q0 ") || !strings.HasSuffix(got, "My new message:\nnew") {
		t.Fatalf("carry over len %d", len(got))
	}
	if carryOver(nil, "x") != "x" {
		t.Fatal("empty history")
	}
}
