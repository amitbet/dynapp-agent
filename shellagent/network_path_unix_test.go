//go:build !windows

package shellagent

import "testing"

func TestParseRouteInterface(t *testing.T) {
	darwin := "   route to: 192.168.1.1\ndestination: 192.168.1.0\n  interface: utun7\n      flags: <UP,DONE>\n"
	linux := "192.168.1.1 dev tailscale0 table 52 src 100.104.163.123 uid 1000 \n    cache \n"
	if got := parseRouteInterface(darwin); got != "utun7" {
		t.Errorf("darwin = %q", got)
	}
	if got := parseRouteInterface(linux); got != "tailscale0" {
		t.Errorf("linux = %q", got)
	}
}
