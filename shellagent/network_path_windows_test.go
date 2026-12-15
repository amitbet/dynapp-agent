//go:build windows

package shellagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestWindowsNetworkPathLive runs the real PowerShell checks and the firewall
// fix against a throwaway program path. It changes firewall rules, so it runs
// only from an elevated shell with DYNAPP_LIVE_FIREWALL_TEST=1.
func TestWindowsNetworkPathLive(t *testing.T) {
	if os.Getenv("DYNAPP_LIVE_FIREWALL_TEST") != "1" {
		t.Skip("set DYNAPP_LIVE_FIREWALL_TEST=1 in an elevated shell")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	conflicts, err := detectRouteConflicts(ctx)
	t.Logf("route conflicts: %+v (err %v)", conflicts, err)
	if err != nil {
		t.Fatal(err)
	}

	real := agentExecutablePath()
	snapshot, err := readPlatformFirewallSnapshot(ctx, real, 9011)
	if err != nil {
		t.Fatal(err)
	}
	state, blocking := firewallVerdict(*snapshot, real, 9011)
	t.Logf("test binary %s: firewall enabled=%v state=%s blocking=%v rules=%+v", real, snapshot.Enabled, state, blocking, snapshot.Rules)

	exe := filepath.Join(t.TempDir(), "dynapp-firewall-probe.exe")
	if err := os.WriteFile(exe, []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	const port = 9399
	ps := func(script string) {
		if output, err := runPowerShell(ctx, script); err != nil {
			t.Fatalf("%s: %v %s", script, err, output)
		}
	}
	cleanup := func() {
		_, _ = runPowerShell(context.Background(), `Get-NetFirewallRule -DisplayName 'dynapp-firewall-probe-block','`+lanFirewallRuleName+`' -ErrorAction SilentlyContinue | Remove-NetFirewallRule`)
	}
	cleanup()
	t.Cleanup(cleanup)
	ps(`New-NetFirewallRule -DisplayName 'dynapp-firewall-probe-block' -Direction Inbound -Action Block -Program ` + psQuote(exe) + ` -Protocol UDP -Profile Any | Out-Null`)

	snapshot, err = readPlatformFirewallSnapshot(ctx, exe, port)
	if err != nil {
		t.Fatal(err)
	}
	if state, _ := firewallVerdict(*snapshot, exe, port); state != "blocked" {
		t.Fatalf("before fix: state %s, rules %+v", state, snapshot.Rules)
	}
	if err := runPlatformFirewallFix(ctx, exe, port); err != nil {
		t.Fatal(err)
	}
	snapshot, err = readPlatformFirewallSnapshot(ctx, exe, port)
	if err != nil {
		t.Fatal(err)
	}
	if state, blocking := firewallVerdict(*snapshot, exe, port); state != "allowed" {
		t.Fatalf("after fix: state %s blocking %v rules %+v", state, blocking, snapshot.Rules)
	}
	output, _ := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-Command", `Get-NetFirewallRule -DisplayName '`+lanFirewallRuleName+`' | Get-NetFirewallAddressFilter | Select-Object -ExpandProperty RemoteAddress`).Output()
	t.Logf("fix rule remote addresses: %s", output)
}
