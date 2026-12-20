package sqldriver

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sync"

	"github.com/amitbet/dynapp-agent/wasmserver/internal/rt"
)

// Function is the Go implementation of an SQL scalar function. args hold
// int64, float64, string, []byte or nil; the result may be any value
// database/sql accepts as a parameter.
type Function func(args []driver.Value) (driver.Value, error)

type function struct {
	Name          string `json:"name"`
	NArgs         int    `json:"nArgs"`
	Deterministic bool   `json:"deterministic"`
	fn            Function
}

var (
	functionsMu sync.RWMutex
	functions   = map[string]*function{}
	// functionDecl is the "functions" member of every db.open, rebuilt on
	// registration.
	functionDecl json.RawMessage

	functionNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{2,63}$`)
)

// MaxFunctions is the most functions one server may register.
const MaxFunctions = 32

func init() { rt.HandleKind("sqlfn", callFunction) }

// RegisterFunction declares an SQL scalar function on every connection
// this driver opens. Call it from init, before the first sql.Open. nArgs
// is the argument count (-1 for any); deterministic functions may be used
// in indexes, generated columns and CHECK constraints. Names are
// lowercase ([a-z_][a-z0-9_]{2,63}), at most MaxFunctions, and may not
// shadow a function SQLite already provides (the agent refuses the
// connection).
//
// The agent calls fn back while it runs the statement that uses it, so fn
// must be pure: compute from args only. It must not use the database (the
// calling connection is busy, and waiting for another one can deadlock)
// or make other host calls; in service mode a host call made inside fn
// fails at once with code InvalidState. It runs in service mode only
// (declare "service": true); a classic per-call server cannot open a
// connection once a function is registered. RegisterFunction panics on an
// invalid or duplicate name, as sql.Register does.
func RegisterFunction(name string, nArgs int, deterministic bool, fn func(args []driver.Value) (driver.Value, error)) {
	if !functionNamePattern.MatchString(name) {
		panic(fmt.Sprintf("sqldriver: invalid function name %q", name))
	}
	if nArgs < -1 || nArgs > 127 {
		panic(fmt.Sprintf("sqldriver: function %s: nArgs must be -1 to 127", name))
	}
	if fn == nil {
		panic("sqldriver: function " + name + " is nil")
	}
	functionsMu.Lock()
	defer functionsMu.Unlock()
	if functions[name] != nil {
		panic("sqldriver: function " + name + " registered twice")
	}
	if len(functions) >= MaxFunctions {
		panic(fmt.Sprintf("sqldriver: more than %d functions", MaxFunctions))
	}
	functions[name] = &function{Name: name, NArgs: nArgs, Deterministic: deterministic, fn: fn}
	list := make([]*function, 0, len(functions))
	for _, f := range functions {
		list = append(list, f)
	}
	functionDecl, _ = json.Marshal(list)
}

func registeredFunctions() json.RawMessage {
	functionsMu.RLock()
	defer functionsMu.RUnlock()
	return functionDecl
}

// callFunction answers an agent "sqlfn" call: {"name":…,"args":[typed…]}.
// It is on the per-row path of every statement that uses a function, so
// the call is parsed and the result encoded by hand.
func callFunction(input []byte) ([]byte, error) {
	name, args, err := decodeCall(input)
	if err != nil {
		return nil, err
	}
	functionsMu.RLock()
	f := functions[name]
	functionsMu.RUnlock()
	if f == nil {
		return nil, errors.New("sqldriver: no function " + name + " is registered")
	}
	result, err := f.fn(args)
	if err != nil {
		return nil, err
	}
	if !driver.IsValue(result) {
		if result, err = driver.DefaultParameterConverter.ConvertValue(result); err != nil {
			return nil, fmt.Errorf("sqldriver: function %s result: %v", name, err)
		}
	}
	return appendValue(nil, result)
}

var errCall = errors.New("sqldriver: invalid sqlfn call")

func decodeCall(input []byte) (name string, args []driver.Value, err error) {
	p := parser{b: input}
	if !p.consume('{') {
		return "", nil, errCall
	}
	for !p.consume('}') {
		key, err := p.str()
		if err != nil || !p.consume(':') {
			return "", nil, errCall
		}
		switch key {
		case "name":
			if name, err = p.str(); err != nil {
				return "", nil, errCall
			}
		case "args":
			if args, err = p.args(); err != nil {
				return "", nil, errCall
			}
		default:
			if err := p.skip(); err != nil {
				return "", nil, errCall
			}
		}
		p.consume(',')
	}
	return name, args, nil
}

func (p *parser) args() ([]driver.Value, error) {
	if !p.consume('[') {
		return nil, errors.New("sqldriver: invalid sqlfn arguments")
	}
	var args []driver.Value
	if p.consume(']') {
		return args, nil
	}
	for {
		value, err := p.value()
		if err != nil {
			return nil, errors.New("sqldriver: invalid sqlfn arguments")
		}
		args = append(args, value)
		if p.consume(',') {
			continue
		}
		if p.consume(']') {
			return args, nil
		}
		return nil, errors.New("sqldriver: invalid sqlfn arguments")
	}
}
