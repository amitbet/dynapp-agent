package shellagent

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"nhooyr.io/websocket"
)

// WebSockets to DynApp-aware servers (docs/mesh-network.md, "Phase 3a",
// servers.websocket). The browser opens a WebSocket to a server this agent
// recently verified, exactly as `http.request` reaches one, and the agent
// relays frames: `servers.websocketOpen/Send/Close` calls go in, and
// `rpc-event` frames ({type:"websocket", id, event:"message"|"close"}) come
// back. Connections belong to the protocol socket that opened them and end
// with it.

const (
	serverWSPerSocket   = 16
	serverWSReadLimit   = 1 << 20
	serverWSSendQueue   = 256
	serverWSDialTimeout = 15 * time.Second
	serverWSWriteTime   = 30 * time.Second
)

func isServerWebSocketMethod(method string) bool {
	return method == "websocketOpen" || method == "websocketSend" || method == "websocketClose"
}

// serverWebSockets holds one protocol socket's server WebSockets.
type serverWebSockets struct {
	mu     sync.Mutex
	conns  map[string]*serverWS
	opens  int
	closed bool
}

type serverWS struct {
	id     string
	conn   *websocket.Conn
	send   chan serverWSFrame
	ctx    context.Context
	cancel context.CancelFunc
}

type serverWSFrame struct {
	kind websocket.MessageType
	data []byte
}

func newServerWebSockets() *serverWebSockets {
	return &serverWebSockets{conns: map[string]*serverWS{}}
}

// reserve claims a slot for a connection being dialed.
func (set *serverWebSockets) reserve() bool {
	set.mu.Lock()
	defer set.mu.Unlock()
	if set.closed || len(set.conns)+set.opens >= serverWSPerSocket {
		return false
	}
	set.opens++
	return true
}

// attach turns a reserved slot into a live connection; false once the
// socket closed.
func (set *serverWebSockets) attach(c *serverWS) bool {
	set.mu.Lock()
	defer set.mu.Unlock()
	set.opens--
	if set.closed {
		return false
	}
	set.conns[c.id] = c
	return true
}

func (set *serverWebSockets) release() {
	set.mu.Lock()
	set.opens--
	set.mu.Unlock()
}

func (set *serverWebSockets) get(id string) *serverWS {
	set.mu.Lock()
	defer set.mu.Unlock()
	return set.conns[id]
}

func (set *serverWebSockets) remove(id string) {
	set.mu.Lock()
	delete(set.conns, id)
	set.mu.Unlock()
}

// closeAll ends every connection when the protocol socket ends.
func (set *serverWebSockets) closeAll() {
	set.mu.Lock()
	set.closed = true
	conns := set.conns
	set.conns = map[string]*serverWS{}
	set.mu.Unlock()
	for _, c := range conns {
		c.cancel()
		go c.conn.Close(websocket.StatusGoingAway, "")
	}
}

// serverWSRequestHeader copies the caller's headers, minus those the
// WebSocket handshake owns.
func serverWSRequestHeader(value any) http.Header {
	header := http.Header{}
	headers, _ := value.(map[string]any)
	for name, raw := range headers {
		lower := strings.ToLower(strings.TrimSpace(name))
		switch {
		case lower == "", lower == "host", lower == "connection", lower == "upgrade", lower == "origin",
			lower == "content-length", lower == "transfer-encoding", strings.HasPrefix(lower, "sec-websocket-"):
			continue
		}
		header.Set(name, stringValue(raw))
	}
	return header
}

func (s *Server) handleServerWebSocketRPC(socket protocolSocket, ctx context.Context, set *serverWebSockets, request message) {
	auth := request.auth
	if auth == nil || !auth.ok || len(auth.serverAPIs) == 0 {
		rpcError(socket, ctx, request, errors.New("the app does not declare servers.connect"))
		return
	}
	options := objectArg(request.Args, 0)
	switch request.Method {
	case "websocketOpen":
		go func() {
			result, err := s.openServerWebSocket(socket, ctx, set, request, options)
			if err != nil {
				rpcError(socket, ctx, request, err)
			}
			if result != nil {
				result.start()
			}
		}()
	case "websocketSend":
		c := set.get(stringValue(options["id"]))
		if c == nil {
			rpcError(socket, ctx, request, errors.New("the WebSocket is closed"))
			return
		}
		frame := serverWSFrame{kind: websocket.MessageText, data: []byte(stringValue(options["text"]))}
		if encoded, ok := options["base64"].(string); ok {
			data, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				rpcError(socket, ctx, request, errors.New("WebSocket base64 data is invalid"))
				return
			}
			frame = serverWSFrame{kind: websocket.MessageBinary, data: data}
		}
		if len(frame.data) > serverWSReadLimit {
			rpcError(socket, ctx, request, errors.New("WebSocket messages are limited to 1 MiB"))
			return
		}
		select {
		case c.send <- frame:
			rpcResult(socket, ctx, request, map[string]any{"ok": true})
		case <-c.ctx.Done():
			rpcError(socket, ctx, request, errors.New("the WebSocket is closed"))
		default:
			rpcError(socket, ctx, request, errors.New("the WebSocket send queue is full"))
		}
	case "websocketClose":
		c := set.get(stringValue(options["id"]))
		if c == nil {
			rpcResult(socket, ctx, request, map[string]any{"ok": true})
			return
		}
		code := websocket.StatusNormalClosure
		if raw, present := options["code"]; present && raw != nil {
			number := int(integer64(raw))
			if number != 1000 && (number < 3000 || number > 4999) {
				rpcError(socket, ctx, request, errors.New("WebSocket close code must be 1000 or 3000-4999"))
				return
			}
			code = websocket.StatusCode(number)
		}
		reason := stringValue(options["reason"])
		if len(reason) > 123 {
			reason = reason[:123]
		}
		// The reader reports the close once the server answers it.
		go c.conn.Close(code, reason)
		rpcResult(socket, ctx, request, map[string]any{"ok": true})
	default:
		rpcError(socket, ctx, request, errors.New("unsupported servers method"))
	}
}

// pendingServerWS is an open connection whose relays start after the
// open result went out, so the browser knows the id before any event.
type pendingServerWS struct {
	start func()
}

func (s *Server) openServerWebSocket(socket protocolSocket, ctx context.Context, set *serverWebSockets, request message, options map[string]any) (*pendingServerWS, error) {
	parsed, err := url.Parse(stringValue(options["url"]))
	if err != nil {
		return nil, errors.New("WebSocket URL is invalid")
	}
	address, ok := s.serverHTTPTarget(request.auth, parsed)
	if !ok {
		return nil, errors.New("the WebSocket target is not a recently verified server for this app; verify it first")
	}
	if !set.reserve() {
		return nil, fmt.Errorf("at most %d server WebSockets per connection", serverWSPerSocket)
	}
	reserved := true
	defer func() {
		if reserved {
			set.release()
		}
	}()
	target := *parsed
	target.Fragment = ""
	if strings.EqualFold(target.Scheme, "https") {
		target.Scheme = "wss"
	} else {
		target.Scheme = "ws"
	}
	var protocols []string
	if list, ok := options["protocols"].([]any); ok {
		for _, item := range list {
			if text := stringValue(item); text != "" {
				protocols = append(protocols, text)
			}
		}
	}
	scheme := strings.ToLower(parsed.Scheme)
	transport := safeHTTPTransport(nil, parsed.Hostname())
	client := &http.Client{
		Transport: transport,
		// The handshake may not leave the verified server.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if !sameServerTarget(req.URL, address, scheme) {
				return errors.New("WebSocket redirect leaves the verified server")
			}
			if len(via) >= 5 {
				return errors.New("too many WebSocket redirects")
			}
			return nil
		},
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, serverWSDialTimeout)
	defer cancelDial()
	conn, response, err := websocket.Dial(dialCtx, target.String(), &websocket.DialOptions{
		HTTPClient: client, HTTPHeader: serverWSRequestHeader(options["headers"]), Subprotocols: protocols,
	})
	if err != nil {
		transport.CloseIdleConnections()
		if response != nil && response.StatusCode != http.StatusSwitchingProtocols {
			// The server refused the upgrade: the caller decides (a 401
			// asks for a fresh server token).
			rpcResult(socket, ctx, request, map[string]any{"ok": false, "status": response.StatusCode})
			return nil, nil
		}
		return nil, fmt.Errorf("WebSocket connection failed: %v", err)
	}
	conn.SetReadLimit(serverWSReadLimit)
	connCtx, cancel := context.WithCancel(ctx)
	c := &serverWS{id: randomToken(12), conn: conn, send: make(chan serverWSFrame, serverWSSendQueue), ctx: connCtx, cancel: cancel}
	reserved = false
	if !set.attach(c) {
		cancel()
		_ = conn.Close(websocket.StatusGoingAway, "")
		return nil, errors.New("the connection closed")
	}
	if !send(socket, ctx, map[string]any{"type": "rpc-result", "id": request.ID, "service": request.Service,
		"result": map[string]any{"ok": true, "id": c.id, "protocol": conn.Subprotocol()}}) {
		set.remove(c.id)
		cancel()
		_ = conn.Close(websocket.StatusGoingAway, "")
		return nil, nil
	}
	return &pendingServerWS{start: func() {
		go s.serverWSWriter(c)
		go s.serverWSReader(socket, ctx, set, c)
	}}, nil
}

func serverWSEvent(socket protocolSocket, ctx context.Context, event map[string]any) bool {
	event["type"] = "websocket"
	return send(socket, ctx, map[string]any{"type": "rpc-event", "service": "servers", "event": event})
}

func (s *Server) serverWSWriter(c *serverWS) {
	for {
		select {
		case <-c.ctx.Done():
			return
		case frame := <-c.send:
			writeCtx, cancel := context.WithTimeout(c.ctx, serverWSWriteTime)
			err := c.conn.Write(writeCtx, frame.kind, frame.data)
			cancel()
			if err != nil {
				_ = c.conn.Close(websocket.StatusGoingAway, "")
				return
			}
		}
	}
}

func (s *Server) serverWSReader(socket protocolSocket, ctx context.Context, set *serverWebSockets, c *serverWS) {
	defer c.cancel()
	defer set.remove(c.id)
	for {
		kind, data, err := c.conn.Read(c.ctx)
		if err != nil {
			code, reason := int(websocket.CloseStatus(err)), ""
			var closeErr websocket.CloseError
			if errors.As(err, &closeErr) {
				reason = closeErr.Reason
			}
			if code < 0 {
				code = 1006
			}
			if ctx.Err() == nil {
				serverWSEvent(socket, ctx, map[string]any{"id": c.id, "event": "close", "code": code, "reason": reason})
			}
			return
		}
		event := map[string]any{"id": c.id, "event": "message"}
		if kind == websocket.MessageBinary {
			event["base64"] = base64.StdEncoding.EncodeToString(data)
		} else {
			event["text"] = string(data)
		}
		if !serverWSEvent(socket, ctx, event) {
			_ = c.conn.Close(websocket.StatusGoingAway, "")
			return
		}
	}
}
