package shellagent

import (
	"context"
	"sync/atomic"
)

// Each service has its own FIFO. Never block the socket reader on admission:
// even a full queue must allow control frames to get through.
func orderedRequests(ctx context.Context) func(int, func()) bool {
	const maxPendingBytes = 64 << 20
	queue := make(chan func(), 32)
	var pending atomic.Int64
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case run := <-queue:
				if ctx.Err() != nil {
					return
				}
				run()
			}
		}
	}()
	return func(size int, run func()) bool {
		n := int64(size)
		if pending.Add(n) <= maxPendingBytes {
			select {
			case queue <- func() { pending.Add(-n); run() }:
				return true
			default:
			}
		}
		pending.Add(-n)
		return false
	}
}
