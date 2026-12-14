package assistant

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

var providerLabels = map[string]string{ProviderClaude: "Claude Code", ProviderCodex: "Codex"}

// Claude built-in tools that must never run (belt and braces next to
// --tools "" and --restricted).
const claudeDisallowed = "Bash,Edit,Write,Read,Glob,Grep,WebFetch,WebSearch,Task,NotebookEdit"

// Codex features that give the agent capabilities beyond the MCP tools.
// Only features the installed CLI lists are disabled: unknown names are a
// fatal CLI error.
var codexDisableWanted = []string{"shell_tool", "unified_exec", "apps", "multi_agent", "browser_use",
	"browser_use_external", "computer_use", "image_generation", "plugins", "view_image", "in_app_browser"}

// Proven on older Codex versions (FormFuel server) when `features list` fails.
var codexDisableFallback = []string{"shell_tool", "unified_exec", "apps", "multi_agent"}

type probeResult struct {
	path      string
	found     bool
	signedIn  *bool
	reason    string
	features  map[string]bool // codex: disable-able feature names
	checkedAt time.Time
}

type probeCache struct {
	mu      sync.Mutex
	results map[string]probeResult
}

const probeTTL = time.Minute

func (s *Service) defaultProvider() string {
	if p := s.opts.Provider(); contains(s.allowed, p) {
		return p
	}
	return s.allowed[0]
}

func (s *Service) providerList(ctx context.Context) []map[string]any {
	def := s.defaultProvider()
	out := make([]map[string]any, len(s.allowed))
	var wg sync.WaitGroup
	for i, id := range s.allowed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := s.probe(ctx, id)
			entry := map[string]any{
				"id":        id,
				"label":     providerLabels[id],
				"available": p.found && (p.signedIn == nil || *p.signedIn),
				"default":   id == def,
			}
			if p.signedIn != nil {
				entry["signedIn"] = *p.signedIn
			}
			if p.reason != "" {
				entry["reason"] = p.reason
			}
			out[i] = entry
		}()
	}
	wg.Wait()
	return out
}

func (s *Service) probe(ctx context.Context, provider string) probeResult {
	s.probes.mu.Lock()
	defer s.probes.mu.Unlock()
	if p, ok := s.probes.results[provider]; ok && s.opts.Now().Sub(p.checkedAt) < probeTTL {
		return p
	}
	p := probeResult{checkedAt: s.opts.Now()}
	path, err := s.resolve(provider)
	if err != nil {
		p.reason = "Not installed on this machine"
	} else {
		p.path, p.found = path, true
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		signedIn, known := s.checkSignIn(pctx, provider, path)
		if known {
			p.signedIn = &signedIn
			if !signedIn {
				p.reason = "Not signed in on this machine"
			}
		}
		if provider == ProviderCodex {
			p.features = s.codexFeatures(pctx, path)
		}
		cancel()
	}
	if s.probes.results == nil {
		s.probes.results = map[string]probeResult{}
	}
	s.probes.results[provider] = p
	return p
}

func (s *Service) checkSignIn(ctx context.Context, provider, path string) (signedIn, known bool) {
	args := []string{"login", "status"}
	if provider == ProviderClaude {
		args = []string{"auth", "status"}
	}
	cmd := s.opts.CommandContext(ctx, path, args...)
	cmd.Env = providerEnv(path, s.searchDirs())
	configureCommand(cmd)
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return false, false
	}
	if provider == ProviderClaude {
		var st struct {
			LoggedIn *bool `json:"loggedIn"`
		}
		if json.Unmarshal(out, &st) == nil && st.LoggedIn != nil {
			return *st.LoggedIn, true
		}
	}
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) {
		return false, true
	}
	return err == nil, err == nil
}

func (s *Service) codexFeatures(ctx context.Context, path string) map[string]bool {
	cmd := s.opts.CommandContext(ctx, path, "features", "list")
	cmd.Env = providerEnv(path, s.searchDirs())
	configureCommand(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	feats := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[1] != "removed" {
			feats[f[0]] = true
		}
	}
	return feats
}

// resolve finds a provider binary on PATH or in common install locations
// (services often run with a minimal PATH).
func (s *Service) resolve(provider string) (string, error) {
	if p, err := s.opts.LookPath(provider); err == nil {
		return p, nil
	}
	names := []string{provider}
	if runtime.GOOS == "windows" {
		names = []string{provider + ".exe", provider + ".cmd", provider + ".bat"}
	}
	for _, dir := range s.searchDirs() {
		for _, n := range names {
			p := filepath.Join(dir, n)
			if st, err := os.Stat(p); err == nil && !st.IsDir() && (runtime.GOOS == "windows" || st.Mode()&0o111 != 0) {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("%s is not installed on this machine", provider)
}

func (s *Service) searchDirs() []string {
	if s.opts.SearchDirs != nil {
		return s.opts.SearchDirs
	}
	return defaultSearchDirs()
}

func defaultSearchDirs() []string {
	home, _ := os.UserHomeDir()
	var dirs []string
	add := func(parts ...string) {
		for _, p := range parts {
			if p == "" {
				return
			}
		}
		dirs = append(dirs, filepath.Join(parts...))
	}
	if runtime.GOOS == "windows" {
		local, appdata := os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA")
		add(home, ".local", "bin")
		add(appdata, "npm")
		add(local, "Microsoft", "WinGet", "Links")
		add(local, "Programs", "claude")
		add(local, "Programs", "codex")
		add(local, "AnthropicClaude")
		add(home, ".bun", "bin")
		add(local, "Volta", "bin")
		return dirs
	}
	add(home, ".local", "bin")
	add(home, ".claude", "local")
	add("/opt/homebrew/bin")
	add("/usr/local/bin")
	add(home, ".npm-global", "bin")
	add(home, ".bun", "bin")
	add(home, ".volta", "bin")
	add(home, ".cargo", "bin")
	add("/usr/bin")
	return dirs
}

// providerEnv inherits the environment and puts the binary's directory and
// the common install dirs on PATH (npm shims need node next to them).
func providerEnv(bin string, dirs []string) []string {
	env := os.Environ()
	extra := append([]string{filepath.Dir(bin)}, dirs...)
	key := "PATH"
	for i, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "PATH") {
			key = k
			env[i] = k + "=" + strings.Join(append(extra, v), string(os.PathListSeparator))
			return env
		}
	}
	return append(env, key+"="+strings.Join(extra, string(os.PathListSeparator)))
}

// ---------------------------------------------------------------------------
// One CLI turn.

func (s *Service) toolNames(r *run) []string {
	var names []string
	for _, t := range s.toolsFor(r) {
		names = append(names, t.Name)
	}
	return names
}

func (s *Service) claudeArgs(r *run, mcpPath, native string) []string {
	args := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "dontAsk", "--tools", "", "--restricted", "--setting-sources", "",
		"--strict-mcp-config", "--mcp-config", mcpPath}
	var allowed []string
	for _, n := range s.toolNames(r) {
		allowed = append(allowed, "mcp__"+s.name+"__"+n)
	}
	if len(allowed) > 0 {
		args = append(args, "--allowedTools", strings.Join(allowed, ","))
	}
	args = append(args, "--disallowedTools", claudeDisallowed)
	if r.instructions != "" {
		args = append(args, "--append-system-prompt", r.instructions)
	}
	if native != "" {
		args = append(args, "--resume", native)
	}
	return args
}

func tomlString(v string) string {
	b, _ := json.Marshal(v) // JSON string escapes are valid TOML basic strings
	return string(b)
}

func (s *Service) codexArgs(r *run, ctx context.Context, mcpURL, lastMsgPath, native string, extra []string) []string {
	args := []string{"-a", "never", "exec"}
	if native != "" {
		args = append(args, "resume")
	}
	args = append(args, "--json", "--skip-git-repo-check", "--ignore-user-config", "--ignore-rules")
	if native == "" {
		args = append(args, "--sandbox", "read-only")
	} else {
		args = append(args, "-c", `sandbox_mode="read-only"`)
	}
	disable := codexDisableFallback
	if feats := s.probe(ctx, ProviderCodex).features; feats != nil {
		disable = nil
		for _, f := range codexDisableWanted {
			if feats[f] {
				disable = append(disable, f)
			}
		}
	}
	for _, f := range disable {
		args = append(args, "--disable", f)
	}
	names := s.toolNames(r)
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = tomlString(n)
	}
	pre := "mcp_servers." + s.name + "."
	args = append(args,
		"-c", `web_search="disabled"`,
		"-c", pre+"url="+tomlString(mcpURL),
		"-c", pre+`default_tools_approval_mode="approve"`,
		"-c", pre+"enabled_tools=["+strings.Join(quoted, ",")+"]",
		"-c", pre+"tool_timeout_sec=120",
	)
	if r.instructions != "" {
		args = append(args, "-c", "developer_instructions="+tomlString(r.instructions))
	}
	args = append(args, extra...)
	args = append(args, "-o", lastMsgPath)
	if native != "" {
		args = append(args, native)
	}
	return append(args, "-")
}

// streamState accumulates what a provider's JSONL stream reports.
type streamState struct {
	native      string
	reply       string
	lastMessage string
	providerErr string
}

func (s *Service) runCLI(sess *session, r *run, prompt, native string) (string, error) {
	path, err := s.resolve(r.provider)
	if err != nil {
		return "", err
	}
	runDir := filepath.Join(s.opts.DataDir, "runs", r.id)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return "", err
	}
	defer os.RemoveAll(runDir)
	mcpURL := strings.TrimRight(s.opts.BaseURL(), "/") + "/_mcp/" + r.token
	lastMsgPath := filepath.Join(runDir, "last-message.txt")
	extra, prompt, err := s.turnArgs(r, runDir, prompt)
	if err != nil {
		return "", err
	}
	var args []string
	switch r.provider {
	case ProviderClaude:
		cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{s.name: map[string]any{"type": "http", "url": mcpURL}}})
		mcpPath := filepath.Join(runDir, "mcp.json")
		if err := os.WriteFile(mcpPath, cfg, 0o600); err != nil {
			return "", err
		}
		args = append(s.claudeArgs(r, mcpPath, native), extra...)
	case ProviderCodex:
		args = s.codexArgs(r, r.ctx, mcpURL, lastMsgPath, native, extra)
	default:
		return "", fmt.Errorf("unsupported provider %q", r.provider)
	}
	cmd := s.opts.CommandContext(r.ctx, path, args...)
	cmd.Dir = filepath.Join(sess.dir, "work")
	_ = os.MkdirAll(cmd.Dir, 0o700)
	cmd.Env = providerEnv(path, s.searchDirs())
	cmd.Stdin = strings.NewReader(prompt) // stdin: no argv length limit or option parsing
	configureCommand(cmd)
	configureProcessTree(cmd)
	cmd.WaitDelay = 5 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	stderr := &tailBuffer{max: 8 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("could not start %s: %w", r.provider, err)
	}
	st := &streamState{}
	s.readStream(sess, r, stdout, st)
	waitErr := cmd.Wait()
	if cause := context.Cause(r.ctx); cause != nil {
		return "", cause
	}
	if waitErr != nil && native != "" && sessionMissing(stderr.String()+" "+st.providerErr) {
		return "", errSessionMissing
	}
	if st.providerErr != "" {
		return "", errors.New(providerLabels[r.provider] + ": " + truncate(st.providerErr, 500))
	}
	if waitErr != nil {
		return "", fmt.Errorf("%s exited (%v): %s", providerLabels[r.provider], waitErr, truncate(lastLines(stderr.String(), 3), 500))
	}
	reply := st.reply
	if reply == "" {
		reply = st.lastMessage
	}
	if reply == "" && r.provider == ProviderCodex {
		if b, err := os.ReadFile(lastMsgPath); err == nil {
			reply = strings.TrimSpace(string(b))
		}
	}
	if reply == "" {
		return "", errors.New(providerLabels[r.provider] + " returned no answer")
	}
	if len(r.plan.Schema) > 0 && !json.Valid([]byte(reply)) {
		return "", errors.New("provider returned invalid structured output")
	}
	return reply, nil
}

func sessionMissing(msg string) bool {
	m := strings.ToLower(msg)
	for _, p := range []string{"no session found", "session not found", "could not find session", "unknown session",
		"no conversation found", "no rollout found", "thread not found"} {
		if strings.Contains(m, p) {
			return true
		}
	}
	return false
}

func (s *Service) readStream(sess *session, r *run, stdout io.Reader, st *streamState) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		kind, _ := ev["type"].(string)
		if r.provider == ProviderClaude {
			s.claudeEvent(sess, r, kind, ev, st)
		} else {
			s.codexEvent(sess, r, kind, ev, st)
		}
	}
	// Drain the rest so the process never blocks on a full pipe.
	_, _ = io.Copy(io.Discard, stdout)
}

func (s *Service) noteNative(sess *session, r *run, st *streamState, id string) {
	if r.plan.Ephemeral {
		return
	}
	if id != "" && id != st.native {
		st.native = id
		s.setNative(sess, r.provider, id)
	}
}

func (s *Service) toolProgress(sess *session, r *run, tool string) {
	tool = strings.TrimPrefix(tool, "mcp__"+s.name+"__")
	s.mu.Lock()
	r.tools = append(r.tools, tool)
	s.mu.Unlock()
	s.event(sess, r, EventProgress, map[string]any{"message": "Using " + tool, "tool": tool})
}

func (s *Service) claudeEvent(sess *session, r *run, kind string, ev map[string]any, st *streamState) {
	id, _ := ev["session_id"].(string)
	s.noteNative(sess, r, st, id)
	switch kind {
	case "system":
		if tools, ok := ev["tools"].([]any); ok {
			s.logf("debug", fmt.Sprintf("assistant: claude tools %v", tools))
		}
		if servers, ok := ev["mcp_servers"].([]any); ok {
			for _, raw := range servers {
				srv, _ := raw.(map[string]any)
				if srv["name"] == s.name && srv["status"] != "connected" {
					s.logf("warn", fmt.Sprintf("assistant: claude reports MCP server %s status %v", s.name, srv["status"]))
				}
			}
		}
	case "assistant":
		msg, _ := ev["message"].(map[string]any)
		blocks, _ := msg["content"].([]any)
		for _, raw := range blocks {
			block, _ := raw.(map[string]any)
			switch block["type"] {
			case "tool_use":
				name, _ := block["name"].(string)
				s.toolProgress(sess, r, name)
			case "text":
				if text, _ := block["text"].(string); strings.TrimSpace(text) != "" {
					st.lastMessage = text
					s.event(sess, r, EventMessage, map[string]any{"text": text})
				}
			}
		}
	case "result":
		result, _ := ev["result"].(string)
		subtype, _ := ev["subtype"].(string)
		if ev["is_error"] == true || (subtype != "" && subtype != "success") {
			if result == "" {
				result = subtype
			}
			st.providerErr = result
			return
		}
		if value, ok := ev["structured_output"]; ok && len(r.plan.Schema) > 0 {
			b, _ := json.Marshal(value)
			result = string(b)
		}
		st.reply = result
	}
}

func (s *Service) codexEvent(sess *session, r *run, kind string, ev map[string]any, st *streamState) {
	if id, _ := ev["thread_id"].(string); id != "" {
		s.noteNative(sess, r, st, id)
	}
	item, _ := ev["item"].(map[string]any)
	itemType, _ := item["type"].(string)
	switch {
	case kind == "item.started" && itemType == "mcp_tool_call":
		tool, _ := item["tool"].(string)
		s.toolProgress(sess, r, tool)
	case kind == "item.completed" && itemType == "agent_message":
		if text, _ := item["text"].(string); strings.TrimSpace(text) != "" {
			st.lastMessage = text
			s.event(sess, r, EventMessage, map[string]any{"text": text})
		}
	case kind == "turn.failed":
		errObj, _ := ev["error"].(map[string]any)
		msg, _ := errObj["message"].(string)
		if msg == "" {
			msg = "turn failed"
		}
		st.providerErr = msg
	case kind == "error":
		if msg, _ := ev["message"].(string); msg != "" {
			st.providerErr = msg
		}
	}
}

// tailBuffer keeps the last max bytes written.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
