// Command hosted-dev installs and runs one hosted DynApp server package from
// a local directory through the agent's real hosted-server code path
// (shellagent/hosted): the same manifest validation, compatibility check,
// install layout, sandbox, host ops, assets, loopback serverkit listener and
// public listener. It needs no Dyner and no running agent.
//
//	go run ./cmd/hosted-dev -package ./my-server -state /tmp/my-server-state \
//	  -config mediaFolders=/srv/media -config ffmpegPath=/usr/bin/ffmpeg [-lan]
//
// The package directory holds app.json and content/ (entry file and
// server.assets archives). Installing grants every permission the manifest
// declares, as an owner-approved install does; -config sets owner config,
// including owner-only `paths` folder grants and ffmpegPath. Running it
// again with the same -state reinstalls the package over the previous
// install, keeping data/, ports and config. Server logs stream to stdout;
// Ctrl-C stops the server, its jobs and any ffmpeg processes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/hosted"
)

type configFlags []string

func (c *configFlags) String() string     { return strings.Join(*c, ",") }
func (c *configFlags) Set(v string) error { *c = append(*c, v); return nil }

var releasePattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+$`)

func main() {
	var (
		packageDir   = flag.String("package", ".", "server package directory (app.json and content/)")
		stateDir     = flag.String("state", "", "agent state directory for the install (default: a new temporary directory)")
		lan          = flag.Bool("lan", false, "also bind the public listener on LAN addresses (server.http lan: true)")
		agentVersion = flag.String("agent-version", "", "agent version to report (default: the package's minAgentVersion)")
		portLow      = flag.Int("port-low", 19100, "lowest loopback port for the serverkit listener")
		portHigh     = flag.Int("port-high", 19199, "highest loopback port")
		dynerURL     = flag.String("dyner", "https://dynapp.io", "Dyner origin used as the DynApp token issuer")
		slow         = flag.Duration("slow", 2*time.Second, "log every sandbox call that takes at least this long (0 = off)")
		callBudget   = flag.Duration("call-budget", 0, "override the per-call CPU budget (0 = the agent default of 10 s)")
		stats        = flag.Duration("stats", 30*time.Second, "print memory and request counters this often when they change (0 = off)")
		configs      configFlags
	)
	flag.Var(&configs, "config", "owner config key=value (repeatable; `paths` values are comma-separated or repeated)")
	flag.Parse()
	if err := run(*packageDir, *stateDir, *lan, *agentVersion, *portLow, *portHigh, *dynerURL, *slow, *callBudget, *stats, configs); err != nil {
		fmt.Fprintln(os.Stderr, "hosted-dev:", err)
		os.Exit(1)
	}
}

func run(packageDir, stateDir string, lan bool, agentVersion string, portLow, portHigh int, dynerURL string, slow, callBudget, stats time.Duration, configs []string) error {
	pkg, err := hosted.ReadLocalPackage(packageDir)
	if err != nil {
		return err
	}
	config, err := parseConfig(pkg.Package.Server.Config, configs)
	if err != nil {
		return err
	}
	if stateDir == "" {
		if stateDir, err = os.MkdirTemp("", "hosted-dev-"); err != nil {
			return err
		}
	}
	if stateDir, err = filepath.Abs(stateDir); err != nil {
		return err
	}
	if agentVersion == "" {
		agentVersion = pkg.Package.Server.MinAgentVersion
		if agentVersion == "" {
			agentVersion = "0.0.0"
		}
	} else if !releasePattern.MatchString(agentVersion) {
		return errors.New("-agent-version must be major.minor.patch")
	}
	opts := hosted.Options{
		StateDir:     stateDir,
		DynerBaseURL: func() string { return dynerURL },
		Logf:         func(format string, args ...any) { printLine("agent", fmt.Sprintf(format, args...)) },
		PortLow:      portLow,
		PortHigh:     portHigh,
		AgentVersion: agentVersion,
		SlowCall:     slow,
		CallBudget:   callBudget,
	}
	if lan {
		opts.LANAddresses = lanAddresses
	}
	manager := hosted.NewManager(opts)
	info := manager.RuntimeInfo()

	fmt.Printf("package      %s (%s %s) from %s\n", pkg.StoreID, pkg.Package.Name, pkg.Package.Version, pkg.Dir)
	fmt.Printf("state        %s\n", stateDir)
	fmt.Printf("runtime      %s, agent %s, media tools %v, image decoder %s\n", pkg.Package.Server.Runtime, info.AgentVersion, info.MediaTools, info.ImageDecoder)
	fmt.Println("permissions  (granted by this install)")
	for _, p := range pkg.Package.Server.Permissions {
		var extra []string
		if p.QuotaMB > 0 {
			extra = append(extra, fmt.Sprintf("quota %d MB", p.QuotaMB))
		}
		if len(p.Connect) > 0 {
			extra = append(extra, "connect "+strings.Join(p.Connect, " "))
		}
		if p.ConfigKey != "" {
			extra = append(extra, "folders from config "+p.ConfigKey)
		}
		if p.Transcode {
			extra = append(extra, "transcode")
		}
		if len(p.Providers) > 0 {
			extra = append(extra, "providers "+strings.Join(p.Providers, " "))
		}
		line := "  " + p.Permission
		if len(extra) > 0 {
			line += " [" + strings.Join(extra, "; ") + "]"
		}
		fmt.Println(line)
	}
	if len(config) > 0 {
		encoded, _ := json.Marshal(config)
		fmt.Printf("config       %s\n", encoded)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logsDone := make(chan struct{})
	logCtx, stopLogs := context.WithCancel(context.Background())
	go func() {
		defer close(logsDone)
		streamLogs(logCtx, manager, pkg.StoreID)
	}()
	shutdown := func() {
		fmt.Println("stopping…")
		manager.Close()
		time.Sleep(300 * time.Millisecond) // let the last log lines print
		stopLogs()
		<-logsDone
	}

	entry, err := manager.InstallLocal(ctx, pkg, config)
	if err != nil {
		shutdown()
		return err
	}
	fmt.Printf("serverkit    http://127.0.0.1:%d (instance %s)\n", entry.Port, entry.InstanceID)
	if entry.PublicPort > 0 {
		fmt.Printf("public       http://127.0.0.1:%d\n", entry.PublicPort)
		if lan {
			for _, ip := range lanAddresses() {
				fmt.Printf("             http://%s\n", net.JoinHostPort(ip.String(), strconv.Itoa(entry.PublicPort)))
			}
		}
	}
	fmt.Println("running; Ctrl-C to stop")
	go reportStats(ctx, manager, pkg.StoreID, stats)
	<-ctx.Done()
	shutdown()
	return nil
}

// reportStats prints the request runtime's Wasm memory and the request
// and error counters when they change.
func reportStats(ctx context.Context, manager *hosted.Manager, storeID string, every time.Duration) {
	if every <= 0 {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	var last hosted.StatusInfo
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		info, err := manager.Status(storeID)
		if err != nil || info.MemoryBytes == last.MemoryBytes && info.Requests == last.Requests && info.Errors == last.Errors && info.Status == last.Status {
			continue
		}
		last = info
		printLine("stats", fmt.Sprintf("%s, memory %.1f MiB, %d requests, %d errors", info.Status, float64(info.MemoryBytes)/(1<<20), info.Requests, info.Errors))
	}
}

// parseConfig turns key=value flags into config values typed by the
// package's schema.
func parseConfig(schema []hosted.ConfigField, flags []string) (map[string]any, error) {
	fields := map[string]hosted.ConfigField{}
	for _, field := range schema {
		fields[field.Key] = field
	}
	values := map[string]any{}
	for _, item := range flags {
		key, value, ok := strings.Cut(item, "=")
		if !ok {
			return nil, fmt.Errorf("-config %q: want key=value", item)
		}
		field, known := fields[key]
		if !known {
			return nil, fmt.Errorf("-config %s: the package declares no such config key", key)
		}
		switch field.Type {
		case "paths":
			list, _ := values[key].([]string)
			for _, part := range strings.Split(value, ",") {
				if part = strings.TrimSpace(part); part != "" {
					if abs, err := filepath.Abs(part); err == nil {
						part = abs
					}
					list = append(list, part)
				}
			}
			values[key] = list
		case "boolean":
			flag, err := strconv.ParseBool(value)
			if err != nil {
				return nil, fmt.Errorf("-config %s: want true or false", key)
			}
			values[key] = flag
		case "number":
			number, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return nil, fmt.Errorf("-config %s: want a number", key)
			}
			values[key] = number
		default:
			values[key] = value
		}
	}
	return values, nil
}

// streamLogs prints the server log as it grows.
func streamLogs(ctx context.Context, manager *hosted.Manager, storeID string) {
	var after int64
	// A reused state directory reloads the previous run's log tail.
	since := time.Now().Add(-time.Second).UnixMilli()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		for {
			entries, next, err := manager.Logs(storeID, after, 500)
			if err != nil || len(entries) == 0 {
				break
			}
			for _, entry := range entries {
				if entry.Time >= since {
					printAt(time.UnixMilli(entry.Time), entry.Level, entry.Message)
				}
			}
			after = next
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func printLine(level, message string) { printAt(time.Now(), level, message) }

func printAt(at time.Time, level, message string) {
	fmt.Printf("%s %-5s %s\n", at.Format("15:04:05.000"), level, message)
}

// lanAddresses lists the machine's non-loopback unicast addresses on
// interfaces that are up.
func lanAddresses() []net.IP {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var result []net.IP
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, address := range addresses {
			network, ok := address.(*net.IPNet)
			if !ok || network.IP.IsLoopback() || network.IP.IsLinkLocalUnicast() || !network.IP.IsGlobalUnicast() {
				continue
			}
			result = append(result, network.IP)
		}
	}
	return result
}
