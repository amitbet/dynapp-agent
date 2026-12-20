// Command mediaguest exercises the section 4c helpers (files, images,
// host-streamed bodies and WebSockets) against the agent in its tests.
package main

import (
	"errors"

	"github.com/amitbet/dynapp-agent/wasmserver"
)

func errorCode(err error) string {
	var coded *wasmserver.Error
	if errors.As(err, &coded) {
		return coded.Code
	}
	return ""
}

func init() {
	wasmserver.Serve(&wasmserver.Server{
		Handle: func(req *wasmserver.Request, ctx *wasmserver.Context) (*wasmserver.Response, error) {
			switch req.Path {
			case "/library":
				roots, err := wasmserver.FS.Roots()
				if err != nil {
					return nil, err
				}
				entries, err := wasmserver.FS.List(roots[0].Path)
				if err != nil {
					return nil, err
				}
				info, err := wasmserver.FS.Stat(roots[0].Path + "/poster.png")
				if err != nil {
					return nil, err
				}
				head, size, err := wasmserver.FS.Read(roots[0].Path+"/poster.png", 1, 3)
				if err != nil {
					return nil, err
				}
				width, height, mime, err := wasmserver.Image.Info(wasmserver.ImageSource{Path: info.Path})
				if err != nil {
					return nil, err
				}
				thumb, err := wasmserver.Image.Resize(wasmserver.ImageSource{Path: info.Path}, 10, 0, 80, "jpeg")
				if err != nil {
					return nil, err
				}
				_, outside := wasmserver.FS.Stat(req.Query["outside"])
				return wasmserver.JSON(200, map[string]any{"entries": len(entries), "size": size, "head": string(head), "width": width, "height": height,
					"mime": mime, "thumb": thumb.Width, "public": ctx.Public, "anonymous": ctx.User == nil, "scheme": req.Scheme,
					"deniedCode": errorCode(outside)}), nil
			case "/poster":
				return &wasmserver.Response{File: &wasmserver.FileBody{Path: req.Query["p"]}}, nil
			case "/notify":
				ids, err := wasmserver.WS.List()
				if err != nil {
					return nil, err
				}
				for _, id := range ids {
					if err := wasmserver.WS.Send(id, "notified"); err != nil {
						return nil, err
					}
				}
				return wasmserver.JSON(200, map[string]any{"n": len(ids)}), nil
			}
			return wasmserver.JSON(404, map[string]any{}), nil
		},
		WebSocket: func(event *wasmserver.WSEvent) (*wasmserver.WSReply, error) {
			if event.Event == "message" {
				return &wasmserver.WSReply{Send: []string{"go:" + event.Text}}, nil
			}
			return nil, nil
		},
	})
}

func main() {}
