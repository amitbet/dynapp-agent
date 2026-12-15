//go:build windows

package shellagent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf16"
)

const firewallFixSupported = true

// psQuote makes a PowerShell single-quoted string literal.
func psQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// psEncoded encodes a script for powershell.exe -EncodedCommand, which takes
// UTF-16LE base64 and so avoids every quoting problem in arguments.
func psEncoded(script string) string {
	units := utf16.Encode([]rune(script))
	bytes := make([]byte, len(units)*2)
	for i, unit := range units {
		bytes[2*i], bytes[2*i+1] = byte(unit), byte(unit>>8)
	}
	return base64.StdEncoding.EncodeToString(bytes)
}

func runPowerShell(ctx context.Context, script string) ([]byte, error) {
	command := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", psEncoded(script))
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	return command.Output()
}

// matchProgram is a PowerShell filter for application filters that name exe,
// directly or through environment variables such as %ProgramFiles%.
func matchProgram(exe string) string {
	return fmt.Sprintf(`Where-Object { $_.Program -eq %[1]s -or [Environment]::ExpandEnvironmentVariables($_.Program) -eq %[1]s }`, psQuote(exe))
}

func readPlatformFirewallSnapshot(ctx context.Context, exe string, port int) (*firewallSnapshot, error) {
	script := fmt.Sprintf(`$ErrorActionPreference = 'SilentlyContinue'
$port = %[2]s
$enabled = @(Get-NetFirewallProfile | Where-Object { [string]$_.Enabled -eq 'True' }).Count -gt 0
$byProgram = @(Get-NetFirewallApplicationFilter | %[1]s | Get-NetFirewallRule)
$byPort = @(Get-NetFirewallPortFilter -Protocol UDP | Where-Object { @($_.LocalPort) -contains $port } | Get-NetFirewallRule)
$seen = @{}
$rules = foreach ($r in ($byProgram + $byPort)) {
  if (-not $r -or $seen[$r.Name]) { continue }
  $seen[$r.Name] = 1
  if ([string]$r.Direction -ne 'Inbound') { continue }
  $pf = $r | Get-NetFirewallPortFilter
  $af = $r | Get-NetFirewallApplicationFilter
  [pscustomobject]@{ name = [string]$r.DisplayName; action = [string]$r.Action; enabled = ([string]$r.Enabled -eq 'True'); protocol = [string]$pf.Protocol; localPort = (@($pf.LocalPort) -join ','); program = [string]$af.Program; profile = [string]$r.Profile }
}
ConvertTo-Json -Compress -Depth 4 -InputObject ([pscustomobject]@{ enabled = $enabled; rules = @($rules) })`, matchProgram(exe), psQuote(strconv.Itoa(port)))
	output, err := runPowerShell(ctx, script)
	if err != nil {
		return nil, err
	}
	var snapshot firewallSnapshot
	if err := json.Unmarshal(output, &snapshot); err != nil {
		return nil, fmt.Errorf("reading firewall rules: %w", err)
	}
	if snapshot.Rules == nil {
		snapshot.Rules = []firewallRule{}
	}
	return &snapshot, nil
}

// runPlatformFirewallFix starts an elevated PowerShell, which shows the UAC
// prompt on this machine, and waits for it. Exit code 1223 is Windows'
// ERROR_CANCELLED, used here when the prompt is declined.
func runPlatformFirewallFix(ctx context.Context, exe string, port int) error {
	elevated := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$exe = %[1]s
$blocks = @(Get-NetFirewallApplicationFilter | %[2]s | Get-NetFirewallRule | Where-Object { [string]$_.Direction -eq 'Inbound' -and [string]$_.Action -eq 'Block' -and [string]$_.Enabled -eq 'True' })
foreach ($r in $blocks) {
  $pf = $r | Get-NetFirewallPortFilter
  if (@('UDP', 'Any') -contains [string]$pf.Protocol) { $r | Disable-NetFirewallRule }
}
Get-NetFirewallRule -DisplayName %[3]s -ErrorAction SilentlyContinue | Remove-NetFirewallRule
New-NetFirewallRule -DisplayName %[3]s -Description 'Lets browsers on this network and on your tailnet reach the DynApp agent directly.' -Direction Inbound -Action Allow -Program $exe -Protocol UDP -LocalPort %[4]d -RemoteAddress @('LocalSubnet', '100.64.0.0/10') -Profile Any | Out-Null
exit 0`, psQuote(exe), matchProgram(exe), psQuote(lanFirewallRuleName), port)
	launcher := fmt.Sprintf(`try {
  $p = Start-Process -FilePath powershell.exe -Verb RunAs -WindowStyle Hidden -Wait -PassThru -ArgumentList @('-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-EncodedCommand', %s)
  exit $p.ExitCode
} catch { exit 1223 }`, psQuote(psEncoded(elevated)))
	_, err := runPowerShell(ctx, launcher)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.ExitCode() == 1223 {
			return errFirewallFixCancelled
		}
		return fmt.Errorf("updating the firewall failed (exit code %d)", exitErr.ExitCode())
	}
	return err
}

// platformRouteInterfaces asks Windows which interface it would use for each
// address. Go names Windows interfaces by their alias, as Find-NetRoute does.
func platformRouteInterfaces(ctx context.Context, addresses []net.IP) (map[string]string, error) {
	quoted := make([]string, len(addresses))
	for i, ip := range addresses {
		quoted[i] = psQuote(ip.String())
	}
	script := fmt.Sprintf(`$ErrorActionPreference = 'SilentlyContinue'
$out = foreach ($ip in @(%s)) {
  $r = Find-NetRoute -RemoteIPAddress $ip | Where-Object { $_.DestinationPrefix } | Select-Object -First 1
  [pscustomobject]@{ ip = $ip; alias = [string]$r.InterfaceAlias }
}
ConvertTo-Json -Compress -InputObject @($out)`, strings.Join(quoted, ","))
	output, err := runPowerShell(ctx, script)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		IP    string `json:"ip"`
		Alias string `json:"alias"`
	}
	if err := json.Unmarshal(output, &rows); err != nil {
		return nil, fmt.Errorf("reading routes: %w", err)
	}
	routed := map[string]string{}
	for _, row := range rows {
		routed[row.IP] = row.Alias
	}
	return routed, nil
}
