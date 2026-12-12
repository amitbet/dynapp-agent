package assistant

// The test binary doubles as fake `claude` and `codex` CLIs: the
// CommandContext seam re-executes it with "--fake-cli <provider> <args...>".
// The fakes behave like the real CLIs' JSONL streams and really call the
// service's MCP endpoint. Prompt keywords select behaviour:
//   HANG         block until killed (spawns a grandchild on Unix)
//   FAIL         report a provider error
//   LOSTSESSION  pretend a resumed native session no longer exists

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "--fake-cli" {
		os.Exit(fakeCLI(os.Args[2], os.Args[3:]))
	}
	os.Exit(m.Run())
}

type fakeCall struct {
	Provider string   `json:"provider"`
	Args     []string `json:"args"`
	Stdin    string   `json:"stdin"`
	Dir      string   `json:"dir"`
}

func logCall(c fakeCall) {
	path := os.Getenv("FAKE_CLI_LOG")
	if path == "" {
		return
	}
	b, _ := json.Marshal(c)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.Write(append(b, '\n'))
		f.Close()
	}
}

func emit(v any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

func argValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func hasArg(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

// mcpCall performs one JSON-RPC request against the MCP endpoint.
func mcpCall(url string, id int, method string, params any) (map[string]any, error) {
	req := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		req["params"] = params
	}
	if id > 0 {
		req["id"] = id
	}
	b, _ := json.Marshal(req)
	res, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if id == 0 {
		if res.StatusCode != http.StatusAccepted {
			return nil, fmt.Errorf("notification status %d", res.StatusCode)
		}
		return nil, nil
	}
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("mcp status %d: %s", res.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// useTool runs initialize, tools/list and tools/call echo_notes like a CLI.
func useTool(url, query string) (string, error) {
	if _, err := mcpCall(url, 1, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "fake", "version": "1"}}); err != nil {
		return "", err
	}
	if _, err := mcpCall(url, 0, "notifications/initialized", nil); err != nil {
		return "", err
	}
	list, err := mcpCall(url, 2, "tools/list", map[string]any{})
	if err != nil {
		return "", err
	}
	if !strings.Contains(fmt.Sprint(list), "echo_notes") {
		return "", fmt.Errorf("tools/list lacks echo_notes: %v", list)
	}
	res, err := mcpCall(url, 3, "tools/call", map[string]any{"name": "echo_notes", "arguments": map[string]any{"query": query}})
	if err != nil {
		return "", err
	}
	result, _ := res["result"].(map[string]any)
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		return "", fmt.Errorf("no content: %v", res)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	return text, nil
}

func hang() int {
	if runtime.GOOS != "windows" {
		child := exec.Command("sleep", "60")
		if child.Start() == nil {
			if p := os.Getenv("FAKE_CLI_LOG"); p != "" {
				_ = os.WriteFile(p+".pid", []byte(strconv.Itoa(child.Process.Pid)), 0o600)
			}
		}
	}
	time.Sleep(time.Minute)
	return 0
}

func fakeCLI(provider string, args []string) int {
	if provider == "claude" && len(args) >= 2 && args[0] == "auth" {
		fmt.Println(`{"loggedIn": true, "authMethod": "claude.ai"}`)
		return 0
	}
	if provider == "codex" && len(args) >= 2 && args[0] == "login" {
		fmt.Println("Logged in using ChatGPT")
		return 0
	}
	if provider == "codex" && len(args) >= 2 && args[0] == "features" {
		fmt.Println("apps                stable   true\nshell_tool          stable   true\nunified_exec        stable   true\nmulti_agent         deprecated true\njs_repl             removed  false\nview_image          stable   true")
		return 0
	}
	stdin, _ := io.ReadAll(os.Stdin)
	prompt := string(stdin)
	dir, _ := os.Getwd()
	logCall(fakeCall{Provider: provider, Args: args, Stdin: prompt, Dir: dir})
	switch provider {
	case "claude":
		return fakeClaude(args, prompt)
	case "codex":
		return fakeCodex(args, prompt)
	}
	return 2
}

func fakeClaude(args []string, prompt string) int {
	resume := argValue(args, "--resume")
	if resume != "" && strings.Contains(prompt, "LOSTSESSION") {
		fmt.Fprintln(os.Stderr, "No conversation found with session ID: "+resume)
		return 1
	}
	sid := resume
	if sid == "" {
		sid = fmt.Sprintf("claude-%d", time.Now().UnixNano())
	}
	raw, err := os.ReadFile(argValue(args, "--mcp-config"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "no mcp config")
		return 1
	}
	var cfg struct {
		MCPServers map[string]struct{ Type, URL string } `json:"mcpServers"`
	}
	_ = json.Unmarshal(raw, &cfg)
	var name, url string
	for n, s := range cfg.MCPServers {
		name, url = n, s.URL
	}
	emit(map[string]any{"type": "system", "subtype": "init", "session_id": sid, "mcp_servers": []any{map[string]any{"name": name, "status": "connected"}}})
	if strings.Contains(prompt, "HANG") {
		return hang()
	}
	if strings.Contains(prompt, "FAIL") {
		emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": "model overloaded", "session_id": sid})
		return 1
	}
	emit(map[string]any{"type": "assistant", "session_id": sid, "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": "t1", "name": "mcp__" + name + "__echo_notes", "input": map[string]any{"query": prompt}}}}})
	text, err := useTool(url, prompt)
	if err != nil {
		emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "result": err.Error(), "session_id": sid})
		return 1
	}
	emit(map[string]any{"type": "assistant", "session_id": sid, "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "Looking at your notes."}}}})
	emit(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": "echo: " + text, "session_id": sid})
	return 0
}

func fakeCodex(args []string, prompt string) int {
	var url, thread string
	for i, a := range args {
		if a == "-c" && i+1 < len(args) && strings.Contains(args[i+1], ".url=") {
			_, v, _ := strings.Cut(args[i+1], "=")
			_ = json.Unmarshal([]byte(v), &url)
		}
	}
	if hasArg(args, "resume") && len(args) >= 2 {
		thread = args[len(args)-2]
		if strings.Contains(prompt, "LOSTSESSION") {
			fmt.Fprintln(os.Stderr, "Error: thread not found: "+thread)
			return 1
		}
	} else {
		thread = fmt.Sprintf("codex-%d", time.Now().UnixNano())
	}
	emit(map[string]any{"type": "thread.started", "thread_id": thread})
	emit(map[string]any{"type": "turn.started"})
	if strings.Contains(prompt, "HANG") {
		return hang()
	}
	if strings.Contains(prompt, "FAIL") {
		emit(map[string]any{"type": "turn.failed", "error": map[string]any{"message": "usage limit reached"}})
		return 1
	}
	emit(map[string]any{"type": "item.started", "item": map[string]any{"id": "i1", "type": "mcp_tool_call", "server": "notes", "tool": "echo_notes", "status": "in_progress"}})
	text, err := useTool(url, prompt)
	if err != nil {
		emit(map[string]any{"type": "error", "message": err.Error()})
		return 1
	}
	emit(map[string]any{"type": "item.completed", "item": map[string]any{"id": "i1", "type": "mcp_tool_call", "status": "completed"}})
	reply := "echo: " + text
	emit(map[string]any{"type": "item.completed", "item": map[string]any{"id": "i2", "type": "agent_message", "text": reply}})
	_ = os.WriteFile(argValue(args, "-o"), []byte(reply), 0o600)
	emit(map[string]any{"type": "turn.completed", "usage": map[string]any{"input_tokens": 1}})
	return 0
}
