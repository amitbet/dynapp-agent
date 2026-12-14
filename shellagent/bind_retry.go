package shellagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"
)

// A per-user agent is started once, at sign-in, by the Windows Run key, and
// nothing restarts it. A port that is briefly unavailable then (Hyper-V and
// WSL reserve different port ranges on each boot, a slow network has not
// assigned the LAN address yet) used to end the process for the whole
// session. With RetryBind set, ListenAndServe waits the port out instead.
// The retry lives in the agent itself: a separate watchdog that relaunches a
// hidden executable looks like malware persistence to antivirus.

const (
	bindRetryFirstDelay = 2 * time.Second
	bindRetryMaxDelay   = time.Minute
)

// errAgentAlreadyRunning means another DynApp agent serves the address, so
// waiting for it would only leave a second process idling forever.
var errAgentAlreadyRunning = errors.New("another DynApp agent is already running")

// bindRetryDelays is replaceable so tests do not sleep.
var bindRetryDelays = func() (first, max time.Duration) { return bindRetryFirstDelay, bindRetryMaxDelay }

func (s *Server) bindStopChannel() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bindStop == nil {
		s.bindStop = make(chan struct{})
	}
	return s.bindStop
}

func (s *Server) stopBindRetries() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bindStop == nil {
		s.bindStop = make(chan struct{})
	}
	select {
	case <-s.bindStop:
	default:
		close(s.bindStop)
	}
}

// listenTCP binds the loopback HTTP listener, retrying while RetryBind is set.
func (s *Server) listenTCP(address string) (net.Listener, error) {
	stop := s.bindStopChannel()
	first, max := bindRetryDelays()
	delay := first
	for {
		listener, err := net.Listen("tcp", address)
		if err == nil || !s.RetryBind {
			return listener, err
		}
		if agentAnswers(address) {
			return nil, fmt.Errorf("%w on %s", errAgentAlreadyRunning, address)
		}
		log.Printf("DynApp Shell agent: cannot listen on %s yet (%v); retrying in %s", address, err, delay)
		select {
		case <-stop:
			return nil, http.ErrServerClosed
		case <-time.After(delay):
		}
		delay = min(delay*2, max)
	}
}

// retryLANStart keeps trying to open the LAN listener after it failed at
// startup, while the rest of the agent already serves loopback clients.
func (s *Server) retryLANStart() {
	stop := s.bindStopChannel()
	first, max := bindRetryDelays()
	delay := first
	for {
		select {
		case <-stop:
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, max)
		s.mu.Lock()
		config := s.Config
		running := s.lanClose != nil
		s.mu.Unlock()
		if running || !config.LANEnabled || config.ListenerMode == ListenerOff {
			// The settings page restarted or turned off the listener meanwhile.
			return
		}
		closeLAN, err := s.startLAN(config)
		if err != nil {
			log.Printf("DynApp Shell agent: LAN listener on %s is still unavailable (%v); retrying in %s", config.LANAddress, err, delay)
			continue
		}
		s.mu.Lock()
		select {
		case <-stop:
			s.mu.Unlock()
			_ = closeLAN()
			return
		default:
		}
		if s.lanClose != nil {
			s.mu.Unlock()
			_ = closeLAN()
			return
		}
		s.lanClose = closeLAN
		s.mu.Unlock()
		log.Printf("DynApp Shell agent: LAN listener started on %s", config.LANAddress)
		return
	}
}

// agentAnswers reports whether a DynApp agent already serves address.
func agentAnswers(address string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/healthz", nil)
	if err != nil {
		return false
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	var health struct {
		OK       bool `json:"ok"`
		Protocol any  `json:"protocol"`
	}
	return response.StatusCode == http.StatusOK && json.NewDecoder(response.Body).Decode(&health) == nil && health.OK && health.Protocol != nil
}
