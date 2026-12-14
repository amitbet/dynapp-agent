// Command example is a small hosted DynApp server written in Go. The agent's
// tests build it to Wasm and run it; it doubles as a starting point.
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o server.wasm ./example
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/amitbet/dynapp-agent/wasmserver"
)

// calls survives between requests: the module stays loaded.
var calls int

func init() {
	wasmserver.Serve(&wasmserver.Server{
		Handle: handle,
		OnStart: func(ctx *wasmserver.HookContext) error {
			_, err := wasmserver.DB.Exec(`CREATE TABLE IF NOT EXISTS items (id TEXT PRIMARY KEY, owner TEXT, text TEXT)`)
			if err != nil && !isDenied(err) {
				return err
			}
			wasmserver.Log("info", "example started for", ctx.StoreID)
			return nil
		},
		Assistant: &wasmserver.Assistant{
			Name:         "example",
			Instructions: "You answer questions about the user's items.",
			Tools: map[string]wasmserver.Tool{
				"count_items": {
					Description: "Count the user's items",
					InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
					Run: func(args json.RawMessage, ctx *wasmserver.Context) (any, error) {
						rows, err := wasmserver.DB.Query(`SELECT count(*) AS n FROM items WHERE owner = ?`, ctx.User.Sub)
						if err != nil {
							return nil, err
						}
						return map[string]any{"count": rows[0]["n"], "user": ctx.User.Sub}, nil
					},
				},
			},
		},
	})
}

func main() {}

func isDenied(err error) bool {
	var coded *wasmserver.Error
	return errors.As(err, &coded) && coded.Code == "PermissionDenied"
}

func handle(req *wasmserver.Request, ctx *wasmserver.Context) (*wasmserver.Response, error) {
	calls++
	switch {
	case req.Path == "/v1/hello":
		return wasmserver.JSON(200, map[string]any{"hello": ctx.User.Sub, "calls": calls, "query": req.Query["q"], "now": time.Now().UnixMilli() > 0}), nil
	case req.Path == "/v1/items" && req.Method == "POST":
		var body struct {
			Text string `json:"text"`
		}
		if err := req.DecodeJSON(&body); err != nil {
			return wasmserver.JSON(400, map[string]string{"error": err.Error()}), nil
		}
		id, err := wasmserver.UUID()
		if err != nil {
			return nil, err
		}
		if _, err := wasmserver.DB.Exec(`INSERT INTO items (id, owner, text) VALUES (?, ?, ?)`, id, ctx.User.Sub, body.Text); err != nil {
			return nil, err
		}
		return wasmserver.JSON(201, map[string]string{"id": id}), nil
	case req.Path == "/v1/items":
		type item struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		}
		var items []item
		if err := wasmserver.DB.QueryInto(&items, `SELECT id, text FROM items WHERE owner = ? ORDER BY text`, ctx.User.Sub); err != nil {
			return nil, err
		}
		return wasmserver.JSON(200, map[string]any{"items": items}), nil
	case strings.HasPrefix(req.Path, "/v1/blobs/"):
		key := strings.TrimPrefix(req.Path, "/v1/blobs/")
		if req.Method == "PUT" {
			data, err := req.Bytes()
			if err != nil {
				return nil, err
			}
			info, err := wasmserver.Blobs.Put(key, data, req.Headers["content-type"])
			if err != nil {
				return nil, err
			}
			return wasmserver.JSON(200, info), nil
		}
		blob, err := wasmserver.Blobs.Get(key)
		if err != nil {
			return nil, err
		}
		if blob == nil {
			return wasmserver.JSON(404, map[string]string{"error": "not found"}), nil
		}
		return wasmserver.Binary(200, blob.Data, blob.Mime), nil
	case req.Path == "/v1/config":
		config, err := wasmserver.Config()
		if err != nil {
			return nil, err
		}
		return wasmserver.JSON(200, config), nil
	case req.Path == "/v1/print":
		fmt.Println("printed to stdout")
		return wasmserver.Text(200, "ok"), nil
	case req.Path == "/v1/fail":
		return nil, &wasmserver.Error{Code: "Teapot", Message: "deliberate failure"}
	case req.Path == "/v1/panic":
		panic("deliberate panic")
	case req.Path == "/v1/spin":
		for {
			calls++
		}
	}
	return wasmserver.JSON(404, map[string]string{"error": "no route"}), nil
}
