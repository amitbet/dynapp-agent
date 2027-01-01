//go:build !windows

package browser

import (
	"bufio"
	"os"
	"os/exec"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/proc"
)

// pipeTools speaks DevTools over inherited descriptors 3 and 4. Nothing else
// on the machine can attach, and Chrome exits when the agent goes away.
type pipeTools struct {
	in  *os.File
	out *os.File
	buf *bufio.Reader
}

func (p *pipeTools) read() ([]byte, error) {
	data, err := p.buf.ReadBytes(0)
	if err != nil {
		return nil, err
	}
	return data[:len(data)-1], nil
}
func (p *pipeTools) write(data []byte) error {
	_, err := p.in.Write(append(data, 0))
	return err
}
func (p *pipeTools) close() { _ = p.in.Close(); _ = p.out.Close() }

func startDevtools(command *exec.Cmd, _ string, _ time.Duration) (devtools, func(), error) {
	command.Args = append(command.Args, "--remote-debugging-pipe", "about:blank")
	chromeIn, agentIn, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	agentOut, chromeOut, err := os.Pipe()
	if err != nil {
		_ = chromeIn.Close()
		_ = agentIn.Close()
		return nil, nil, err
	}
	command.ExtraFiles = []*os.File{chromeIn, chromeOut}
	stop, err := proc.StartChild(command)
	_ = chromeIn.Close()
	_ = chromeOut.Close()
	tools := &pipeTools{in: agentIn, out: agentOut, buf: bufio.NewReaderSize(agentOut, 1<<16)}
	if err != nil {
		tools.close()
		return nil, nil, err
	}
	return tools, stop, nil
}
