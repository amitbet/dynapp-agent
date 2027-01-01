package wasmserver

// http.RoundTripper over host net.request.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// HTTPTransport sends requests through the agent's net.request, so
// ordinary client code works unchanged inside a hosted server:
//
//	client := &http.Client{Transport: wasmserver.HTTPTransport}
//	res, err := client.Get("https://api.example.com/v1/items")
//
// The URL must match app.json server.net (a connect entry or an
// owner-configured origin). The host follows redirects itself, checking
// each hop, and enforces its limits: a 16 MiB response body and at most
// 60 seconds. A request context deadline (or http.Client.Timeout) becomes
// timeoutMs. The call is synchronous, so cancelling a context without a
// deadline does not interrupt it. Response headers arrive with one value
// each (repeated headers joined by ", ").
var HTTPTransport http.RoundTripper = netTransport{}

// HTTPTransportManual is HTTPTransport without the host following
// redirects: http.Client follows them itself, so CheckRedirect, a cookie
// jar and redirects to other schemes (magnet:, app links) work as in native
// Go. Each hop must match server.net. It needs "net.redirects" in
// server.requires.
var HTTPTransportManual http.RoundTripper = netTransport{redirect: "manual"}

type netTransport struct{ redirect string }

func (t netTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if req.URL == nil {
		return nil, errors.New("wasmserver: http request has no URL")
	}
	switch req.URL.Scheme {
	case "http", "https":
	default:
		return nil, fmt.Errorf("wasmserver: unsupported protocol scheme %q", req.URL.Scheme)
	}
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := NetRequest{URL: req.URL.String(), Method: req.Method, Redirect: t.redirect}
	if out.Method == "" {
		out.Method = http.MethodGet
	}
	if len(req.Header) > 0 {
		out.Headers = make(map[string]string, len(req.Header))
		for name, values := range req.Header {
			if len(values) == 0 {
				continue
			}
			separator := ", "
			if strings.EqualFold(name, "Cookie") {
				separator = "; "
			}
			out.Headers[name] = strings.Join(values, separator)
		}
	}
	if req.Body != nil && req.Body != http.NoBody {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, fmt.Errorf("wasmserver: reading request body: %w", err)
		}
		if utf8.Valid(data) {
			text := string(data)
			out.Body = &text
		} else {
			encoded := base64.StdEncoding.EncodeToString(data)
			out.BodyBase64 = &encoded
		}
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, context.DeadlineExceeded
		}
		out.TimeoutMs = int((remaining + time.Millisecond - 1) / time.Millisecond)
	}
	answer, err := Net.Request(out)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("wasmserver: %s %s: %w (%v)", out.Method, req.URL.Redacted(), ctxErr, err)
		}
		var coded *Error
		if errors.As(err, &coded) && coded.Code == "NetworkError" && strings.Contains(coded.Message, "deadline exceeded") {
			return nil, fmt.Errorf("wasmserver: %s %s: %w (%v)", out.Method, req.URL.Redacted(), context.DeadlineExceeded, err)
		}
		return nil, fmt.Errorf("wasmserver: %s %s: %w", out.Method, req.URL.Redacted(), err)
	}
	body, err := answer.Bytes()
	if err != nil {
		return nil, fmt.Errorf("wasmserver: decoding response body: %w", err)
	}
	header := make(http.Header, len(answer.Headers))
	for name, value := range answer.Headers {
		header.Set(name, value)
	}
	for name, values := range answer.HeaderValues {
		header[http.CanonicalHeaderKey(name)] = values
	}
	header.Del("Content-Length")
	response := &http.Response{
		Status:        strconv.Itoa(answer.Status) + " " + http.StatusText(answer.Status),
		StatusCode:    answer.Status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
	if req.Method == http.MethodHead {
		response.Body = http.NoBody
	}
	return response, nil
}
