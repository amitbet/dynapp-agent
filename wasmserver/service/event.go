package service

import (
	"bytes"
	"encoding/json"
	"strconv"
)

type event struct {
	ID    uint64          `json:"id"`
	Kind  string          `json:"kind"`
	Input json.RawMessage `json:"input"`
}

// parseEvent turns a service.next reply into the event id and the
// {"kind","input"} call dispatch takes. The agent writes the event as
// {"result":{"id":N,"kind":…,"input":…}}; that layout is sliced without
// decoding the input (a full decode costs more than most handlers).
// Anything else goes through encoding/json.
func parseEvent(reply []byte) (uint64, []byte, bool) {
	const prefix = `{"result":{"id":`
	if rest, ok := bytes.CutPrefix(reply, []byte(prefix)); ok {
		digits := 0
		for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
			digits++
		}
		id, err := strconv.ParseUint(string(rest[:digits]), 10, 64)
		body := rest[digits:]
		kind, hasKind := bytes.CutPrefix(body, []byte(`,"kind":"`))
		end := bytes.IndexAny(kind, `"\\`)
		if err == nil && id > 0 && hasKind && end > 0 && kind[end] == '"' &&
			bytes.HasPrefix(kind[end+1:], []byte(`,"input":`)) && bytes.HasSuffix(body, []byte("}}")) {
			// {"kind":…,"input":…}
			input := make([]byte, 0, len(body))
			input = append(input, '{')
			input = append(input, body[1:len(body)-1]...)
			return id, input, true
		}
	}
	var decoded struct {
		Result *event `json:"result"`
	}
	if err := json.Unmarshal(reply, &decoded); err != nil || decoded.Result == nil || decoded.Result.ID == 0 {
		return 0, nil, false
	}
	ev := decoded.Result
	input := make([]byte, 0, len(ev.Input)+len(ev.Kind)+24)
	input = append(input, `{"kind":`...)
	input = strconv.AppendQuote(input, ev.Kind)
	input = append(input, `,"input":`...)
	if len(ev.Input) == 0 {
		input = append(input, "null"...)
	} else {
		input = append(input, ev.Input...)
	}
	input = append(input, '}')
	return ev.ID, input, true
}
