package browser

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

var errBrowserClosed = errors.New("the browser closed")

// devtools is a DevTools connection: a private pipe, or a loopback WebSocket
// on Windows, where Chrome cannot inherit the pipe from Go.
type devtools interface {
	read() ([]byte, error)
	write([]byte) error
	close()
}

type cdpEvent struct {
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Params    json.RawMessage `json:"params"`
}

type cdpReply struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
	cdpEvent
}

// cdp sends commands and delivers events in order on one goroutine, which may
// itself call commands.
type cdp struct {
	tools   devtools
	writeMu sync.Mutex
	mu      sync.Mutex
	wake    *sync.Cond
	nextID  int64
	pending map[int64]chan cdpReply
	events  []cdpEvent
	err     error
	done    chan struct{}
}

func newCDP(tools devtools) *cdp {
	c := &cdp{tools: tools, pending: map[int64]chan cdpReply{}, done: make(chan struct{})}
	c.wake = sync.NewCond(&c.mu)
	return c
}

// run reads until the browser goes away.
func (c *cdp) run(handle func(cdpEvent)) {
	go func() {
		for {
			c.mu.Lock()
			for len(c.events) == 0 && c.err == nil {
				c.wake.Wait()
			}
			if len(c.events) == 0 {
				c.mu.Unlock()
				return
			}
			event := c.events[0]
			c.events = c.events[1:]
			c.mu.Unlock()
			handle(event)
		}
	}()
	for {
		data, err := c.tools.read()
		if err != nil {
			c.mu.Lock()
			c.err = errBrowserClosed
			c.pending = map[int64]chan cdpReply{}
			c.wake.Broadcast()
			c.mu.Unlock()
			close(c.done)
			return
		}
		var message cdpReply
		if json.Unmarshal(data, &message) != nil {
			continue
		}
		c.mu.Lock()
		if message.ID != 0 {
			if reply := c.pending[message.ID]; reply != nil {
				delete(c.pending, message.ID)
				reply <- message
			}
		} else {
			c.events = append(c.events, message.cdpEvent)
			c.wake.Signal()
		}
		c.mu.Unlock()
	}
}

func (c *cdp) post(session, method string, params any, reply chan cdpReply) (int64, error) {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return 0, c.err
	}
	c.nextID++
	id := c.nextID
	if reply != nil {
		c.pending[id] = reply
	}
	c.mu.Unlock()
	command := map[string]any{"id": id, "method": method}
	if params != nil {
		command["params"] = params
	}
	if session != "" {
		command["sessionId"] = session
	}
	data, err := json.Marshal(command)
	if err == nil {
		c.writeMu.Lock()
		err = c.tools.write(data)
		c.writeMu.Unlock()
	}
	if err != nil {
		c.forget(id)
	}
	return id, err
}

func (c *cdp) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// send issues a command without waiting. Input and setup commands use it: a
// page blocked by a dialog answers late or never.
func (c *cdp) send(session, method string, params any) {
	_, _ = c.post(session, method, params, nil)
}

func (c *cdp) call(session, method string, params, result any, timeout time.Duration) error {
	reply := make(chan cdpReply, 1)
	id, err := c.post(session, method, params, reply)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	select {
	case message := <-reply:
		if message.Error != nil {
			return errors.New(message.Error.Message)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(message.Result, result)
	case <-c.done:
		return errBrowserClosed
	case <-ctx.Done():
		c.forget(id)
		return errors.New("the page did not answer in time")
	}
}
