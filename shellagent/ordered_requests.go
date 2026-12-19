package shellagent

import (
	"context"
	"strings"
	"sync/atomic"
)

// maxConcurrentHTTP bounds the HTTP reads one logical connection runs at
// once. Browsers open about six connections per host; a page of thumbnails
// should not wait for each image in turn.
const maxConcurrentHTTP = 6

// Each service has its own FIFO. Never block the socket reader on admission:
// even a full queue must allow control frames to get through.
func orderedRequests(ctx context.Context) func(int, func()) bool {
	return queuedRequests(ctx, 1)
}

// queuedRequests admits work in FIFO order and runs it on `workers`
// goroutines. With one worker, requests also finish in order.
func queuedRequests(ctx context.Context, workers int) func(int, func()) bool {
	const maxPendingBytes = 64 << 20
	queue := make(chan func(), 32)
	var pending atomic.Int64
	for range max(workers, 1) {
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
	}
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

// isIdempotentHTTPRequest reports an http.request RPC whose method is safe to
// run alongside others: GET, HEAD or OPTIONS. Downloads write files and stay
// ordered.
func isIdempotentHTTPRequest(request message) bool {
	if request.Method != "request" || len(request.Args) == 0 {
		return false
	}
	options, ok := request.Args[0].(map[string]any)
	if !ok {
		return false
	}
	method, _ := options["method"].(string)
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "", "GET", "HEAD", "OPTIONS":
		return true
	}
	return false
}
