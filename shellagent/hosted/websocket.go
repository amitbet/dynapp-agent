package hosted

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"nhooyr.io/websocket"
)

// WebSockets on the server.http listener (section 4c). The guest sees
// open, message and close events through the `ws` call kind, serialized
// with every other call, and writes with ws.send / ws.sendMany from any
// call. Text frames cross as strings, binary frames as base64.

const (
	maxWSConnections = 64
	maxWSFrame       = 1 << 20
	wsPingInterval   = 30 * time.Second
	wsWriteTimeout   = 30 * time.Second
	wsSendQueue      = 256
	// Queued, not yet written frame bytes: per connection (a slow client
	// beyond it is closed) and per server (sends beyond it are refused).
	wsConnQueueBytes   = 4 << 20
	wsServerQueueBytes = 32 << 20
)

// wsFrame is one queued outgoing message.
type wsFrame struct {
	binary bool
	data   []byte
}

func (f wsFrame) kind() websocket.MessageType {
	if f.binary {
		return websocket.MessageBinary
	}
	return websocket.MessageText
}

// newWSFrame checks one outgoing message: exactly one of text or base64
// bytes.
func newWSFrame(text, encoded *string) (wsFrame, error) {
	switch {
	case text != nil && encoded != nil:
		return wsFrame{}, invalid("pass text or bytes, not both")
	case text != nil:
		if len(*text) > maxWSFrame {
			return wsFrame{}, invalid("a WebSocket frame may be at most %d bytes", maxWSFrame)
		}
		if !utf8.ValidString(*text) {
			return wsFrame{}, invalid("WebSocket text must be UTF-8")
		}
		return wsFrame{data: []byte(*text)}, nil
	case encoded != nil:
		if base64.StdEncoding.DecodedLen(len(*encoded)) > maxWSFrame+2 {
			return wsFrame{}, invalid("a WebSocket frame may be at most %d bytes", maxWSFrame)
		}
		data, err := base64.StdEncoding.DecodeString(*encoded)
		if err != nil {
			return wsFrame{}, invalid("bytes must be standard base64")
		}
		if len(data) > maxWSFrame {
			return wsFrame{}, invalid("a WebSocket frame may be at most %d bytes", maxWSFrame)
		}
		return wsFrame{binary: true, data: data}, nil
	}
	return wsFrame{}, invalid("text must be a string (or bytes a base64 string)")
}

type wsConn struct {
	id     string
	conn   *websocket.Conn
	send   chan wsFrame
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	hub    *wsHub
	queued atomic.Int64
}

type wsHub struct {
	mu     sync.Mutex
	conns  map[string]*wsConn
	closed bool
	queued atomic.Int64
}

func newWSHub() *wsHub { return &wsHub{conns: map[string]*wsConn{}} }

// reserve claims a connection slot before the guest is asked.
func (h *wsHub) reserve(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.conns) >= maxWSConnections {
		return false
	}
	h.conns[id] = nil
	return true
}

func (h *wsHub) attach(c *wsConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.conns[c.id] = c
	return true
}

func (h *wsHub) remove(id string) {
	h.mu.Lock()
	delete(h.conns, id)
	h.mu.Unlock()
}

func (h *wsHub) get(id string) *wsConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[id]
}

// closeAll ends every connection; the hub accepts no more.
func (h *wsHub) closeAll() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.closeConns()
}

// closeConns ends every connection (the runtime restarted).
func (h *wsHub) closeConns() {
	if h == nil {
		return
	}
	h.mu.Lock()
	conns := make([]*wsConn, 0, len(h.conns))
	for _, c := range h.conns {
		if c != nil {
			conns = append(conns, c)
		}
	}
	h.mu.Unlock()
	for _, c := range conns {
		c.close(websocket.StatusGoingAway)
	}
}

// close starts the close handshake; the reader then sees the end.
func (c *wsConn) close(code websocket.StatusCode) {
	c.once.Do(func() {
		c.cancel()
		if c.conn != nil {
			go func() { _ = c.conn.Close(code, "") }()
		}
	})
}

// enqueueText queues a text frame (see enqueue).
func (c *wsConn) enqueueText(text string) error {
	frame, err := newWSFrame(&text, nil)
	if err != nil {
		return err
	}
	return c.enqueue(frame)
}

// enqueue queues a checked frame without blocking the caller (a guest
// call). A connection whose queue passes its byte budget is closed (1008);
// a frame that would pass the server's budget is refused.
func (c *wsConn) enqueue(frame wsFrame) error {
	select {
	case <-c.ctx.Done():
		return &hostError{Code: "NotFound", Message: "the connection is closed"}
	default:
	}
	size := int64(len(frame.data))
	if c.queued.Load()+size > wsConnQueueBytes {
		c.close(websocket.StatusPolicyViolation)
		return &hostError{Code: "Busy", Message: "the client is not reading; the connection was closed"}
	}
	if c.hub != nil && c.hub.queued.Add(size) > wsServerQueueBytes {
		c.hub.queued.Add(-size)
		return &hostError{Code: "Busy", Message: "too much WebSocket data is queued"}
	}
	c.queued.Add(size)
	select {
	case c.send <- frame:
		return nil
	default:
		c.dequeued(size)
		return &hostError{Code: "Busy", Message: "the connection's send queue is full"}
	}
}

func (c *wsConn) dequeued(size int64) {
	c.queued.Add(-size)
	if c.hub != nil {
		c.hub.queued.Add(-size)
	}
}

func (h *hostAPI) wsOp(op string, payload json.RawMessage) (any, error) {
	if !h.spec.hasWebSockets() {
		return nil, &hostError{Code: "PermissionDenied", Message: "the server declares no WebSocket paths (server.websocket or server.http.websocket)"}
	}
	if h.ws == nil {
		return nil, &hostError{Code: "Unavailable", Message: "WebSockets are not running"}
	}
	var args struct {
		ConnID  string      `json:"connId"`
		ConnIDs []string    `json:"connIds"`
		Text    *string     `json:"text"`
		Bytes   *string     `json:"bytes"`
		Code    json.Number `json:"code"`
	}
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	if op == "ws.list" {
		h.ws.mu.Lock()
		ids := make([]string, 0, len(h.ws.conns))
		for id, c := range h.ws.conns {
			if c != nil {
				ids = append(ids, id)
			}
		}
		h.ws.mu.Unlock()
		sort.Strings(ids)
		return ids, nil
	}
	if op == "ws.sendMany" {
		return h.ws.sendMany(args.ConnIDs, args.Text, args.Bytes)
	}
	conn := h.ws.get(args.ConnID)
	if conn == nil {
		return nil, &hostError{Code: "NotFound", Message: "no such connection"}
	}
	if op == "ws.send" {
		frame, err := newWSFrame(args.Text, args.Bytes)
		if err != nil {
			return nil, err
		}
		return nil, conn.enqueue(frame)
	}
	code := int64(websocket.StatusNormalClosure)
	if args.Code != "" {
		value, err := args.Code.Int64()
		if err != nil || value != 1000 && (value < 3000 || value > 4999) {
			return nil, invalid("code must be 1000 or 3000 to 4999")
		}
		if value != 0 {
			code = value
		}
	}
	conn.close(websocket.StatusCode(code))
	return nil, nil
}

// sendMany queues one frame to each listed connection. Per-connection
// budgets apply; the ids that could not take the frame (closed, unknown,
// over budget) are returned instead of failing the call.
func (h *wsHub) sendMany(ids []string, text, encoded *string) ([]string, error) {
	if len(ids) > maxWSConnections {
		return nil, invalid("connIds may list at most %d connections", maxWSConnections)
	}
	frame, err := newWSFrame(text, encoded)
	if err != nil {
		return nil, err
	}
	failed := []string{}
	for _, id := range ids {
		conn := h.get(id)
		if conn == nil || conn.enqueue(frame) != nil {
			failed = append(failed, id)
		}
	}
	return failed, nil
}

type wsReply struct {
	Accept bool     `json:"accept"`
	Send   []string `json:"send"`
	// SendBinary holds base64 binary frames, queued after Send.
	SendBinary []string `json:"sendBinary"`
}

// queueReply queues the frames a ws reply carries.
func (s *server) queueReply(c *wsConn, reply wsReply) {
	for _, text := range reply.Send {
		if err := c.enqueueText(text); err != nil {
			s.log.Addf("warn", "WebSocket send dropped: %v", err)
		}
	}
	for _, encoded := range reply.SendBinary {
		frame, err := newWSFrame(nil, &encoded)
		if err == nil {
			err = c.enqueue(frame)
		}
		if err != nil {
			s.log.Addf("warn", "WebSocket send dropped: %v", err)
		}
	}
}

// serveWebSocket runs one connection on a declared path.
// The handshake and origin were checked by checkWebSocketHandshake;
// release ends the request's admission once the guest answered open.
func (s *server) serveWebSocket(w http.ResponseWriter, r *http.Request, request, ctx map[string]any, release func()) {
	s.mu.Lock()
	host, handler := s.host, s.wsHandler
	s.mu.Unlock()
	if host == nil || host.ws == nil || !handler {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	hub := host.ws
	id := randomID()
	if !hub.reserve(id) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "too many WebSocket connections"})
		return
	}
	attached := false
	defer func() {
		if !attached {
			hub.remove(id)
		}
	}()
	raw, err := s.call("ws", map[string]any{"event": "open", "connId": id, "req": request, "ctx": ctx})
	release()
	var reply wsReply
	if err != nil || json.Unmarshal(raw, &reply) != nil || !reply.Accept {
		if err != nil {
			s.log.Addf("warn", "WebSocket open %s failed: %v", r.URL.Path, err)
		}
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "the server refused the connection"})
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.log.Addf("warn", "WebSocket upgrade %s failed: %v", r.URL.Path, err)
		s.wsClosed(id)
		return
	}
	conn.SetReadLimit(maxWSFrame)
	connCtx, cancel := context.WithCancel(context.Background())
	c := &wsConn{id: id, conn: conn, send: make(chan wsFrame, wsSendQueue), ctx: connCtx, cancel: cancel, hub: hub}
	if !hub.attach(c) {
		cancel()
		_ = conn.Close(websocket.StatusGoingAway, "")
		return
	}
	attached = true
	s.queueReply(c, reply)
	go s.wsWriter(c)
	s.wsReader(c)
	hub.remove(id)
	c.close(websocket.StatusNormalClosure)
	for drained := false; !drained; {
		select {
		case frame := <-c.send:
			c.dequeued(int64(len(frame.data)))
		default:
			drained = true
		}
	}
	s.wsClosed(id)
}

func (s *server) wsClosed(id string) {
	if _, err := s.call("ws", map[string]any{"event": "close", "connId": id}); err != nil && !errors.Is(err, errSandboxStopped) {
		s.log.Addf("warn", "WebSocket close event failed: %v", err)
	}
}

// wsReader delivers frames to the guest until the connection ends: text
// as "text", binary as base64 "binary".
func (s *server) wsReader(c *wsConn) {
	for {
		kind, data, err := c.conn.Read(context.Background())
		if err != nil {
			return
		}
		event := map[string]any{"event": "message", "connId": c.id}
		if kind == websocket.MessageBinary {
			event["binary"] = base64.StdEncoding.EncodeToString(data)
		} else {
			event["text"] = string(data)
		}
		raw, err := s.call("ws", event)
		if err != nil {
			s.log.Addf("warn", "WebSocket message failed: %v", err)
			continue
		}
		var reply wsReply
		if json.Unmarshal(raw, &reply) == nil {
			s.queueReply(c, reply)
		}
	}
}

// wsWriter sends queued frames and pings idle connections every 30 s.
func (s *server) wsWriter(c *wsConn) {
	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()
	defer func() {
		// Give back the budget of frames that will never be written.
		for {
			select {
			case frame := <-c.send:
				c.dequeued(int64(len(frame.data)))
			default:
				return
			}
		}
	}()
	for {
		select {
		case <-c.ctx.Done():
			return
		case frame := <-c.send:
			ctx, cancel := context.WithTimeout(c.ctx, wsWriteTimeout)
			err := c.conn.Write(ctx, frame.kind(), frame.data)
			cancel()
			c.dequeued(int64(len(frame.data)))
			if err != nil {
				c.close(websocket.StatusGoingAway)
				return
			}
			ticker.Reset(wsPingInterval)
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(c.ctx, wsWriteTimeout)
			err := c.conn.Ping(ctx)
			cancel()
			if err != nil {
				c.close(websocket.StatusGoingAway)
				return
			}
		}
	}
}
