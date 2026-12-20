package sqldriver

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/amitbet/dynapp-agent/wasmserver"
)

func resetFunctions(t *testing.T) {
	t.Cleanup(func() {
		functionsMu.Lock()
		functions, functionDecl = map[string]*function{}, nil
		functionsMu.Unlock()
	})
}

func TestRegisterFunctionDispatch(t *testing.T) {
	resetFunctions(t)
	RegisterFunction("echo_args", -1, true, func(args []driver.Value) (driver.Value, error) {
		parts := make([]string, len(args))
		for i, arg := range args {
			parts[i] = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(
				strings.ReplaceAll(jsonOf(arg), "\n", ""), " ", ""), "\t", ""))
		}
		return strings.Join(parts, "|"), nil
	})
	RegisterFunction("fail_now", 0, false, func([]driver.Value) (driver.Value, error) { return nil, errors.New("nope") })
	RegisterFunction("small_int", 0, false, func([]driver.Value) (driver.Value, error) { return int32(7), nil })
	RegisterFunction("when_now", 0, false, func([]driver.Value) (driver.Value, error) {
		return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), nil
	})

	reply := string(wasmserver.Dispatch("sqlfn", json.RawMessage(`{"name":"echo_args","args":[1,2.5,"x",{"b":"AAE="},null,-3]}`)))
	if reply != `{"ok":true,"result":"1|2.5|\"x\"|\"AAE=\"|null|-3"}` {
		t.Fatal(reply)
	}
	if reply := string(wasmserver.Dispatch("sqlfn", json.RawMessage(`{"name":"echo_args","args":[]}`))); reply != `{"ok":true,"result":""}` {
		t.Fatal(reply)
	}
	if reply := string(wasmserver.Dispatch("sqlfn", json.RawMessage(`{"name":"small_int","args":[]}`))); reply != `{"ok":true,"result":7}` {
		t.Fatal(reply)
	}
	if reply := string(wasmserver.Dispatch("sqlfn", json.RawMessage(`{"name":"when_now","args":[]}`))); reply != `{"ok":true,"result":{"t":"2026-01-02T03:04:05Z"}}` {
		t.Fatal(reply)
	}
	for _, input := range []string{`{"name":"fail_now","args":[]}`, `{"name":"missing_fn","args":[]}`, `{"name":"echo_args","args":[1,}`} {
		if reply := string(wasmserver.Dispatch("sqlfn", json.RawMessage(input))); !strings.Contains(reply, `"ok":false`) {
			t.Fatal(input, reply)
		}
	}

	host := &fakeHost{}
	host.install(t)
	connector, _ := NewConnector("main")
	cn, err := connector.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_ = cn.Close()
	var opened struct {
		Functions []map[string]any `json:"functions"`
	}
	_ = json.Unmarshal([]byte(strings.TrimPrefix(host.calls[0], "db.open ")), &opened)
	if len(opened.Functions) != 4 {
		t.Fatalf("db.open did not declare the functions: %s", host.calls[0])
	}
}

func TestRegisterFunctionRejects(t *testing.T) {
	resetFunctions(t)
	RegisterFunction("good_name", 1, false, func([]driver.Value) (driver.Value, error) { return nil, nil })
	for _, bad := range []func(){
		func() {
			RegisterFunction("ab", 1, false, func([]driver.Value) (driver.Value, error) { return nil, nil })
		},
		func() {
			RegisterFunction("Bad", 1, false, func([]driver.Value) (driver.Value, error) { return nil, nil })
		},
		func() {
			RegisterFunction("good_name", 1, false, func([]driver.Value) (driver.Value, error) { return nil, nil })
		},
		func() {
			RegisterFunction("nargs_bad", 128, false, func([]driver.Value) (driver.Value, error) { return nil, nil })
		},
		func() { RegisterFunction("nil_fn", 1, false, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("accepted")
				}
			}()
			bad()
		}()
	}
}

func jsonOf(v driver.Value) string {
	data, _ := json.Marshal(v)
	return string(data)
}
