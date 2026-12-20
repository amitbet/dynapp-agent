package hosted

import "errors"

// server.service (capability wasm.service): the agent keeps one Wasm
// instance running for the life of the server and delivers every call to
// it as an event (service_sandbox.go).
//
// Interaction with the other execution features:
//
//   - server.isolatedJobs is refused: jobs exist to run batches beside the
//     serialized request runtime. In service mode onJob is just another
//     event handled concurrently with requests (or a goroutine started in
//     onStart does the work).
//   - Server.ParallelGET (the read-worker pool) is ignored: the single
//     instance already handles requests concurrently, and separate worker
//     instances would not share its in-memory state.
//   - onTick, onJob, WebSocket events, hooks and assistant calls are
//     events like requests; they may overlap each other.

// parseService reads server.service. It runs after requirements so it can
// see isolatedJobs.
func (s *Spec) parseService(raw map[string]any) error {
	value, present := raw["service"]
	if !present || value == nil {
		return nil
	}
	flag, ok := value.(bool)
	if !ok {
		return errors.New("server.service must be a boolean")
	}
	if !flag {
		return nil
	}
	if s.Runtime != RuntimeWasm {
		return errors.New(`server.service requires "runtime": "wasm"`)
	}
	if s.IsolatedJobs {
		return errors.New("server.service cannot be combined with server.isolatedJobs (jobs already run concurrently in service mode)")
	}
	s.Service = true
	return nil
}

// coversService: turning service mode on lets the code run continuously
// (background goroutines and timers between requests), so it needs the
// owner's review like any other widening. Turning it off may update
// automatically.
func (s *Spec) coversService(next *Spec) bool {
	return !next.Service || s.Service
}
