// Package wasmserver writes hosted DynApp servers in Go.
//
// Build the server as a WASI preview 1 reactor and ship the .wasm file as the
// package's server.entry with "runtime": "wasm":
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o content/server.wasm .
//
// A reactor never runs main, so register the server from init:
//
//	func init() {
//		wasmserver.Serve(&wasmserver.Server{Handle: handle})
//	}
//
//	func main() {}
//
// The DynApp agent runs the module with wazero, 128 MB of memory (app.json
// server.memoryMB raises it to 1024) and a 10-second budget per call. Calls are serialized; package-level state
// survives between calls until the runtime restarts. Do not start goroutines
// that must outlive a call (service mode, package wasmserver/service, runs
// one long-lived instance with concurrent handlers instead). Host APIs (DB, Blobs, Secrets, Net, Config, Log)
// need the matching server.permissions entry in app.json.
package wasmserver

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"

	"github.com/amitbet/dynapp-agent/wasmserver/internal/rt"
)

func init() { rt.Dispatch, rt.DispatchKind = dispatch, dispatchKind }

// Request is the HTTP request the agent passes to Handle. Binary bodies
// (images, audio, octet-stream, non-UTF-8) arrive in BodyBase64.
type Request struct {
	Method     string            `json:"method"`
	Path       string            `json:"path"`
	Query      map[string]string `json:"query"`
	Headers    map[string]string `json:"headers"`
	Body       *string           `json:"body"`
	BodyBase64 *string           `json:"bodyBase64"`
	// QueryAll holds every value of repeated query parameters (public
	// HTTP servers only; Query keeps the first value).
	QueryAll map[string][]string `json:"queryAll,omitempty"`
	// RemoteAddr is the client's address (public HTTP servers only).
	RemoteAddr string `json:"remoteAddr,omitempty"`
	// Scheme and Host describe how the client reached the server, for
	// building absolute URLs (public HTTP servers only).
	Scheme string `json:"scheme,omitempty"`
	Host   string `json:"host,omitempty"`
}

// Bytes returns the request body, decoding BodyBase64 when needed.
func (r *Request) Bytes() ([]byte, error) {
	switch {
	case r.BodyBase64 != nil:
		return base64.StdEncoding.DecodeString(*r.BodyBase64)
	case r.Body != nil:
		return []byte(*r.Body), nil
	}
	return nil, nil
}

// DecodeJSON decodes the request body into v.
func (r *Request) DecodeJSON(v any) error {
	data, err := r.Bytes()
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return &Error{Code: "BadRequest", Message: "the request has no body"}
	}
	if err := json.Unmarshal(data, v); err != nil {
		return &Error{Code: "BadRequest", Message: "the request body is not valid JSON: " + err.Error()}
	}
	return nil
}

// User is the signed-in user a request or assistant run belongs to.
type User struct {
	Sub   string `json:"sub"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
	// AuthTime is the last fresh Google sign-in in ms since the epoch, or
	// nil (docs/hosted-servers.md, "Step-up sign-in").
	AuthTime *int64   `json:"authTime"`
	AMR      []string `json:"amr"`
}

// Turn carries agent-provided session metadata and untrusted client context.
type Turn struct {
	Text       string          `json:"text"`
	SessionID  string          `json:"sessionId"`
	RunID      string          `json:"runId"`
	Purpose    string          `json:"purpose"`
	Skills     []string        `json:"skills"`
	AnalysisID string          `json:"analysisId"`
	Provider   string          `json:"provider"`
	Context    json.RawMessage `json:"context"`
	ImageID    string          `json:"imageId"`
}
type Context struct {
	Turn *Turn `json:"turn,omitempty"`
	// User is nil on a public (server.http with auth "self") request that
	// carries no DynApp token.
	User *User  `json:"user"`
	API  string `json:"api"`
	// Public is true for requests that arrived on a self-authenticated
	// public listener (server.http).
	Public bool `json:"public,omitempty"`
	// Isolated marks a GET dispatched to a separate worker without startup hooks.
	Isolated  bool   `json:"isolated,omitempty"`
	RequestID string `json:"requestId"`
}

// TickContext accompanies Tick (app.json server.tick).
type TickContext struct {
	StoreID string `json:"storeId"`
	// Now is the tick's time in ms since the epoch.
	Now int64 `json:"now"`
	// DtMs is the time since the previous tick in ms.
	DtMs int64 `json:"dtMs"`
	// Tick counts ticks from 1 since the server started.
	Tick int64 `json:"tick"`
}

// HookContext accompanies OnInstall and OnStart. It has no user.
type HookContext struct {
	Isolated bool   `json:"isolated,omitempty"`
	Now      int64  `json:"now"`
	StoreID  string `json:"storeId"`
}

// Response is what Handle returns. Set one of JSON, Body or BodyBase64; the
// agent picks a Content-Type when Headers has none.
type Submission struct {
	SessionID string `json:"sessionId"`
	Message   any    `json:"message"`
}
type Response struct {
	Submit     *Submission       `json:"submit,omitempty"`
	Status     int               `json:"status,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	JSON       any               `json:"json,omitempty"`
	Body       *string           `json:"body,omitempty"`
	BodyBase64 *string           `json:"bodyBase64,omitempty"`
	// File, Blob, Asset and Transcode ask the host to stream the body
	// itself (with Range support where it applies) instead of passing it
	// through the sandbox. Set at most one, and no JSON/Body/BodyBase64.
	File      *FileBody      `json:"file,omitempty"`
	Blob      *BlobBody      `json:"blob,omitempty"`
	Asset     *AssetBody     `json:"asset,omitempty"`
	Transcode *TranscodeBody `json:"transcode,omitempty"`

	// HeaderValues sends a header once per value (for example several
	// Set-Cookie lines). It is merged with Headers on the wire.
	HeaderValues map[string][]string `json:"-"`
}

// JSON returns a JSON response.
func JSON(status int, value any) *Response { return &Response{Status: status, JSON: value} }

// Text returns a text/plain response.
func Text(status int, text string) *Response { return &Response{Status: status, Body: &text} }

// Binary returns a binary response with contentType.
func Binary(status int, data []byte, contentType string) *Response {
	encoded := base64.StdEncoding.EncodeToString(data)
	return &Response{Status: status, BodyBase64: &encoded, Headers: map[string]string{"Content-Type": contentType}}
}

// Handler answers one authenticated request.
type Handler func(req *Request, ctx *Context) (*Response, error)

// Server is the hosted server's code.
type Server struct {
	Features map[string]bool
	// ParallelGET opts stateless GET/HEAD routes into isolated workers.
	// A * matches one nonempty path segment. Older agents use Handle normally.
	ParallelGET []string
	// OnJob returns milliseconds until the next batch, or zero to stop.
	OnJob func(*HookContext) (int64, error)
	// Handle answers every authenticated request. Required.
	Handle Handler
	// OnInstall runs once, the first time the installed server starts.
	OnInstall func(ctx *HookContext) error
	// OnStart runs each time the runtime starts.
	OnStart func(ctx *HookContext) error
	// Assistant is required when app.json declares server.agent.
	Assistant *Assistant
	// WebSocket handles connections on the paths listed in app.json
	// server.websocket and server.http.websocket. Optional.
	WebSocket func(event *WSEvent) (*WSReply, error)
	// Tick runs at the rate app.json server.tick sets. Return pause true to
	// stop ticks until the next request or WebSocket event. Without Tick,
	// the first tick pauses.
	Tick func(ctx *TickContext) (pause bool, err error)
	// OnFsChange receives coalesced changes under the server.files roots
	// when app.json sets "watch": true (agent capability fs.watch), one
	// batch per call, serialized with other calls. Service-mode servers
	// use FS.Watch instead.
	OnFsChange func(ctx *FsChangeContext) error
}

// Assistant describes the MCP tools a coding agent may use.
type Skill struct {
	ID           string   `json:"id"`
	Description  string   `json:"description"`
	Instructions string   `json:"instructions"`
	Tools        []string `json:"tools"`
}
type Plan struct {
	Ephemeral    bool
	Instructions string
	Model        string
	Effort       string
	Images       []string
	Schema       any
}
type Assistant struct {
	CustomRoutes         bool
	StructuredCompletion bool
	DeleteSession        func(User, string) error
	Skills               []Skill
	Prepare              func(*Context) (*Plan, error)
	Complete             func(string, *Context) (string, error)
	// Name becomes the MCP server name: tools appear as mcp__<name>__<tool>.
	Name string
	// Instructions are appended to the agent's system prompt.
	Instructions string
	Tools        map[string]Tool
}

// Tool is one assistant tool.
type Tool struct {
	Description string
	// InputSchema is a JSON Schema object; nil means {"type":"object"}.
	InputSchema any
	Run         func(args json.RawMessage, ctx *Context) (any, error)
}

// Error is an error with a code. Host API failures are *Error (for example
// Code "PermissionDenied"); return one from Handle to report a code.
type Error struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return e.Message
}

var registered *Server

// Serve registers the server. Call it from init.
func Serve(server *Server) { registered = server }

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *wireError      `json:"error,omitempty"`
}

type wireError struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	Stack   string `json:"stack,omitempty"`
}

// dispatch runs one agent call: input is {"kind","input"}, the reply is the
// envelope the agent decodes.
func dispatch(input []byte) (reply []byte) {
	defer func() {
		if recovered := recover(); recovered != nil {
			reply = failure(&wireError{Message: fmt.Sprint(recovered), Code: "Panic", Stack: string(debug.Stack())})
		}
	}()
	var call struct {
		Kind  string          `json:"kind"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(input, &call); err != nil {
		return failure(&wireError{Message: "invalid call: " + err.Error(), Code: "Internal"})
	}
	result, err := run(call.Kind, call.Input)
	if err != nil {
		wire := &wireError{Message: err.Error()}
		var coded *Error
		if errors.As(err, &coded) {
			wire.Message, wire.Code = coded.Message, coded.Code
		}
		return failure(wire)
	}
	// Marshal once. Re-marshalling a RawMessage rescans and copies every
	// byte of binary responses inside the reactor's time and memory limits.
	data, err := json.Marshal(struct {
		OK     bool `json:"ok"`
		Result any  `json:"result"`
	}{true, result})
	if err != nil {
		return failure(&wireError{Message: "the result is not JSON: " + err.Error(), Code: "Internal"})
	}
	return data
}

func failure(err *wireError) []byte {
	data, _ := json.Marshal(envelope{OK: false, Error: err})
	return data
}

func run(kind string, input json.RawMessage) (any, error) {
	if handler := rt.Handler(kind); handler != nil {
		result, err := handler(input)
		return json.RawMessage(result), err
	}
	server := registered
	if server == nil {
		return nil, &Error{Code: "NoServer", Message: "wasmserver.Serve was not called (call it from init)"}
	}
	switch kind {
	case "check":
		shape := map[string]any{"handle": server.Handle != nil, "assistant": server.Assistant != nil}
		if server.WebSocket != nil {
			shape["websocket"] = true
		}
		if len(server.Features) > 0 {
			shape["features"] = server.Features
		}
		if len(server.ParallelGET) > 0 {
			shape["parallelGet"] = server.ParallelGET
		}
		return shape, nil
	case "handle":
		if server.Handle == nil {
			return nil, &Error{Code: "NoHandler", Message: "Server.Handle is nil"}
		}
		var args struct {
			Req Request `json:"req"`
			Ctx Context `json:"ctx"`
		}
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, &Error{Code: "Internal", Message: "invalid handle input: " + err.Error()}
		}
		response, err := server.Handle(&args.Req, &args.Ctx)
		if err != nil {
			return nil, err
		}
		if response == nil {
			return nil, &Error{Code: "NoResponse", Message: "Handle returned no response"}
		}
		return wireResponse(response), nil
	case "ws":
		if server.WebSocket == nil {
			return nil, &Error{Code: "NoHandler", Message: "Server.WebSocket is nil"}
		}
		var event WSEvent
		if err := json.Unmarshal(input, &event); err != nil {
			return nil, &Error{Code: "Internal", Message: "invalid ws input: " + err.Error()}
		}
		reply, err := server.WebSocket(&event)
		if err != nil {
			return nil, err
		}
		if reply == nil {
			reply = &WSReply{Accept: event.Event == "open"}
		}
		return reply, nil
	case "hook":
		var args struct {
			Name string      `json:"name"`
			Ctx  HookContext `json:"ctx"`
		}
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, &Error{Code: "Internal", Message: "invalid hook input: " + err.Error()}
		}
		if args.Name == "onTick" {
			return tick(server, input)
		}
		if args.Name == "onFsChange" {
			return nil, fsChange(server, input)
		}
		var hook func(*HookContext) error
		switch args.Name {
		case "onInstall":
			hook = server.OnInstall
		case "onJob":
			if server.OnJob != nil {
				after, err := server.OnJob(&args.Ctx)
				return map[string]int64{"afterMs": after}, err
			}
		case "onStart":
			hook = server.OnStart
		}
		if hook == nil {
			return nil, nil
		}
		return nil, hook(&args.Ctx)
	case "assistant":
		assistant := server.Assistant
		if assistant == nil {
			return nil, nil
		}
		names := make([]string, 0, len(assistant.Tools))
		for name, tool := range assistant.Tools {
			if tool.Run != nil {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		tools := make([]map[string]any, 0, len(names))
		for _, name := range names {
			tool := assistant.Tools[name]
			schema := tool.InputSchema
			if schema == nil {
				schema = map[string]any{"type": "object"}
			}
			tools = append(tools, map[string]any{"name": name, "description": tool.Description, "inputSchema": schema})
		}
		meta := map[string]any{"name": assistant.Name, "instructions": assistant.Instructions, "tools": tools}
		if assistant.CustomRoutes {
			meta["customRoutes"] = true
		}
		if assistant.StructuredCompletion {
			meta["structuredCompletion"] = true
		}
		if assistant.DeleteSession != nil {
			meta["deleteSession"] = true
		}
		if assistant.Complete != nil {
			meta["complete"] = true
		}
		if assistant.Prepare != nil {
			meta["prepare"] = true
		}
		if len(assistant.Skills) > 0 {
			meta["skills"] = assistant.Skills
		}
		return meta, nil
	case "deleteSession":
		var args struct {
			User      User
			SessionID string
		}
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, err
		}
		if server.Assistant == nil || server.Assistant.DeleteSession == nil {
			return nil, errors.New("no delete hook")
		}
		return nil, server.Assistant.DeleteSession(args.User, args.SessionID)
	case "complete":
		var args struct {
			Ctx   Context
			Reply string
		}
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, err
		}
		if server.Assistant == nil || server.Assistant.Complete == nil {
			return nil, errors.New("no assistant completion hook")
		}
		return server.Assistant.Complete(args.Reply, &args.Ctx)
	case "prepare":
		var args struct {
			Ctx Context `json:"ctx"`
		}
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, err
		}
		if server.Assistant == nil || server.Assistant.Prepare == nil {
			return nil, errors.New("no assistant prepare hook")
		}
		return server.Assistant.Prepare(&args.Ctx)
	case "tool":
		var args struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
			Ctx  Context         `json:"ctx"`
		}
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, &Error{Code: "Internal", Message: "invalid tool input: " + err.Error()}
		}
		var tool Tool
		found := false
		if server.Assistant != nil {
			tool, found = server.Assistant.Tools[args.Name]
		}
		if !found || tool.Run == nil {
			return nil, &Error{Code: "UnknownTool", Message: "unknown tool " + args.Name}
		}
		if len(args.Args) == 0 {
			args.Args = json.RawMessage("null")
		}
		return tool.Run(args.Args, &args.Ctx)
	}
	return nil, &Error{Code: "Internal", Message: "unknown dispatch " + kind}
}

func tick(server *Server, input json.RawMessage) (any, error) {
	if server.Tick == nil {
		return map[string]bool{"pause": true}, nil
	}
	var args struct {
		Ctx TickContext `json:"ctx"`
	}
	if err := json.Unmarshal(input, &args); err != nil {
		return nil, &Error{Code: "Internal", Message: "invalid tick input: " + err.Error()}
	}
	pause, err := server.Tick(&args.Ctx)
	if err != nil {
		return nil, err
	}
	if pause {
		return map[string]bool{"pause": true}, nil
	}
	return nil, nil
}

func marshalCall(kind string, input any) ([]byte, error) {
	return json.Marshal(map[string]any{"kind": kind, "input": input})
}

func fsChange(server *Server, input json.RawMessage) error {
	if server.OnFsChange == nil {
		return nil
	}
	var args struct {
		Ctx FsChangeContext `json:"ctx"`
	}
	if err := json.Unmarshal(input, &args); err != nil {
		return &Error{Code: "Internal", Message: "invalid onFsChange input: " + err.Error()}
	}
	return server.OnFsChange(&args.Ctx)
}
