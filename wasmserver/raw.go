package wasmserver

import (
	"bytes"
	"encoding/binary"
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

// callData runs an op whose result carries bytes. It asks for them as they
// are and decodes the other fields into out; a host that answers in JSON
// only (a test's) sends base64. found is false for a null result.
func callData(op string, args map[string]any, out any) (data []byte, found bool, err error) {
	args["raw"] = true
	encoded, err := json.Marshal(args)
	if err != nil {
		return nil, false, &Error{Code: "InvalidArgument", Message: err.Error()}
	}
	reply, result, err := CallBinary(op, encoded)
	if err != nil {
		return nil, false, err
	}
	fields := []byte(result)
	if reply != nil {
		if fields, data, err = cutData(reply); err != nil {
			return nil, false, err
		}
	} else {
		var plain *struct {
			Base64 string `json:"base64"`
		}
		if err := json.Unmarshal(result, &plain); err != nil {
			return nil, false, &Error{Code: "Internal", Message: "invalid host reply: " + err.Error()}
		}
		if plain == nil {
			return nil, false, nil
		}
		if data, err = decodeB64(plain.Base64); err != nil {
			return nil, false, err
		}
	}
	if out != nil {
		if err := json.Unmarshal(fields, out); err != nil {
			return nil, false, &Error{Code: "Internal", Message: "invalid host reply: " + err.Error()}
		}
	}
	return data, true, nil
}

// cutData splits a u32 length, that much JSON and the bytes after it.
func cutData(packed []byte) (fields, data []byte, err error) {
	if len(packed) < 4 || uint64(binary.LittleEndian.Uint32(packed)) > uint64(len(packed)-4) {
		return nil, nil, &Error{Code: "Internal", Message: "invalid host reply"}
	}
	end := 4 + int(binary.LittleEndian.Uint32(packed))
	return packed[4:end:end], packed[end:], nil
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
