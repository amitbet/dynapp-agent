package hosted

import "errors"

// Real-time server settings: server.tick and server.memoryMB.

const (
	minTickHz              = 1
	maxTickHz              = 60
	defaultSandboxMemoryMB = 128
	minSandboxMemoryMB     = 128
	maxSandboxMemoryMB     = 1024
)

// TickSpec is server.tick: the agent calls the onTick hook Hz times a
// second while the server runs.
type TickSpec struct {
	Hz int `json:"hz"`
}

// MemoryBytes is the runtime memory limit (server.memoryMB, default 128).
func (s *Spec) MemoryBytes() int64 {
	mb := s.MemoryMB
	if mb == 0 {
		mb = defaultSandboxMemoryMB
	}
	return int64(mb) << 20
}

func (s *Spec) parseRealtime(raw map[string]any) error {
	if value, present := raw["tick"]; present && value != nil {
		object, ok := value.(map[string]any)
		if !ok {
			return errors.New("server.tick must be an object")
		}
		hz, ok := wholeNumber(object["hz"])
		if !ok || hz < minTickHz || hz > maxTickHz {
			return errors.New("server.tick.hz must be a whole number from 1 to 60")
		}
		s.Tick = &TickSpec{Hz: int(hz)}
	}
	if value, present := raw["memoryMB"]; present && value != nil {
		mb, ok := wholeNumber(value)
		if !ok || mb < minSandboxMemoryMB || mb > maxSandboxMemoryMB {
			return errors.New("server.memoryMB must be a whole number from 128 to 1024")
		}
		s.MemoryMB = int(mb)
	}
	return nil
}

// coversRealtime requires manual review when an update raises the memory
// limit: like a storage quota, it is a larger claim on the machine.
func (s *Spec) coversRealtime(next *Spec) bool {
	return next.MemoryBytes() <= s.MemoryBytes()
}
