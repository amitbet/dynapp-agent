// Command serviceguest is a service-mode server (app.json
// "service": true) the agent's tests build and run: concurrent slow host
// calls, a background loop started in OnStart, and handlers that spin,
// deadlock or crash on purpose.
package main

import (
	"strconv"
	"sync/atomic"
	"time"

	"github.com/amitbet/dynapp-agent/wasmserver"
	_ "github.com/amitbet/dynapp-agent/wasmserver/service"
)

var (
	ticks   atomic.Int64
	started atomic.Int64
	spin    int64
)

func init() {
	wasmserver.Serve(&wasmserver.Server{
		OnStart: func(*wasmserver.HookContext) error {
			started.Add(1)
			// A background loop that keeps running between requests.
			go func() {
				ticker := time.NewTicker(10 * time.Millisecond)
				for range ticker.C {
					ticks.Add(1)
				}
			}()
			return nil
		},
		Handle: func(req *wasmserver.Request, ctx *wasmserver.Context) (*wasmserver.Response, error) {
			switch req.Path {
			case "/echo":
				return wasmserver.Text(200, "ok"), nil
			case "/slow":
				response, err := wasmserver.Net.Request(wasmserver.NetRequest{URL: req.Query["url"]})
				if err != nil {
					return nil, err
				}
				return wasmserver.JSON(200, map[string]any{"status": response.Status}), nil
			case "/sleep":
				ms, _ := strconv.Atoi(req.Query["ms"])
				time.Sleep(time.Duration(ms) * time.Millisecond)
				return wasmserver.Text(200, "slept"), nil
			case "/counter":
				return wasmserver.JSON(200, map[string]any{"ticks": ticks.Load(), "starts": started.Load()}), nil
			case "/spin":
				for {
					spin++
				}
			case "/deadlock":
				<-make(chan struct{})
			case "/panic-background":
				go func() { panic("background failure") }()
				return wasmserver.Text(200, "scheduled"), nil
			case "/uuid":
				id, err := wasmserver.UUID()
				if err != nil {
					return nil, err
				}
				return wasmserver.Text(200, id), nil
			}
			return wasmserver.Text(404, "not found"), nil
		},
	})
}

func main() {}
