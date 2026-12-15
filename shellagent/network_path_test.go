package shellagent

import (
	"context"
	"net"
	"reflect"
	"testing"
	"time"
)

func TestFirewallVerdict(t *testing.T) {
	exe := `C:\Users\me\AppData\Local\DynApp\dynapp-shell-agent.exe`
	block := firewallRule{Name: "dynapp-shell-agent.exe", Action: "Block", Enabled: true, Protocol: "UDP", LocalPort: "Any", Program: exe}
	allow := firewallRule{Name: lanFirewallRuleName, Action: "Allow", Enabled: true, Protocol: "UDP", LocalPort: "9011", Program: exe}
	cases := []struct {
		name     string
		snapshot firewallSnapshot
		state    string
		blocking []string
	}{
		{"firewall off", firewallSnapshot{Enabled: false, Rules: []firewallRule{block}}, "allowed", []string{}},
		{"no rules", firewallSnapshot{Enabled: true}, "missing", []string{}},
		{"allow", firewallSnapshot{Enabled: true, Rules: []firewallRule{allow}}, "allowed", []string{}},
		{"block beats allow", firewallSnapshot{Enabled: true, Rules: []firewallRule{allow, block}}, "blocked", []string{"dynapp-shell-agent.exe"}},
		{"disabled block", firewallSnapshot{Enabled: true, Rules: []firewallRule{allow, {Name: "old", Action: "Block", Enabled: false, Protocol: "UDP", Program: exe}}}, "allowed", []string{}},
		{"tcp block ignored", firewallSnapshot{Enabled: true, Rules: []firewallRule{allow, {Name: "tcp", Action: "Block", Enabled: true, Protocol: "TCP", Program: exe}}}, "allowed", []string{}},
		{"other program ignored", firewallSnapshot{Enabled: true, Rules: []firewallRule{{Name: "x", Action: "Allow", Enabled: true, Protocol: "UDP", LocalPort: "9011", Program: `C:\old\dynapp-shell-agent.exe`}}}, "missing", []string{}},
		{"port rule for any program", firewallSnapshot{Enabled: true, Rules: []firewallRule{{Name: "port", Action: "Allow", Enabled: true, Protocol: "UDP", LocalPort: "9000-9100", Program: "Any"}}}, "allowed", []string{}},
		{"case-insensitive path", firewallSnapshot{Enabled: true, Rules: []firewallRule{{Name: "b", Action: "Block", Enabled: true, Protocol: "Any", Program: `c:\users\ME\appdata\local\dynapp\DYNAPP-SHELL-AGENT.EXE`}}}, "blocked", []string{"b"}},
	}
	for _, tc := range cases {
		state, blocking := firewallVerdict(tc.snapshot, exe, 9011)
		if state != tc.state || !reflect.DeepEqual(blocking, tc.blocking) {
			t.Errorf("%s: got %q %v, want %q %v", tc.name, state, blocking, tc.state, tc.blocking)
		}
	}
}

func TestPortListCovers(t *testing.T) {
	for value, want := range map[string]bool{"": true, "Any": true, "9011": true, "9012": false, "9000-9100": true, "80,9011": true, "80, 443": false, "9012-9020": false} {
		if got := portListCovers(value, 9011); got != want {
			t.Errorf("portListCovers(%q) = %v, want %v", value, got, want)
		}
	}
}

func cidr(t *testing.T, value string) *net.IPNet {
	t.Helper()
	ip, network, err := net.ParseCIDR(value)
	if err != nil {
		t.Fatal(err)
	}
	network.IP = ip
	return network
}

func TestRouteConflictsFlagTailscaleRouteOverLocalSubnet(t *testing.T) {
	interfaces := []localInterface{
		{Name: "Ethernet 3", Addresses: []*net.IPNet{cidr(t, "192.168.1.81/24")}},
		{Name: "Tailscale", Addresses: []*net.IPNet{cidr(t, "100.104.163.123/32")}},
		{Name: "vEthernet", Addresses: []*net.IPNet{cidr(t, "172.20.0.1/20")}},
		{Name: "Public", Addresses: []*net.IPNet{cidr(t, "8.8.4.4/24")}},
	}
	subnets := localSubnets(interfaces)
	if len(subnets) != 2 || subnets[0].Network.String() != "192.168.1.0/24" || subnets[0].Probe.String() != "192.168.1.1" {
		t.Fatalf("subnets = %+v", subnets)
	}
	routed := map[string]string{"192.168.1.1": "Tailscale", "172.20.0.2": "vEthernet"}
	got := routeConflicts(subnets, routed, interfaces)
	want := []routeConflict{{Subnet: "192.168.1.0/24", Interface: "Ethernet 3", Via: "Tailscale", Tailscale: true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("conflicts = %+v, want %+v", got, want)
	}
	if got := routeConflicts(subnets, map[string]string{"192.168.1.1": "Ethernet 3"}, interfaces); len(got) != 0 {
		t.Fatalf("no conflict expected, got %+v", got)
	}
}

func TestLocalSubnetsProbeSkipsOwnAddress(t *testing.T) {
	subnets := localSubnets([]localInterface{{Name: "en0", Addresses: []*net.IPNet{cidr(t, "10.0.0.1/24")}}})
	if len(subnets) != 1 || subnets[0].Probe.String() != "10.0.0.2" {
		t.Fatalf("subnets = %+v", subnets)
	}
}

func TestNetworkPathStatusReportsFixableFirewall(t *testing.T) {
	oldRead, oldRoutes, oldList := readFirewallSnapshot, routeInterfacesFor, listLocalInterfaces
	t.Cleanup(func() { readFirewallSnapshot, routeInterfacesFor, listLocalInterfaces = oldRead, oldRoutes, oldList })
	readFirewallSnapshot = func(_ context.Context, exe string, port int) (*firewallSnapshot, error) {
		return &firewallSnapshot{Enabled: true, Rules: []firewallRule{{Name: "blocked", Action: "Block", Enabled: true, Protocol: "UDP", Program: exe}}}, nil
	}
	listLocalInterfaces = func() ([]localInterface, error) {
		return []localInterface{{Name: "en0", Addresses: []*net.IPNet{cidr(t, "192.168.1.22/24")}}, {Name: "utun7", Addresses: []*net.IPNet{cidr(t, "100.67.83.79/32")}}}, nil
	}
	routeInterfacesFor = func(context.Context, []net.IP) (map[string]string, error) {
		return map[string]string{"192.168.1.1": "utun7"}, nil
	}
	server := &Server{}
	status := server.networkPathStatus(context.Background(), 9011)
	firewall := status["firewall"].(map[string]any)
	if firewall["state"] != "blocked" || firewall["canFix"] != firewallFixSupported || firewall["port"] != 9011 {
		t.Fatalf("firewall = %+v", firewall)
	}
	conflicts := status["routes"].(map[string]any)["conflicts"].([]routeConflict)
	if len(conflicts) != 1 || !conflicts[0].Tailscale || conflicts[0].Via != "utun7" {
		t.Fatalf("conflicts = %+v", conflicts)
	}
}

func TestNetworkPathCacheServesStaleWhileRefreshing(t *testing.T) {
	oldRead, oldList := readFirewallSnapshot, listLocalInterfaces
	t.Cleanup(func() { readFirewallSnapshot, listLocalInterfaces = oldRead, oldList })
	listLocalInterfaces = func() ([]localInterface, error) { return nil, nil }
	calls := make(chan struct{}, 4)
	release := make(chan struct{})
	state := "first"
	readFirewallSnapshot = func(context.Context, string, int) (*firewallSnapshot, error) {
		calls <- struct{}{}
		if state == "second" {
			<-release
		}
		return &firewallSnapshot{Enabled: true, Rules: []firewallRule{{Name: state, Action: "Block", Enabled: true}}}, nil
	}
	var cache networkPathCache
	if got := cache.get(context.Background(), 9011).firewall.Rules[0].Name; got != "first" {
		t.Fatalf("first read = %s", got)
	}
	<-calls
	cache.mu.Lock()
	cache.at = cache.at.Add(-2 * networkPathCacheTTL)
	cache.mu.Unlock()
	state = "second"
	if got := cache.get(context.Background(), 9011).firewall.Rules[0].Name; got != "first" {
		t.Fatalf("stale read should return the old result at once, got %s", got)
	}
	<-calls
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cache.mu.Lock()
		name := cache.result.firewall.Rules[0].Name
		cache.mu.Unlock()
		if name == "second" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("background refresh did not store the new result")
}
