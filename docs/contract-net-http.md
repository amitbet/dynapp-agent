# Contract: owner-configured network origins and the Go `net/http` adapter

This is the app-facing contract for two hosted-server features. Agent
internals live in `docs/hosted-servers.md`; the Go SDK reference is
`wasmserver/README.md`.

## Owner-configured network origins (`net.ownerOrigins`)

Some servers talk to a service whose address only the machine owner knows:
a model server on the LAN, a NAS, a self-hosted API. A package cannot list
that address in `connect`, so `server.net` can instead name config fields
the owner fills in.

```json
"server": {
  "requires": ["net.ownerOrigins"],
  "permissions": [
    { "permission": "server.net", "reason": "Calls the inference service you configure.",
      "connect": ["https://api.example.com/v1/"],
      "configKeys": ["serviceUrl"] }
  ],
  "config": [
    { "key": "serviceUrl", "type": "string", "label": "Inference service URL",
      "help": "For example http://192.168.1.20:8000/" }
  ]
}
```

Rules:

- `configKeys` lists 1–8 keys. Each must name a `string` field in
  `server.config` with no default (an empty default is the same as none).
  Only the machine owner sets it; a package default is rejected when the
  manifest is parsed.
- `connect` may be empty or absent when `configKeys` is present. At least
  one of the two is required.
- The URL the owner stores becomes an allowed destination prefix for
  `net.request` and `net.download`, exactly like a `connect` entry: origin
  plus optional path prefix, no credentials, query, fragment or wildcard.
- The value is read again on every request. Changing it in the owner's
  config takes effect on the next request, without restarting the server.
- `https://` owner URLs may point anywhere.
- `http://` owner URLs are accepted only for private destinations: a
  loopback, RFC 1918 (`10/8`, `172.16/12`, `192.168/16`), CGNAT
  (`100.64/10`), link-local (`169.254/16`, `fe80::/10`) or ULA
  (`fc00::/7`) IP literal, or a host name that is a single label
  (`localhost`, `nas`) or ends in `.local`, `.lan`, `.home.arpa` or
  `.internal`.
- Every connection made for a plain `http` request, including each
  redirect hop, must reach a private address. A name that resolves to a
  public address is refused (DNS rebinding guard). The agent does not use
  an HTTP proxy for these requests.
- Redirects must stay inside the allowed set (connect entries plus the
  current owner origins); a redirect that leaves it fails with
  `NetworkError`.
- An empty or invalid owner value is ignored (requests to it fail with
  `PermissionDenied`) and logged once per value.
- Adding `configKeys` (or a new key) in an update is a new grant: automatic
  updates pause until the owner approves. Removing keys updates
  automatically.
- Agents that support this list `net.ownerOrigins` in
  `hostedServers.runtimeInfo`. List it in `server.requires` so older agents
  refuse the package instead of rejecting `configKeys`.

## Many addresses in one field (`net.originList`)

One owner string may hold up to 128 URLs, separated by spaces, commas or new
lines. Each follows the rules above; an invalid one is skipped and logged and
the others keep working. An agent without this capability reads the whole
string as one URL, so list `net.originList` in `server.requires` when your
field's help text asks for more than one.

The entry `https://*` allows every public https address. Only the owner can
write it: `connect` in a manifest never accepts it. Connections it allows
must reach a public address. A name that resolves to a loopback, private,
link-local or CGNAT address is refused, so it does not open the owner's
network. Say in the field's help text what it means.

## Redirects the server follows itself (`net.redirects`)

`net.request` accepts `redirect`:

| Value | Result |
| --- | --- |
| `"follow"` (default) | the agent follows up to its limit; every hop must be allowed |
| `"manual"` | the first response is returned as it is, `3xx` and `Location` included |

Use `"manual"` when your code must see the redirect: to read its cookies, to
treat a `magnet:` target as an answer, or to tell the owner which address is
missing. Following it is another `net.request`, checked like any other.

The reply also has `headerValues`, an object of header name to array, when a
header was sent more than once (`Set-Cookie`). `headers` is unchanged.

In Go, `wasmserver.HTTPTransportManual` is an `http.RoundTripper` that uses
both, so `http.Client` follows redirects and keeps cookies as it does outside
the sandbox. `wasmserver.HTTPTransport` is unchanged.

## Go SDK: `net/http` adapter (`wasmserver`)

Standard library only; no capability token is needed beyond the host APIs
the code uses.

### Outgoing requests: `wasmserver.HTTPTransport`

```go
client := &http.Client{Transport: wasmserver.HTTPTransport, Timeout: 20 * time.Second}
res, err := client.Post(serviceURL+"/predict", "application/json", body)
```

- An `http.RoundTripper` over `net.request`. Method, headers, body, status,
  response headers and body round-trip. Bodies that are not valid UTF-8
  travel as base64 in both directions.
- The request context deadline (and so `http.Client.Timeout`) becomes
  `timeoutMs`; the host caps it at 60 s and defaults to 30 s. An expired
  deadline fails before the call and errors wrap `context.DeadlineExceeded`.
  The call is synchronous: cancelling a context that has no deadline does
  not interrupt it.
- The host follows redirects itself (checking each hop), so the client sees
  the final response. Response headers have one value each (repeats joined
  with `, `). Responses are limited to 16 MiB.
- Host failures are returned wrapped; `errors.As(err, &*wasmserver.Error)`
  exposes `Code` (`PermissionDenied`, `NetworkError`, `InvalidArgument`).

### Serving: `wasmserver.HTTPHandler`

```go
mux := http.NewServeMux()
mux.HandleFunc("GET /api/items", listItems)
func init() { wasmserver.Serve(&wasmserver.Server{Handle: wasmserver.HTTPHandler(mux)}) }
```

- Builds an `*http.Request` from the agent request: method, path, query
  (`QueryAll` when the agent supplies it, so repeated parameters survive;
  otherwise `Query`), headers, body, `RemoteAddr`, `Host`, `RequestURI` and
  scheme (`r.TLS` is non-nil for https). Query parameter order is
  normalized (sorted by key).
- `wasmserver.ContextFrom(r)` returns the agent's `*Context` (user, API,
  request id, `Public`).
- The response is buffered: status (default 200), headers and body. A
  handler that writes nothing answers 200 with an empty body. Text bodies
  (valid UTF-8 with a textual or no content type) become `Body`; others
  become `BodyBase64`, with a sniffed `Content-Type` when none was set.
  Repeated headers (for example several `Set-Cookie`) are sent once per
  value; the agent passes `Set-Cookie` only on public (`server.http`)
  listeners. `http.Flusher` is supported as a no-op; streaming responses,
  hijacking and trailers are not.
- `wasmserver.ServeFile(w, r, hostPath)` makes the host stream a file under
  a `server.files` root (Range, If-Modified-Since, ETag, HEAD) instead of
  copying it through the guest. Headers set before the call (for example
  `Content-Type`, `Cache-Control`) are kept. Outside `HTTPHandler` (native
  tests, or after the handler already wrote a body) it falls back to
  `http.ServeFile`.
- `wasmserver.ServeBlob(w, r, key, contentType)` makes the host stream a
  `server.blobs` object the same way (`contentType` empty uses the stored
  type). Outside `HTTPHandler` it answers 500 and returns
  `wasmserver.ErrBlobNeedsHost`.
- After `ServeFile`/`ServeBlob`, writing a body fails with an error; the
  marker wins. Wrapping writers are followed through
  `Unwrap() http.ResponseWriter`.
- `wasmserver.NewHTTPRequest(req, ctx)` exposes the request conversion for
  code that needs it without `HTTPHandler`.
