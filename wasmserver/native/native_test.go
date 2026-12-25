package native_test

import (
	"testing"

	"github.com/amitbet/dynapp-agent/wasmserver/native/nativecheck"
)

func TestMatchesStandardLibrary(t *testing.T) {
	if err := nativecheck.Run(); err != nil {
		t.Fatal(err)
	}
}
