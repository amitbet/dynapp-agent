package shellagent

import (
	"errors"
	"net"
	"net/http"
	"testing"
	"time"
)

func fastBindRetries(t *testing.T) {
	t.Helper()
	previous := bindRetryDelays
	bindRetryDelays = func() (time.Duration, time.Duration) { return 10 * time.Millisecond, 20 * time.Millisecond }
	t.Cleanup(func() { bindRetryDelays = previous })
}

func TestListenTCPWaitsForBusyPort(t *testing.T) {
	fastBindRetries(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := busy.Addr().String()
	go func() {
		time.Sleep(100 * time.Millisecond)
		busy.Close()
	}()
	server := &Server{RetryBind: true}
	listener, err := server.listenTCP(address)
	if err != nil {
		t.Fatalf("listenTCP should wait for the port: %v", err)
	}
	listener.Close()
}

func TestListenTCPFailsFastWithoutRetry(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	if _, err := (&Server{}).listenTCP(busy.Addr().String()); err == nil {
		t.Fatal("listenTCP without RetryBind should fail on a busy port")
	}
}

func TestListenTCPStopsWhenAnotherAgentServes(t *testing.T) {
	fastBindRetries(t)
	other := &Server{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpServer := &http.Server{Handler: other.Handler()}
	go httpServer.Serve(listener)
	defer httpServer.Close()
	_, err = (&Server{RetryBind: true}).listenTCP(listener.Addr().String())
	if !errors.Is(err, errAgentAlreadyRunning) {
		t.Fatalf("err = %v, want errAgentAlreadyRunning", err)
	}
}

func TestShutdownEndsBindRetry(t *testing.T) {
	fastBindRetries(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	server := &Server{RetryBind: true}
	done := make(chan error, 1)
	go func() {
		_, err := server.listenTCP(busy.Addr().String())
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	server.stopBindRetries()
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("err = %v, want http.ErrServerClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bind retry did not stop")
	}
}
