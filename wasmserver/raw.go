package wasmserver

import (
	"bytes"
	"encoding/json"
)

// CallRaw runs host API op with args already encoded as JSON and returns
// the result's JSON without decoding it. Packages that decode large
// results themselves (sqldriver) use it; most code wants Call.
func CallRaw(op string, args []byte) (json.RawMessage, error) {
	if args == nil {
		args = []byte("null")
	}
	reply := transport(op, args)
	// The agent writes {"result":…} exactly; skip re-scanning big results.
	const prefix = `{"result":`
	if bytes.HasPrefix(reply, []byte(prefix)) && len(reply) > len(prefix) && reply[len(reply)-1] == '}' {
		return reply[len(prefix) : len(reply)-1], nil
	}
	var decoded struct {
		Result json.RawMessage `json:"result"`
		Error  *Error          `json:"error"`
	}
	if err := json.Unmarshal(reply, &decoded); err != nil {
		return nil, &Error{Code: "Internal", Message: "invalid host reply: " + err.Error()}
	}
	if decoded.Error != nil {
		return nil, decoded.Error
	}
	return decoded.Result, nil
}
