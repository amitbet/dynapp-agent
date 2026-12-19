package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Only explicitly declared read routes may run outside the stateful runtime.
// Workers are instantiated on demand, never one per client or route.
const maxReadWorkers = 3

type readPool struct {
	host   *hostAPI
	source []byte
	routes [][]string
	idle   chan *isolatedWorker
}

func newReadPool(h *hostAPI, source []byte, patterns []string) (*readPool, error) {
	if len(patterns) > 32 {
		return nil, errors.New("at most 32 parallelGet routes")
	}
	p := &readPool{host: h, source: source, idle: make(chan *isolatedWorker, maxReadWorkers)}
	for _, pattern := range patterns {
		if !strings.HasPrefix(pattern, "/") || len(pattern) > 512 {
			return nil, errors.New("invalid parallelGet path")
		}
		parts := strings.Split(pattern[1:], "/")
		for _, part := range parts {
			if part == "" || part == "." || part == ".." || (part != "*" && strings.ContainsAny(part, "*?#")) {
				return nil, errors.New("invalid parallelGet segment")
			}
		}
		p.routes = append(p.routes, parts)
	}
	for i := 0; i < cap(p.idle); i++ {
		p.idle <- &isolatedWorker{}
	}
	return p, nil
}

func (p *readPool) matches(method, path string) bool {
	if (method != http.MethodGet && method != http.MethodHead) || !strings.HasPrefix(path, "/") {
		return false
	}
	parts := strings.Split(path[1:], "/")
routes:
	for _, route := range p.routes {
		if len(route) != len(parts) {
			continue
		}
		for i, part := range parts {
			if part == "" || part == "." || part == ".." || (route[i] != "*" && route[i] != part) {
				continue routes
			}
		}
		return true
	}
	return false
}

func (p *readPool) call(ctx context.Context, s *server, input any) (json.RawMessage, error) {
	defer p.host.wakeTicks()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.host.work.ctx.Done():
		return nil, errSandboxStopped
	case w := <-p.idle:
		defer func() { p.idle <- w }()
		if p.host.work.ctx.Err() != nil {
			return nil, errSandboxStopped
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return w.call(s, p.host, p.source, "read worker", "handle", input)
	}
}

// The host context is canceled before teardown. Drain every lease before
// closing shared services, including calls still running after HTTP shutdown.
func (p *readPool) close() {
	for i := 0; i < cap(p.idle); i++ {
		(<-p.idle).close()
	}
}
