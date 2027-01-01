package hosted

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tetratelabs/wazero"
	"modernc.org/sqlite" // pure-Go SQLite with FTS5
)

// hostError is a JS-visible error: the shim throws Error(message) with
// .code = Code.
type hostError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *hostError) Error() string { return e.Message }

func denied(permission string) error {
	return &hostError{Code: "PermissionDenied", Message: "this server does not declare " + permission}
}

func invalid(format string, args ...any) error {
	return &hostError{Code: "InvalidArgument", Message: fmt.Sprintf(format, args...)}
}

const (
	maxBlobBytes        = 64 << 20
	maxNetBodyBytes     = 16 << 20
	defaultNetTimeout   = 30 * time.Second
	maxNetTimeout       = 60 * time.Second
	maxQueryRows        = 10000
	maxRandomBytes      = 1024
	secretModelDeadline = 60 * time.Second
)

var blobKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// hostAPI implements the host.* globals for one installed server. Its
// methods run on the sandbox goroutine, one call at a time.
type hostAPI struct {
	spec    *Spec
	dataDir string
	log     *serverLog
	config  func() map[string]any
	scanner SecretScanner
	client  *http.Client

	wasmCache wazero.CompilationCache
	// codeCacheDir is the manager's on-disk compiled-code cache, or "".
	codeCacheDir string
	parent       *hostAPI // isolated worker shares blob locks, quotas and downloads
	dbOnce       sync.Once
	db           *sql.DB
	conn         *sql.Conn
	dbErr        error
	dbs          dbState // db.v2 handles and cursors

	// Section 4c services; nil when the package does not use them.
	media  *mediaJobs
	ws     *wsHub
	assets *assetStore
	tick   *tickLoop
	// watching is server.files "watch" (watch.go).
	watching watchState
	// disk is server.disk's usage (wasi_write.go).
	disk diskState

	work      backgroundWork
	blobMu    sync.Mutex
	blobUsage int64
	blobKnown bool

	ownerNet ownerNet // server.net configKeys (net_owner.go)
}

func (h *hostAPI) close() {
	h.stopWork()
	if h.wasmCache != nil {
		_ = h.wasmCache.Close(context.Background())
	}
	if h.media != nil {
		h.media.close()
	}
	h.assets.close()
	h.closeDatabases()
	if h.conn != nil {
		_ = h.conn.Close()
	}
	if h.db != nil {
		_ = h.db.Close()
	}
}

// dispatch runs one host op and returns the JSON reply the JS shim parses:
// {"result":…} or {"error":{"code","message"}}.
func (h *hostAPI) dispatch(ctx context.Context, op, payload string) (reply string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			reply = encodeReply(nil, &hostError{Code: "InternalError", Message: fmt.Sprint(recovered)})
		}
	}()
	result, err := h.run(ctx, op, json.RawMessage(payload))
	return encodeReply(result, err)
}

// binaryReply is a result that reaches a Wasm guest as raw bytes instead of
// JSON: a zero byte, which JSON never starts with, and then the bytes. Ops
// give one only to callers that asked for it.
type binaryReply []byte

// dataReply is a result that carries bytes: base64 beside its fields, or
// with raw (for Wasm guests, which decode base64 and JSON slowly) a
// binaryReply of a u32 length, the fields as JSON and the bytes.
func dataReply(raw bool, data []byte, fields map[string]any) any {
	if raw {
		return binaryReply(packData(fields, data))
	}
	reply := map[string]any{"base64": base64.StdEncoding.EncodeToString(data)}
	maps.Copy(reply, fields)
	return reply
}

func packData(fields map[string]any, data []byte) []byte {
	if fields == nil {
		fields = map[string]any{}
	}
	head, _ := json.Marshal(fields)
	packed := make([]byte, 0, 4+len(head)+len(data))
	packed = binary.LittleEndian.AppendUint32(packed, uint32(len(head)))
	return append(append(packed, head...), data...)
}

// cutArgData splits binary arguments: a zero byte, a u32 length, the
// arguments as JSON and the bytes. ok is false for plain JSON arguments.
func cutArgData(payload []byte) (args json.RawMessage, data []byte, ok bool, err error) {
	if len(payload) == 0 || payload[0] != 0 {
		return payload, nil, false, nil
	}
	if len(payload) < 5 || uint64(binary.LittleEndian.Uint32(payload[1:])) > uint64(len(payload)-5) {
		return nil, nil, false, invalid("invalid binary arguments")
	}
	end := 5 + int(binary.LittleEndian.Uint32(payload[1:]))
	return payload[5:end], payload[end:], true, nil
}

func encodeReply(result any, err error) string {
	if data, ok := result.(binaryReply); ok && err == nil {
		return "\x00" + string(data)
	}
	if raw, ok := result.(rawReply); ok && err == nil {
		return `{"result":` + string(raw) + `}`
	}
	if err != nil {
		var he *hostError
		if !errors.As(err, &he) {
			he = &hostError{Code: "Error", Message: err.Error()}
		}
		data, _ := json.Marshal(map[string]any{"error": he})
		return string(data)
	}
	data, marshalErr := json.Marshal(map[string]any{"result": result})
	if marshalErr != nil {
		data, _ = json.Marshal(map[string]any{"error": &hostError{Code: "InternalError", Message: marshalErr.Error()}})
	}
	return string(data)
}

func decodeArgs(payload json.RawMessage, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return invalid("invalid arguments: %v", err)
	}
	return nil
}

func (h *hostAPI) run(ctx context.Context, op string, payload json.RawMessage) (any, error) {
	if h.parent != nil && !strings.HasPrefix(op, "db.") {
		return h.parent.run(ctx, op, payload)
	}
	if strings.HasPrefix(op, "crypto.") {
		return h.cryptoOp(ctx, op, payload)
	}
	switch op {
	case "net.download", "net.downloadStatus", "blobs.read", "blobs.zip":
		return h.workOp(op, payload)
	case "fs.link", "fs.rename", "fs.space":
		return h.mountOp(op, payload)
	case "fs.roots", "fs.list", "fs.stat", "fs.read":
		return h.fsOp(op, payload)
	case "disk.usage":
		return h.diskUsageOp()
	case "fs.watch":
		return h.fsWatchOp(ctx, payload)
	case "media.indexKeyframes":
		return h.indexKeyframes(payload)
	case "media.remuxPlan":
		return h.remuxDurations(ctx, payload)
	case "media.probe", "media.extractImage", "media.extractSubtitle", "media.sceneChanges", "media.stopTranscode":
		return h.mediaOp(ctx, op, payload)
	case "media.convert":
		return h.mediaConvert(ctx, payload)
	case "image.info", "image.resize":
		return h.imageOp(ctx, op, payload)
	case "ws.send", "ws.sendMany", "ws.close", "ws.list":
		return h.wsOp(op, payload)
	case "db.exec", "db.query", "db.open", "db.close", "db.next", "db.closeCursor":
		return h.dbOp(ctx, op, payload)
	case "blobs.put", "blobs.get", "blobs.delete", "blobs.usage":
		if !h.spec.Has(PermBlobs) {
			return nil, denied(PermBlobs)
		}
		var args struct {
			Key    string `json:"key"`
			Base64 string `json:"base64"`
			Mime   string `json:"mime"`
			// Raw asks blobs.get for the bytes (dataReply).
			Raw bool `json:"raw"`
		}
		var data []byte
		binaryArgs := false
		if op == "blobs.put" {
			var err error
			if payload, data, binaryArgs, err = cutArgData(payload); err != nil {
				return nil, err
			}
		}
		if err := decodeArgs(payload, &args); err != nil {
			return nil, err
		}
		switch op {
		case "blobs.put":
			if !binaryArgs {
				var err error
				if data, err = decodeBlob(args.Base64); err != nil {
					return nil, err
				}
			}
			return h.blobPut(args.Key, data, args.Mime)
		case "blobs.get":
			return h.blobGet(args.Key, args.Raw)
		case "blobs.delete":
			return h.blobDelete(args.Key)
		}
		return h.blobUsageResult()
	case "secrets.scan", "secrets.redact":
		if !h.spec.Has(PermSecrets) {
			return nil, denied(PermSecrets)
		}
		var args struct {
			Text  *string       `json:"text"`
			Spans *[]SecretSpan `json:"spans"`
		}
		if err := decodeArgs(payload, &args); err != nil {
			return nil, err
		}
		if args.Text == nil {
			return nil, invalid("text must be a string")
		}
		if op == "secrets.redact" && args.Spans != nil {
			return h.secretScanner().Redact(*args.Text, *args.Spans), nil
		}
		spans := h.scan(ctx, *args.Text)
		if op == "secrets.scan" {
			if spans == nil {
				spans = []SecretSpan{}
			}
			return spans, nil
		}
		return h.secretScanner().Redact(*args.Text, spans), nil
	case "config.get":
		return h.config(), nil
	case "log":
		var args struct {
			Level   string `json:"level"`
			Message string `json:"message"`
		}
		if err := decodeArgs(payload, &args); err != nil {
			return nil, err
		}
		h.log.Add(args.Level, args.Message)
		return nil, nil
	case "uuid":
		return newUUID(), nil
	case "randomBase64":
		var args struct {
			N json.Number `json:"n"`
		}
		if err := decodeArgs(payload, &args); err != nil {
			return nil, err
		}
		n, err := args.N.Int64()
		if err != nil || n < 1 || n > maxRandomBytes {
			return nil, invalid("randomBase64 takes 1 to %d bytes", maxRandomBytes)
		}
		buffer := make([]byte, n)
		_, _ = rand.Read(buffer)
		return base64.StdEncoding.EncodeToString(buffer), nil
	case "net.request":
		if !h.spec.Has(PermNet) {
			return nil, denied(PermNet)
		}
		return h.netRequest(ctx, payload)
	}
	return nil, invalid("unknown host function %q", op)
}

func (h *hostAPI) secretScanner() SecretScanner {
	if h.scanner != nil {
		return h.scanner
	}
	return noSecretScanner{}
}

func (h *hostAPI) scan(ctx context.Context, text string) []SecretSpan {
	ctx, cancel := context.WithTimeout(ctx, secretModelDeadline+5*time.Second)
	defer cancel()
	return h.secretScanner().Scan(ctx, text, h.config())
}

// redact is the safety net for assistant tool results.
func (h *hostAPI) redact(text string) string {
	if !h.spec.Has(PermSecrets) {
		return text
	}
	spans := h.scan(context.Background(), text)
	if len(spans) == 0 {
		return text
	}
	return h.secretScanner().Redact(text, spans)
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---- host.db ----

// sqliteLimitAttached is SQLITE_LIMIT_ATTACHED. Setting it to 0 refuses
// ATTACH and VACUUM INTO, which would otherwise reach arbitrary files.
const sqliteLimitAttached = 7

func (h *hostAPI) database() (*sql.Conn, error) {
	h.dbOnce.Do(func() {
		if err := os.MkdirAll(h.dataDir, 0o700); err != nil {
			h.dbErr = err
			return
		}
		path := filepath.Join(h.dataDir, "db.sqlite")
		dsn := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			h.dbErr = err
			return
		}
		db.SetMaxOpenConns(1)
		conn, err := db.Conn(context.Background())
		if err == nil {
			_, err = sqlite.Limit(conn, sqliteLimitAttached, 0)
			if err != nil {
				_ = conn.Close()
			}
		}
		if err != nil {
			_ = db.Close()
			h.dbErr = err
			return
		}
		h.db, h.conn = db, conn
	})
	if h.dbErr != nil {
		return nil, &hostError{Code: "DatabaseError", Message: h.dbErr.Error()}
	}
	return h.conn, nil
}

// ---- host.blobs ----

func (h *hostAPI) blobDir() string { return filepath.Join(h.dataDir, "blobs") }

func (h *hostAPI) blobPaths(key string) (string, string, error) {
	if !blobKeyPattern.MatchString(key) || key == "." || key == ".." {
		return "", "", invalid("blob keys must match [A-Za-z0-9._-]{1,128}")
	}
	return filepath.Join(h.blobDir(), "data", key), filepath.Join(h.blobDir(), "meta", key+".json"), nil
}

func (h *hostAPI) usageLocked() int64 {
	if h.blobKnown {
		return h.blobUsage
	}
	var total int64
	entries, _ := os.ReadDir(filepath.Join(h.blobDir(), "data"))
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
	}
	h.blobUsage, h.blobKnown = total, true
	return total
}

func decodeBlob(encoded string) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(encoded); err != nil {
			return nil, invalid("blob data must be base64")
		}
	}
	return data, nil
}

func (h *hostAPI) blobPut(key string, data []byte, mime string) (any, error) {
	dataPath, metaPath, err := h.blobPaths(key)
	if err != nil {
		return nil, err
	}
	if len(data) > maxBlobBytes {
		return nil, invalid("a blob may be at most %d bytes", maxBlobBytes)
	}
	if len(mime) > 200 {
		return nil, invalid("mime is too long")
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	h.blobMu.Lock()
	defer h.blobMu.Unlock()
	usage := h.usageLocked()
	var existing int64
	if info, err := os.Stat(dataPath); err == nil {
		existing = info.Size()
	}
	quota := h.spec.BlobQuotaBytes()
	if usage-existing+int64(len(data)) > quota {
		return nil, &hostError{Code: "QuotaExceeded", Message: fmt.Sprintf("blob storage quota of %d MB is full", quota>>20)}
	}
	h.invalidateZip(key)
	if err := writeFileAtomic(dataPath, data, 0o600); err != nil {
		return nil, &hostError{Code: "StorageError", Message: err.Error()}
	}
	meta, _ := json.Marshal(map[string]any{"mime": mime, "size": len(data)})
	if err := writeFileAtomic(metaPath, meta, 0o600); err != nil {
		return nil, &hostError{Code: "StorageError", Message: err.Error()}
	}
	h.blobUsage = usage - existing + int64(len(data))
	return map[string]any{"key": key, "size": len(data)}, nil
}

func (h *hostAPI) blobGet(key string, raw bool) (any, error) {
	dataPath, metaPath, err := h.blobPaths(key)
	if err != nil {
		return nil, err
	}
	h.blobMu.Lock()
	defer h.blobMu.Unlock()
	if fi, e := os.Stat(dataPath); e == nil && fi.Size() > maxBlobBytes {
		return nil, invalid("use blobs.read for large files")
	}
	data, err := os.ReadFile(dataPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, &hostError{Code: "StorageError", Message: err.Error()}
	}
	mime := "application/octet-stream"
	if raw, err := os.ReadFile(metaPath); err == nil {
		var meta struct {
			Mime string `json:"mime"`
		}
		if json.Unmarshal(raw, &meta) == nil && meta.Mime != "" {
			mime = meta.Mime
		}
	}
	return dataReply(raw, data, map[string]any{"mime": mime, "size": len(data)}), nil
}

func (h *hostAPI) blobDelete(key string) (any, error) {
	dataPath, metaPath, err := h.blobPaths(key)
	if err != nil {
		return nil, err
	}
	h.blobMu.Lock()
	defer h.blobMu.Unlock()
	usage := h.usageLocked()
	if info, err := os.Stat(dataPath); err == nil {
		h.invalidateZip(key)
		if err := os.Remove(dataPath); err != nil {
			return nil, &hostError{Code: "StorageError", Message: err.Error()}
		}
		h.blobUsage = usage - info.Size()
	}
	_ = os.Remove(metaPath)
	return nil, nil
}

func (h *hostAPI) blobUsageResult() (any, error) {
	h.blobMu.Lock()
	defer h.blobMu.Unlock()
	return map[string]any{"bytes": h.usageLocked(), "quotaBytes": h.spec.BlobQuotaBytes()}, nil
}

// ---- host.net ----

func (h *hostAPI) netRequest(ctx context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		URL        string            `json:"url"`
		Method     string            `json:"method"`
		Headers    map[string]string `json:"headers"`
		Body       *string           `json:"body"`
		BodyBase64 *string           `json:"bodyBase64"`
		TimeoutMs  json.Number       `json:"timeoutMs"`
		// Redirect is "follow" (default) or "manual": answer the 3xx itself.
		Redirect string `json:"redirect"`
	}
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	switch args.Redirect {
	case "", "follow", "manual":
	default:
		return nil, invalid("redirect must be follow or manual")
	}
	patterns := h.netPatterns()
	if !netURLAllowed(args.URL, patterns) {
		return nil, &hostError{Code: "PermissionDenied", Message: "the URL is not in server.net connect or an owner-configured origin"}
	}
	method := strings.ToUpper(strings.TrimSpace(args.Method))
	if method == "" {
		method = http.MethodGet
	}
	timeout := defaultNetTimeout
	if args.TimeoutMs != "" {
		ms, err := args.TimeoutMs.Int64()
		if err != nil || ms < 1 {
			return nil, invalid("timeoutMs must be a positive integer")
		}
		timeout = time.Duration(ms) * time.Millisecond
		if timeout > maxNetTimeout {
			timeout = maxNetTimeout
		}
	}
	var body io.Reader
	switch {
	case args.BodyBase64 != nil:
		data, err := base64.StdEncoding.DecodeString(*args.BodyBase64)
		if err != nil {
			return nil, invalid("bodyBase64 is not base64")
		}
		body = bytes.NewReader(data)
	case args.Body != nil:
		body = strings.NewReader(*args.Body)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, args.URL, body)
	if err != nil {
		return nil, invalid("invalid request: %v", err)
	}
	for name, value := range args.Headers {
		switch strings.ToLower(name) {
		case "host", "content-length", "connection", "transfer-encoding":
			continue
		}
		request.Header.Set(name, value)
	}
	h.log.Add("debug", method+" "+parseURLForLog(args.URL))
	client := h.netClient(patterns)
	if args.Redirect == "manual" {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, &hostError{Code: "NetworkError", Message: err.Error()}
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxNetBodyBytes+1))
	if err != nil {
		return nil, &hostError{Code: "NetworkError", Message: err.Error()}
	}
	if len(data) > maxNetBodyBytes {
		return nil, &hostError{Code: "NetworkError", Message: "response body is larger than 16 MiB"}
	}
	headers, repeated := map[string]string{}, map[string][]string{}
	for name, values := range response.Header {
		headers[strings.ToLower(name)] = strings.Join(values, ", ")
		if len(values) > 1 {
			repeated[strings.ToLower(name)] = values
		}
	}
	result := map[string]any{"status": response.StatusCode, "headers": headers}
	if len(repeated) > 0 {
		result["headerValues"] = repeated
	}
	if textContent(response.Header.Get("Content-Type"), data) {
		result["body"] = string(data)
	} else {
		result["bodyBase64"] = base64.StdEncoding.EncodeToString(data)
	}
	return result, nil
}

func (h *hostAPI) netClient(patterns []string) *http.Client {
	base := h.client
	if base == nil {
		base = http.DefaultClient
	}
	client := *base
	client.Transport = h.netTransport(base.Transport, patterns)
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if !netURLAllowed(request.URL.String(), patterns) {
			return errors.New("redirect leaves the server.net allowed destinations")
		}
		return nil
	}
	return &client
}

// textContent decides whether a body crosses into JS as text or base64.
func textContent(contentType string, data []byte) bool {
	media := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch {
	case strings.HasPrefix(media, "text/"), media == "application/json", strings.HasSuffix(media, "+json"),
		media == "application/xml", strings.HasSuffix(media, "+xml"), media == "application/javascript",
		media == "application/x-www-form-urlencoded", media == "application/x-ndjson", media == "application/graphql":
		return utf8.Valid(data)
	case media == "":
		return utf8.Valid(data)
	}
	return false
}

// parseURLForLog trims query strings from URLs in log lines.
func parseURLForLog(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "(invalid url)"
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func (h *hostAPI) readImage(key string) ([]byte, error) {
	if !h.spec.Has(PermBlobs) {
		return nil, denied(PermBlobs)
	}
	path, _, err := h.blobPaths(key)
	if err != nil {
		return nil, err
	}
	h.blobMu.Lock()
	defer h.blobMu.Unlock()
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, (16<<20)+1))
}
