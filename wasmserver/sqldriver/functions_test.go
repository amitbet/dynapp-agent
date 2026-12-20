package sqldriver

import (
	"bytes"
	"database/sql/driver"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/amitbet/dynapp-agent/wasmserver"
	"github.com/amitbet/dynapp-agent/wasmserver/internal/rt"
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

func TestFunctionFrames(t *testing.T) {
	resetFunctions(t)
	RegisterFunction("join_args", -1, true, func(args []driver.Value) (driver.Value, error) {
		return jsonOf(args), nil
	})
	RegisterFunction("fail_now", 0, false, func([]driver.Value) (driver.Value, error) { return nil, errors.New("nope") })
	RegisterFunction("blob_out", 0, false, func([]driver.Value) (driver.Value, error) { return []byte{1, 2}, nil })
	RegisterFunction("panic_now", 0, false, func([]driver.Value) (driver.Value, error) { panic("boom") })
	handler := rt.Frames(frameKindSQLFunction)
	id := []byte{9, 0, 0, 0, 0, 0, 0, 0}
	frame := func(name string, values ...[]byte) []byte {
		b := append([]byte{byte(len(name))}, name...)
		b = append(b, byte(len(values)))
		for _, v := range values {
			b = append(b, v...)
		}
		return b
	}
	i64 := binary.LittleEndian.AppendUint64([]byte{frameInt}, uint64(1<<40))
	f64 := binary.LittleEndian.AppendUint64([]byte{frameFloat}, math.Float64bits(2.5))
	text := append(binary.LittleEndian.AppendUint32([]byte{frameText}, 2), "hé"[:2]...)
	blob := append(binary.LittleEndian.AppendUint32([]byte{frameBlob}, 3), 0, 1, 2)
	out := handler(frame("join_args", i64, f64, text, []byte{frameNull}, blob), append([]byte{}, id...))
	if !bytes.HasPrefix(out, id) || out[8] != 0 || out[9] != frameText || string(out[14:]) != `[1099511627776,2.5,"h\ufffd",null,"AAEC"]` {
		t.Fatalf("%q", out)
	}
	if out := handler(frame("blob_out"), append([]byte{}, id...)); !bytes.Equal(out[8:], []byte{0, frameBlob, 2, 0, 0, 0, 1, 2}) {
		t.Fatalf("%v", out)
	}
	for name, message := range map[string]string{"fail_now": "nope", "missing_fn": "no function missing_fn"} {
		if out := handler(frame(name), append([]byte{}, id...)); out[8] != 1 || !strings.Contains(string(out[9:]), message) {
			t.Fatalf("%s: %q", name, out)
		}
	}
	if out := handler([]byte{40, 'x'}, append([]byte{}, id...)); out[8] != 1 {
		t.Fatalf("malformed: %q", out)
	}
	if out := handler(frame("join_args", []byte{frameText, 200, 0, 0, 0}), append([]byte{}, id...)); out[8] != 1 {
		t.Fatalf("overlong: %q", out)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the handler swallowed a panic (wasmserver/service reports it)")
			}
		}()
		handler(frame("panic_now"), append([]byte{}, id...))
	}()
}
