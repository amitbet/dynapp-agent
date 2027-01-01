package browser

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/proc"
	"nhooyr.io/websocket"
)

// socketTools speaks DevTools over the loopback port Chrome picked. Chrome
// refuses connections from web pages to it (they carry an Origin).
type socketTools struct{ conn *websocket.Conn }

func (s *socketTools) read() ([]byte, error) {
	_, data, err := s.conn.Read(context.Background())
	return data, err
}
func (s *socketTools) write(data []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.conn.Write(ctx, websocket.MessageText, data)
}
func (s *socketTools) close() { _ = s.conn.Close(websocket.StatusNormalClosure, "") }

func startDevtools(command *exec.Cmd, profile string, timeout time.Duration) (devtools, func(), error) {
	portFile := filepath.Join(profile, "DevToolsActivePort")
	_ = os.Remove(portFile)
	command.Args = append(command.Args, "--remote-debugging-port=0", "about:blank")
	stop, err := proc.StartChild(command)
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) (devtools, func(), error) {
		stop()
		_ = command.Wait()
		return nil, nil, err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		lines := strings.Fields(readText(portFile))
		if len(lines) == 2 {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			conn, _, err := websocket.Dial(ctx, "ws://127.0.0.1:"+lines[0]+lines[1], nil)
			cancel()
			if err == nil {
				conn.SetReadLimit(-1)
				return &socketTools{conn: conn}, stop, nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fail(errors.New("the browser did not start in time"))
}

func readText(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}
