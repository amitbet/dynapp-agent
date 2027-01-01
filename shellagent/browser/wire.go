package browser

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
)

// The session protocol runs over one reliable byte stream (an agent bridge).
// Every record is
//
//	uint32 header length | uint32 body length | JSON header | body
//
// in both directions. Only screen frames and uploaded files carry a body.

const (
	maxHeaderBytes = 1 << 20
	maxBodyBytes   = 1 << 20 // from the app; upload chunks are smaller
	maxQueuedBytes = 16 << 20
)

var errRecord = errors.New("browser session record is invalid")

func encodeRecord(header any, body []byte) ([]byte, error) {
	text, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	record := make([]byte, 8, 8+len(text)+len(body))
	binary.BigEndian.PutUint32(record[:4], uint32(len(text)))
	binary.BigEndian.PutUint32(record[4:8], uint32(len(body)))
	record = append(record, text...)
	return append(record, body...), nil
}

func readRecord(reader io.Reader, header any) ([]byte, error) {
	var prefix [8]byte
	if _, err := io.ReadFull(reader, prefix[:]); err != nil {
		return nil, err
	}
	headerLength, bodyLength := binary.BigEndian.Uint32(prefix[:4]), binary.BigEndian.Uint32(prefix[4:])
	if headerLength > maxHeaderBytes || bodyLength > maxBodyBytes {
		return nil, errRecord
	}
	payload := make([]byte, int(headerLength)+int(bodyLength))
	if _, err := io.ReadFull(reader, payload); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(payload[:headerLength], header); err != nil {
		return nil, errRecord
	}
	return payload[headerLength:], nil
}

// client is the app side of one bridge. Messages keep their order; only the
// newest unsent screen frame is kept, so a slow link skips frames instead of
// falling behind.
type client struct {
	conn    net.Conn
	mu      sync.Mutex
	wake    *sync.Cond
	queue   [][]byte
	queued  int
	frame   *frame
	closing bool
	closed  bool
}

func newClient(conn net.Conn) *client {
	c := &client{conn: conn}
	c.wake = sync.NewCond(&c.mu)
	go c.write()
	return c
}

func (c *client) send(header map[string]any) {
	record, err := encodeRecord(header, nil)
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closing {
		return
	}
	if c.queued+len(record) > maxQueuedBytes {
		c.closed = true
		c.wake.Broadcast()
		_ = c.conn.Close()
		return
	}
	c.queue = append(c.queue, record)
	c.queued += len(record)
	c.wake.Signal()
}

// sendFrame queues a frame and returns the unsent one it replaced.
func (c *client) sendFrame(next *frame) *frame {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closing {
		return next
	}
	replaced := c.frame
	c.frame = next
	c.wake.Signal()
	return replaced
}

// finish closes the connection once the queued messages went out.
func (c *client) finish() {
	c.mu.Lock()
	c.closing = true
	c.wake.Signal()
	c.mu.Unlock()
}

func (c *client) close() {
	c.mu.Lock()
	c.closed = true
	c.wake.Broadcast()
	c.mu.Unlock()
	_ = c.conn.Close()
}

func (c *client) write() {
	for {
		c.mu.Lock()
		for !c.closed && !c.closing && len(c.queue) == 0 && c.frame == nil {
			c.wake.Wait()
		}
		if c.closed || (c.closing && len(c.queue) == 0) {
			c.closed = true
			c.mu.Unlock()
			_ = c.conn.Close()
			return
		}
		var record []byte
		if len(c.queue) > 0 {
			record = c.queue[0]
			c.queue = c.queue[1:]
			c.queued -= len(record)
		} else {
			frame := c.frame
			c.frame = nil
			record, _ = encodeRecord(frame.header(), frame.data)
		}
		c.mu.Unlock()
		if _, err := c.conn.Write(record); err != nil {
			c.close()
			return
		}
	}
}
