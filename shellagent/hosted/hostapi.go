package hosted

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/amitbet/dynapp-agent/shellagent/connect"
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
	parent    *hostAPI // isolated worker shares blob locks, quotas and downloads
	dbOnce    sync.Once
	db        *sql.DB
	conn      *sql.Conn
	dbErr     error

	// Section 4c services; nil when the package does not use them.
	media  *mediaJobs
	ws     *wsHub
	assets *assetStore
	tick   *tickLoop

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

func encodeReply(result any, err error) string {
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
	if h.parent != nil && op != "db.exec" && op != "db.query" {
		return h.parent.run(ctx, op, payload)
	}
	if strings.HasPrefix(op, "crypto.") {
		return h.cryptoOp(ctx, op, payload)
	}
	switch op {
	case "net.download", "net.downloadStatus", "blobs.read", "blobs.zip":
		return h.workOp(op, payload)
	case "fs.roots", "fs.list", "fs.stat", "fs.read":
		return h.fsOp(op, payload)
	case "media.indexKeyframes":
		return h.indexKeyframes(payload)
	case "media.remuxPlan":
		return h.remuxDurations(ctx, payload)
	case "media.probe", "media.extractImage", "media.extractSubtitle", "media.stopTranscode":
		return h.mediaOp(ctx, op, payload)
	case "image.info", "image.resize":
		return h.imageOp(ctx, op, payload)
	case "ws.send", "ws.sendMany", "ws.close", "ws.list":
		return h.wsOp(op, payload)
	case "db.exec", "db.query":
		if !h.spec.Has(PermStore) {
			return nil, denied(PermStore)
		}
		var args struct {
			SQL    string `json:"sql"`
			Params any    `json:"params"`
		}
		if err := decodeArgs(payload, &args); err != nil {
			return nil, err
		}
		if op == "db.exec" {
			return h.dbExec(ctx, args.SQL, args.Params)
		}
		return h.dbQuery(ctx, args.SQL, args.Params)
	case "blobs.put", "blobs.get", "blobs.delete", "blobs.usage":
		if !h.spec.Has(PermBlobs) {
			return nil, denied(PermBlobs)
		}
		var args struct {
			Key    string `json:"key"`
			Base64 string `json:"base64"`
			Mime   string `json:"mime"`
		}
		if err := decodeArgs(payload, &args); err != nil {
			return nil, err
		}
		switch op {
		case "blobs.put":
			return h.blobPut(args.Key, args.Base64, args.Mime)
		case "blobs.get":
			return h.blobGet(args.Key)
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

func sqlParams(params any) ([]any, error) {
	switch typed := params.(type) {
	case nil:
		return nil, nil
	case []any:
		result := make([]any, 0, len(typed))
		for _, value := range typed {
			converted, err := sqlValue(value)
			if err != nil {
				return nil, err
			}
			result = append(result, converted)
		}
		return result, nil
	case map[string]any:
		result := make([]any, 0, len(typed))
		for name, value := range typed {
			converted, err := sqlValue(value)
			if err != nil {
				return nil, err
			}
			result = append(result, sql.Named(strings.TrimLeft(name, ":@$"), converted))
		}
		return result, nil
	}
	return nil, invalid("params must be an array or an object")
}

func sqlValue(value any) (any, error) {
	switch typed := value.(type) {
	case nil, string, bool:
		return typed, nil
	case json.Number:
		if integer, err := typed.Int64(); err == nil {
			return integer, nil
		}
		number, err := typed.Float64()
		if err != nil {
			return nil, invalid("invalid number %s", typed)
		}
		return number, nil
	}
	return nil, invalid("SQL parameters must be strings, numbers, booleans or null")
}

func dbError(err error) error {
	return &hostError{Code: "SQLiteError", Message: err.Error()}
}

func (h *hostAPI) dbExec(ctx context.Context, statement string, params any) (any, error) {
	db, err := h.database()
	if err != nil {
		return nil, err
	}
	args, err := sqlParams(params)
	if err != nil {
		return nil, err
	}
	result, err := db.ExecContext(ctx, statement, args...)
	if err != nil {
		return nil, dbError(err)
	}
	changes, _ := result.RowsAffected()
	last, _ := result.LastInsertId()
	return map[string]any{"changes": changes, "lastInsertRowid": last}, nil
}

func (h *hostAPI) dbQuery(ctx context.Context, statement string, params any) (any, error) {
	db, err := h.database()
	if err != nil {
		return nil, err
	}
	args, err := sqlParams(params)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, dbError(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, dbError(err)
	}
	result := []map[string]any{}
	for rows.Next() {
		if len(result) >= maxQueryRows {
			return nil, &hostError{Code: "SQLiteError", Message: fmt.Sprintf("query returned more than %d rows; add a LIMIT", maxQueryRows)}
		}
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, dbError(err)
		}
		row := make(map[string]any, len(columns))
		for i, column := range columns {
			switch value := values[i].(type) {
			case []byte:
				if utf8.Valid(value) {
					row[column] = string(value)
				} else {
					row[column] = base64.StdEncoding.EncodeToString(value)
				}
			case time.Time:
				row[column] = value.UTC().Format(time.RFC3339Nano)
			default:
				row[column] = value
			}
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, dbError(err)
	}
	return result, nil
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

func (h *hostAPI) blobPut(key, encoded, mime string) (any, error) {
	dataPath, metaPath, err := h.blobPaths(key)
	if err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(encoded); err != nil {
			return nil, invalid("blob data must be base64")
		}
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

func (h *hostAPI) blobGet(key string) (any, error) {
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
	return map[string]any{"base64": base64.StdEncoding.EncodeToString(data), "mime": mime, "size": len(data)}, nil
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
	}
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	patterns := h.netPatterns()
	if !connect.URLAllowed(args.URL, patterns) {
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
	headers := map[string]string{}
	for name, values := range response.Header {
		headers[strings.ToLower(name)] = strings.Join(values, ", ")
	}
	result := map[string]any{"status": response.StatusCode, "headers": headers}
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
	client.Transport = h.netTransport(base.Transport)
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if !connect.URLAllowed(request.URL.String(), patterns) {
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
