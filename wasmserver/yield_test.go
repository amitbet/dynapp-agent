//go:build !wasip1

package wasmserver

import "testing"

func TestYieldNativeIsNoOp(t *testing.T) {
	calls := 0
	TestHost = func(string, []byte) []byte { calls++; return []byte(`{"result":null}`) }
	defer func() { TestHost = nil }()
	lastYield.Store(0)
	for range 1000 {
		Yield()
	}
	if calls != 0 {
		t.Fatalf("native Yield made %d host calls", calls)
	}
}
