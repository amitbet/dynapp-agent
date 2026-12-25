// Command nativeguest compares the agent's native operations with the Go
// standard library inside the sandbox, for the agent's tests.
package main

import (
	"github.com/amitbet/dynapp-agent/wasmserver"
	"github.com/amitbet/dynapp-agent/wasmserver/native/nativecheck"
	_ "github.com/amitbet/dynapp-agent/wasmserver/service"
)

func init() {
	wasmserver.Serve(&wasmserver.Server{
		Handle: func(req *wasmserver.Request, _ *wasmserver.Context) (*wasmserver.Response, error) {
			if req.Path == "/bad-pointer" {
				badPointer(req.Query["fn"])
				return wasmserver.Text(200, "survived"), nil
			}
			switch req.Path {
			case "/blobs":
				if err := checkBlobs(); err != nil {
					return nil, err
				}
				return wasmserver.Text(200, "same"), nil
			case "/blob-times":
				return wasmserver.Text(200, timeBlobs()), nil
			}
			if err := nativecheck.Run(); err != nil {
				return nil, err
			}
			return wasmserver.Text(200, "same"), nil
		},
	})
}

func main() {}
