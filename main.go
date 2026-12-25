package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent"
	"github.com/amitbet/dynapp-agent/shellagent/hosted"
	"github.com/kardianos/service"
)

type program struct {
	server      *shellagent.Server
	started     chan error
	serviceMode bool
	updateMu    sync.Mutex
	updateDone  chan struct{}
}

// In-process updates close the listener before replacing/restarting the agent.
// Keep the main routine alive until the handoff finishes, or process exit kills
// the updater too. Service helpers retain ownership of their existing handoff.
func (p *program) listenAndServe() error {
	err := p.server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		p.updateMu.Lock()
		done := p.updateDone
		p.updateMu.Unlock()
		if done != nil {
			<-done
		}
	}
	return err
}

func (p *program) Start(service.Service) error {
	p.started = make(chan error, 1)
	go func() {
		err := p.listenAndServe()
		p.started <- err
		if err != nil && err.Error() != "http: Server closed" {
			log.Printf("DynApp Shell agent stopped: %v", err)
		}
	}()
	// Listener setup happens before ListenAndServe blocks. Give immediate bind and
	// certificate errors a chance to reach service managers instead of leaving an
	// inert process behind.
	select {
	case err := <-p.started:
		return err
	case <-time.After(150 * time.Millisecond):
	}
	return nil
}
func (p *program) Stop(service.Service) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return p.server.Shutdown(ctx)
}

// bestEffortWriter never fails, so a missing console cannot stop io.MultiWriter
// from reaching the log file.
type bestEffortWriter struct{ io.Writer }

func (w bestEffortWriter) Write(data []byte) (int, error) {
	_, _ = w.Writer.Write(data)
	return len(data), nil
}

func configureLogging(stateDir string, console bool) (func(), error) {
	logDir := filepath.Join(stateDir, "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(logDir, "agent.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	// stdout is intentional: some terminal hosts capture or hide stderr for a
	// long-running `go run` process. Always tee every standard-library log call
	// to the visible console and the service-owned persistent log.
	if console {
		log.SetOutput(io.MultiWriter(bestEffortWriter{os.Stdout}, file))
	} else {
		log.SetOutput(file)
	}
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
	return func() { _ = file.Close() }, nil
}

func availableLoopbackAddress(preferred string) (string, error) {
	host, port, err := net.SplitHostPort(preferred)
	if err != nil {
		return "", err
	}
	for candidate := port; ; candidate = "0" {
		udp, udpErr := net.ListenPacket("udp", net.JoinHostPort(host, candidate))
		if udpErr != nil {
			if candidate == "0" {
				return "", udpErr
			}
			continue
		}
		resolvedPort := udp.LocalAddr().(*net.UDPAddr).Port
		tcp, tcpErr := net.Listen("tcp", net.JoinHostPort(host, fmt.Sprint(resolvedPort)))
		_ = udp.Close()
		if tcpErr == nil {
			_ = tcp.Close()
			return net.JoinHostPort(host, fmt.Sprint(resolvedPort)), nil
		}
		if candidate == "0" {
			return "", tcpErr
		}
	}
}

func startupAddress(preferred string, explicit, enableLAN bool, config shellagent.Config) string {
	if !explicit && !enableLAN && config.ListenerMode == shellagent.ListenerLocal && config.LANAddress != "" {
		return config.LANAddress
	}
	return preferred
}

func main() {
	prepareConsole(os.Args[1:])
	address := flag.String("address", shellagent.DefaultAddress, "loopback HTTP address for health, settings UI, and launcher control")
	stateDir := flag.String("state-dir", "", "service-owned state directory")
	dynerURL := flag.String("dyner-url", "", "Dyner base URL (defaults to DYNER_BASE_URL or the packaged local Dyner)")
	credential := flag.String("device-credential", "", "optional existing device credential; omitted to create one like Electron")
	enableLAN := flag.Bool("enable-lan", false, "expose the WebTransport listener on the LAN using this hostname")
	relay := flag.Bool("relay", false, "enable the account-configured internet relay")
	lanAddress := flag.String("lan-address", "", "UDP bind address for LAN WebTransport (default 0.0.0.0:<port>)")
	appID := flag.String("app-id", "", "hosted app id for launcher/associations")
	appName := flag.String("app-name", "", "hosted app display name")
	appURL := flag.String("app-url", "", "hosted PWA URL")
	extensions := flag.String("extensions", "", "comma-separated file extensions")
	mcpEndpoint := flag.String("mcp-endpoint", "", "internal Claude MCP parent endpoint")
	mcpToken := flag.String("mcp-token", "", "internal Claude MCP bearer token")
	noSelfUpdate := flag.Bool("no-self-update", false, "disable hourly GitHub release checks")
	updateRepository := flag.String("update-repository", "", "GitHub owner/repository for agent updates")
	updateHelper := flag.Bool("update-helper", false, "run the private self-update helper")
	updateSource := flag.String("update-source", "", "downloaded binary for the self-update helper")
	updateTarget := flag.String("update-target", "", "installed binary for the self-update helper")
	updateLibrary := flag.String("update-library-source", "", "prepared companion library for the self-update helper")
	updateParent := flag.Int("update-parent", 0, "old agent PID for the self-update helper")
	printVersion := flag.Bool("version", false, "print version and exit")
	printRuntimeInfo := flag.Bool("runtime-info", false, "print the hosted-server runtime info (JSON) and exit")
	background := flag.Bool("background", false, "run without a console window (per-user agent started at sign-in)")
	updateNow := flag.Bool("update", false, "ask the running agent to update to the latest release now, and wait for it")
	updateForce := flag.Bool("force", false, "with --update: close active bridges instead of waiting for them")
	flag.Parse()
	if *printVersion {
		fmt.Println(shellagent.AgentVersion)
		return
	}
	if *printRuntimeInfo {
		// Release checks read imageDecoder here to prove the bundled
		// libturbojpeg loads from beside this executable.
		info := hosted.NewManager(hosted.Options{AgentVersion: shellagent.AgentVersion}).RuntimeInfo()
		data, _ := json.Marshal(info)
		fmt.Println(string(data))
		return
	}
	if *updateNow || (flag.NArg() >= 1 && flag.Arg(0) == "update") {
		force := *updateForce
		for _, arg := range flag.Args()[min(1, flag.NArg()):] {
			if arg == "--force" || arg == "-force" {
				force = true
			} else {
				fmt.Fprintf(os.Stderr, "dynapp-shell-agent: unexpected argument to update: %s\n", arg)
				os.Exit(2)
			}
		}
		if err := runUpdateNow(*address, force); err != nil {
			fmt.Fprintln(os.Stderr, "dynapp-shell-agent:", err)
			os.Exit(1)
		}
		return
	}
	if len(flag.Args()) >= 1 && flag.Arg(0) == "app" {
		appFlags := flag.NewFlagSet("app", flag.ExitOnError)
		var options appHostOptions
		appFlags.StringVar(&options.StoreID, "id", "", "installed app store id (owner/slug)")
		appFlags.StringVar(&options.Pipe, "pipe", "", "agent named pipe")
		appFlags.StringVar(&options.URL, "url", "", "start URL when the agent is unavailable")
		appFlags.StringVar(&options.Origin, "origin", "", "app origin")
		appFlags.StringVar(&options.Name, "name", "DynApp", "window title")
		appFlags.StringVar(&options.Icon, "icon", "", "window icon (.ico)")
		_ = appFlags.Parse(flag.Args()[1:])
		options.Files = appFlags.Args()
		if err := runAppHost(options); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) >= 1 && flag.Arg(0) == "install-user" {
		installFlags := flag.NewFlagSet("install-user", flag.ExitOnError)
		nativeApps := installFlags.Bool("native-apps", false, "also turn on native desktop apps")
		_ = installFlags.Parse(flag.Args()[1:])
		if err := runInstallUser(*nativeApps); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) == 1 && flag.Arg(0) == "remove-service" {
		if err := runRemoveService(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if flag.Arg(0) == "enroll" {
		options := flag.NewFlagSet("enroll", flag.ExitOnError)
		onlyIfNeeded := options.Bool("if-needed", false, "skip sign-in if this agent already has an account")
		_ = options.Parse(flag.Args()[1:])
		if options.NArg() != 0 {
			log.Fatal("usage: dynapp-shell-agent enroll [--if-needed]")
		}
		if err := runEnrollment(*address, *onlyIfNeeded); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) >= 1 && flag.Arg(0) == "open-url" {
		// Launched by the browser for dynapp:// links: never keep a console.
		detachConsole()
		if err := runOpenURL(flag.Arg(1), *address); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) == 2 && flag.Arg(0) == "presentation-helper" {
		token := os.Getenv("DYNAPP_PRESENTATION_TOKEN")
		os.Unsetenv("DYNAPP_PRESENTATION_TOKEN")
		if err := shellagent.RunPresentationHelper(flag.Arg(1), token); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *updateHelper {
		if err := runUpdateHelper(*updateSource, *updateLibrary, *updateTarget, *updateParent); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) >= 1 && flag.Arg(0) == "hosted" {
		os.Exit(runHostedCommand(flag.Args()[1:], *stateDir, os.Stdout, os.Stderr))
	}
	if len(flag.Args()) >= 1 && flag.Arg(0) == "native" {
		os.Exit(shellagent.RunNativeAutomationCLI(flag.Args()[1:], *stateDir, os.Stdout, os.Stderr))
	}
	if len(flag.Args()) == 1 && flag.Arg(0) == "file-promise-helper" {
		if err := shellagent.RunFilePromiseHelper(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) == 1 && flag.Arg(0) == "mcp-proxy" {
		if err := shellagent.RunMCPProxyMain(*mcpEndpoint, *mcpToken); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *stateDir == "" {
		resolved, err := shellagent.DefaultStateDir()
		if err != nil {
			log.Fatal(err)
		}
		*stateDir = resolved
	}
	if *background {
		detachConsole()
	}
	closeLog, err := configureLogging(*stateDir, !*background)
	if err != nil {
		log.Fatal(err)
	}
	defer closeLog()
	if *dynerURL == "" {
		*dynerURL = shellagent.DefaultDynerBaseURL()
	}
	if !*enableLAN {
		*enableLAN = shellagent.EnvEnabled("DYNAPP_ENABLE_LAN")
	}
	if len(flag.Args()) >= 1 && flag.Arg(0) == "launch-app" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := shellagent.QueueExternalOpen(ctx, *address, *appID, flag.Args()[1:]); err != nil {
			if fallbackErr := shellagent.QueueExternalOpenFallback(*stateDir, *appID, flag.Args()[1:]); fallbackErr != nil {
				log.Printf("could not queue external open: %v (service: %v)", fallbackErr, err)
			}
		}
		if err := shellagent.OpenHostedApp(*appURL, *appName); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) == 1 && flag.Arg(0) == "install-associations" {
		executable, err := os.Executable()
		if err != nil {
			log.Fatal(err)
		}
		values := []string{}
		for _, value := range strings.Split(*extensions, ",") {
			value = strings.TrimPrefix(strings.TrimSpace(value), ".")
			if value != "" {
				values = append(values, value)
			}
		}
		if err := shellagent.InstallAssociations(shellagent.AssociationOptions{AppID: *appID, Name: *appName, URL: *appURL, Executable: executable, Extensions: values}); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) == 1 && flag.Arg(0) == "remove-associations" {
		if err := shellagent.RemoveAssociations(*appID); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) == 1 && flag.Arg(0) == "enroll" {
		config, err := shellagent.LoadConfig(*stateDir)
		if err != nil {
			log.Fatal(err)
		}
		config.DynerBaseURL = *dynerURL
		config.RelayEnabled = *relay
		if *credential != "" {
			parts := strings.SplitN(*credential, ".", 2)
			if len(parts) != 2 {
				log.Fatal("invalid device credential")
			}
			config.EnvironmentID = parts[0]
			config.DeviceCredential = *credential
		}
		config.ApplyListenerDefaults(*address, *enableLAN)
		if err := shellagent.SaveConfig(*stateDir, config); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) == 1 && flag.Arg(0) == "status" {
		config, err := shellagent.LoadConfig(*stateDir)
		if err != nil {
			log.Fatal(err)
		}
		if err := json.NewEncoder(os.Stdout).Encode(config.Redacted()); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(flag.Args()) == 1 && flag.Arg(0) == "configure-lan" {
		config, err := shellagent.LoadConfig(*stateDir)
		if err != nil {
			log.Fatal(err)
		}
		if *lanAddress != "" {
			config.LANAddress = *lanAddress
		}
		config.ApplyListenerDefaults(*address, true)
		if err := shellagent.SaveConfig(*stateDir, config); err != nil {
			log.Fatal(err)
		}
		certificate, err := (&shellagent.Server{StateDir: *stateDir}).LANCertificateHash()
		if err != nil {
			log.Fatal(err)
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"enabled": true, "address": config.LANAddress, "name": config.ListenerName, "serverCertificateHash": certificate})
		return
	}
	config, err := shellagent.LoadConfig(*stateDir)
	if err != nil {
		log.Fatal(err)
	}
	if *dynerURL != "" {
		config.DynerBaseURL = *dynerURL
	}
	if *relay {
		config.RelayEnabled = true
	}
	if *lanAddress != "" {
		config.LANAddress = *lanAddress
	}
	if *credential != "" {
		parts := strings.SplitN(*credential, ".", 2)
		if len(parts) == 2 {
			config.EnvironmentID = parts[0]
			config.DeviceCredential = *credential
		}
	}
	addressExplicit := false
	flag.Visit(func(item *flag.Flag) { addressExplicit = addressExplicit || item.Name == "address" })
	preserveConfiguredLANAddress := !addressExplicit && !*enableLAN && *lanAddress == "" &&
		(config.ListenerMode == shellagent.ListenerLAN || (config.ListenerMode == "" && config.LANEnabled))
	configuredLANAddress := config.LANAddress
	*address = startupAddress(*address, addressExplicit, *enableLAN, config)
	if !addressExplicit && !*enableLAN && config.EnvironmentID == "" {
		available, listenErr := availableLoopbackAddress(*address)
		if listenErr != nil {
			log.Fatal(listenErr)
		}
		if available != *address {
			log.Printf("DynApp Shell agent: %s is occupied; using %s", *address, available)
			*address = available
		}
	}
	config.ApplyListenerDefaults(*address, *enableLAN)
	if preserveConfiguredLANAddress {
		config.LANAddress = configuredLANAddress
	}
	if *lanAddress != "" {
		config.LANAddress = *lanAddress
		config.ListenerMode = shellagent.ListenerLAN
		config.LANEnabled = true
	}
	if err := shellagent.SaveConfig(*stateDir, config); err != nil {
		log.Fatal(err)
	}
	accountToken, err := shellagent.ResolveAccountToken("", "")
	if err != nil {
		log.Printf("DynApp Shell agent: could not read Dyner account: %v", err)
	}
	// The per-user agent (--background) is started once at sign-in and has no
	// service manager to restart it, so it waits for a busy port instead of
	// exiting.
	p := &program{server: &shellagent.Server{Address: *address, StateDir: *stateDir, Config: config, AccountToken: accountToken, RetryBind: *background}}
	selfUpdate := shellagent.DefaultSelfUpdateConfig()
	if *noSelfUpdate || !selfUpdateSupported {
		selfUpdate.Enabled = false
	}
	if strings.TrimSpace(*updateRepository) != "" {
		selfUpdate.Repository = strings.TrimSpace(*updateRepository)
	}
	selfUpdate.OnUpdate = p.scheduleSelfUpdate
	selfUpdate.OnRestart = p.scheduleRestart
	p.server.SelfUpdate = selfUpdate
	serviceOptions := service.KeyValue{}
	if runtime.GOOS != "windows" {
		serviceOptions["UserService"] = true
	}
	serviceConfig := &service.Config{
		Name: "dynapp-shell-agent", DisplayName: "DynApp Agent",
		Description: "Gives DynApps local access to this machine",
		Arguments:   []string{"--address", *address, "--state-dir", *stateDir},
		Option:      serviceOptions,
	}
	if *enableLAN {
		serviceConfig.Arguments = append(serviceConfig.Arguments, "--enable-lan")
	}
	if config.ListenerMode == shellagent.ListenerLAN {
		serviceConfig.Arguments = append(serviceConfig.Arguments, "--lan-address", config.LANAddress)
	}
	if *noSelfUpdate {
		serviceConfig.Arguments = append(serviceConfig.Arguments, "--no-self-update")
	}
	if strings.TrimSpace(*updateRepository) != "" {
		serviceConfig.Arguments = append(serviceConfig.Arguments, "--update-repository", strings.TrimSpace(*updateRepository))
	}
	svc, err := service.New(p, serviceConfig)
	if err != nil {
		log.Fatal(err)
	}
	p.serviceMode = !service.Interactive()
	if len(flag.Args()) == 1 {
		switch flag.Arg(0) {
		case "install":
			if err := service.Control(svc, flag.Arg(0)); err != nil {
				log.Fatal(err)
			}
			executable, err := os.Executable()
			if err != nil {
				_ = service.Control(svc, "uninstall")
				log.Fatal(err)
			}
			if err := provisionServiceFirewall(config, executable); err != nil {
				_ = service.Control(svc, "uninstall")
				log.Fatal(err)
			}
			return
		case "uninstall":
			executable, err := os.Executable()
			serviceErr := service.Control(svc, flag.Arg(0))
			if err == nil {
				if firewallErr := removeServiceFirewall(config, executable); firewallErr != nil {
					log.Printf("DynApp Shell agent: could not remove firewall rule: %v", firewallErr)
				}
			} else {
				log.Printf("DynApp Shell agent: could not remove firewall rule: %v", err)
			}
			if serviceErr != nil {
				log.Fatal(serviceErr)
			}
			return
		case "start", "stop", "restart":
			if err := service.Control(svc, flag.Arg(0)); err != nil {
				log.Fatal(err)
			}
			if flag.Arg(0) == "start" && desktopBrowserAvailable() {
				if err := runEnrollment(*address, true); err != nil {
					log.Printf("To link this computer, run dynapp-shell-agent enroll: %v", err)
				}
			}
			return
		}
	}
	if executable, err := installedExecutable(); err == nil && (shellagent.IsReleaseBuild() || shellagent.EnvEnabled("DYNAPP_REGISTER_URL_HANDLER")) {
		if err := registerURLHandler(*stateDir, executable); err != nil {
			log.Printf("DynApp Shell agent: could not register dynapp:// links: %v", err)
		}
	}
	log.Printf("DynApp Shell agent listening on %s · WebTransport %s (%s) · settings http://%s/", *address, config.LANAddress, config.ListenerMode, *address)
	if service.Interactive() || os.Getenv("DYNAPP_AGENT_FOREGROUND") == "1" {
		if err := p.listenAndServe(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if executable, err := os.Executable(); err == nil {
		if err := refreshServiceFirewall(config, executable); err != nil {
			log.Printf("DynApp Shell agent: could not refresh the firewall rule: %v", err)
		}
		if err := prepareServiceRecovery(); err != nil {
			log.Printf("DynApp Shell agent: could not set service recovery (updates keep the helper route): %v", err)
		}
	}
	if err := svc.Run(); err != nil {
		log.Fatal(err)
	}
}
