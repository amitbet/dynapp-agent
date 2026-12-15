package shellagent

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/amitbet/dynapp-agent/internal/download"
)

// httpAllowlistFor returns the connect patterns for a request. Paired sockets
// use the identity's approved allowlist; sockets without an identity (relay,
// direct handler calls) fall back to the request's declared list.
func httpAllowlistFor(request message, scheme string, options map[string]any) ([]string, error) {
	if request.auth != nil && request.auth.keyID != "" {
		patterns := request.auth.connect[scheme]
		if len(patterns) == 0 {
			return nil, fmt.Errorf("HTTP destination is not in the app's declared connect list")
		}
		return patterns, nil
	}
	return httpConnectPatterns(options["connect"], scheme)
}

// hostNamedByAllowlist reports whether a connect pattern (or one of the extra
// named hosts) names this exact host. Only then may a loopback, link-local,
// or private address be reached.
func hostNamedByAllowlist(hostname string, patterns []string, namedHosts ...string) bool {
	hostname = strings.ToLower(strings.Trim(hostname, "[]"))
	for _, named := range namedHosts {
		if strings.ToLower(strings.Trim(named, "[]")) == hostname {
			return true
		}
	}
	for _, pattern := range patterns {
		parsed, err := url.Parse(pattern)
		if err != nil {
			continue
		}
		if strings.ToLower(strings.Trim(parsed.Hostname(), "[]")) == hostname {
			return true
		}
	}
	return false
}

// restrictedDialIP covers loopback, link-local (169.254/16, fe80::/10),
// RFC1918 private ranges, and unspecified addresses.
func restrictedDialIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func restrictedHostname(hostname string) bool {
	if loopbackHostname(hostname) {
		return true
	}
	if ip := net.ParseIP(strings.Trim(hostname, "[]")); ip != nil {
		return restrictedDialIP(ip)
	}
	return false
}

// assertHTTPTargetAllowed applies the allowlist and the SSRF denylist to one
// URL (initial request or redirect hop). namedHosts are hosts that count as
// named for the private-address guard (a scoped socket's shared targets).
func assertHTTPTargetAllowed(target *url.URL, patterns []string, namedHosts ...string) error {
	if err := assertURLAllowedByHTTPConnect(target.String(), patterns); err != nil {
		return err
	}
	if restrictedHostname(target.Hostname()) && !hostNamedByAllowlist(target.Hostname(), patterns, namedHosts...) {
		return fmt.Errorf("HTTP destination %s is a local or private address that the app did not declare", target.Hostname())
	}
	return nil
}

// safeHTTPTransport re-checks the resolved addresses at dial time so a public
// hostname cannot resolve to a private address (DNS rebinding).
func safeHTTPTransport(patterns []string, namedHosts ...string) *http.Transport {
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			named := hostNamedByAllowlist(host, patterns, namedHosts...)
			var last error
			for _, candidate := range addresses {
				if restrictedDialIP(candidate.IP) && !named {
					last = fmt.Errorf("HTTP destination %s resolves to a local or private address", host)
					continue
				}
				connection, err := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.IP.String(), port))
				if err == nil {
					return connection, nil
				}
				last = err
			}
			if last == nil {
				last = fmt.Errorf("HTTP destination %s has no usable address", host)
			}
			return nil, last
		},
	}
}

func (s *Server) handleHTTPRPC(ctx context.Context, request message) (any, error) {
	return s.handleHTTPRPCBody(ctx, request, nil)
}

func (s *Server) handleHTTPRPCBody(ctx context.Context, request message, binaryBody []byte) (any, error) {
	options := objectArg(request.Args, 0)
	parsed, err := url.Parse(stringValue(options["url"]))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("HTTP URL is invalid")
	}
	// A scoped (shared) socket reaches only its targets: the initial URL and
	// every redirect hop must be one of them, on top of the connect list.
	scoped := request.auth != nil && request.auth.scoped
	if scoped && (request.Method != "request" || !scopedHTTPTargetAllowed(request.auth, parsed)) {
		return nil, errors.New(errNotShared)
	}
	namedHosts := scopedNamedHosts(request.auth)
	patterns, err := httpAllowlistFor(request, parsed.Scheme, options)
	if err == nil {
		err = assertHTTPTargetAllowed(parsed, patterns, namedHosts...)
	}
	// Phase 3a "HTTP to servers": outside the connect list, a recently
	// verified server providing a declared API may be reached, and every
	// redirect hop must stay on that address.
	serverAddress, serverScheme := "", ""
	if err != nil {
		address, ok := s.serverHTTPTarget(request.auth, parsed)
		if !ok || request.Method != "request" {
			return nil, err
		}
		serverAddress, serverScheme = address, strings.ToLower(parsed.Scheme)
		patterns = nil
		namedHosts = append(namedHosts, parsed.Hostname())
	}
	if request.Method == "download" {
		if err := s.requireCapability(ctx, request, "fs.writeBase64", "http.download requires fs.writeBase64"); err != nil {
			return nil, err
		}
	}
	timeout := time.Duration(integer64(options["timeoutMs"])) * time.Millisecond
	if timeout < time.Second {
		timeout = 30 * time.Second
	}
	maximum := 60 * time.Second
	if request.Method == "download" {
		maximum = 10 * time.Minute
	}
	if timeout > maximum {
		timeout = maximum
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var payload []byte
	if binaryBody != nil {
		if options["body"] != nil {
			return nil, errors.New("HTTP request cannot combine text and binary bodies")
		}
		payload = binaryBody
	} else {
		payload = []byte(stringValue(options["body"]))
	}
	body := bytes.NewReader(payload)
	if body.Size() > 10*1024*1024 {
		return nil, errors.New("HTTP request body is limited to 10 MiB")
	}
	httpRequest, err := http.NewRequestWithContext(requestCtx, strings.ToUpper(stringValue(options["method"])), parsed.String(), body)
	if err != nil {
		return nil, err
	}
	if httpRequest.Method == "" {
		httpRequest.Method = http.MethodGet
	}
	if headers, ok := options["headers"].(map[string]any); ok {
		for key, value := range headers {
			httpRequest.Header.Set(key, stringValue(value))
		}
	}
	transport := safeHTTPTransport(patterns, namedHosts...)
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many HTTP redirects")
			}
			if scoped && !scopedHTTPTargetAllowed(request.auth, req.URL) {
				return errors.New(errNotShared)
			}
			if serverAddress != "" {
				if !sameServerTarget(req.URL, serverAddress, serverScheme) {
					return errors.New("HTTP redirect leaves the verified server")
				}
				return nil
			}
			return assertHTTPTargetAllowed(req.URL, patterns, namedHosts...)
		},
	}
	response, err := client.Do(httpRequest)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	headers := map[string][]string(response.Header)
	if request.Method == "request" {
		binary, _ := options["binary"].(bool)
		limit := 8 * 1024 * 1024
		if binary {
			limit = 32 * 1024 * 1024
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
		if err != nil {
			return nil, err
		}
		if len(data) > limit {
			return nil, errors.New("HTTP response is too large")
		}
		result := map[string]any{"status": response.StatusCode, "ok": response.StatusCode >= 200 && response.StatusCode < 300, "url": response.Request.URL.String(), "headers": headers, "text": string(data)}
		if request.BinaryReply {
			// handleRPC sends these bytes after the JSON header; the client
			// rebuilds text or base64 from them.
			delete(result, "text")
			result["binary"] = binary
			if encoded, ok := gzipReplyBody(data, response.Header, request.AcceptEncoding); ok {
				result["bodyEncoding"] = "gzip"
				result["bodyBytes"] = len(data)
				data = encoded
			}
			result[httpReplyBodyKey] = httpReplyBody(data)
			return result, nil
		}
		if binary {
			result["text"] = ""
			result["base64"] = base64.StdEncoding.EncodeToString(data)
		}
		return result, nil
	}
	if request.Method != "download" {
		return nil, errors.New("unsupported HTTP method")
	}
	target := stringValue(options["targetPath"])
	if !filepath.IsAbs(target) {
		return nil, errors.New("download target path must be absolute")
	}
	maximumBytes := integer64(options["maxBytes"])
	if maximumBytes <= 0 || maximumBytes > 512*1024*1024 {
		maximumBytes = 512 * 1024 * 1024
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, err
	}
	written, err := download.Save(response.Body, target, maximumBytes, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": response.StatusCode, "url": response.Request.URL.String(), "headers": headers, "bytes": written, "path": target}, nil
}

// httpReplyBodyKey holds the raw response body of an http.request asked for
// with binaryReply; handleRPC moves it out of the JSON result into the frame.
const httpReplyBodyKey = "\x00body"

type httpReplyBody []byte

// gzipReplyMinimum is the smallest body worth compressing: below it the
// gzip header and the client's decompression cost more than they save.
const gzipReplyMinimum = 1024

// gzipReplyBody compresses an http.request reply body for the hop between
// the agent and the browser, where it crosses the LAN, WebRTC or the relay.
// It applies only when the client accepts gzip, the body is large enough,
// the upstream did not already encode it and its type is not a compressed
// format, and it keeps the original when compression saves under a tenth.
func gzipReplyBody(data []byte, headers http.Header, accepted []string) ([]byte, bool) {
	if len(data) < gzipReplyMinimum || !acceptsEncoding(accepted, "gzip") {
		return nil, false
	}
	if encoding := strings.TrimSpace(headers.Get("Content-Encoding")); encoding != "" && !strings.EqualFold(encoding, "identity") {
		return nil, false
	}
	if !compressibleContentType(headers.Get("Content-Type")) {
		return nil, false
	}
	var out bytes.Buffer
	writer, err := gzip.NewWriterLevel(&out, gzip.DefaultCompression)
	if err != nil {
		return nil, false
	}
	if _, err := writer.Write(data); err != nil {
		return nil, false
	}
	if err := writer.Close(); err != nil {
		return nil, false
	}
	if out.Len() > len(data)-len(data)/10 {
		return nil, false
	}
	return out.Bytes(), true
}

func acceptsEncoding(accepted []string, encoding string) bool {
	for _, value := range accepted {
		if strings.EqualFold(strings.TrimSpace(value), encoding) {
			return true
		}
	}
	return false
}

// compressibleContentType reports whether a body of this type is worth
// compressing: text, JSON, XML, JavaScript and SVG are; images, audio, video,
// archives and fonts already are compressed. An unknown type is tried, since
// gzipReplyBody keeps the original when compression does not help.
func compressibleContentType(contentType string) bool {
	value := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch {
	case value == "":
		return true
	case strings.HasPrefix(value, "text/"), strings.HasSuffix(value, "+json"), strings.HasSuffix(value, "+xml"):
		return true
	case value == "application/json", value == "application/xml", value == "application/javascript",
		value == "application/x-ndjson", value == "image/svg+xml", value == "application/octet-stream":
		return true
	case strings.HasPrefix(value, "image/"), strings.HasPrefix(value, "audio/"), strings.HasPrefix(value, "video/"),
		strings.HasPrefix(value, "font/"), strings.Contains(value, "zip"), strings.Contains(value, "compressed"):
		return false
	}
	return true
}
