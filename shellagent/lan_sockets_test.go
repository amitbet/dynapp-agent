package shellagent

import (
	"net"
	"reflect"
	"strconv"
	"sync"
	"testing"
)

func freeUDPPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).Port
}

// A wildcard listener binds each local address separately, so replies leave
// from the address the browser dialed, and follows address changes.
func TestLANSocketsBindEachAddressAndFollowChanges(t *testing.T) {
	old := lanBindAddresses
	t.Cleanup(func() { lanBindAddresses = old })
	var mu sync.Mutex
	addresses := []net.IP{net.IPv4(127, 0, 0, 1).To4()}
	lanBindAddresses = func() []net.IP { mu.Lock(); defer mu.Unlock(); return append([]net.IP(nil), addresses...) }
	served := make(chan net.PacketConn, 4)
	port := freeUDPPort(t)
	sockets, err := openLANSockets(net.JoinHostPort("0.0.0.0", strconv.Itoa(port)), func(conn net.PacketConn) { served <- conn })
	if err != nil {
		t.Fatal(err)
	}
	defer sockets.close()
	first := <-served
	if got := first.LocalAddr().String(); got != net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) {
		t.Fatalf("bound %s", got)
	}
	mu.Lock()
	addresses = []net.IP{net.IPv4(127, 0, 0, 1).To4(), net.IPv4(127, 0, 0, 2).To4()}
	mu.Unlock()
	if err := sockets.sync(); err != nil {
		t.Skipf("127.0.0.2 is not bindable here: %v", err)
	}
	<-served
	if got := sockets.addresses(); !reflect.DeepEqual(got, []string{"127.0.0.1", "127.0.0.2"}) {
		t.Fatalf("addresses = %v", got)
	}
	mu.Lock()
	addresses = []net.IP{net.IPv4(127, 0, 0, 2).To4()}
	mu.Unlock()
	_ = sockets.sync()
	if got := sockets.addresses(); !reflect.DeepEqual(got, []string{"127.0.0.2"}) {
		t.Fatalf("addresses after removal = %v", got)
	}
	if _, err := first.WriteTo([]byte("x"), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9}); err == nil {
		t.Fatal("the removed address's socket should be closed")
	}
}

func TestLANSocketsSpecificHostBindsOnce(t *testing.T) {
	port := freeUDPPort(t)
	served := make(chan net.PacketConn, 1)
	sockets, err := openLANSockets(net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), func(conn net.PacketConn) { served <- conn })
	if err != nil {
		t.Fatal(err)
	}
	defer sockets.close()
	<-served
	if got := sockets.addresses(); !reflect.DeepEqual(got, []string{"127.0.0.1"}) {
		t.Fatalf("addresses = %v", got)
	}
}

func TestLANSocketsFailWhenNothingBinds(t *testing.T) {
	old := lanBindAddresses
	t.Cleanup(func() { lanBindAddresses = old })
	blocker, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	lanBindAddresses = func() []net.IP { return []net.IP{net.IPv4(127, 0, 0, 1).To4()} }
	port := blocker.LocalAddr().(*net.UDPAddr).Port
	if _, err := openLANSockets(net.JoinHostPort("0.0.0.0", strconv.Itoa(port)), func(net.PacketConn) {}); err == nil {
		t.Fatal("expected a bind error")
	}
}
