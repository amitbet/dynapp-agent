//go:build !wasip1

package wasmserver

// Outside wasip1 there is no agent: host calls go to TestHost, so handlers
// can be unit-tested with plain `go test`.

// TestHost answers host API calls in native tests. It receives the op and
// its JSON args and returns {"result": ...} or {"error": {...}}. nil makes
// every host call fail with code "NoHost".
var TestHost func(op string, args []byte) []byte

func transport(op string, args []byte) []byte {
	if TestHost == nil {
		return []byte(`{"error":{"code":"NoHost","message":"host APIs need the DynApp agent (set wasmserver.TestHost in tests)"}}`)
	}
	return TestHost(op, args)
}

// Dispatch runs one agent call against the registered server, as the agent
// would, and returns the reply envelope. For native tests.
func Dispatch(kind string, input any) []byte {
	payload, err := marshalCall(kind, input)
	if err != nil {
		return failure(&wireError{Message: err.Error(), Code: "Internal"})
	}
	return dispatch(payload)
}

// hosted reports whether host calls reach a real agent.
func hosted() bool { return false }
