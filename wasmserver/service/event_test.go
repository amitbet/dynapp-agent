package service

import "testing"

func TestParseEvent(t *testing.T) {
	cases := []struct {
		reply, input string
		id           uint64
		ok           bool
	}{
		{`{"result":{"id":7,"kind":"handle","input":{"req":{"path":"/}}"}}}}`, `{"kind":"handle","input":{"req":{"path":"/}}"}}}`, 7, true},
		{`{"result":{"input":{},"kind":"check","id":3}}`, `{"kind":"check","input":{}}`, 3, true},
		{`{"result":{"id":2,"kind":"hook"}}`, `{"kind":"hook","input":null}`, 2, true},
		{`{"error":{"code":"Busy","message":"x"}}`, "", 0, false},
		{`{"result":{"id":0,"kind":"check","input":{}}}`, "", 0, false},
		{`not json`, "", 0, false},
	}
	for _, c := range cases {
		id, input, ok := parseEvent([]byte(c.reply))
		if id != c.id || ok != c.ok || string(input) != c.input {
			t.Errorf("%s: got %d %q %v", c.reply, id, input, ok)
		}
	}
}

func TestSplitCall(t *testing.T) {
	_, call, ok := parseEvent([]byte(`{"result":{"id":3,"kind":"sqlfn","input":{"name":"f_x","args":[1]}}}`))
	if !ok {
		t.Fatal("parseEvent")
	}
	kind, body, ok := splitCall(call)
	if !ok || kind != "sqlfn" || string(body) != `{"name":"f_x","args":[1]}` {
		t.Fatalf("%q %q %v", kind, body, ok)
	}
	for _, bad := range []string{`{"input":1,"kind":"x"}`, `{"kind":"a\"b","input":1}`, `{"kind":"","input":1}`, `{"kind":"x","input":1`} {
		if _, _, ok := splitCall([]byte(bad)); ok {
			t.Fatal(bad)
		}
	}
}
