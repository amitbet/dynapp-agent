package shellagent

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"time"

	"nhooyr.io/websocket"
)

// DUB1 is private to the native page bridge. Send text so the installed
// Swift launcher passes it through without encoding binary on its UI thread.
// Each length-prefixed DFB1 record becomes one ordinary page socket event.
const (
	udpBatchPrefix  = "DUB1:"
	udpBatchDelay   = 2 * time.Millisecond
	udpBatchLimit   = 96 * 1024
	udpBatchPackets = 32
)

type nativeUDPBatch struct {
	records []byte
	count   int
	timer   *time.Timer
}

func (socket *nativeFrameSocket) queueUDP(ctx context.Context, frame []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	socket.writeMu.Lock()
	defer socket.writeMu.Unlock()
	if len(frame)+4 > udpBatchLimit {
		if err := socket.flushUDPLocked(); err != nil {
			return err
		}
		return socket.writeLocked(websocket.MessageBinary, frame)
	}
	if socket.udpBatch != nil && len(socket.udpBatch.records)+4+len(frame) > udpBatchLimit {
		if err := socket.flushUDPLocked(); err != nil {
			return err
		}
	}
	batch := socket.udpBatch
	if batch == nil {
		batch = &nativeUDPBatch{}
		socket.udpBatch = batch
		// Anchor to the first packet. A stopped timer may already be
		// waiting for the lock, so never flush a newer batch from it.
		batch.timer = time.AfterFunc(udpBatchDelay, func() {
			socket.writeMu.Lock()
			defer socket.writeMu.Unlock()
			if socket.udpBatch == batch {
				if err := socket.flushUDPLocked(); err != nil {
					_ = socket.conn.Close()
				}
			}
		})
	}
	batch.records = binary.BigEndian.AppendUint32(batch.records, uint32(len(frame)))
	batch.records = append(batch.records, frame...)
	batch.count++
	if batch.count >= udpBatchPackets {
		return socket.flushUDPLocked()
	}
	return nil
}

func (socket *nativeFrameSocket) flushUDPLocked() error {
	batch := socket.udpBatch
	if batch == nil {
		return nil
	}
	socket.udpBatch = nil
	batch.timer.Stop()
	text := make([]byte, len(udpBatchPrefix), len(udpBatchPrefix)+base64.StdEncoding.EncodedLen(len(batch.records)))
	copy(text, udpBatchPrefix)
	text = base64.StdEncoding.AppendEncode(text, batch.records)
	return socket.writeLocked(websocket.MessageText, text)
}
