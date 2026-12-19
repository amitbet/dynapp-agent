package hosted

import (
	"encoding/json"
	"errors"
	"time"
)

// server.tick: the agent calls the onTick hook at a fixed rate while the
// server runs. Ticks share the serialized call path with every other call;
// a tick that cannot start on time is dropped, never queued. A guest that
// replies {"pause": true} sleeps until the next request or WebSocket event.

const tickWarnInterval = 10 * time.Second

type tickLoop struct {
	interval time.Duration
	// wake is signalled (without blocking) by requests and WebSocket
	// events; a paused loop resumes on it.
	wake chan struct{}
}

func newTickLoop(hz int) *tickLoop {
	return &tickLoop{interval: time.Second / time.Duration(hz), wake: make(chan struct{}, 1)}
}

// wakeTicks resumes a paused tick loop. It never blocks.
func (h *hostAPI) wakeTicks() {
	if h == nil || h.tick == nil {
		return
	}
	select {
	case h.tick.wake <- struct{}{}:
	default:
	}
}

// ticks runs until the server stops (h.work.ctx ends).
func (h *hostAPI) ticks(s *server) {
	defer h.work.wg.Done()
	loop := h.tick
	ticker := time.NewTicker(loop.interval)
	defer ticker.Stop()
	var (
		count    int64
		previous = time.Now()
		dropped  int
		failed   int
		lastWarn time.Time
	)
	warn := func(now time.Time, err error) {
		if now.Sub(lastWarn) < tickWarnInterval {
			return
		}
		if dropped > 0 {
			s.log.Addf("warn", "onTick is falling behind: %d ticks dropped", dropped)
		}
		if failed > 0 && err != nil {
			s.log.Addf("warn", "onTick failed %d times: %v", failed, err)
		}
		dropped, failed, lastWarn = 0, 0, now
	}
	for {
		var scheduled time.Time
		select {
		case <-h.work.ctx.Done():
			return
		case scheduled = <-ticker.C:
		}
		now := time.Now()
		// The ticker keeps one tick buffered while a call runs; a tick
		// that is a whole interval late is dropped.
		if now.Sub(scheduled) >= loop.interval {
			dropped++
			warn(now, nil)
			continue
		}
		// Events before this tick do not cancel a pause it asks for.
		select {
		case <-loop.wake:
		default:
		}
		count++
		raw, err := s.call("hook", map[string]any{"name": "onTick", "ctx": map[string]any{
			"storeId": s.storeID, "now": now.UnixMilli(), "dtMs": now.Sub(previous).Milliseconds(), "tick": count}})
		previous = now
		if err != nil {
			if !errors.Is(err, errSandboxStopped) {
				failed++
				warn(time.Now(), err)
			}
			continue
		}
		var reply struct {
			Pause bool `json:"pause"`
		}
		if json.Unmarshal(raw, &reply) != nil || !reply.Pause {
			continue
		}
		select {
		case <-h.work.ctx.Done():
			return
		case <-loop.wake:
		}
		ticker.Reset(loop.interval)
	}
}
