package wasmserver

import (
	"sync/atomic"
	"time"
)

// yieldEvery is how often Yield reaches the host. The agent's execution
// budget (10 s by default) restarts on every host call, so once a second
// keeps a long computation well clear of it at negligible cost.
const yieldEvery = time.Second

var lastYield atomic.Int64

// Yield lets a long computation keep running. The agent stops a server
// whose code runs for its execution budget without a host call, which
// catches runaway loops but also ends legitimate CPU-bound work such as
// loading a large index at startup. Call Yield inside such loops: it is a
// clock read on most calls and a cheap host call at most once a second.
// Outside the agent (native builds and tests) it does nothing.
func Yield() {
	now := time.Now().UnixNano()
	last := lastYield.Load()
	if now-last < int64(yieldEvery) || !lastYield.CompareAndSwap(last, now) {
		return
	}
	if hosted() {
		_ = Call("uuid", nil, nil)
	}
}
