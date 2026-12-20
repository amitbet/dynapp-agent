package hosted

import "time"

// watchService connects a service runtime's own failures to the restart
// path. A per-call runtime only fails inside a call, and server.call
// restarts it; a service runtime can also fail between calls (a
// background goroutine panics, dynapp_serve returns, the watchdog fires),
// and when it fails during calls every waiting caller sees a
// runtimeLostError instead, so the restart and crash-loop count happen
// once, here.
func (s *server) watchService(sb sandbox) {
	service, ok := sb.(*serviceSandbox)
	if !ok {
		return
	}
	service.onCrash = func(err error) {
		// A failure while the server is starting or restarting surfaces
		// as that operation's error; wait for it to settle, then act only
		// if the server runs with a dead runtime.
		deadline := time.Now().Add(time.Minute)
		var pkg *Package
		for {
			s.mu.Lock()
			current, status := s.sandbox == sb, s.status
			pkg = s.pkg
			s.mu.Unlock()
			if !current {
				return
			}
			if status == StatusRunning {
				break
			}
			if status != StatusStarting && status != StatusRestarting || time.Now().After(deadline) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		if service.Alive() {
			return
		}
		s.log.Add("error", err.Error())
		s.recoverRuntime(sb, pkg, err)
	}
}
