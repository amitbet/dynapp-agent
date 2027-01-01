// Package browser runs headless Chromium sessions that an app on another
// device can watch and drive. Pages load on this machine, so DNS, localhost
// and LAN addresses are this machine's. The app gets a small message protocol
// (docs/browser-sessions.md), never raw DevTools.
package browser

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// idleTimeout keeps tabs alive after the app disconnects, so a phone that
// changes networks or a reloaded app finds them again.
const idleTimeout = 10 * time.Minute

// Manager owns one browser per app.
type Manager struct {
	StateDir string
	// BlockedPorts are the agent's own ports. Its settings page trusts
	// loopback, so a page driven by an app must not reach it.
	BlockedPorts []int

	mu       sync.Mutex
	browsers map[string]*Browser
	closed   bool
}

// Open connects to the app's browser, starting it when needed. The newest
// connection drives the browser; an older one is told it was replaced.
func (m *Manager) Open(appID string) (net.Conn, error) {
	executable, err := Find()
	if err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 {
		return nil, errors.New("Browser sessions need the browser sandbox, which is unavailable to root. Run the DynApp agent as a normal user on this machine")
	}
	app, agent := net.Pipe()
	go m.serve(appID, executable, agent)
	return app, nil
}

func (m *Manager) serve(appID, executable string, conn net.Conn) {
	c := newClient(conn)
	// The app speaks first. Until then its end of the bridge may have no
	// listener, and anything sent would be lost.
	var first request
	if _, err := readRecord(conn, &first); err != nil {
		c.close()
		return
	}
	browser, err := m.browser(appID, executable)
	if err != nil {
		c.send(map[string]any{"t": "error", "message": err.Error()})
		c.finish()
		return
	}
	browser.serve(c, first)
}

func (m *Manager) browser(appID, executable string) (*Browser, error) {
	sum := sha256.Sum256([]byte(appID))
	key := hex.EncodeToString(sum[:12])
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("The agent is shutting down")
	}
	if m.browsers == nil {
		m.browsers = map[string]*Browser{}
	}
	current := m.browsers[key]
	if current == nil {
		current = &Browser{
			executable: executable,
			dir:        filepath.Join(m.StateDir, "browser", key),
			blocked:    m.BlockedPorts,
			ready:      make(chan struct{}),
			gone:       make(chan struct{}),
		}
		current.onGone = func() {
			m.mu.Lock()
			if m.browsers[key] == current {
				delete(m.browsers, key)
			}
			m.mu.Unlock()
		}
		m.browsers[key] = current
		go current.start()
	}
	m.mu.Unlock()
	<-current.ready
	return current, current.startErr
}

// Close ends every browser.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	browsers := make([]*Browser, 0, len(m.browsers))
	for _, browser := range m.browsers {
		browsers = append(browsers, browser)
	}
	m.mu.Unlock()
	var wait sync.WaitGroup
	for _, browser := range browsers {
		wait.Go(browser.shutdown)
	}
	wait.Wait()
}
