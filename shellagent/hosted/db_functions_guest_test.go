package hosted

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	sqlfnGuestMu    sync.Mutex
	sqlfnGuestCache = map[string][]byte{}
)

// sqlfnGuest builds wasmserver/testdata/sqlfnguest with main.flavor set,
// once per flavor and test binary.
func sqlfnGuest(t testing.TB, flavor string) []byte {
	t.Helper()
	sqlfnGuestMu.Lock()
	defer sqlfnGuestMu.Unlock()
	if code := sqlfnGuestCache[flavor]; code != nil {
		return code
	}
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goTool); err != nil {
		goTool = "go"
	}
	output := filepath.Join(t.TempDir(), "server.wasm")
	command := exec.Command(goTool, "build", "-buildmode=c-shared", "-ldflags=-X=main.flavor="+flavor, "-o", output, "./testdata/sqlfnguest")
	command.Dir = filepath.Join("..", "..", "wasmserver")
	command.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("building sqlfnguest: %v\n%s", err, out)
	}
	code, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	sqlfnGuestCache[flavor] = code
	return code
}

func startSQLFnService(t testing.TB, flavor string) (*serviceSandbox, *hostAPI) {
	t.Helper()
	spec := serviceTestSpec(t, true, perm(PermStore, "databases", []any{"docs"}))
	sb, host := newTestServiceSandbox(t, spec, sqlfnGuest(t, flavor))
	startService(t, sb)
	if _, err := sb.Call("hook", map[string]any{"name": "onStart", "ctx": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	return sb, host
}

func sqlfnPath(t testing.TB, sb sandbox, path string) any {
	t.Helper()
	response := mustCallPath(t, sb, path)
	if response["status"] != float64(200) {
		t.Fatalf("%s: %v", path, response)
	}
	return response["json"]
}

// TestSQLFunctionsWasmGuest: functions registered with
// sqldriver.RegisterFunction run in the guest from a trigger, an UPSERT,
// a SELECT list and a WHERE clause.
func TestSQLFunctionsWasmGuest(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	sb, host := startSQLFnService(t, "a")
	started := time.Now()
	if got := sqlfnPath(t, sb, "/setup?n=1000"); got != float64(1000) {
		t.Fatal(got)
	}
	t.Logf("1000 inserts through pack_text and the unpack_text trigger: %v", time.Since(started))
	result := sqlfnPath(t, sb, "/select?like=row 99%").(map[string]any)
	titles := result["titles"].([]any)
	if len(titles) != 11 || titles[0] != "row 99 of a" || titles[10] != "row 999 of a" {
		t.Fatal(titles)
	}
	if result["audited"] != float64(1000) || result["firstAudit"] != "ROW 1 OF A" || result["prefix"] != "PK1a" {
		t.Fatal(result)
	}
	if got := sqlfnPath(t, sb, "/upsert"); got != "row 1 of a!" {
		t.Fatal(got)
	}
	if got := sqlfnPath(t, sb, "/foreign").(string); !strings.Contains(got, "unpack_text") || !strings.Contains(got, "not packed by this server") {
		t.Fatal(got)
	}
	if got := sqlfnPath(t, sb, "/host-inside").(string); !strings.Contains(got, "not allowed inside a SQL function") {
		t.Fatalf("a host call inside a SQL function: %s", got)
	}
	if n := sqlFunctionBindingCount(); n < 3 {
		t.Fatalf("%d bindings", n)
	}
	host.resetDatabases()
}

// TestSQLFunctionsTwoInstalls: two servers declare the same names with
// different implementations; each statement calls its own guest.
func TestSQLFunctionsTwoInstalls(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	servers := map[string]*serviceSandbox{}
	for _, flavor := range []string{"a", "b"} {
		servers[flavor], _ = startSQLFnService(t, flavor)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for flavor, sb := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, path := range []string{"/setup?n=300", "/select?like=row 29%"} {
				response, err := callPath(sb, path)
				if err != nil || response["status"] != float64(200) {
					errs <- fmt.Errorf("%s %s: %v %v", flavor, path, response, err)
					return
				}
				if path[1] != 's' || path[2] != 'e' || path[3] != 'l' {
					continue
				}
				result := response["json"].(map[string]any)
				titles := result["titles"].([]any)
				if len(titles) != 11 || titles[0] != "row 29 of "+flavor || result["prefix"] != "PK1"+flavor {
					errs <- fmt.Errorf("%s routed elsewhere: %v", flavor, result)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// TestSQLFunctionsGuestCrash: a guest that dies inside a callback fails
// the statement promptly, and the restart releases the bindings.
func TestSQLFunctionsGuestCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	before := sqlFunctionBindingCount()
	sb, host := startSQLFnService(t, "a")
	sqlfnPath(t, sb, "/setup?n=1")
	started := time.Now()
	_, err := callPath(sb, "/crash")
	if err == nil {
		t.Fatal("the crash went unnoticed")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the crash took %v to fail the call", elapsed)
	}
	t.Logf("crash mid-callback: %v after %v", err, time.Since(started))
	// The host op that ran the statement must finish too: resetting the
	// databases (what recoverRuntime does) waits for in-flight handles.
	done := make(chan struct{})
	go func() { host.resetDatabases(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the statement is still running after the crash")
	}
	if n := sqlFunctionBindingCount(); n != before {
		t.Fatalf("bindings %d after restart, %d before", n, before)
	}
}

// TestSQLFunctionsClassicRefused: a per-call (classic) server cannot open
// a connection that declares functions.
func TestSQLFunctionsClassicRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a Wasm module")
	}
	spec := serviceTestSpec(t, false, perm(PermStore, "databases", []any{"docs"}))
	host := newTestHost(t, spec)
	built, err := newSandbox(spec, sqlfnGuest(t, "a"), host, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()
	if err := built.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := built.Call("hook", map[string]any{"name": "onStart", "ctx": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	response := mustCallPath(t, built, "/setup?n=1")
	if response["status"] != float64(500) || !strings.Contains(fmt.Sprint(response["json"]), "service mode") {
		t.Fatalf("classic: %v", response)
	}
}

// BenchmarkSQLFunctionWasmSelect1000 reports the per-row cost of an SQL
// function implemented in the guest: a 1000-row SELECT calling it once
// per row, against the same SELECT without it.
func BenchmarkSQLFunctionWasmSelect1000(b *testing.B) {
	sb, _ := startSQLFnService(b, "a")
	sqlfnPath(b, sb, "/setup?n=1000")
	sizes := sqlfnPath(b, sb, "/setup-big").(map[string]any)
	b.Logf("big rows: %.0f-byte packed blob in, %.0f-byte text out", sizes["packed"], sizes["text"])
	for _, variant := range []struct{ name, path string }{{"plain", "/bench?fn=0"}, {"same_value", "/bench?fn=same"}, {"unpack_text", "/bench?fn=1"},
		{"big/decode_in_guest", "/bench?fn=bigraw"}, {"big/unpack_text", "/bench?fn=big"}, {"big/length_unpack_text", "/bench?fn=biglen"}, {"big/noesc", "/bench?fn=bignoesc"}} {
		b.Run(variant.name, func(b *testing.B) {
			var guestMicros, decodeMicros float64
			for b.Loop() {
				result := sqlfnPath(b, sb, variant.path).(map[string]any)
				if result["rows"] != float64(1000) {
					b.Fatal(result)
				}
				guestMicros += result["micros"].(float64)
				decodeMicros += result["decodeMicros"].(float64)
			}
			b.ReportMetric(guestMicros/float64(b.N)/1000, "µs/row")
			if decodeMicros > 0 {
				b.ReportMetric(decodeMicros/float64(b.N)/1000, "decode-µs/row")
			}
		})
	}
}
