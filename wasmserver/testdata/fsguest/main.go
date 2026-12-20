// Command fsguest exercises the read-only WASI mounts of server.files roots
// (fs.wasi) with plain os and path/filepath code; the agent's tests and
// benchmarks build and run it.
package main

import (
	"errors"
	"hash/crc32"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"

	"github.com/amitbet/dynapp-agent/wasmserver"
)

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func init() {
	wasmserver.Serve(&wasmserver.Server{
		Handle: func(req *wasmserver.Request, ctx *wasmserver.Context) (*wasmserver.Response, error) {
			root := req.Query["root"]
			switch req.Path {
			case "/roots":
				roots, err := wasmserver.FS.Roots()
				return wasmserver.JSON(200, roots), err
			case "/walk":
				var walked []string
				err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
					if err != nil {
						return err
					}
					rel, _ := filepath.Rel(root, p)
					kind := "file"
					switch {
					case d.IsDir():
						kind = "dir"
					case d.Type()&fs.ModeSymlink != 0:
						kind = "link"
					}
					walked = append(walked, rel+":"+kind)
					return nil
				})
				hello, readErr := os.ReadFile(path.Join(root, "sub", "hello.txt"))
				_, writeErr := os.Create(path.Join(root, "new.txt"))
				appendFile, appendErr := os.OpenFile(path.Join(root, "sub", "hello.txt"), os.O_WRONLY|os.O_APPEND, 0)
				if appendFile != nil {
					appendFile.Close()
				}
				removeErr := os.Remove(path.Join(root, "sub", "hello.txt"))
				mkdirErr := os.Mkdir(path.Join(root, "made"), 0o755)
				renameErr := os.Rename(path.Join(root, "sub", "hello.txt"), path.Join(root, "moved.txt"))
				_, escapeErr := os.ReadFile(path.Join(root, "escape", "secret.txt"))
				_, escapeFileErr := os.ReadFile(path.Join(root, "secret-link"))
				_, dotdotErr := os.ReadFile(path.Join(root, "sub", "..", "..", "outside", "secret.txt"))
				_, inRootLinkErr := os.ReadFile(path.Join(root, "inner-link"))
				info, statErr := os.Stat(path.Join(root, "sub", "hello.txt"))
				size := int64(-1)
				if info != nil {
					size = info.Size()
				}
				entries, readDirErr := os.ReadDir(root)
				names := []string{}
				for _, entry := range entries {
					names = append(names, entry.Name())
				}
				return wasmserver.JSON(200, map[string]any{
					"walked": walked, "walkErr": errText(err), "hello": string(hello), "readErr": errText(readErr),
					"writeErr": errText(writeErr), "appendErr": errText(appendErr), "removeErr": errText(removeErr),
					"mkdirErr": errText(mkdirErr), "renameErr": errText(renameErr),
					"escapeErr": errText(escapeErr), "escapeFileErr": errText(escapeFileErr), "dotdotErr": errText(dotdotErr),
					"inRootLink": errText(inRootLinkErr), "size": size, "statErr": errText(statErr),
					"names": names, "readDirErr": errText(readDirErr),
					"readOnly": errors.Is(writeErr, fs.ErrPermission) || errText(writeErr) != "",
				}), nil
			case "/readfile":
				data, err := os.ReadFile(req.Query["p"])
				if err != nil {
					return nil, err
				}
				return wasmserver.JSON(200, map[string]any{"size": len(data), "crc": crc32.ChecksumIEEE(data)}), nil
			case "/readchunks":
				hash := crc32.NewIEEE()
				total, offset := 0, int64(0)
				for {
					data, size, err := wasmserver.FS.Read(req.Query["p"], offset, 1<<20)
					if err != nil {
						return nil, err
					}
					hash.Write(data)
					total += len(data)
					offset += int64(len(data))
					if len(data) == 0 || offset >= size {
						break
					}
				}
				return wasmserver.JSON(200, map[string]any{"size": total, "crc": hash.Sum32()}), nil
			case "/readdir":
				entries, err := os.ReadDir(req.Query["p"])
				if err != nil {
					return nil, err
				}
				return wasmserver.JSON(200, map[string]any{"count": len(entries)}), nil
			case "/list":
				entries, err := wasmserver.FS.List(req.Query["p"])
				if err != nil {
					return nil, err
				}
				return wasmserver.JSON(200, map[string]any{"count": len(entries)}), nil
			case "/write":
				return wasmserver.JSON(200, writeChecks(root)), nil
			case "/escape":
				return wasmserver.JSON(200, escapeChecks(root)), nil
			case "/fill":
				return wasmserver.JSON(200, fill(req.Query["p"])), nil
			case "/rm":
				return wasmserver.JSON(200, map[string]any{"err": errText(os.Remove(req.Query["p"]))}), nil
			case "/usage":
				used, quota, err := wasmserver.Disk.Usage()
				return wasmserver.JSON(200, map[string]any{"used": used, "quota": quota, "err": errText(err)}), nil
			case "/bench":
				n, _ := strconv.Atoi(req.Query["n"])
				size, _ := strconv.Atoi(req.Query["size"])
				return wasmserver.JSON(200, map[string]any{"err": errText(writeMany(req.Query["p"], n, size))}), nil
			case "/convert":
				if dir := req.Query["mkdir"]; dir != "" {
					_ = os.MkdirAll(dir, 0o700)
				}
				maxBytes, _ := strconv.ParseInt(req.Query["max"], 10, 64)
				n, err := wasmserver.Media.Convert(wasmserver.ConvertOptions{To: req.Query["to"], MaxBytes: maxBytes, TranscodeBody: wasmserver.TranscodeBody{
					Path: req.Query["p"], Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"}})
				return wasmserver.JSON(200, map[string]any{"bytes": n, "err": errText(err)}), nil
			case "/servechecked":
				// Check the open file, then (replace=1) let a concurrent
				// writer replace it before the host streams the path.
				g := req.Query["g"]
				f, err := os.Open(g)
				if err != nil {
					return wasmserver.Text(500, err.Error()), nil
				}
				info, err := f.Stat()
				f.Close()
				if err != nil {
					return wasmserver.Text(500, err.Error()), nil
				}
				if req.Query["replace"] == "1" {
					if err := os.WriteFile(g+".new", []byte("replaced!"), 0o600); err != nil {
						return wasmserver.Text(500, err.Error()), nil
					}
					if err := os.Rename(g+".new", g); err != nil {
						return wasmserver.Text(500, err.Error()), nil
					}
				}
				size := info.Size()
				return &wasmserver.Response{File: &wasmserver.FileBody{GuestPath: g, Size: &size, ModTimeUnixNano: info.ModTime().UnixNano()}}, nil
			case "/serve":
				return &wasmserver.Response{File: &wasmserver.FileBody{GuestPath: req.Query["g"], Path: req.Query["p"]}}, nil
			}
			return wasmserver.Text(404, "no route "+req.Path+" "+strconv.Quote(root)), nil
		},
	})
}

func main() {}
