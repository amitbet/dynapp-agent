package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type builtWasm struct {
	once sync.Once
	code []byte
	err  error
}

var (
	serviceGuestWasm  builtWasm
	serviceReturnWasm builtWasm
)

// buildWasmOnce builds pkg (relative to dir) as a wasip1 reactor once per
// test binary.
func buildWasmOnce(t testing.TB, cache *builtWasm, dir, pkg string) []byte {
	t.Helper()
	cache.once.Do(func() {
		goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
		if _, err := os.Stat(goTool); err != nil {
			goTool = "go"
		}
		out, err := os.MkdirTemp("", "dynapp-service-")
		if err != nil {
			cache.err = err
			return
		}
		defer os.RemoveAll(out)
		output := filepath.Join(out, "server.wasm")
		command := exec.Command(goTool, "build", "-buildmode=c-shared", "-o", output, pkg)
		command.Dir = dir
		command.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
		if combined, err := command.CombinedOutput(); err != nil {
			cache.err = fmt.Errorf("building %s: %v\n%s", pkg, err, combined)
			return
		}
		cache.code, cache.err = os.ReadFile(output)
	})
	if cache.err != nil {
		t.Fatal(cache.err)
	}
	return cache.code
}

func serviceGuest(t testing.TB) []byte {
	return buildWasmOnce(t, &serviceGuestWasm, filepath.Join("..", "..", "wasmserver"), "./testdata/serviceguest")
}

func serviceTestSpec(t testing.TB, service bool, permissions ...map[string]any) *Spec {
	t.Helper()
	list := []any{}
	for _, p := range permissions {
		list = append(list, p)
	}
	spec, err := ParseSpec(map[string]any{
		"runtime": "wasm", "entry": "server.wasm", "service": service,
		"provides":    []any{map[string]any{"api": "acme/items", "v": float64(1)}},
		"permissions": list,
	})
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

func newTestHost(t testing.TB, spec *Spec) *hostAPI {
	dir := t.TempDir()
	host := &hostAPI{spec: spec, dataDir: filepath.Join(dir, "data"), log: newServerLog(filepath.Join(dir, "server.log")),
		config: func() map[string]any { return map[string]any{} }}
	t.Cleanup(func() { host.close(); host.log.Close() })
	return host
}

func newTestServiceSandbox(t testing.TB, spec *Spec, code []byte) (*serviceSandbox, *hostAPI) {
	t.Helper()
	host := newTestHost(t, spec)
	built, err := newSandbox(spec, code, host, 0)
	if err != nil {
		t.Fatal(err)
	}
	sb, ok := built.(*serviceSandbox)
	if !ok {
		t.Fatalf("newSandbox built %T", built)
	}
	t.Cleanup(sb.Close)
	return sb, host
}

func serviceRequest(path string) map[string]any {
	request := map[string]any{"method": "GET", "path": path, "query": map[string]string{}, "headers": map[string]string{}}
	if before, query, ok := strings.Cut(path, "?"); ok {
		request["path"] = before
		values := map[string]string{}
		for _, pair := range strings.Split(query, "&") {
			key, value, _ := strings.Cut(pair, "=")
			values[key] = value
		}
		request["query"] = values
	}
	return map[string]any{"req": request, "ctx": map[string]any{"user": map[string]any{"sub": "u1"}, "api": "acme/items", "requestId": "r"}}
}

func callPath(sb sandbox, path string) (map[string]any, error) {
	raw, err := sb.Call("handle", serviceRequest(path))
	if err != nil {
		return nil, err
	}
	var response map[string]any
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, fmt.Errorf("%s: %s", path, raw)
	}
	return response, nil
}

func mustCallPath(t testing.TB, sb sandbox, path string) map[string]any {
	t.Helper()
	response, err := callPath(sb, path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return response
}

func startService(t testing.TB, sb *serviceSandbox) {
	t.Helper()
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Call("check", map[string]any{}); err != nil {
		t.Fatal(err)
	}
}

// (1) Twenty requests, each waiting on a 200 ms host op, finish in about
// one op's latency.
func TestServiceConcurrentHostOps(t *testing.T) {
	slow := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte("done"))
	}))
	defer slow.Close()
	spec := serviceTestSpec(t, true, perm(PermNet, "connect", []any{slow.URL + "/api/"}))
	sb, host := newTestServiceSandbox(t, spec, serviceGuest(t))
	client := slow.Client()
	client.Transport.(*http.Transport).MaxIdleConnsPerHost = 32
	host.client = client
	startService(t, sb)

	run := func(path string) time.Duration {
		started := time.Now()
		var wg sync.WaitGroup
		errs := make(chan error, 20)
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				response, err := callPath(sb, path)
				if err == nil && response["status"] != float64(200) {
					err = fmt.Errorf("response %v", response)
				}
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		return time.Since(started)
	}
	elapsed := run("/slow?url=" + slow.URL + "/api/x")
	t.Logf("20 concurrent 200 ms net.request calls: %v", elapsed)
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("20 concurrent slow host ops took %v; they did not overlap", elapsed)
	}
	// Guest timers overlap as well.
	elapsed = run("/sleep?ms=200")
	t.Logf("20 concurrent 200 ms guest sleeps: %v", elapsed)
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("20 concurrent sleeps took %v", elapsed)
	}
}

// (2) A goroutine started in onStart keeps running between calls.
func TestServiceBackgroundGoroutine(t *testing.T) {
	sb, _ := newTestServiceSandbox(t, serviceTestSpec(t, true), serviceGuest(t))
	startService(t, sb)
	if _, err := sb.Call("hook", map[string]any{"name": "onStart", "ctx": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	ticks := func() float64 {
		return mustCallPath(t, sb, "/counter")["json"].(map[string]any)["ticks"].(float64)
	}
	first := ticks()
	time.Sleep(300 * time.Millisecond)
	second := ticks()
	if second-first < 10 {
		t.Fatalf("background ticker advanced %v -> %v in 300 ms", first, second)
	}
}

// (4) A handler that never answers fails alone at its deadline.
func TestServiceEventDeadline(t *testing.T) {
	sb, _ := newTestServiceSandbox(t, serviceTestSpec(t, true), serviceGuest(t))
	sb.eventDeadline = 300 * time.Millisecond
	startService(t, sb)
	failed := make(chan error, 1)
	go func() {
		_, err := callPath(sb, "/deadlock")
		failed <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if response := mustCallPath(t, sb, "/echo"); response["body"] != "ok" {
		t.Fatalf("echo %v", response)
	}
	err := <-failed
	if !errors.Is(err, errEventDeadline) || !serviceTimedOut(err) || errors.Is(err, ErrCallTimeout) {
		t.Fatalf("deadlock error %v", err)
	}
	if !sb.Alive() {
		t.Fatal("the runtime died with the deadlocked event")
	}
	if response := mustCallPath(t, sb, "/echo"); response["body"] != "ok" {
		t.Fatalf("echo after deadline %v", response)
	}
}

// (3, sandbox level) A busy loop trips the watchdog: every waiting event
// fails, onCrash runs once, and Start builds a fresh instance.
func TestServiceWatchdog(t *testing.T) {
	spec := serviceTestSpec(t, true)
	host := newTestHost(t, spec)
	built, _ := newSandbox(spec, serviceGuest(t), host, 300*time.Millisecond)
	sb := built.(*serviceSandbox)
	defer sb.Close()
	crashes := make(chan error, 4)
	sb.onCrash = func(err error) { crashes <- err }
	startService(t, sb)
	waiting := make(chan error, 1)
	go func() {
		_, err := callPath(sb, "/sleep?ms=5000")
		waiting <- err
	}()
	time.Sleep(50 * time.Millisecond)
	_, err := callPath(sb, "/spin")
	var lost *runtimeLostError
	if !errors.As(err, &lost) || !lost.timeout || !serviceTimedOut(err) {
		t.Fatalf("spin error %v", err)
	}
	if other := <-waiting; !errors.Is(other, errRuntimeLost) {
		t.Fatalf("waiting event error %v", other)
	}
	select {
	case cause := <-crashes:
		if !errors.Is(cause, ErrCallTimeout) {
			t.Fatalf("crash cause %v", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("onCrash did not run")
	}
	if sb.Alive() {
		t.Fatal("still alive after the watchdog fired")
	}
	if _, err := sb.Call("check", map[string]any{}); !errors.Is(err, errSandboxStopped) {
		t.Fatalf("call on a dead runtime: %v", err)
	}
	startService(t, sb)
	if response := mustCallPath(t, sb, "/echo"); response["body"] != "ok" {
		t.Fatalf("echo after restart %v", response)
	}
	select {
	case err := <-crashes:
		t.Fatalf("second crash report %v", err)
	default:
	}
}

// (5) dynapp_serve returning, or a background panic, is a crash.
func TestServiceGuestExitIsCrash(t *testing.T) {
	code := buildWasmOnce(t, &serviceReturnWasm, ".", "./testdata/servicereturn")
	sb, _ := newTestServiceSandbox(t, serviceTestSpec(t, true), code)
	crashes := make(chan error, 1)
	sb.onCrash = func(err error) { crashes <- err }
	if err := sb.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-crashes:
		if !errors.Is(err, ErrSandboxCrashed) || !strings.Contains(err.Error(), "returned") {
			t.Fatalf("cause %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("returning from dynapp_serve was not reported")
	}
	if sb.Alive() {
		t.Fatal("alive after dynapp_serve returned")
	}

	sb2, _ := newTestServiceSandbox(t, serviceTestSpec(t, true), serviceGuest(t))
	crashes2 := make(chan error, 1)
	sb2.onCrash = func(err error) { crashes2 <- err }
	startService(t, sb2)
	_, _ = callPath(sb2, "/panic-background")
	select {
	case err := <-crashes2:
		if !errors.Is(err, ErrSandboxCrashed) {
			t.Fatalf("cause %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a background panic was not reported")
	}
}

// (6) Close leaves no goroutines behind, with ops and events in flight.
func TestServiceShutdownLeaksNothing(t *testing.T) {
	code := serviceGuest(t)
	spec := serviceTestSpec(t, true)
	runtime.GC()
	before := runtime.NumGoroutine()
	for range 2 {
		host := &hostAPI{spec: spec, dataDir: t.TempDir(), log: newServerLog(filepath.Join(t.TempDir(), "log")), config: func() map[string]any { return map[string]any{} }}
		built, _ := newSandbox(spec, code, host, 0)
		sb := built.(*serviceSandbox)
		startService(t, sb)
		if _, err := sb.Call("hook", map[string]any{"name": "onStart", "ctx": map[string]any{}}); err != nil {
			t.Fatal(err)
		}
		mustCallPath(t, sb, "/uuid")
		var wg sync.WaitGroup
		for range 10 {
			wg.Add(1)
			go func() { defer wg.Done(); _, _ = callPath(sb, "/sleep?ms=2000") }()
		}
		time.Sleep(100 * time.Millisecond)
		sb.Close()
		wg.Wait()
		host.close()
		host.log.Close()
	}
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		buf := make([]byte, 1<<20)
		t.Fatalf("goroutines %d -> %d\n%s", before, after, buf[:runtime.Stack(buf, true)])
	}
}

// (7) An idle service blocks in poll_oneoff instead of spinning.
func TestServiceIdleDoesNotSpin(t *testing.T) {
	sb, _ := newTestServiceSandbox(t, serviceTestSpec(t, true), serviceGuest(t))
	startService(t, sb)
	mustCallPath(t, sb, "/echo")
	inst := sb.live.Load()
	time.Sleep(100 * time.Millisecond)
	polls := inst.polls.Load()
	time.Sleep(2 * time.Second)
	idle := inst.polls.Load() - polls
	t.Logf("poll_oneoff calls while idle for 2 s: %d", idle)
	if idle >= 20 {
		t.Fatalf("%d poll_oneoff calls in 2 idle seconds", idle)
	}
	if response := mustCallPath(t, sb, "/echo"); response["body"] != "ok" {
		t.Fatalf("echo after idling %v", response)
	}
}

// The same module runs in the per-call runtime: the service imports are
// stubs there.
func TestServiceModuleRunsClassic(t *testing.T) {
	spec := serviceTestSpec(t, false)
	host := newTestHost(t, spec)
	built, err := newSandbox(spec, serviceGuest(t), host, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()
	if _, ok := built.(*wasmSandbox); !ok {
		t.Fatalf("classic spec built %T", built)
	}
	if err := built.Start(); err != nil {
		t.Fatal(err)
	}
	if response := mustCallPath(t, built, "/uuid"); len(response["body"].(string)) != 36 {
		t.Fatalf("uuid %v", response)
	}
}

func TestServiceRejectsClassicModule(t *testing.T) {
	sb, _ := newTestServiceSandbox(t, serviceTestSpec(t, true), goExampleModule(t))
	err := sb.Start()
	if err == nil || !strings.Contains(err.Error(), wasmServeExport) {
		t.Fatalf("start %v", err)
	}
}

func TestServiceManifest(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{"runtime": "wasm", "entry": "server.wasm", "service": true,
			"provides": []any{map[string]any{"api": "acme/items", "v": float64(1)}}}
	}
	spec, err := ParseSpec(base())
	if err != nil || !spec.Service {
		t.Fatalf("%+v %v", spec, err)
	}
	js := base()
	js["runtime"], js["entry"] = "js", "server.js"
	if _, err := ParseSpec(js); err == nil {
		t.Fatal("service accepted with the js runtime")
	}
	notBool := base()
	notBool["service"] = "yes"
	if _, err := ParseSpec(notBool); err == nil {
		t.Fatal("non-boolean service accepted")
	}
	isolated := base()
	isolated["isolatedJobs"] = true
	isolated["permissions"] = []any{perm(PermJobs)}
	if _, err := ParseSpec(isolated); err == nil || !strings.Contains(err.Error(), "isolatedJobs") {
		t.Fatalf("isolatedJobs with service: %v", err)
	}
	classic := base()
	delete(classic, "service")
	plain, _ := ParseSpec(classic)
	if plain.covers(spec) {
		t.Fatal("turning service mode on updated automatically")
	}
	if !spec.covers(plain) || !spec.covers(spec) {
		t.Fatal("turning service mode off needs review")
	}
	m := &Manager{}
	if !slices.Contains(m.RuntimeInfo().Capabilities, CapWasmService) {
		t.Fatal("RuntimeInfo lacks wasm.service")
	}
}

func serviceManifest() map[string]any {
	manifest := notesManifest()
	block := manifest["server"].(map[string]any)
	block["runtime"], block["entry"], block["service"] = "wasm", "server.wasm", true
	block["requires"] = []any{CapWasmService}
	return manifest
}

// (3, end to end) A spinning request trips the watchdog; the server
// restarts its runtime, runs onStart again and keeps serving.
func TestManagerRestartsServiceAfterWatchdog(t *testing.T) {
	dyner := newFakeDyner(t, serviceManifest(), string(serviceGuest(t)))
	dyner.entry = "server.wasm"
	m := newTestManager(t, dyner, t.TempDir(), func(o *Options) { o.CallBudget = time.Second })
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", entry.Port)
	token := dyner.token(t, entry.InstanceID, "acme/notes", "u1")
	counter := func() map[string]any {
		status, _, body := doRequest(t, "GET", base+"/counter", token, "", nil)
		var values map[string]any
		if status != 200 || json.Unmarshal(body, &values) != nil {
			t.Fatalf("counter %d %s", status, body)
		}
		return values
	}
	if starts := counter()["starts"]; starts != float64(1) {
		t.Fatalf("starts %v", starts)
	}
	if status, _, body := doRequest(t, "GET", base+"/spin", token, "", nil); status != http.StatusGatewayTimeout {
		t.Fatalf("spin %d %s", status, body)
	}
	waitFor(t, func() bool {
		status, _, body := doRequest(t, "GET", base+"/counter", token, "", nil)
		return status == 200 && strings.Contains(string(body), `"starts":1`)
	})
	info, _ := m.Status("acme/notes-server")
	if info.Status != StatusRunning || info.MemoryBytes <= 0 {
		t.Fatalf("status %+v", info)
	}
	// The fresh runtime's background loop runs too.
	first := counter()["ticks"].(float64)
	time.Sleep(200 * time.Millisecond)
	if counter()["ticks"].(float64) <= first {
		t.Fatal("background loop did not restart")
	}
}

func BenchmarkServiceRoundTrip(b *testing.B) {
	code := serviceGuest(b)
	for _, mode := range []struct {
		name    string
		service bool
	}{{"classic", false}, {"service", true}} {
		spec := serviceTestSpec(b, mode.service)
		host := newTestHost(b, spec)
		sb, err := newSandbox(spec, code, host, 0)
		if err != nil {
			b.Fatal(err)
		}
		if err := sb.Start(); err != nil {
			b.Fatal(err)
		}
		input := serviceRequest("/echo")
		b.Run(mode.name+"/sequential", func(b *testing.B) {
			for b.Loop() {
				if _, err := sb.Call("handle", input); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(mode.name+"/32-concurrent", func(b *testing.B) {
			for b.Loop() {
				var wg sync.WaitGroup
				for range 32 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						if _, err := sb.Call("handle", input); err != nil {
							b.Error(err)
						}
					}()
				}
				wg.Wait()
			}
			b.ReportMetric(float64(32*b.N)/b.Elapsed().Seconds(), "req/s")
		})
		sb.Close()
	}
}
