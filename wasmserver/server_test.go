package wasmserver

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDispatchLikeTheAgent(t *testing.T) {
	TestHost = func(op string, args []byte) []byte {
		switch op {
		case "uuid":
			return []byte(`{"result":"id-1"}`)
		case "db.query":
			if !strings.Contains(string(args), `"params":["u1"]`) {
				return []byte(`{"error":{"code":"InvalidArgument","message":"bad params"}}`)
			}
			return []byte(`{"result":[{"n":3}]}`)
		}
		return []byte(`{"error":{"code":"PermissionDenied","message":"no"}}`)
	}
	defer func() { TestHost = nil }()
	Serve(&Server{
		Handle: func(req *Request, ctx *Context) (*Response, error) {
			if req.Path == "/fail" {
				return nil, &Error{Code: "Nope", Message: "failed"}
			}
			if req.Path == "/panic" {
				panic("boom")
			}
			id, err := UUID()
			if err != nil {
				return nil, err
			}
			body, _ := req.Bytes()
			return JSON(200, map[string]any{"path": req.Path, "user": ctx.User.Sub, "id": id, "body": body}), nil
		},
		Assistant: &Assistant{Name: "t", Tools: map[string]Tool{
			"count": {Description: "Count", Run: func(args json.RawMessage, ctx *Context) (any, error) {
				rows, err := DB.Query("select count(*) as n", ctx.User.Sub)
				if err != nil {
					return nil, err
				}
				return rows[0]["n"], nil
			}},
		}},
	})
	defer Serve(nil)

	cases := []struct {
		kind, want string
		input      any
	}{
		{"check", `{"ok":true,"result":{"assistant":true,"handle":true}}`, map[string]any{}},
		{"handle", `{"ok":true,"result":{"status":200,"json":{"body":"AAH/","id":"id-1","path":"/x","user":"u1"}}}`,
			map[string]any{"req": map[string]any{"path": "/x", "bodyBase64": "AAH/"}, "ctx": map[string]any{"user": map[string]any{"sub": "u1"}}}},
		{"handle", `{"ok":false,"error":{"message":"failed","code":"Nope"}}`, map[string]any{"req": map[string]any{"path": "/fail"}}},
		{"hook", `{"ok":true,"result":null}`, map[string]any{"name": "onStart"}},
		{"assistant", `{"ok":true,"result":{"instructions":"","name":"t","tools":[{"description":"Count","inputSchema":{"type":"object"},"name":"count"}]}}`, map[string]any{}},
		{"tool", `{"ok":true,"result":3}`, map[string]any{"name": "count", "ctx": map[string]any{"user": map[string]any{"sub": "u1"}}}},
		{"tool", `{"ok":false,"error":{"message":"unknown tool nope","code":"UnknownTool"}}`, map[string]any{"name": "nope"}},
	}
	for _, c := range cases {
		if got := string(Dispatch(c.kind, c.input)); got != c.want {
			t.Errorf("%s %v:\n got %s\nwant %s", c.kind, c.input, got, c.want)
		}
	}
	panicked := string(Dispatch("handle", map[string]any{"req": map[string]any{"path": "/panic"}}))
	if !strings.Contains(panicked, `"code":"Panic"`) || !strings.Contains(panicked, `"message":"boom"`) {
		t.Fatal(panicked)
	}
	if _, err := DB.Exec("x"); err == nil || err.(*Error).Code != "PermissionDenied" {
		t.Fatalf("host error %v", err)
	}
}

func TestJobAndTurnDispatch(t *testing.T) {
	Serve(&Server{OnJob: func(ctx *HookContext) (int64, error) { return ctx.Now, nil }, Assistant: &Assistant{
		Prepare:  func(ctx *Context) (*Plan, error) { return &Plan{Model: ctx.Turn.Purpose}, nil },
		Complete: func(reply string, ctx *Context) (string, error) { return ctx.Turn.SessionID + reply, nil },
	}})
	defer Serve(nil)
	ctx := map[string]any{"now": 123, "turn": map[string]any{"purpose": "model1", "sessionId": "session"}}
	for kind, want := range map[string]string{"hook": `"afterMs":123`, "prepare": `"Model":"model1"`, "complete": `"sessionreply"`} {
		got := Dispatch(kind, map[string]any{"ctx": ctx, "name": "onJob", "reply": "reply"})
		if !strings.Contains(string(got), want) {
			t.Fatal(string(got))
		}
	}
}

func TestGetBase64(t *testing.T) {
	defer func() { TestHost = nil }()
	for _, test := range []struct {
		reply           string
		want            string
		missing, denied bool
	}{
		{`{"result":{"base64":"+/8=","mime":"image/jpeg","size":2}}`, "+/8=", false, false},
		{`{"result":{"base64":"","size":0}}`, "", false, false},
		{`{"result":{"size":2, "base64":"+/8="}}`, "+/8=", false, false},
		{`{"result":{"base64":"+\/8="}}`, "+/8=", false, false},
		{`{"result":null}`, "", true, false},
		{`{"error":{"code":"PermissionDenied","message":"denied"}}`, "", true, true},
	} {
		TestHost = func(op string, args []byte) []byte {
			if op != "blobs.get" || string(args) != `{"key":"image"}` {
				t.Fatal(op, string(args))
			}
			return []byte(test.reply)
		}
		got, err := Blobs.GetBase64("image")
		if (err != nil) != test.denied || (got == nil) != test.missing || got != nil && *got != test.want {
			t.Fatal(test.reply, got, err)
		}
	}
}

func TestWebSocketEventCarriesContext(t *testing.T) {
	defer Serve(nil)
	var seen *WSEvent
	Serve(&Server{
		Handle: func(*Request, *Context) (*Response, error) { return JSON(200, nil), nil },
		WebSocket: func(event *WSEvent) (*WSReply, error) {
			seen = event
			return nil, nil
		},
	})
	reply := string(Dispatch("ws", map[string]any{"event": "open", "connId": "c1", "req": map[string]any{"path": "/socket"},
		"ctx": map[string]any{"user": map[string]any{"sub": "u1"}, "public": true, "requestId": "r"}}))
	if reply != `{"ok":true,"result":{"accept":true}}` {
		t.Fatal(reply)
	}
	if seen == nil || seen.Ctx == nil || seen.Ctx.User == nil || seen.Ctx.User.Sub != "u1" || !seen.Ctx.Public || seen.Req.Path != "/socket" {
		t.Fatalf("%+v", seen)
	}
	if check := string(Dispatch("check", map[string]any{})); !strings.Contains(check, `"websocket":true`) {
		t.Fatal(check)
	}
}

func TestTickDispatch(t *testing.T) {
	defer Serve(nil)
	Serve(&Server{Handle: func(*Request, *Context) (*Response, error) { return JSON(200, nil), nil }})
	ctx := map[string]any{"storeId": "acme/game", "now": 1000, "dtMs": 50, "tick": 7}
	if got := string(Dispatch("hook", map[string]any{"name": "onTick", "ctx": ctx})); got != `{"ok":true,"result":{"pause":true}}` {
		t.Fatalf("without Tick: %s", got)
	}
	var seen *TickContext
	pause := false
	Serve(&Server{Tick: func(ctx *TickContext) (bool, error) { seen = ctx; return pause, nil }})
	if got := string(Dispatch("hook", map[string]any{"name": "onTick", "ctx": ctx})); got != `{"ok":true,"result":null}` {
		t.Fatal(got)
	}
	if seen == nil || *seen != (TickContext{StoreID: "acme/game", Now: 1000, DtMs: 50, Tick: 7}) {
		t.Fatalf("%+v", seen)
	}
	pause = true
	if got := string(Dispatch("hook", map[string]any{"name": "onTick", "ctx": ctx})); got != `{"ok":true,"result":{"pause":true}}` {
		t.Fatal(got)
	}
	Serve(&Server{Tick: func(*TickContext) (bool, error) { return false, &Error{Code: "Boom", Message: "no"} }})
	if got := string(Dispatch("hook", map[string]any{"name": "onTick", "ctx": ctx})); !strings.Contains(got, `"code":"Boom"`) {
		t.Fatal(got)
	}
}

func TestWebSocketBinary(t *testing.T) {
	defer Serve(nil)
	Serve(&Server{WebSocket: func(event *WSEvent) (*WSReply, error) {
		return &WSReply{Send: []string{event.Text}, SendBinary: [][]byte{event.Binary}}, nil
	}})
	reply := string(Dispatch("ws", map[string]any{"event": "message", "connId": "c1", "binary": "AAEC/w=="}))
	if reply != `{"ok":true,"result":{"send":[""],"sendBinary":["AAEC/w=="]}}` {
		t.Fatal(reply)
	}

	defer func() { TestHost = nil }()
	var calls []string
	TestHost = func(op string, args []byte) []byte {
		calls = append(calls, op+" "+string(args))
		if op == "ws.sendMany" {
			return []byte(`{"result":["c2"]}`)
		}
		return []byte(`{"result":null}`)
	}
	if err := WS.SendBinary("c1", []byte{0xde, 0xad}); err != nil {
		t.Fatal(err)
	}
	failed, err := WS.SendMany([]string{"c1", "c2"}, "hi")
	if err != nil || len(failed) != 1 || failed[0] != "c2" {
		t.Fatal(failed, err)
	}
	if _, err := WS.SendManyBinary([]string{"c1"}, []byte{1}); err != nil {
		t.Fatal(err)
	}
	want := []string{`ws.send {"bytes":"3q0=","connId":"c1"}`, `ws.sendMany {"connIds":["c1","c2"],"text":"hi"}`, `ws.sendMany {"bytes":"AQ==","connIds":["c1"]}`}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", calls)
	}
}

func TestParallelGET(t *testing.T) {
	Serve(&Server{ParallelGET: []string{"/art/*"}, Handle: func(_ *Request, ctx *Context) (*Response, error) {
		return JSON(200, ctx.Isolated), nil
	}})
	defer Serve(nil)
	shape, err := run("check", nil)
	if err != nil || shape.(map[string]any)["parallelGet"].([]string)[0] != "/art/*" {
		t.Fatal(shape, err)
	}
	result, err := run("handle", json.RawMessage(`{"req":{"method":"GET","path":"/art/a"},"ctx":{"isolated":true}}`))
	if err != nil || result.(*Response).JSON != true {
		t.Fatal(result, err)
	}
}
