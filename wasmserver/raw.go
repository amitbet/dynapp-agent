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
	return decodeReply(transport(op, args))
}

// CallBinary is CallRaw for ops that can answer with bytes instead of JSON
// ("raw": true): it returns those bytes, or else the result's JSON.
func CallBinary(op string, args []byte) (data []byte, result json.RawMessage, err error) {
	reply := transport(op, args)
	if len(reply) > 0 && reply[0] == 0 { // JSON never starts with a zero byte
		return reply[1:], nil, nil
	}
	result, err = decodeReply(reply)
	return nil, result, err
}

func decodeReply(reply []byte) (json.RawMessage, error) {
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
