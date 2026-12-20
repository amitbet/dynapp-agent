package wasmserver

import (
	"errors"
	"fmt"
	"runtime/debug"

	"github.com/amitbet/dynapp-agent/wasmserver/internal/rt"
)

// dispatchKind answers a call for a registered kind handler (rt.HandleKind)
// with the envelope dispatch would build, minus a decode of the call and a
// re-encode of the result: those dominate small, frequent calls such as
// SQL function callbacks.
func dispatchKind(handler rt.KindHandler, input []byte) (reply []byte) {
	defer func() {
		if recovered := recover(); recovered != nil {
			reply = failure(&wireError{Message: fmt.Sprint(recovered), Code: "Panic", Stack: string(debug.Stack())})
		}
	}()
	result, err := handler(input)
	if err != nil {
		wire := &wireError{Message: err.Error()}
		var coded *Error
		if errors.As(err, &coded) {
			wire.Message, wire.Code = coded.Message, coded.Code
		}
		return failure(wire)
	}
	if len(result) == 0 {
		result = []byte("null")
	}
	reply = make([]byte, 0, len(result)+22)
	reply = append(reply, `{"ok":true,"result":`...)
	reply = append(reply, result...)
	return append(reply, '}')
}
