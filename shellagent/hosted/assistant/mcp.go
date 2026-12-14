package assistant

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// MCP protocol versions this endpoint accepts; others get the newest.
var mcpVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05", "2025-11-25"}

const mcpDefaultVersion = "2025-06-18"

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// lookupToken returns the live run for a token (constant-time compare).
func (s *Service) lookupToken(token string) *run {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found *run
	for t, r := range s.tokens {
		if subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 {
			found = r
		}
	}
	if found != nil && found.ctx.Err() != nil {
		return nil
	}
	return found
}

// serveMCP is a minimal MCP streamable-HTTP server: JSON-RPC 2.0 over POST,
// answered with application/json (no SSE stream).
func (s *Service) serveMCP(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if token == "" {
		token = strings.TrimPrefix(r.URL.Path, "/_mcp/")
	}
	// Browsers send Origin; the CLIs do not. Refusing it blocks DNS
	// rebinding and cross-site requests to the loopback port.
	if r.Header.Get("Origin") != "" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	run := s.lookupToken(token)
	if run == nil {
		http.Error(w, "unknown or expired token", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete:
		w.WriteHeader(http.StatusOK)
		return
	default:
		// No server-initiated SSE stream.
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	trimmed := strings.TrimSpace(string(body))
	var reqs []rpcRequest
	batch := strings.HasPrefix(trimmed, "[")
	if batch {
		err = json.Unmarshal(body, &reqs)
	} else {
		var one rpcRequest
		err = json.Unmarshal(body, &one)
		reqs = []rpcRequest{one}
	}
	if err != nil {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
		return
	}
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	go func() {
		select {
		case <-run.ctx.Done():
			stop()
		case <-ctx.Done():
		}
	}()
	var out []rpcResponse
	for _, req := range reqs {
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue // notification (e.g. notifications/initialized)
		}
		out = append(out, s.dispatch(ctx, run, req))
	}
	if len(out) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if batch {
		writeRPC(w, out)
		return
	}
	writeRPC(w, out[0])
}

func writeRPC(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Service) dispatch(ctx context.Context, run *run, req rpcRequest) rpcResponse {
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := mcpDefaultVersion
		if contains(mcpVersions, p.ProtocolVersion) {
			version = p.ProtocolVersion
		}
		resp.Result = map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": s.name, "version": "1.0.0"},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		tools := []map[string]any{}
		for _, t := range s.toolsFor(run) {
			schema := t.InputSchema
			if len(schema) == 0 || string(schema) == "null" {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": schema})
		}
		resp.Result = map[string]any{"tools": tools}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			resp.Error = &rpcError{-32602, "invalid params"}
			return resp
		}
		known := false
		for _, t := range s.toolsFor(run) {
			if t.Name == p.Name {
				known = true
			}
		}
		if !known {
			resp.Error = &rpcError{-32602, "unknown tool " + p.Name}
			return resp
		}
		args := p.Arguments
		if len(args) == 0 || string(args) == "null" {
			args = json.RawMessage("{}")
		}
		result, err := s.opts.Runner.Call(context.WithValue(ctx, turnKey{}, run.turn), run.user, p.Name, args)
		if err != nil {
			s.logf("warn", "assistant: tool "+p.Name+" failed: "+err.Error())
			resp.Result = map[string]any{"content": []map[string]any{{"type": "text", "text": s.redact("Error: " + err.Error())}}, "isError": true}
			return resp
		}
		result = s.toolResult(run, result)
		text := string(result)
		if len(result) == 0 {
			text = "null"
		}
		resp.Result = map[string]any{"content": []map[string]any{{"type": "text", "text": s.redact(text)}}, "isError": false}
	default:
		resp.Error = &rpcError{-32601, "method not found: " + req.Method}
	}
	return resp
}

func (s *Service) redact(text string) string {
	if s.opts.Redact == nil {
		return text
	}
	return s.opts.Redact(text)
}
