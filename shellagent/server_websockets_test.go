package shellagent

import (
	"encoding/base64"
	"strings"
	"testing"
)

// servers.websocketOpen/Send/Close relay a WebSocket to a verified server.
func TestServerWebSocketsThroughDispatch(t *testing.T) {
	server := newTestDynappServer(t)
	address := server.address(t)
	agent := &Server{}
	auth := socketAuthentication{ok: true, capabilities: []string{serversPermission},
		serverAPIs: []ServerAPI{{API: testServerAPI, Min: 1, Max: 1}}}
	harness := startScopedDispatch(t, agent, func(message) socketAuthentication { return auth })
	open := func(id, path string, headers map[string]any) map[string]any {
		t.Helper()
		return harness.roundTrip(map[string]any{"type": "rpc", "id": id, "service": "servers", "method": "websocketOpen",
			"args": []any{map[string]any{"url": server.URL + path, "headers": headers}}})
	}
	if frame := open("early", "/ws", nil); frame["type"] != "rpc-error" || !strings.Contains(frame["error"].(string), "verified") {
		t.Fatalf("unverified server = %#v", frame)
	}
	if frame := harness.roundTrip(map[string]any{"type": "rpc", "id": "v", "service": "servers", "method": "verify",
		"args": []any{map[string]any{"address": address, "instanceId": server.id}}}); frame["type"] != "rpc-result" {
		t.Fatalf("verify = %#v", frame)
	}
	if frame := open("denied", "/ws-denied", nil); frame["type"] != "rpc-result" || frame["result"].(map[string]any)["ok"] != false || frame["result"].(map[string]any)["status"] != float64(401) {
		t.Fatalf("refused upgrade = %#v", frame)
	}
	frame := open("o", "/ws", map[string]any{"Authorization": "Bearer abc", "Origin": "https://evil.example", "Sec-WebSocket-Key": "x"})
	result, _ := frame["result"].(map[string]any)
	if frame["type"] != "rpc-result" || result["ok"] != true || result["id"] == "" {
		t.Fatalf("open = %#v", frame)
	}
	id := result["id"].(string)
	event := func() map[string]any {
		t.Helper()
		frame := harness.next()
		if frame["type"] != "rpc-event" || frame["service"] != "servers" {
			t.Fatalf("event frame = %#v", frame)
		}
		event := frame["event"].(map[string]any)
		if event["type"] != "websocket" || event["id"] != id {
			t.Fatalf("event = %#v", event)
		}
		return event
	}
	// The caller's Authorization reaches the server; Origin does not.
	if got := event(); got["event"] != "message" || got["text"] != "auth:Bearer abc origin:" {
		t.Fatalf("greeting = %#v", got)
	}
	if frame := harness.roundTrip(map[string]any{"type": "rpc", "id": "s", "service": "servers", "method": "websocketSend", "args": []any{map[string]any{"id": id, "text": "hi"}}}); frame["type"] != "rpc-result" {
		t.Fatalf("send = %#v", frame)
	}
	if got := event(); got["text"] != "echo:hi" {
		t.Fatalf("echo = %#v", got)
	}
	harness.send(map[string]any{"type": "rpc", "id": "b", "service": "servers", "method": "websocketSend", "args": []any{map[string]any{"id": id, "base64": base64.StdEncoding.EncodeToString([]byte{1, 2})}}})
	if frame := harness.next(); frame["type"] != "rpc-result" {
		t.Fatalf("binary send = %#v", frame)
	}
	if got := event(); got["base64"] != base64.StdEncoding.EncodeToString([]byte("echo:\x01\x02")) {
		t.Fatalf("binary echo = %#v", got)
	}
	if frame := harness.roundTrip(map[string]any{"type": "rpc", "id": "c", "service": "servers", "method": "websocketClose", "args": []any{map[string]any{"id": id, "code": float64(1001)}}}); frame["type"] != "rpc-error" {
		t.Fatalf("reserved close code = %#v", frame)
	}
	// The server closes: the browser hears its code and reason.
	harness.send(map[string]any{"type": "rpc", "id": "bye", "service": "servers", "method": "websocketSend", "args": []any{map[string]any{"id": id, "text": "bye"}}})
	if frame := harness.next(); frame["type"] != "rpc-result" {
		t.Fatalf("bye = %#v", frame)
	}
	if got := event(); got["event"] != "close" || got["code"] != float64(4002) || got["reason"] != "bye" {
		t.Fatalf("close = %#v", got)
	}
	if frame := harness.roundTrip(map[string]any{"type": "rpc", "id": "late", "service": "servers", "method": "websocketSend", "args": []any{map[string]any{"id": id, "text": "x"}}}); frame["type"] != "rpc-error" {
		t.Fatalf("send after close = %#v", frame)
	}

	// A browser close ends the connection the same way.
	frame = open("o2", "/ws", nil)
	id = frame["result"].(map[string]any)["id"].(string)
	event()
	if frame := harness.roundTrip(map[string]any{"type": "rpc", "id": "c2", "service": "servers", "method": "websocketClose", "args": []any{map[string]any{"id": id, "code": float64(4000), "reason": "done"}}}); frame["type"] != "rpc-result" {
		t.Fatalf("close = %#v", frame)
	}
	if got := event(); got["event"] != "close" || got["code"] != float64(4000) {
		t.Fatalf("closed by the browser = %#v", got)
	}
}

func TestScopedServerWebSocketsStayOnTargets(t *testing.T) {
	server := newTestDynappServer(t)
	agent := &Server{}
	harness := startScopedDispatch(t, agent, func(message) socketAuthentication { return *scopedServersAuth("127.0.0.1:1") })
	frame := harness.roundTrip(map[string]any{"type": "rpc", "id": "o", "service": "servers", "method": "websocketOpen", "args": []any{map[string]any{"url": server.URL + "/ws"}}})
	if frame["type"] != "rpc-error" || frame["error"] != errNotShared {
		t.Fatalf("scoped open outside targets = %#v", frame)
	}
}

func TestServerWSRequestHeader(t *testing.T) {
	header := serverWSRequestHeader(map[string]any{"Authorization": "Bearer t", "X-Client": "1", "Host": "evil", "Origin": "o", "Sec-WebSocket-Protocol": "p", "Upgrade": "h2c"})
	if header.Get("Authorization") != "Bearer t" || header.Get("X-Client") != "1" || len(header) != 2 {
		t.Fatalf("headers = %v", header)
	}
}
