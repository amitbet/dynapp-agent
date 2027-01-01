package browser

import (
	"encoding/json"
	"time"
)

// Frames go out one at a time as the app confirms them. Chrome stops
// producing frames while confirmations are outstanding, so a slow link lowers
// the frame rate instead of building a backlog. On a slow link moving content
// also drops to a lower quality, and sharpens again when it settles.
const (
	sharpQuality = 85
	fastQuality  = 45
	slowFrame    = 250 * time.Millisecond
	settleTime   = 500 * time.Millisecond
)

type frame struct {
	seq     int64
	tab     string
	session string
	ack     int
	width   float64
	height  float64
	sentAt  time.Time
	data    []byte
}

func (f *frame) header() map[string]any {
	return map[string]any{"t": "frame", "seq": f.seq, "tab": f.tab, "width": f.width, "height": f.height, "type": "image/jpeg"}
}

type screencast struct {
	running bool
	quality int
	seq     int64
	pending map[int64]*frame
	latency time.Duration
	settle  *time.Timer
}

func (b *Browser) startCast() {
	t := b.activeTab()
	if t == nil || b.client == nil || b.paused || b.cast.running {
		return
	}
	if b.cast.quality == 0 {
		b.cast.quality = sharpQuality
	}
	b.cast.running = true
	b.cast.pending = map[int64]*frame{}
	b.cdp.send(t.session, "Page.startScreencast", map[string]any{
		"format": "jpeg", "quality": b.cast.quality,
		"maxWidth": int(float64(b.view.Width) * b.view.Scale), "maxHeight": int(float64(b.view.Height) * b.view.Scale),
	})
}

func (b *Browser) stopCast() {
	if b.cast.settle != nil {
		b.cast.settle.Stop()
		b.cast.settle = nil
	}
	if t := b.activeTab(); t != nil && b.cast.running {
		b.cdp.send(t.session, "Page.stopScreencast", nil)
	}
	b.cast.running = false
	b.cast.pending = nil
}

func (b *Browser) restartCast() {
	b.stopCast()
	b.startCast()
}

func (b *Browser) frame(event cdpEvent) {
	var p struct {
		Data      []byte `json:"data"`
		SessionID int    `json:"sessionId"`
		Metadata  struct {
			DeviceWidth  float64 `json:"deviceWidth"`
			DeviceHeight float64 `json:"deviceHeight"`
		} `json:"metadata"`
	}
	t := b.activeTab()
	if json.Unmarshal(event.Params, &p) != nil || t == nil || t.session != event.SessionID || !b.cast.running || b.client == nil {
		b.cdp.send(event.SessionID, "Page.screencastFrameAck", map[string]any{"sessionId": p.SessionID})
		return
	}
	b.cast.seq++
	next := &frame{seq: b.cast.seq, tab: t.id, session: event.SessionID, ack: p.SessionID, width: p.Metadata.DeviceWidth, height: p.Metadata.DeviceHeight, sentAt: time.Now(), data: p.Data}
	b.cast.pending[next.seq] = next
	if replaced := b.client.sendFrame(next); replaced != nil {
		b.ack(replaced.seq)
	}
	if b.cast.settle != nil {
		b.cast.settle.Stop()
		b.cast.settle = nil
	}
	if b.cast.quality != sharpQuality {
		b.cast.settle = time.AfterFunc(settleTime, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.cast.running && b.cast.quality != sharpQuality {
				b.cast.quality = sharpQuality
				// A page that keeps moving is measured again from here.
				b.cast.latency = 0
				b.restartCast()
			}
		})
	}
}

func (b *Browser) ack(seq int64) {
	shown := b.cast.pending[seq]
	if shown == nil {
		return
	}
	delete(b.cast.pending, seq)
	b.cdp.send(shown.session, "Page.screencastFrameAck", map[string]any{"sessionId": shown.ack})
	took := time.Since(shown.sentAt)
	if b.cast.latency == 0 {
		// One slow frame, such as a first paint, does not make a slow link.
		b.cast.latency = took / 2
	} else {
		b.cast.latency = (b.cast.latency*2 + took) / 3
	}
	if b.cast.quality == sharpQuality && b.cast.latency > slowFrame {
		b.cast.quality = fastQuality
		b.restartCast()
	}
}
