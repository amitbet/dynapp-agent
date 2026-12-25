package shellagent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"net"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"nhooyr.io/websocket"
)

type batchCapture struct {
	net.Conn
	bytes.Buffer
}

func (c *batchCapture) Write(data []byte) (int, error) { return c.Buffer.Write(data) }
func (c *batchCapture) Read(data []byte) (int, error)  { return c.Buffer.Read(data) }

func TestNativeUDPBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		capture := &batchCapture{}
		socket := newNativeFrameSocket(capture)
		defer connectionWriters.Delete(socket)
		sendPacket := func(id string, body []byte) {
			t.Helper()
			if !sendBinary(socket, context.Background(), map[string]any{"type": "net-data", "bridgeId": id}, body) {
				t.Fatal("send failed")
			}
		}
		read := func(want websocket.MessageType) []byte {
			t.Helper()
			kind, data, err := socket.Read(context.Background())
			if err != nil || kind != want {
				t.Fatalf("read %v %v", kind, err)
			}
			return data
		}
		readBatch := func(bodies ...[]byte) {
			t.Helper()
			text := read(websocket.MessageText)
			if !bytes.HasPrefix(text, []byte("DUB1:")) {
				t.Fatal("missing prefix")
			}
			records, err := base64.StdEncoding.DecodeString(string(text[5:]))
			if err != nil {
				t.Fatal(err)
			}
			for _, body := range bodies {
				if len(records) < 4 {
					t.Fatal("missing packet")
				}
				size := int(binary.BigEndian.Uint32(records))
				if size < 8 || size > len(records)-4 {
					t.Fatal("bad size")
				}
				frame := records[4 : 4+size]
				if string(frame[:4]) != "DFB1" || !bytes.Equal(frame[8+int(binary.BigEndian.Uint32(frame[4:])):], body) {
					t.Fatal("packet mismatch")
				}
				records = records[4+size:]
			}
			if len(records) != 0 {
				t.Fatal("extra packets")
			}
		}
		one, two := []byte{0, 1, 255}, []byte{4, 5}
		sendPacket("udp_1", one)
		if !bytes.HasSuffix(read(websocket.MessageBinary), one) {
			t.Fatal("legacy delivery")
		}
		socket.batchUDP = true
		sendPacket("udp_1", one)
		time.Sleep(time.Millisecond)
		sendPacket("udp_2", two)
		socket.writeMu.Lock()
		early := capture.Len()
		socket.writeMu.Unlock()
		if early != 0 {
			t.Fatal("batch flushed early")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		readBatch(one, two)
		sendPacket("udp_1", one)
		sendPacket("tcp_3", two)
		readBatch(one)
		if !bytes.HasSuffix(read(websocket.MessageBinary), two) {
			t.Fatal("TCP delivery")
		}
		big := bytes.Repeat([]byte{99}, 65535)
		sendPacket("udp_1", big)
		sendPacket("udp_1", big)
		readBatch(big)
		writeNative(t, socket, map[string]any{"type": "net-close"})
		readBatch(big)
		if !bytes.Contains(read(websocket.MessageText), []byte("net-close")) {
			t.Fatal("close out of order")
		}
		var bodies [][]byte
		for i := 0; i < 32; i++ {
			body := []byte{byte(i)}
			bodies = append(bodies, body)
			sendPacket("udp_1", body)
		}
		readBatch(bodies...)
		time.Sleep(time.Second)
		synctest.Wait()
		if capture.Len() != 0 || socket.reader.Buffered() != 0 {
			t.Fatal("duplicate flush")
		}
	})
}

func TestNativeUDPBatchNegotiation(t *testing.T) {
	app := notesNativeApp()
	app.ApprovedAt = time.Now().UnixMilli()
	app.Capabilities = []string{"fs.readText"}
	app.Declared = []string{"fs.readText"}
	agent, _ := nativeTestAgent(t, app)
	agent.Config.DynerBaseURL = "http://127.0.0.1:1"
	agent.DynerHTTPClient = nil
	for _, optIn := range []bool{true, false} {
		host := dialNative(t, agent, app.StoreID, "app")
		if ready := readNative(t, host); ready["type"] != "native-host-ready" {
			t.Fatal(ready)
		}
		writeNative(t, host, map[string]any{"type": "hello", "protocol": 2, "nativeUDPBatch": optIn})
		reply := readNative(t, host)
		features, ok := reply["features"].(map[string]any)
		if !ok || (features["nativeUDPBatch"] == true) != (optIn && runtime.GOOS == "darwin") {
			t.Fatalf("opt in %v: %v", optIn, reply)
		}
	}
}
