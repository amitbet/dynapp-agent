package shellagent

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The LAN listener's direct path can be broken by the machine it runs on in
// two ways the agent can see but browsers cannot:
//
//   - a firewall rule blocks inbound UDP to the agent (on Windows, dismissing
//     the "allow this app?" prompt creates a Block rule, and Block wins over
//     any Allow rule);
//   - a VPN route covers the agent's own local subnet, for example a
//     Tailscale subnet router advertising the home network while this machine
//     accepts routes. Replies to LAN clients then leave through the tunnel and
//     never reach them, so browsers fall back to the relay.
//
// networkPathStatus reports both on the agent settings page, with a one-click
// firewall fix where the platform supports it.

var errFirewallUnsupported = errors.New("firewall rules are not inspected on this platform")
var errFirewallFixCancelled = errors.New("the administrator prompt was cancelled")

const networkPathCacheTTL = time.Minute

// lanFirewallRuleName is the rule the one-click fix creates.
const lanFirewallRuleName = "DynApp agent LAN"

// firewallRule is one inbound rule that applies to the agent's program or to
// its UDP port.
type firewallRule struct {
	Name      string `json:"name"`
	Action    string `json:"action"` // "Allow" or "Block"
	Enabled   bool   `json:"enabled"`
	Protocol  string `json:"protocol"`  // "UDP", "TCP", "Any", ...
	LocalPort string `json:"localPort"` // "Any", "9011", "9000-9100", "9011,9012"
	Program   string `json:"program"`   // "Any" or an executable path
	Profile   string `json:"profile"`
}

type firewallSnapshot struct {
	Enabled bool           `json:"enabled"` // the firewall is on for at least one profile
	Rules   []firewallRule `json:"rules"`
}

// routeConflict is a local subnet whose traffic the OS sends through another
// interface instead of the one the subnet is on.
type routeConflict struct {
	Subnet    string `json:"subnet"`
	Interface string `json:"interface"` // the interface that owns the subnet
	Via       string `json:"via"`       // the interface the OS routes it through
	Tailscale bool   `json:"tailscale"`
}

// localSubnet is one IPv4 network this machine sits on directly.
type localSubnet struct {
	Interface string
	IP        net.IP
	Network   *net.IPNet
	Probe     net.IP // an address in the subnet other than our own
}

// Replaced per platform and in tests.
var (
	readFirewallSnapshot = readPlatformFirewallSnapshot
	runFirewallFix       = runPlatformFirewallFix
	routeInterfacesFor   = platformRouteInterfaces
	listLocalInterfaces  = systemLocalInterfaces
)

type networkPathCache struct {
	mu         sync.Mutex
	at         time.Time
	port       int
	refreshing bool
	result     networkPathResult
}

type networkPathResult struct {
	firewall  *firewallSnapshot
	fwErr     error
	conflicts []routeConflict
	routeErr  error
}

func (c *networkPathCache) invalidate() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

// get returns the last result at once and refreshes a stale one in the
// background: reading Windows Firewall rules takes several seconds, which
// the settings page should not wait for. Only the first read (or a read for
// another port, or after invalidate) waits.
func (c *networkPathCache) get(ctx context.Context, port int) networkPathResult {
	c.mu.Lock()
	fresh := !c.at.IsZero() && c.port == port && time.Since(c.at) < networkPathCacheTTL
	usable := !c.at.IsZero() && c.port == port
	if fresh || (usable && c.refreshing) {
		result := c.result
		c.mu.Unlock()
		return result
	}
	if usable {
		c.refreshing = true
		result := c.result
		c.mu.Unlock()
		go func() {
			next := readNetworkPath(context.Background(), port)
			c.store(port, next)
		}()
		return result
	}
	c.mu.Unlock()
	next := readNetworkPath(ctx, port)
	c.store(port, next)
	return next
}

func (c *networkPathCache) store(port int, result networkPathResult) {
	c.mu.Lock()
	c.result, c.port, c.at, c.refreshing = result, port, time.Now(), false
	c.mu.Unlock()
}

func readNetworkPath(ctx context.Context, port int) networkPathResult {
	readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var result networkPathResult
	result.firewall, result.fwErr = readFirewallSnapshot(readCtx, agentExecutablePath(), port)
	result.conflicts, result.routeErr = detectRouteConflicts(readCtx)
	return result
}

func agentExecutablePath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe
}

// networkPathStatus is the settings-page view. It only matters while the
// listener accepts LAN connections, but is reported in every mode so the page
// can warn before the user switches.
func (s *Server) networkPathStatus(ctx context.Context, port int) map[string]any {
	result := s.networkPath.get(ctx, port)
	snapshot, fwErr, conflicts, routeErr := result.firewall, result.fwErr, result.conflicts, result.routeErr
	firewall := map[string]any{"supported": false}
	if fwErr == nil && snapshot != nil {
		state, blocking := firewallVerdict(*snapshot, agentExecutablePath(), port)
		firewall = map[string]any{
			"supported": true, "state": state, "blocking": blocking, "port": port,
			"canFix": state != "allowed" && firewallFixSupported,
		}
	}
	// On Windows the per-address LAN sockets keep replies on the right
	// interface (strong host model); elsewhere replies may still follow the
	// VPN route, so direct connections can fail.
	routes := map[string]any{"supported": routeErr == nil, "conflicts": conflicts, "lanRepliesHandled": runtime.GOOS == "windows"}
	if conflicts == nil {
		routes["conflicts"] = []routeConflict{}
	}
	return map[string]any{"firewall": firewall, "routes": routes}
}

// fixLANFirewall asks for administrator approval on this machine, then
// disables inbound Block rules for the agent and adds one Allow rule for its
// UDP port, limited to the local subnet and the Tailscale address range.
func (s *Server) fixLANFirewall(ctx context.Context, port int) error {
	if !firewallFixSupported {
		return errFirewallUnsupported
	}
	exe := agentExecutablePath()
	if exe == "" {
		return errors.New("the agent's executable path is unknown")
	}
	err := runFirewallFix(ctx, exe, port)
	s.networkPath.invalidate()
	return err
}

// firewallVerdict decides whether inbound UDP on port reaches exe:
// "blocked" when an enabled Block rule applies (Block beats Allow),
// "allowed" when an enabled Allow rule applies or the firewall is off,
// "missing" when no rule applies, which Windows treats as blocked.
func firewallVerdict(snapshot firewallSnapshot, exe string, port int) (string, []string) {
	if !snapshot.Enabled {
		return "allowed", []string{}
	}
	blocking := []string{}
	allowed := false
	for _, rule := range snapshot.Rules {
		if !rule.Enabled || !firewallRuleApplies(rule, exe, port) {
			continue
		}
		switch strings.ToLower(rule.Action) {
		case "block":
			blocking = append(blocking, rule.Name)
		case "allow":
			allowed = true
		}
	}
	sort.Strings(blocking)
	switch {
	case len(blocking) > 0:
		return "blocked", blocking
	case allowed:
		return "allowed", blocking
	default:
		return "missing", blocking
	}
}

func firewallRuleApplies(rule firewallRule, exe string, port int) bool {
	protocol := strings.ToLower(strings.TrimSpace(rule.Protocol))
	if protocol != "" && protocol != "any" && protocol != "udp" && protocol != "17" {
		return false
	}
	program := strings.TrimSpace(rule.Program)
	if program != "" && !strings.EqualFold(program, "any") && !sameExecutable(program, exe) {
		return false
	}
	return portListCovers(rule.LocalPort, port)
}

func sameExecutable(a, b string) bool {
	if b == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(expandPercentEnv(a)), filepath.Clean(b))
}

// expandPercentEnv expands Windows %VAR% references such as
// %ProgramFiles% that firewall rules may store in program paths.
func expandPercentEnv(path string) string {
	return percentEnv.ReplaceAllStringFunc(path, func(match string) string {
		if value, ok := os.LookupEnv(strings.Trim(match, "%")); ok {
			return value
		}
		return match
	})
}

var percentEnv = regexp.MustCompile(`%[A-Za-z0-9_()]+%`)

// portListCovers reads a firewall LocalPort value: "Any", a number, a range,
// or a comma-separated mix.
func portListCovers(value string, port int) bool {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "any") {
		return true
	}
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if low, high, isRange := strings.Cut(part, "-"); isRange {
			lo, errLo := strconv.Atoi(strings.TrimSpace(low))
			hi, errHi := strconv.Atoi(strings.TrimSpace(high))
			if errLo == nil && errHi == nil && port >= lo && port <= hi {
				return true
			}
			continue
		}
		if number, err := strconv.Atoi(part); err == nil && number == port {
			return true
		}
	}
	return false
}

// localInterface is the part of net.Interface the route check needs.
type localInterface struct {
	Name      string
	Addresses []*net.IPNet
}

func systemLocalInterfaces() ([]localInterface, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := []localInterface{}
	for _, ifc := range interfaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, _ := ifc.Addrs()
		item := localInterface{Name: ifc.Name}
		for _, address := range addresses {
			if network, ok := address.(*net.IPNet); ok {
				item.Addresses = append(item.Addresses, network)
			}
		}
		out = append(out, item)
	}
	return out, nil
}

func tailscaleAddress(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
}

// localSubnets lists the private IPv4 networks this machine is directly on,
// each with a probe address to ask the OS how it would route there.
func localSubnets(interfaces []localInterface) []localSubnet {
	subnets := []localSubnet{}
	seen := map[string]bool{}
	for _, ifc := range interfaces {
		for _, address := range ifc.Addresses {
			ip := address.IP.To4()
			if ip == nil || !ip.IsPrivate() || tailscaleAddress(ip) {
				continue
			}
			ones, bits := address.Mask.Size()
			if bits != 32 || ones < 8 || ones > 30 {
				continue
			}
			network := &net.IPNet{IP: ip.Mask(address.Mask), Mask: address.Mask}
			if seen[network.String()] {
				continue
			}
			seen[network.String()] = true
			probe := addToIPv4(network.IP, 1)
			if probe.Equal(ip) {
				probe = addToIPv4(network.IP, 2)
			}
			subnets = append(subnets, localSubnet{Interface: ifc.Name, IP: ip, Network: network, Probe: probe})
		}
	}
	return subnets
}

func addToIPv4(ip net.IP, n uint32) net.IP {
	v4 := ip.To4()
	value := uint32(v4[0])<<24 | uint32(v4[1])<<16 | uint32(v4[2])<<8 | uint32(v4[3])
	value += n
	return net.IPv4(byte(value>>24), byte(value>>16), byte(value>>8), byte(value)).To4()
}

func detectRouteConflicts(ctx context.Context) ([]routeConflict, error) {
	interfaces, err := listLocalInterfaces()
	if err != nil {
		return nil, err
	}
	subnets := localSubnets(interfaces)
	if len(subnets) == 0 {
		return []routeConflict{}, nil
	}
	probes := make([]net.IP, len(subnets))
	for i, subnet := range subnets {
		probes[i] = subnet.Probe
	}
	routed, err := routeInterfacesFor(ctx, probes)
	if err != nil {
		return nil, err
	}
	return routeConflicts(subnets, routed, interfaces), nil
}

// routeConflicts compares each subnet's own interface with the interface the
// OS picked for its probe address. routed maps probe address to interface.
func routeConflicts(subnets []localSubnet, routed map[string]string, interfaces []localInterface) []routeConflict {
	tailnet := map[string]bool{}
	for _, ifc := range interfaces {
		for _, address := range ifc.Addresses {
			if tailscaleAddress(address.IP) {
				tailnet[ifc.Name] = true
			}
		}
	}
	conflicts := []routeConflict{}
	for _, subnet := range subnets {
		via := strings.TrimSpace(routed[subnet.Probe.String()])
		if via == "" || via == subnet.Interface {
			continue
		}
		conflicts = append(conflicts, routeConflict{
			Subnet: subnet.Network.String(), Interface: subnet.Interface, Via: via,
			Tailscale: tailnet[via] || strings.Contains(strings.ToLower(via), "tailscale"),
		})
	}
	return conflicts
}
