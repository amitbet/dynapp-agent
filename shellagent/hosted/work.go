package hosted

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/amitbet/dynapp-agent/internal/download"
	"github.com/amitbet/dynapp-agent/shellagent/connect"
)

type backgroundWork struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	status downloadStatus
	// Protected by blobMu. Reuse the central directory across batches.
	archive     *zip.Reader
	archiveFile *os.File
	key         string
}
type downloadStatus struct {
	State string `json:"state"`
	Key   string `json:"key"`
	Bytes int64  `json:"bytes"`
	Error string `json:"error,omitempty"`
}

func (h *hostAPI) stopWork() {
	if h.work.cancel != nil {
		h.work.cancel()
	}
	h.work.wg.Wait()
	h.invalidateZip(h.work.key)
}
func (h *hostAPI) invalidateZip(key string) {
	if h.work.archive != nil && key == h.work.key {
		h.work.archiveFile.Close()
		h.work.archiveFile = nil
		h.work.archive = nil
	}
}

// Jobs are cooperative. Each batch has the same watchdog as an HTTP call.
// The server owns durable cursors and due dates in its private database.
func (h *hostAPI) jobs(s *server, source []byte) {
	defer h.work.wg.Done()
	var worker isolatedWorker
	defer worker.close()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-h.work.ctx.Done():
			return
		case <-timer.C:
		}
		input := map[string]any{"name": "onJob", "ctx": map[string]any{"storeId": s.storeID, "now": time.Now().UnixMilli(), "isolated": h.spec.IsolatedJobs}}
		var raw json.RawMessage
		var err error
		if h.spec.IsolatedJobs {
			raw, err = worker.call(s, h, source, "jobs runtime", "hook", input)
		} else {
			raw, err = s.call("hook", input)
		}
		var next struct {
			AfterMs int64 `json:"afterMs"`
		}
		if err == nil {
			err = json.Unmarshal(raw, &next)
		}
		if err != nil {
			s.log.Addf("warn", "background batch failed, retrying in one minute: %v", err)
			next.AfterMs = 60000
		}
		if next.AfterMs <= 0 {
			return
		}
		timer.Reset(time.Duration(max(100, min(next.AfterMs, 86400000))) * time.Millisecond)
	}
}

type workArgs struct {
	Key      string
	URL      string
	MaxBytes int64
	Offset   int64
	Length   int
	Raw      bool // blobs.read: the bytes (dataReply)
}

func (h *hostAPI) workOp(op string, payload json.RawMessage) (any, error) {
	if !h.spec.Has(PermBlobs) {
		return nil, denied(PermBlobs)
	}
	var a workArgs
	if err := decodeArgs(payload, &a); err != nil {
		return nil, err
	}
	if op == "net.download" || op == "net.downloadStatus" {
		if !h.spec.Has(PermNet) {
			return nil, denied(PermNet)
		}
		if !h.spec.Has(PermJobs) {
			return nil, denied(PermJobs)
		}
		w := &h.work
		w.mu.Lock()
		defer w.mu.Unlock()
		if op == "net.downloadStatus" {
			return w.status, nil
		}
		if _, _, err := h.blobPaths(a.Key); err != nil {
			return nil, err
		}
		if !connect.URLAllowed(a.URL, h.netPatterns()) {
			return nil, denied(PermNet)
		}
		if w.ctx == nil || w.ctx.Err() != nil {
			return nil, errSandboxStopped
		}
		if w.status.State == "running" {
			return nil, invalid("download already running")
		}
		limit := min(h.spec.BlobQuotaBytes(), int64(2<<30))
		if a.MaxBytes < 0 || a.MaxBytes > limit {
			return nil, invalid("invalid download size limit")
		}
		if a.MaxBytes == 0 {
			a.MaxBytes = limit
		}
		w.status = downloadStatus{State: "running", Key: a.Key}
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			n, err := h.download(a)
			w.mu.Lock()
			defer w.mu.Unlock()
			w.status.Bytes = n
			w.status.State = "done"
			if err != nil {
				w.status.State = "failed"
				w.status.Error = err.Error()
			}
		}()
		return w.status, nil
	}
	path, _, err := h.blobPaths(a.Key)
	if err != nil {
		return nil, err
	}
	if a.Offset < 0 || a.Length < 1 {
		return nil, invalid("expected non-negative offset and positive length")
	}
	h.blobMu.Lock()
	defer h.blobMu.Unlock()
	if op == "blobs.zip" {
		return h.zipBatch(path, a)
	}
	if a.Length > 1<<20 {
		return nil, invalid("range exceeds 1 MiB")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if a.Offset > fi.Size() {
		return nil, invalid("offset past end")
	}
	data, err := io.ReadAll(io.NewSectionReader(file, a.Offset, int64(a.Length)))
	if err != nil {
		return nil, err
	}
	return dataReply(a.Raw, data, map[string]any{"size": fi.Size()}), nil
}

func (h *hostAPI) download(a workArgs) (int64, error) {
	ctx, cancel := context.WithTimeout(h.work.ctx, 30*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", a.URL, nil)
	if err != nil {
		return 0, err
	}
	res, err := h.netClient(h.netPatterns()).Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 0, errors.New(res.Status)
	}
	path, meta, _ := h.blobPaths(a.Key)
	if err = os.MkdirAll(h.blobDir(), 0700); err != nil {
		return 0, err
	}
	// Stage outside data/ so incomplete bytes are never visible as blobs.
	return download.Save(res.Body, filepath.Join(h.blobDir(), "stage"), a.MaxBytes, func(tmp string, n int64) error {
		h.blobMu.Lock()
		defer h.blobMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		total := h.usageLocked() + n
		if fi, err := os.Stat(path); err == nil {
			total -= fi.Size()
		}
		if total > h.spec.BlobQuotaBytes() {
			return errors.New("blob quota exceeded")
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		h.invalidateZip(a.Key)
		if err := os.Rename(tmp, path); err != nil {
			return err
		}
		h.blobUsage = total
		mime := res.Header.Get("Content-Type")
		if len(mime) > 200 {
			mime = ""
		}
		data, _ := json.Marshal(map[string]any{"size": n, "mime": mime})
		return writeFileAtomic(meta, data, 0600)
	})
}

type zipReader struct {
	file *os.File
	left int64
}

func (r *zipReader) ReadAt(p []byte, off int64) (int, error) {
	if r.left >= 0 {
		if int64(len(p)) > r.left {
			return 0, errors.New("archive directory exceeds 64 MiB")
		}
		r.left -= int64(len(p))
	}
	return r.file.ReadAt(p, off)
}

func (h *hostAPI) zipBatch(path string, a workArgs) (any, error) {
	if a.Length > 256 {
		return nil, invalid("maximum 256 archive entries")
	}
	w := &h.work
	if w.archive == nil || w.key != a.Key {
		h.invalidateZip(w.key)
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			return nil, err
		}
		// Cap directory reads separately from the decompressed batch budget.
		index := &zipReader{file: file, left: 64 << 20}
		z, err := zip.NewReader(index, info.Size())
		if err != nil {
			file.Close()
			return nil, err
		}
		index.left = -1
		w.archiveFile = file
		w.archive = z
		w.key = a.Key
	}
	files := w.archive.File
	if a.Offset > int64(len(files)) {
		return nil, invalid("archive offset past end")
	}
	entries := []map[string]any{}
	remaining := int64(2 << 20)
	for _, f := range files[a.Offset:] {
		if len(entries) >= a.Length {
			break
		}
		if f.UncompressedSize64 > uint64(remaining) || f.CompressedSize64 > 4<<20 || len(f.Name) > 4096 {
			if len(entries) > 0 {
				break
			}
			return nil, invalid("archive entry too large")
		}
		reader, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(reader, remaining+1))
		reader.Close()
		if err != nil {
			return nil, err
		}
		remaining -= int64(len(data))
		if remaining < 0 {
			return nil, invalid("archive batch too large")
		}
		entries = append(entries, map[string]any{"name": f.Name, "base64": data})
	}
	return map[string]any{"entries": entries, "next": a.Offset + int64(len(entries)), "total": len(files)}, nil
}

// Each worker has a single caller at a time. It never holds the request
// sandbox lock. On failure discard the pinned connection as well, so even a
// trap between BEGIN and COMMIT cannot strand a writer lock.
type isolatedWorker struct {
	sb   sandbox
	host *hostAPI
}

func (w *isolatedWorker) close() {
	if w.sb != nil {
		w.sb.Close()
	}
	if w.host != nil {
		w.host.close()
	}
	*w = isolatedWorker{}
}
func (w *isolatedWorker) call(s *server, h *hostAPI, source []byte, where, kind string, input any) (out json.RawMessage, err error) {
	defer func() {
		if err != nil {
			w.close()
		}
	}()
	if w.sb == nil {
		w.host = &hostAPI{parent: h, spec: h.spec, dataDir: h.dataDir, log: h.log, config: h.config, scanner: h.scanner, client: h.client}
		w.sb, err = newSandbox(h.spec, source, w.host, s.m.opts.CallBudget)
		if err != nil {
			return nil, err
		}
		if err = w.sb.Start(); err != nil {
			return nil, err
		}
	}
	out, err = s.timedCall(w.sb, where, kind, input)
	if err == nil && w.host.conn != nil {
		// Never carry a transaction into the next call.
		if _, e := w.host.conn.ExecContext(context.Background(), "ROLLBACK"); e == nil {
			return nil, errors.New(where + " left a transaction open")
		}
	}
	if err == nil && w.host.rollbackHandles() {
		return nil, errors.New(where + " left a transaction open")
	}
	return out, err
}
