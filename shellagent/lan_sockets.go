package shellagent

import (
	"errors"
	"log"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"
)

// A LAN listener on a wildcard address (0.0.0.0) binds one UDP socket per
// local IPv4 address instead of one wildcard socket.
//
// A wildcard socket lets the OS pick each reply's source address and route
// from its routing table. When a VPN route covers the local subnet (a
// Tailscale subnet router advertising the home network while this machine
// accepts routes), replies to a LAN browser leave through the tunnel with
// the tunnel's address. Browsers use connected UDP sockets and drop them, so
// the direct path silently fails and the browser falls back to the relay.
// A socket bound to the LAN address sends from that address, and Windows'
// strong host model then sends it out the interface that owns it.
//
// Addresses come and go (DHCP, Wi-Fi changes, a VPN starting), so the set is
// rescanned periodically.

const lanSocketRescanInterval = 15 * time.Second

// lanBindAddresses is replaceable in tests.
var lanBindAddresses = systemLANBindAddresses

func systemLANBindAddresses() []net.IP {
	interfaces, err := net.Interfaces()
	if err != nil {
		return []net.IP{net.IPv4(127, 0, 0, 1).To4()}
	}
	seen := map[string]bool{}
	out := []net.IP{}
	for _, ifc := range interfaces {
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addresses, _ := ifc.Addrs()
		for _, address := range addresses {
			network, ok := address.(*net.IPNet)
			if !ok {
				continue
			}
			ip := network.IP.To4()
			if ip == nil || ip.IsLinkLocalUnicast() || seen[ip.String()] {
				continue
			}
			seen[ip.String()] = true
			out = append(out, ip)
		}
	}
	if !seen["127.0.0.1"] {
		out = append(out, net.IPv4(127, 0, 0, 1).To4())
	}
	return out
}

func wildcardHost(host string) bool {
	return host == "" || host == "0.0.0.0" || host == "::" || host == "[::]"
}

type lanSockets struct {
	mu     sync.Mutex
	port   int
	conns  map[string]*net.UDPConn
	serve  func(net.PacketConn)
	stop   chan struct{}
	done   chan struct{}
	closed bool
}

// openLANSockets binds address and hands every socket to serve. A specific
// host gets one socket; a wildcard host gets one per local IPv4 address and
// a rescan loop. It fails only when no socket could be bound.
func openLANSockets(address string, serve func(net.PacketConn)) (*lanSockets, error) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return nil, err
	}
	sockets := &lanSockets{port: port, conns: map[string]*net.UDPConn{}, serve: serve}
	if !wildcardHost(host) {
		udpAddress, err := net.ResolveUDPAddr("udp", address)
		if err != nil {
			return nil, err
		}
		conn, err := net.ListenUDP("udp", udpAddress)
		if err != nil {
			return nil, err
		}
		sockets.conns[udpAddress.IP.String()] = conn
		go serve(conn)
		return sockets, nil
	}
	if err := sockets.sync(); err != nil && len(sockets.conns) == 0 {
		return nil, err
	}
	sockets.stop, sockets.done = make(chan struct{}), make(chan struct{})
	go sockets.rescan()
	return sockets, nil
}

// sync binds new addresses and closes sockets for addresses that are gone.
// It returns the first bind error.
func (l *lanSockets) sync() error {
	wanted := map[string]net.IP{}
	for _, ip := range lanBindAddresses() {
		wanted[ip.String()] = ip
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	for key, conn := range l.conns {
		if _, ok := wanted[key]; !ok {
			_ = conn.Close()
			delete(l.conns, key)
		}
	}
	var first error
	for key, ip := range wanted {
		if _, ok := l.conns[key]; ok {
			continue
		}
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: l.port})
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		l.conns[key] = conn
		go l.serve(conn)
	}
	return first
}

func (l *lanSockets) rescan() {
	defer close(l.done)
	ticker := time.NewTicker(lanSocketRescanInterval)
	defer ticker.Stop()
	var lastErr string
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			err := l.sync()
			message := ""
			if err != nil {
				message = err.Error()
			}
			if message != "" && message != lastErr && !errors.Is(err, net.ErrClosed) {
				log.Printf("LAN listener: %v", err)
			}
			lastErr = message
		}
	}
}

// addresses lists the bound addresses, for status and tests.
func (l *lanSockets) addresses() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.conns))
	for key := range l.conns {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func (l *lanSockets) close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	for key, conn := range l.conns {
		_ = conn.Close()
		delete(l.conns, key)
	}
	stop, done := l.stop, l.done
	l.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}
