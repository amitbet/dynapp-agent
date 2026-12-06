package shellagent

import (
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// stubNativeHostStart makes the desktop check fail `failures` times, then
// pass, and opens a loopback listener instead of the platform endpoint.
func stubNativeHostStart(t *testing.T, failures int32, retries bool) (*Server, *atomic.Int32) {
	t.Helper()
	// A short state dir keeps the platform sockets out of the shared /tmp
	// fallback a real agent on this machine may use.
	stateDir, err := os.MkdirTemp("", "nh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	checks := &atomic.Int32{}
	previousCheck, previousListen := nativeHostCheck, nativeHostListen
	previousDelays, previousRetries := nativeHostRetryDelays, nativeHostRetries
	nativeHostCheck = func(*Server) (bool, string) {
		if checks.Add(1) <= failures {
			return false, "native apps need a graphical desktop session"
		}
		return true, ""
	}
	nativeHostListen = func(string) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	nativeHostRetryDelays = []time.Duration{time.Millisecond, 2 * time.Millisecond}
	nativeHostRetries = retries
	agent := &Server{StateDir: stateDir}
	t.Cleanup(func() {
		agent.stopNativeHost()
		nativeHostCheck, nativeHostListen = previousCheck, previousListen
		nativeHostRetryDelays, nativeHostRetries = previousDelays, previousRetries
	})
	return agent, checks
}

func nativeHostOpen(agent *Server) bool {
	agent.mu.Lock()
	defer agent.mu.Unlock()
	return agent.nativeListener != nil
}

func TestNativeHostOpensOnceTheDesktopIsReady(t *testing.T) {
	agent, checks := stubNativeHostStart(t, 3, true)
	agent.startNativeHost()
	waitFor(t, "the native endpoint", func() bool { return nativeHostOpen(agent) })
	if got := checks.Load(); got != 4 {
		t.Fatalf("desktop checks = %d, want 4", got)
	}
	waitFor(t, "the retry loop to finish", func() bool {
		agent.mu.Lock()
		defer agent.mu.Unlock()
		return agent.nativeRetryCancel == nil
	})
}

func TestNativeHostRetryStopsWithTheAgent(t *testing.T) {
	agent, checks := stubNativeHostStart(t, 1<<30, true)
	agent.startNativeHost()
	waitFor(t, "a retry", func() bool { return checks.Load() > 2 })
	agent.stopNativeHost()
	waitFor(t, "the retry loop to stop", func() bool {
		agent.mu.Lock()
		defer agent.mu.Unlock()
		return agent.nativeRetryCancel == nil
	})
	if agent.ensureNativeHostListening() {
		t.Fatal("a stopped agent reopened the native endpoint")
	}
}

func TestNativeHostOpensOnDemandWithoutRetries(t *testing.T) {
	agent, _ := stubNativeHostStart(t, 1, false)
	agent.startNativeHost()
	time.Sleep(20 * time.Millisecond)
	if nativeHostOpen(agent) {
		t.Fatal("the endpoint opened without a retry or a request")
	}
	if !agent.ensureNativeHostListening() || !nativeHostOpen(agent) {
		t.Fatal("a request did not open the endpoint")
	}
	if !agent.ensureNativeHostListening() {
		t.Fatal("a second request did not see the open endpoint")
	}
}

func TestNativeHostDoesNotRetryWhenTurnedOff(t *testing.T) {
	agent, checks := stubNativeHostStart(t, 1<<30, true)
	agent.Config.NativeAppsDisabled = true
	agent.startNativeHost()
	agent.mu.Lock()
	retrying := agent.nativeRetryCancel != nil
	agent.mu.Unlock()
	if retrying {
		t.Fatal("a turned-off agent started retrying")
	}
	if got := checks.Load(); got != 1 {
		t.Fatalf("desktop checks = %d, want 1", got)
	}
}

func TestNativeHostReopensAfterAStopAndStart(t *testing.T) {
	agent, _ := stubNativeHostStart(t, 0, true)
	agent.startNativeHost()
	if !nativeHostOpen(agent) {
		t.Fatal("the endpoint did not open")
	}
	agent.stopNativeHost()
	if nativeHostOpen(agent) {
		t.Fatal("stop left the endpoint open")
	}
	agent.startNativeHost()
	if !nativeHostOpen(agent) {
		t.Fatal("a restart did not reopen the endpoint")
	}
}
