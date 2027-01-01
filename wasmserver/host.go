package wasmserver

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
)

// Call runs any host API by name with JSON-encodable args and decodes its
// result into result (which may be nil). The typed helpers below wrap it;
// use Call directly for the crypto.* functions, for example
//
//	var digest string
//	err := wasmserver.Call("crypto.sha256", map[string]string{"data": b64}, &digest)
func Call(op string, args any, result any) error {
	payload := []byte("null")
	if args != nil {
		data, err := json.Marshal(args)
		if err != nil {
			return &Error{Code: "InvalidArgument", Message: err.Error()}
		}
		payload = data
	}
	reply := transport(op, payload)
	var decoded struct {
		Result json.RawMessage `json:"result"`
		Error  *Error          `json:"error"`
	}
	if err := json.Unmarshal(reply, &decoded); err != nil {
		return &Error{Code: "Internal", Message: "invalid host reply: " + err.Error()}
	}
	if decoded.Error != nil {
		return decoded.Error
	}
	if result == nil || len(decoded.Result) == 0 || string(decoded.Result) == "null" {
		return nil
	}
	if err := json.Unmarshal(decoded.Result, result); err != nil {
		return &Error{Code: "Internal", Message: fmt.Sprintf("decoding %s result: %v", op, err)}
	}
	return nil
}

// ---- server.store ----

// ExecResult is what DB.Exec returns.
type ExecResult struct {
	Changes         int64 `json:"changes"`
	LastInsertRowid int64 `json:"lastInsertRowid"`
}

type dbAPI struct{}

// DB is the server's private SQLite database (FTS5 available). Requires
// server.store.
var DB dbAPI

// Exec runs a statement that returns no rows.
func (dbAPI) Exec(sql string, params ...any) (ExecResult, error) {
	var result ExecResult
	err := Call("db.exec", dbArgs(sql, params), &result)
	return result, err
}

// Query returns rows as objects keyed by column name.
func (dbAPI) Query(sql string, params ...any) ([]map[string]any, error) {
	var rows []map[string]any
	err := queryRows(&rows, sql, params)
	return rows, err
}

// QueryInto decodes the rows into dst, a pointer to a slice of structs
// (use `json` tags for column names).
func (dbAPI) QueryInto(dst any, sql string, params ...any) error {
	return queryRows(dst, sql, params)
}

func dbArgs(sql string, params []any) map[string]any {
	if params == nil {
		params = []any{}
	}
	return map[string]any{"sql": sql, "params": params}
}

// ---- server.blobs ----

// BlobInfo is what Blobs.Put returns.
type BlobInfo struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
}

// Blob is a stored blob.
type Blob struct {
	Data []byte `json:"-"`
	Mime string `json:"mime"`
	Size int64  `json:"size"`
}

// BlobUsage is the storage used and the quota, in bytes.
type BlobUsage struct {
	Bytes      int64 `json:"bytes"`
	QuotaBytes int64 `json:"quotaBytes"`
}

type blobsAPI struct{}

// Blobs stores binary data under keys matching [A-Za-z0-9._-]{1,128}.
// Requires server.blobs; the quota is enforced.
var Blobs blobsAPI

// Put stores data under key.
func (blobsAPI) Put(key string, data []byte, mime string) (BlobInfo, error) {
	var info BlobInfo
	if !hosted() { // tests' hosts take JSON
		err := Call("blobs.put", map[string]string{"key": key, "base64": base64.StdEncoding.EncodeToString(data), "mime": mime}, &info)
		return info, err
	}
	// A zero byte, the length of the JSON arguments, those and the data.
	head, err := json.Marshal(map[string]string{"key": key, "mime": mime})
	if err != nil {
		return info, &Error{Code: "InvalidArgument", Message: err.Error()}
	}
	args := make([]byte, 1, 5+len(head)+len(data))
	args = binary.LittleEndian.AppendUint32(args, uint32(len(head)))
	result, err := CallRaw("blobs.put", append(append(args, head...), data...))
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(result, &info)
}

// GetBase64 returns the host's encoded data for use in Response.BodyBase64.
// A missing blob returns nil. The agent checks the same permission as Get.
func (blobsAPI) GetBase64(key string) (*string, error) {
	args, _ := json.Marshal(map[string]string{"key": key})
	raw := transport("blobs.get", args)
	// The agent emits compact JSON with base64 first. Skip scanning the
	// multi-megabyte string in encoding/json when the reply has that shape.
	// Keep normal JSON handling for reordered fields, escapes and errors.
	const prefix = `{"result":{"base64":"`
	if b, ok := bytes.CutPrefix(raw, []byte(prefix)); ok {
		end := bytes.IndexByte(b, '"')
		if end >= 0 && bytes.IndexByte(b[:end], '\\') < 0 {
			trailer := append([]byte(prefix), b[end:]...)
			if json.Valid(trailer) {
				encoded := string(b[:end])
				return &encoded, nil
			}
		}
	}
	var reply struct {
		Result *struct {
			Base64 *string `json:"base64"`
		} `json:"result"`
		Error *Error `json:"error"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, &Error{Code: "Internal", Message: "invalid blob response"}
	}
	if reply.Error != nil {
		return nil, reply.Error
	}
	if reply.Result == nil {
		return nil, nil
	}
	return reply.Result.Base64, nil
}

// Get returns the blob, or nil when there is none.
func (blobsAPI) Get(key string) (*Blob, error) {
	stored := &Blob{}
	data, found, err := callData("blobs.get", map[string]any{"key": key}, stored)
	if err != nil || !found {
		return nil, err
	}
	stored.Data = data
	return stored, nil
}

// Delete removes the blob; a missing blob is not an error.
func (blobsAPI) Delete(key string) error {
	return Call("blobs.delete", map[string]string{"key": key}, nil)
}

// Usage reports storage use against the quota.
func (blobsAPI) Usage() (BlobUsage, error) {
	var usage BlobUsage
	err := Call("blobs.usage", map[string]any{}, &usage)
	return usage, err
}

// ---- server.secrets ----

// SecretSpan is one secret found in text. Start and End are UTF-16
// code-unit offsets (JavaScript string indices), not byte offsets; pass
// spans back to Secrets.Redact unchanged.
type SecretSpan struct {
	Start  int    `json:"start"`
	End    int    `json:"end"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
}

type secretsAPI struct{}

// Secrets finds and redacts passwords and keys. Requires server.secrets.
var Secrets secretsAPI

// Scan returns the secrets in text.
func (secretsAPI) Scan(text string) ([]SecretSpan, error) {
	var spans []SecretSpan
	err := Call("secrets.scan", map[string]string{"text": text}, &spans)
	return spans, err
}

// Redact replaces each secret with [secret:<kind>]. With nil spans it scans
// first.
func (secretsAPI) Redact(text string, spans []SecretSpan) (string, error) {
	args := map[string]any{"text": text}
	if spans != nil {
		args["spans"] = spans
	}
	var redacted string
	err := Call("secrets.redact", args, &redacted)
	return redacted, err
}

// ---- server.net ----

// NetRequest is an outgoing HTTPS request. The URL must match a
// server.net connect entry.
type NetRequest struct {
	URL        string            `json:"url"`
	Method     string            `json:"method,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       *string           `json:"body,omitempty"`
	BodyBase64 *string           `json:"bodyBase64,omitempty"`
	TimeoutMs  int               `json:"timeoutMs,omitempty"`
	// Redirect "manual" returns a 3xx answer instead of following it
	// (agent capability net.redirects). Empty follows redirects.
	Redirect string `json:"redirect,omitempty"`
}

// NetResponse is the answer to a NetRequest.
type NetResponse struct {
	Status     int               `json:"status"`
	Headers    map[string]string `json:"headers"`
	Body       *string           `json:"body"`
	BodyBase64 *string           `json:"bodyBase64"`
	// HeaderValues holds the separate values of each header sent more than
	// once, such as Set-Cookie (agent capability net.redirects).
	HeaderValues map[string][]string `json:"headerValues"`

	decoded []byte // a large base64 body, already decoded
}

// Bytes returns the response body.
func (r *NetResponse) Bytes() ([]byte, error) {
	switch {
	case r.decoded != nil:
		return r.decoded, nil
	case r.BodyBase64 != nil:
		return base64.StdEncoding.DecodeString(*r.BodyBase64)
	case r.Body != nil:
		return []byte(*r.Body), nil
	}
	return nil, nil
}

type netAPI struct{}

// Net makes HTTPS requests. Requires server.net.
var Net netAPI

// Request sends req.
func (netAPI) Request(req NetRequest) (*NetResponse, error) {
	args, err := json.Marshal(req)
	if err != nil {
		return nil, &Error{Code: "InvalidArgument", Message: err.Error()}
	}
	raw, err := CallRaw("net.request", args)
	if err != nil {
		return nil, err
	}
	var response NetResponse
	if err := decodeNetResponse(raw, &response); err != nil {
		return nil, &Error{Code: "Internal", Message: "invalid host reply: " + err.Error()}
	}
	return &response, nil
}

// ---- always available ----

// Config returns the owner's settings with defaults applied, secret values
// included.
func Config() (map[string]any, error) {
	values := map[string]any{}
	err := Call("config.get", map[string]any{}, &values)
	return values, err
}

// Log writes to the server log. level is debug, info, warn or error.
func Log(level string, args ...any) {
	parts := make([]string, len(args))
	for i, arg := range args {
		parts[i] = fmt.Sprint(arg)
	}
	_ = Call("log", map[string]string{"level": level, "message": strings.Join(parts, " ")}, nil)
}

// UUID returns a random UUID.
func UUID() (string, error) {
	var id string
	err := Call("uuid", map[string]any{}, &id)
	return id, err
}

// DownloadStatus describes the one background transfer for this install.
type DownloadStatus struct {
	State string `json:"state"`
	Key   string `json:"key"`
	Bytes int64  `json:"bytes"`
	Error string `json:"error,omitempty"`
}

// Download starts an asynchronous HTTPS GET to a private blob. Zero selects
// the lower of 2 GiB and the declared quota. Requires jobs, net and blobs.
func (netAPI) Download(url, key string, maxBytes int64) (DownloadStatus, error) {
	var result DownloadStatus
	err := Call("net.download", map[string]any{"url": url, "key": key, "maxBytes": maxBytes}, &result)
	return result, err
}
func (netAPI) DownloadStatus() (DownloadStatus, error) {
	var result DownloadStatus
	err := Call("net.downloadStatus", struct{}{}, &result)
	return result, err
}

// Read returns a byte range (up to 1 MiB) and the full blob size.
func (blobsAPI) Read(key string, offset int64, length int) ([]byte, int64, error) {
	var info struct {
		Size int64 `json:"size"`
	}
	data, _, err := callData("blobs.read", map[string]any{"key": key, "offset": offset, "length": length}, &info)
	return data, info.Size, err
}

type ZipBatch struct {
	Entries []struct {
		Name string
		Data []byte `json:"base64"`
	}
	Next  int
	Total int
}

// Zip reads entries by index. Names are untrusted metadata, never paths.
func (blobsAPI) Zip(key string, offset, length int) (ZipBatch, error) {
	var result ZipBatch
	err := Call("blobs.zip", map[string]any{"key": key, "offset": offset, "length": length}, &result)
	return result, err
}
