package sqldriver

import (
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"
	"unsafe"

	"github.com/amitbet/dynapp-agent/wasmserver/internal/rt"
)

// Binary frames for SQL function calls: an agent that supports them sends
// each call as a frame instead of a JSON "sqlfn" event when db.open asks
// for functionWire "frames1" (agents that do not ignore the field and keep
// sending JSON, which callFunction still answers). The layout is in the
// agent's shellagent/hosted/db_functions_frame.go.

const (
	functionWire         = "frames1"
	frameKindSQLFunction = 1

	frameNull  = 0
	frameInt   = 1
	frameFloat = 2
	frameText  = 3
	frameBlob  = 4
)

func init() { rt.HandleFrames(frameKindSQLFunction, callFunctionFrame) }

var errFrame = errors.New("sqldriver: malformed function call frame")

// callFunctionFrame answers one framed call; out holds the event id.
func callFunctionFrame(payload, out []byte) []byte {
	idOnly := out
	result, err := runFunctionFrame(payload)
	if err == nil {
		out = append(out, 0)
		out, err = appendFrameValue(out, result)
	}
	if err != nil {
		out = append(append(idOnly[:len(idOnly):len(idOnly)], 1), err.Error()...)
	}
	return out
}

func runFunctionFrame(payload []byte) (driver.Value, error) {
	if len(payload) < 2 || len(payload) < 2+int(payload[0]) {
		return nil, errFrame
	}
	nameBytes := payload[1 : 1+payload[0]]
	rest := payload[1+len(nameBytes):]
	functionsMu.RLock()
	f := functions[string(nameBytes)]
	functionsMu.RUnlock()
	if f == nil {
		return nil, errors.New("sqldriver: no function " + string(nameBytes) + " is registered")
	}
	argc := int(rest[0])
	rest = rest[1:]
	args := make([]driver.Value, argc)
	for i := range args {
		if len(rest) < 1 {
			return nil, errFrame
		}
		tag := rest[0]
		rest = rest[1:]
		switch tag {
		case frameNull:
		case frameInt, frameFloat:
			if len(rest) < 8 {
				return nil, errFrame
			}
			bits := binary.LittleEndian.Uint64(rest)
			rest = rest[8:]
			if tag == frameInt {
				args[i] = int64(bits)
			} else {
				args[i] = math.Float64frombits(bits)
			}
		case frameText, frameBlob:
			if len(rest) < 4 {
				return nil, errFrame
			}
			n := binary.LittleEndian.Uint32(rest)
			if uint64(n) > uint64(len(rest)-4) {
				return nil, errFrame
			}
			// The payload is not reused, so values may alias it.
			data := rest[4 : 4+n : 4+n]
			rest = rest[4+n:]
			if tag == frameBlob {
				args[i] = data
			} else {
				args[i] = unsafe.String(unsafe.SliceData(data), len(data))
			}
		default:
			return nil, errFrame
		}
	}
	result, err := f.fn(args)
	if err != nil {
		return nil, err
	}
	if !driver.IsValue(result) {
		if result, err = driver.DefaultParameterConverter.ConvertValue(result); err != nil {
			return nil, fmt.Errorf("sqldriver: function %s result: %v", f.Name, err)
		}
	}
	return result, nil
}

func appendFrameValue(out []byte, value driver.Value) ([]byte, error) {
	switch v := value.(type) {
	case nil:
		return append(out, frameNull), nil
	case int64:
		return binary.LittleEndian.AppendUint64(append(out, frameInt), uint64(v)), nil
	case float64:
		return binary.LittleEndian.AppendUint64(append(out, frameFloat), math.Float64bits(v)), nil
	case bool:
		n := uint64(0)
		if v {
			n = 1
		}
		return binary.LittleEndian.AppendUint64(append(out, frameInt), n), nil
	case string:
		out = binary.LittleEndian.AppendUint32(append(out, frameText), uint32(len(v)))
		return append(out, v...), nil
	case []byte:
		out = binary.LittleEndian.AppendUint32(append(out, frameBlob), uint32(len(v)))
		return append(out, v...), nil
	case time.Time:
		return appendFrameValue(out, v.Format("2006-01-02 15:04:05.999999999-07:00"))
	}
	return nil, fmt.Errorf("sqldriver: unsupported result type %T", value)
}
