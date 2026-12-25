package hosted

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var updateQuickJS = flag.Bool("update-quickjs", false, "rewrite qjs-stripped.wasm from the qjs module in go.mod")

func TestQuickJSModuleMatchesQJS(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/fastschema/qjs").Output()
	if err != nil {
		t.Skipf("cannot locate the qjs module: %v", err)
	}
	original, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(out)), "qjs.wasm"))
	if err != nil {
		t.Skipf("cannot read qjs.wasm: %v", err)
	}
	stripped, err := stripWasmCustomSections(original)
	if err != nil {
		t.Fatal(err)
	}
	if *updateQuickJS {
		if err := os.WriteFile("qjs-stripped.wasm", stripped, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if !bytes.Equal(stripped, quickJSWasm) {
		t.Fatal("qjs-stripped.wasm does not match the qjs module in go.mod; rerun with -update-quickjs")
	}
}

func TestStripWasmCustomSections(t *testing.T) {
	header := []byte("\x00asm\x01\x00\x00\x00")
	custom := []byte{0, 3, 1, 'x', 9}      // custom section "x", payload 9
	typeSec := []byte{1, 4, 1, 0x60, 0, 0} // one func type () -> ()
	module := append(append(append(append([]byte{}, header...), custom...), typeSec...), custom...)
	got, err := stripWasmCustomSections(module)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte{}, header...), typeSec...)
	if !bytes.Equal(got, want) {
		t.Fatalf("got %x, want %x", got, want)
	}
	if _, err := stripWasmCustomSections(append(append([]byte{}, header...), 1, 9, 0)); err == nil {
		t.Fatal("truncated section accepted")
	}
}
