package wasmserver

// net/http adapter: run an ordinary http.Handler as Server.Handle.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"unicode/utf8"
)

type contextKey struct{}

// ContextFrom returns the agent's *Context for a request served through
// HTTPHandler (the signed-in user, API, request id), or nil.
func ContextFrom(r *http.Request) *Context {
	if r == nil {
		return nil
	}
	ctx, _ := r.Context().Value(contextKey{}).(*Context)
	return ctx
}

// HTTPHandler adapts h to the Handler signature, so existing net/http code
// (http.ServeMux, routers, middleware) can serve a hosted server:
//
//	wasmserver.Serve(&wasmserver.Server{Handle: wasmserver.HTTPHandler(mux)})
//
// The *http.Request carries the method, path, query (QueryAll when the
// agent sends it), headers, body, RemoteAddr, Host and scheme (r.TLS is
// non-nil for https). ContextFrom(r) returns the agent's *Context. The
// response is buffered and returned in one piece: http.Flusher is a no-op,
// and a handler that writes nothing answers 200 with an empty body. Text
// bodies travel as Response.Body, others as BodyBase64. Use ServeFile and
// ServeBlob to let the host stream large bodies with Range support.
func HTTPHandler(h http.Handler) Handler {
	return func(req *Request, ctx *Context) (*Response, error) {
		r, err := NewHTTPRequest(req, ctx)
		if err != nil {
			return nil, err
		}
		w := &responseWriter{header: http.Header{}}
		h.ServeHTTP(w, r)
		return w.response()
	}
}

// NewHTTPRequest converts an agent Request into an *http.Request whose
// context carries ctx (see ContextFrom). HTTPHandler uses it.
func NewHTTPRequest(req *Request, ctx *Context) (*http.Request, error) {
	if req == nil {
		req = &Request{}
	}
	body, err := req.Bytes()
	if err != nil {
		return nil, &Error{Code: "BadRequest", Message: "the request body is not valid base64"}
	}
	method := strings.ToUpper(req.Method)
	if method == "" {
		method = http.MethodGet
	}
	path := req.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	query := url.Values{}
	if len(req.QueryAll) > 0 {
		for key, values := range req.QueryAll {
			query[key] = append([]string(nil), values...)
		}
	}
	for key, value := range req.Query {
		if _, ok := query[key]; !ok {
			query.Set(key, value)
		}
	}
	scheme := strings.ToLower(req.Scheme)
	if scheme != "https" {
		scheme = "http"
	}
	host := req.Host
	if host == "" {
		host = req.Headers["host"]
	}
	if host == "" {
		host = "localhost"
	}
	target := &url.URL{Scheme: scheme, Host: host, Path: path, RawQuery: query.Encode()}
	if ctx == nil {
		ctx = &Context{}
	}
	r, err := http.NewRequestWithContext(context.WithValue(context.Background(), contextKey{}, ctx), method, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Code: "BadRequest", Message: "invalid request: " + err.Error()}
	}
	for name, value := range req.Headers {
		r.Header.Set(name, value)
	}
	r.Header.Del("Content-Length")
	r.ContentLength = int64(len(body))
	if len(body) == 0 {
		r.Body = http.NoBody
		r.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	}
	r.Host = host
	r.RequestURI = target.RequestURI()
	r.RemoteAddr = req.RemoteAddr
	if scheme == "https" {
		r.TLS = &tls.ConnectionState{HandshakeComplete: true, ServerName: target.Hostname()}
	}
	return r, nil
}

// responseWriter buffers one response. It implements http.Flusher (no-op).
type responseWriter struct {
	header      http.Header
	status      int
	wroteHeader bool
	body        bytes.Buffer
	file        *FileBody
	blob        *BlobBody
}

func (w *responseWriter) Header() http.Header { return w.header }

func (w *responseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	if status < 100 || status > 999 {
		panic(fmt.Sprintf("invalid WriteHeader code %v", status))
	}
	if status < 200 { // informational responses are not forwarded
		return
	}
	w.status = status
	w.wroteHeader = true
}

func (w *responseWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.file != nil || w.blob != nil {
		return 0, errStreamedBody
	}
	return w.body.Write(data)
}

func (w *responseWriter) WriteString(text string) (int, error) {
	return w.Write([]byte(text))
}

// Flush is a no-op: the response is returned in one piece.
func (w *responseWriter) Flush() {}

var errStreamedBody = errors.New("wasmserver: the host streams this response body (ServeFile/ServeBlob); do not write one")

func (w *responseWriter) response() (*Response, error) {
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	response := &Response{Status: status, File: w.file, Blob: w.blob}
	names := make([]string, 0, len(w.header))
	for name := range w.header {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		values := w.header[name]
		if len(values) == 0 || strings.EqualFold(name, "Content-Length") {
			continue
		}
		if len(values) == 1 {
			if response.Headers == nil {
				response.Headers = map[string]string{}
			}
			response.Headers[name] = values[0]
			continue
		}
		if response.HeaderValues == nil {
			response.HeaderValues = map[string][]string{}
		}
		response.HeaderValues[name] = append([]string(nil), values...)
	}
	if w.file != nil || w.blob != nil {
		return response, nil
	}
	data := w.body.Bytes()
	if len(data) == 0 {
		return response, nil
	}
	if textBody(w.header.Get("Content-Type"), data) {
		text := string(data)
		response.Body = &text
	} else {
		if w.header.Get("Content-Type") == "" {
			if response.Headers == nil {
				response.Headers = map[string]string{}
			}
			response.Headers["Content-Type"] = http.DetectContentType(data)
		}
		encoded := base64.StdEncoding.EncodeToString(data)
		response.BodyBase64 = &encoded
	}
	return response, nil
}

// textBody reports whether data can travel as a JSON string: valid UTF-8
// with a textual (or no) content type.
func textBody(contentType string, data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	if contentType == "" {
		return true
	}
	media, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	switch {
	case strings.HasPrefix(media, "text/"), media == "application/json", strings.HasSuffix(media, "+json"),
		media == "application/xml", strings.HasSuffix(media, "+xml"), media == "application/javascript",
		media == "application/x-www-form-urlencoded", media == "application/x-ndjson", media == "image/svg+xml":
		return true
	}
	return false
}

// adapterWriter finds the HTTPHandler writer behind w, following
// Unwrap() http.ResponseWriter like http.ResponseController does.
func adapterWriter(w http.ResponseWriter) *responseWriter {
	for w != nil {
		if found, ok := w.(*responseWriter); ok {
			return found
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		w = unwrapper.Unwrap()
	}
	return nil
}

// ServeFile answers with the file at hostPath, a path under one of the
// server's server.files roots. Under HTTPHandler the host streams the
// file itself (Range, If-Modified-Since, ETag, HEAD), so no bytes pass
// through the guest; the Content-Type header, when set, overrides the
// host's guess. Elsewhere (native tests, other writers) it falls back to
// http.ServeFile on the local file system.
func ServeFile(w http.ResponseWriter, r *http.Request, hostPath string) {
	if adapter := adapterWriter(w); adapter != nil && adapter.body.Len() == 0 {
		adapter.file = &FileBody{Path: hostPath}
		adapter.blob = nil
		return
	}
	http.ServeFile(w, r, hostPath)
}

// ServeGuestFile answers with the file at guestPath, a path in the
// module's own file system under a mounted folder: /data/... (server.disk)
// or a server.files root's GuestPath. The host maps it back to the host
// file through the same confinement as the mount and streams it (Range,
// conditional requests, HEAD), so a cache file such as /data/thumbs/x.jpg
// is served without copying its bytes through the guest. Outside
// HTTPHandler it falls back to http.ServeFile on guestPath.
func ServeGuestFile(w http.ResponseWriter, r *http.Request, guestPath string) {
	if adapter := adapterWriter(w); adapter != nil && adapter.body.Len() == 0 {
		adapter.file = &FileBody{GuestPath: guestPath}
		adapter.blob = nil
		return
	}
	http.ServeFile(w, r, guestPath)
}

// ServeGuestFileChecked is ServeGuestFile for a file the handler has
// open (and validated) at guestPath: the response carries file's size and
// modification time, and the host refuses to stream (503, Retry-After) a
// file at guestPath that no longer matches them, for example one replaced
// by a concurrent writer after the check. Outside HTTPHandler it serves
// file itself with http.ServeContent. file stays open; the caller closes
// it (the host reopens the path).
func ServeGuestFileChecked(w http.ResponseWriter, r *http.Request, guestPath string, file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return err
	}
	if adapter := adapterWriter(w); adapter != nil && adapter.body.Len() == 0 {
		size := info.Size()
		adapter.file = &FileBody{GuestPath: guestPath, Size: &size, ModTimeUnixNano: info.ModTime().UnixNano()}
		adapter.blob = nil
		return nil
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
	return nil
}

// ErrBlobNeedsHost is returned by ServeBlob when w is not the HTTPHandler
// writer: blobs live in the agent and cannot be served without it.
var ErrBlobNeedsHost = errors.New("wasmserver: ServeBlob needs the HTTPHandler response writer")

// ServeBlob answers with the server.blobs object key, streamed by the host
// with Range and conditional-request support. contentType may be empty to
// use the type stored with the blob. Outside HTTPHandler it answers 500
// and returns ErrBlobNeedsHost.
func ServeBlob(w http.ResponseWriter, r *http.Request, key, contentType string) error {
	if adapter := adapterWriter(w); adapter != nil && adapter.body.Len() == 0 {
		adapter.blob = &BlobBody{Key: key, ContentType: contentType}
		adapter.file = nil
		return nil
	}
	http.Error(w, ErrBlobNeedsHost.Error(), http.StatusInternalServerError)
	return ErrBlobNeedsHost
}

// wireResponse merges HeaderValues into the "headers" object the agent
// reads (an array value sends the header once per element).
func wireResponse(response *Response) any {
	if len(response.HeaderValues) == 0 {
		return response
	}
	headers := map[string]any{}
	for name, value := range response.Headers {
		headers[name] = value
	}
	for name, values := range response.HeaderValues {
		for existing := range headers {
			if strings.EqualFold(existing, name) {
				delete(headers, existing)
			}
		}
		headers[name] = values
	}
	return struct {
		*Response
		Headers map[string]any `json:"headers,omitempty"`
	}{response, headers}
}
