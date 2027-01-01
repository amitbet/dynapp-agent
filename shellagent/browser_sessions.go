package shellagent

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"github.com/amitbet/dynapp-agent/shellagent/browser"
)

// browserSessionPermission lets an app browse from this machine. It reaches
// localhost and the LAN and keeps its own logins, so a share never carries it.
const browserSessionPermission = "browser.session"

func (s *Server) browserManager() (*browser.Manager, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.browsers != nil {
		return s.browsers, nil
	}
	stateDir := s.StateDir
	if stateDir == "" {
		resolved, err := DefaultStateDir()
		if err != nil {
			return nil, err
		}
		stateDir = resolved
	}
	s.browsers = &browser.Manager{StateDir: stateDir, BlockedPorts: agentPorts(DefaultAddress, s.Address, s.Config.LANAddress)}
	return s.browsers, nil
}

// agentPorts lists the distinct ports of the agent's own listeners.
func agentPorts(addresses ...string) []int {
	ports := []int{}
	seen := map[int]bool{}
	for _, address := range addresses {
		_, text, err := net.SplitHostPort(address)
		if err != nil {
			continue
		}
		if port, err := strconv.Atoi(text); err == nil && port > 0 && !seen[port] {
			seen[port] = true
			ports = append(ports, port)
		}
	}
	return ports
}

func (s *Server) closeBrowsers() {
	s.mu.Lock()
	manager := s.browsers
	s.mu.Unlock()
	if manager != nil {
		manager.Close()
	}
}

// openBrowserBridge answers a `net` open for protocol "browser". The caller
// already required browser.session.
func (s *Server) openBrowserBridge(socket protocolSocket, ctx context.Context, bridges *bridgeSet, request message) {
	fail := func(text string) {
		send(socket, ctx, map[string]any{"type": "net-error", "id": request.ID, "error": text})
	}
	release, allowed := s.lockBridgeOpen()
	if !allowed {
		fail("The agent is preparing an update")
		return
	}
	defer release()
	manager, err := s.browserManager()
	if err != nil {
		fail(err.Error())
		return
	}
	connection, err := manager.Open(request.AppID)
	if err != nil {
		fail(err.Error())
		return
	}
	bridgeID := fmt.Sprintf("browser_%d", s.bridgeCounter.Add(1))
	bridges.put(bridgeID, connection, socket)
	if !send(socket, ctx, map[string]any{"type": "net-result", "id": request.ID, "result": map[string]any{"bridgeId": bridgeID}}) {
		_ = bridges.take(bridgeID).Close()
		return
	}
	go s.forwardTCPBridge(socket, bridges, bridgeID, connection)
}
