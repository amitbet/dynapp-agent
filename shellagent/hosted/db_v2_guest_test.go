package hosted

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// buildGuest builds a wasmserver testdata guest to a Wasm reactor.
func buildGuest(t testing.TB, dir string) []byte {
	t.Helper()
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goTool); err != nil {
		goTool = "go"
	}
	output := filepath.Join(t.TempDir(), "server.wasm")
	command := exec.Command(goTool, "build", "-buildmode=c-shared", "-o", output, "./testdata/"+dir)
	command.Dir = filepath.Join("..", "..", "wasmserver")
	command.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("building %s: %v\n%s", dir, err, out)
	}
	code, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// TestWasmGuestDatabaseSQL runs wasmserver/testdata/dbguest: database/sql
// over sqldriver with attached databases, BLOB vectors, a 25k-row cursor
// scan, transactions and a read-only pool.
func TestWasmGuestDatabaseSQL(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	code := buildGuest(t, "dbguest")
	spec := wasmTestSpec(t, perm(PermStore, "databases", []any{"catalog", "curation", "ai"}))
	sb, host := newTestWasmSandbox(t, spec, code)
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Call("hook", map[string]any{"name": "onStart", "ctx": map[string]any{"storeId": "acme/items-server"}}); err != nil {
		t.Fatal(err)
	}
	call := func(path string) any {
		t.Helper()
		started := time.Now()
		response := wasmHandle(t, sb, "GET", path, "u1", nil)
		if response["status"] != float64(200) {
			t.Fatalf("%s: %v\n%s", path, response, logText(host))
		}
		t.Logf("%s took %v", path, time.Since(started))
		return response["json"]
	}
	// Rows as frames and as JSON decode alike.
	if got, ok := call("/frames").(float64); !ok || got != 21*7 {
		t.Fatal(call("/frames"))
	}
	if got := call("/setup"); got != "ok" {
		t.Fatal(got)
	}
	if got := call("/vectors"); got != float64(25) {
		t.Fatal(got)
	}
	scan := call("/scan").(map[string]any)
	if scan["count"] != float64(25000) || scan["sum"] != float64(25000*25001/2) || scan["scores"] != float64(25000*25001/2)/4 {
		t.Fatal(scan)
	}
	if got := call("/tx").([]any); got[0] != float64(1) || got[1] != float64(0) {
		t.Fatal(got)
	}
	refused := call("/refused").([]any)
	if !strings.Contains(refused[0].(string), "readonly") || !strings.Contains(refused[1].(string), "too many attached") || !strings.Contains(refused[2].(string), "DETACH") {
		t.Fatal(refused)
	}
	// The guest's pools stay within the handle limit and leave no cursors.
	if n := len(host.namedHandles()); n == 0 || n > 6 || len(host.dbs.cursors) != 0 {
		t.Fatalf("%d handles, %d cursors", n, len(host.dbs.cursors))
	}
}
