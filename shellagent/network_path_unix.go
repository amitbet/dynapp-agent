//go:build !windows

package shellagent

import (
	"context"
	"net"
	"os/exec"
	"runtime"
	"strings"
)

const firewallFixSupported = false

// macOS and Linux firewalls do not block the agent by default and have no
// per-program prompt, so the agent does not inspect them.
func readPlatformFirewallSnapshot(context.Context, string, int) (*firewallSnapshot, error) {
	return nil, errFirewallUnsupported
}

func runPlatformFirewallFix(context.Context, string, int) error { return errFirewallUnsupported }

// platformRouteInterfaces asks the OS which interface it would use for each
// address: `route -n get` on macOS, `ip route get` on Linux (which follows
// Tailscale's policy routing table).
func platformRouteInterfaces(ctx context.Context, addresses []net.IP) (map[string]string, error) {
	routed := map[string]string{}
	for _, ip := range addresses {
		var output []byte
		var err error
		if runtime.GOOS == "darwin" {
			output, err = exec.CommandContext(ctx, "route", "-n", "get", ip.String()).Output()
		} else {
			output, err = exec.CommandContext(ctx, "ip", "route", "get", ip.String()).Output()
		}
		if err != nil {
			return nil, err
		}
		routed[ip.String()] = parseRouteInterface(string(output))
	}
	return routed, nil
}

// parseRouteInterface reads "interface: en0" (macOS) or "... dev eth0 ..."
// (Linux).
func parseRouteInterface(output string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if name, ok := strings.CutPrefix(line, "interface:"); ok {
			return strings.TrimSpace(name)
		}
		fields := strings.Fields(line)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "dev" {
				return fields[i+1]
			}
		}
	}
	return ""
}
