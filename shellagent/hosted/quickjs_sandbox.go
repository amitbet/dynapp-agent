package hosted

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fastschema/qjs"
)

// prelude installs host.*, console and the dispatcher before the entry file
// runs. __host is the single Go binding; data crosses as JSON strings.
const prelude = `(function () {
  "use strict";
  const g = globalThis;
  const raw = g.__host;
  delete g.__host;
  for (const name of ["std", "os", "bjson", "print", "scriptArgs", "setTimeout", "setInterval", "clearTimeout", "clearInterval"]) {
    try { delete g[name]; } catch (_) {}
  }
  function call(op, args) {
    const reply = JSON.parse(raw(op, JSON.stringify(args === undefined ? null : args)));
    if (reply.error) {
      const error = new Error(reply.error.message);
      error.code = reply.error.code;
      throw error;
    }
    return reply.result === undefined ? null : reply.result;
  }
  function show(value) {
    if (typeof value === "string") return value;
    if (value instanceof Error) return value.stack ? value.message + "\n" + value.stack : String(value);
    try { const text = JSON.stringify(value); return text === undefined ? String(value) : text; } catch (_) { return String(value); }
  }
  function opt(value) { return value === undefined || value === null ? null : String(value); }
  function format(args) { return Array.prototype.map.call(args, show).join(" "); }
  function freeze(object) {
    Object.freeze(object);
    for (const key of Object.keys(object)) if (object[key] && typeof object[key] === "object") freeze(object[key]);
    return object;
  }
  const host = freeze({
    db: {
      exec: (sql, params) => call("db.exec", { sql: String(sql), params: params === undefined ? null : params }),
      query: (sql, params) => call("db.query", { sql: String(sql), params: params === undefined ? null : params }),
    },
    blobs: {
      read: options=>call("blobs.read",options), zip: options=>call("blobs.zip",options),
      put: (key, base64, mime) => call("blobs.put", { key: String(key), base64: String(base64), mime: mime === undefined ? "" : String(mime) }),
      get: (key) => call("blobs.get", { key: String(key) }),
      delete: (key) => { call("blobs.delete", { key: String(key) }); },
      usage: () => call("blobs.usage", {}),
    },
    secrets: {
      scan: (text) => call("secrets.scan", { text: String(text) }),
      redact: (text, spans) => call("secrets.redact", spans === undefined || spans === null ? { text: String(text) } : { text: String(text), spans: spans }),
    },
    config: { get: () => call("config.get", {}) },
    log: function (level) { call("log", { level: String(level), message: format(Array.prototype.slice.call(arguments, 1)) }); },
    now: () => Date.now(),
    uuid: () => call("uuid", {}),
    randomBase64: (n) => call("randomBase64", { n: n }),
    fs: {
      roots: () => call("fs.roots", {}),
      list: (path) => call("fs.list", { path: String(path) }),
      stat: (path) => call("fs.stat", { path: String(path) }),
      read: (path, offset, length) => call("fs.read", length === undefined || length === null ? { path: String(path), offset: offset || 0 } : { path: String(path), offset: offset || 0, length: length }),
    },
    media: {
      indexKeyframes: (files) => call("media.indexKeyframes", { files }),
      remuxPlan: (options) => call("media.remuxPlan", options || {}),
      probe: (path) => call("media.probe", { path: String(path) }),
      extractImage: (options) => call("media.extractImage", options || {}),
      extractSubtitle: (options) => call("media.extractSubtitle", options || {}),
      sceneChanges: (options) => call("media.sceneChanges", options || {}),
      convert: (options) => call("media.convert", options || {}),
      stopTranscode: (jobId) => { call("media.stopTranscode", { jobId: String(jobId) }); },
    },
    image: {
      info: (source) => call("image.info", { source: source || {} }),
      resize: (options) => call("image.resize", options || {}),
    },
    ws: {
      send: (connId, text) => { call("ws.send", { connId: String(connId), text: String(text) }); },
      sendBinary: (connId, base64) => { call("ws.send", { connId: String(connId), bytes: String(base64) }); },
      sendMany: (connIds, frame) => {
        const message = frame || {};
        const args = { connIds: Array.prototype.map.call(connIds || [], String) };
        if (message.bytes !== undefined && message.bytes !== null) args.bytes = String(message.bytes); else args.text = String(message.text);
        return call("ws.sendMany", args);
      },
      close: (connId, code) => { call("ws.close", code === undefined || code === null ? { connId: String(connId) } : { connId: String(connId), code: code }); },
      list: () => call("ws.list", {}),
    },
    net: { download: options=>call("net.download",options), downloadStatus: ()=>call("net.downloadStatus",{}), request: (options) => call("net.request", options || {}) },
    crypto: {
      sha256: (data) => call("crypto.sha256", { data: String(data) }),
      hmacSha256: (key, data) => call("crypto.hmacSha256", { key: String(key), data: String(data) }),
      pbkdf2: (password, salt, iterations, length, hash) => call("crypto.pbkdf2", { password: String(password), salt: String(salt), iterations: iterations, length: length, hash: hash === undefined ? "" : String(hash) }),
      aesGcmEncrypt: (key, plaintext, aad) => call("crypto.aesGcmEncrypt", { key: String(key), plaintext: String(plaintext), aad: opt(aad) }),
      aesGcmDecrypt: (key, iv, ciphertext, aad) => call("crypto.aesGcmDecrypt", { key: String(key), iv: String(iv), ciphertext: String(ciphertext), aad: opt(aad) }),
      sealKeyPair: () => call("crypto.sealKeyPair", {}),
      seal: (publicKey, plaintext) => call("crypto.seal", { publicKey: String(publicKey), plaintext: String(plaintext) }),
      open: (privateKey, sealed) => call("crypto.open", { privateKey: String(privateKey), sealed: String(sealed) }),
      timingSafeEqual: (a, b) => call("crypto.timingSafeEqual", { a: String(a), b: String(b) }),
      utf8ToBase64: (text) => call("crypto.utf8ToBase64", { text: String(text) }),
      base64ToUtf8: (data) => call("crypto.base64ToUtf8", { data: String(data) }),
    },
  });
  Object.defineProperty(g, "host", { value: host, writable: false, configurable: false, enumerable: false });
  const logAt = (level) => function () { call("log", { level: level, message: format(arguments) }); };
  g.console = { log: logAt("info"), info: logAt("info"), warn: logAt("warn"), error: logAt("error"), debug: logAt("debug"), trace: logAt("debug") };
  function fail(error) {
    const shape = { message: error && error.message !== undefined ? String(error.message) : String(error) };
    if (error && error.code !== undefined) shape.code = String(error.code);
    if (error && error.stack) shape.stack = String(error.stack);
    return JSON.stringify({ ok: false, error: shape });
  }
  function finish(value) {
    try { return JSON.stringify({ ok: true, result: value === undefined ? null : value }); } catch (error) { return fail(error); }
  }
  function coded(message, code) { const error = new Error(message); error.code = code; return error; }
  function run(kind, input) {
    const server = g.server;
    if (!server || typeof server !== "object") throw coded("globalThis.server is not defined", "NoServer");
    switch (kind) {
      case "check":
        return { features:server.features, handle: typeof server.handle === "function", assistant: !!(server.assistant && typeof server.assistant === "object"), websocket: typeof server.websocket === "function" };
      case "handle":
        if (typeof server.handle !== "function") throw coded("server.handle is not a function", "NoHandler");
        return server.handle(input.req, input.ctx);
      case "ws": {
        if (typeof server.websocket !== "function") throw coded("server.websocket is not a function", "NoHandler");
        const reply = server.websocket(input);
        return reply === undefined || reply === null ? { accept: input.event === "open" } : reply;
      }
      case "hook": {
        const fn = server[input.name];
        if (typeof fn === "function") return fn.call(server, input.ctx);
        return input.name === "onTick" ? { pause: true } : null;
      }
      case "assistant": {
        const assistant = server.assistant;
        if (!assistant || typeof assistant !== "object") return null;
        const tools = [];
        const list = assistant.tools && typeof assistant.tools === "object" ? assistant.tools : {};
        for (const name of Object.keys(list)) {
          const tool = list[name];
          if (!tool || typeof tool.run !== "function") continue;
          tools.push({ name: name, description: String(tool.description || ""), inputSchema: tool.inputSchema || { type: "object" } });
        }
        return { name: String(assistant.name || ""), instructions: String(assistant.instructions || ""), tools: tools, skills:assistant.skills || [], customRoutes:assistant.customRoutes===true, structuredCompletion:assistant.structuredCompletion===true, deleteSession:typeof assistant.deleteSession==="function", complete:typeof assistant.complete==="function", prepare:typeof assistant.prepare==="function" };
      }
      case "deleteSession": return server.assistant.deleteSession(input);
      case "complete": return server.assistant.complete(input.reply,input.ctx);
      case "prepare": return server.assistant.prepare(input.ctx);
      case "tool": {
        const assistant = server.assistant;
        const list = assistant && assistant.tools;
        const tool = list && Object.prototype.hasOwnProperty.call(list, input.name) ? list[input.name] : null;
        if (!tool || typeof tool.run !== "function") throw coded("unknown tool " + input.name, "UnknownTool");
        return tool.run.call(tool, input.args, input.ctx);
      }
    }
    throw coded("unknown dispatch " + kind, "Internal");
  }
  Object.defineProperty(g, "__dynappDispatch", {
    value: function (kind, json) {
      let value;
      try { value = run(kind, JSON.parse(json)); } catch (error) { return fail(error); }
      if (value && typeof value.then === "function") return Promise.resolve(value).then(finish, fail);
      return finish(value);
    },
    writable: false, configurable: false, enumerable: false,
  });
})();`

// jsSandbox runs one server's JavaScript entry file in its own QuickJS
// runtime. Calls are serialized. After a timeout or crash the runtime is
// gone; the next call (or Restart) builds a fresh one.
type jsSandbox struct {
	mu        sync.Mutex
	entryName string
	source    string
	host      *hostAPI
	budget    time.Duration
	wallLimit time.Duration
	// memoryLimit caps the JavaScript heap in bytes (server.memoryMB).
	memoryLimit int64

	rt     *qjs.Runtime
	cancel context.CancelFunc
	// callCtx is cancelled when the current call is abandoned, so host
	// APIs blocked on the network stop too.
	callCtx context.Context
	watch   *watchdog
	// noRoot is a directory that does not exist, mounted as the runtime's
	// WASI root so the built-in std/os modules see no files.
	noRoot string
}

func newJSSandbox(entryName, source string, host *hostAPI) *jsSandbox {
	var random [8]byte
	_, _ = rand.Read(random[:])
	return &jsSandbox{
		entryName: entryName, source: source, host: host,
		budget: defaultCallBudget, wallLimit: defaultCallWallLimit, memoryLimit: sandboxMemoryLimit,
		noRoot: filepath.Join(os.TempDir(), "dynapp-hosted-noroot-"+hex.EncodeToString(random[:])),
	}
}

// Start builds the runtime and evaluates the prelude and entry file.
func (sb *jsSandbox) Start() error {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.rt != nil {
		return nil
	}
	return sb.startLocked()
}

func (sb *jsSandbox) startLocked() (err error) {
	ctx, cancel := context.WithCancel(context.Background())
	sb.watch = newWatchdog(cancel)
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w: %v", ErrSandboxCrashed, recovered)
		}
		if err != nil {
			sb.teardownLocked()
		}
	}()
	// qjs compiles its module once per process, with the first runtime's
	// cache folder. The stripped module (quickjs_module.go) and parallel
	// compile make that compile, and the code it produces, faster.
	cacheDir := ""
	if sb.host != nil && sb.host.codeCacheDir != "" {
		cacheDir = filepath.Join(sb.host.codeCacheDir, "qjs")
	}
	rt, err := qjs.New(qjs.Option{
		MemoryLimit: int(sb.memoryLimit), Context: withCompileWorkers(ctx), CloseOnContextDone: true,
		CWD: sb.noRoot, Stdout: io.Discard, Stderr: io.Discard,
		QuickJSWasmBytes: quickJSWasm, CacheDir: cacheDir,
	})
	if err != nil {
		cancel()
		return fmt.Errorf("could not start the JavaScript runtime: %w", err)
	}
	sb.rt, sb.cancel, sb.callCtx = rt, cancel, ctx
	jsContext := rt.Context()
	jsContext.SetFunc("__host", func(this *qjs.This) (*qjs.Value, error) {
		args := this.Args()
		op, payload := "", "null"
		if len(args) > 0 {
			op = args[0].String()
		}
		if len(args) > 1 {
			payload = args[1].String()
		}
		sb.watch.pause()
		reply := sb.host.dispatch(sb.callCtx, op, payload)
		sb.watch.resume()
		if strings.HasPrefix(reply, "\x00") { // "raw": true is for Wasm guests
			reply = encodeReply(nil, invalid("raw replies are not available to JavaScript"))
		}
		return this.Context().NewString(reply), nil
	})
	sb.watch.start(sb.budget, sb.wallLimit)
	value, err := jsContext.Eval("dynapp-prelude.js", qjs.Code(prelude))
	if err == nil {
		value.Free()
		value, err = jsContext.Eval(sb.entryName, qjs.Code(sb.source))
		if err == nil {
			value.Free()
		}
	}
	if timeout := sb.watch.stop("JavaScript startup", nil); timeout != nil {
		return timeout
	}
	if err != nil {
		return &JSError{Message: err.Error(), Code: "EvalError"}
	}
	return nil
}

// Close tears the runtime down.
func (sb *jsSandbox) Close() {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	sb.teardownLocked()
}

func (sb *jsSandbox) teardownLocked() {
	if sb.cancel != nil {
		sb.cancel()
	}
	if sb.rt != nil {
		func() {
			defer func() { _ = recover() }()
			sb.rt.Close()
		}()
	}
	sb.rt, sb.cancel = nil, nil
}

// Alive reports whether a runtime exists.
func (sb *jsSandbox) Alive() bool {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.rt != nil
}

// MemoryBytes is the size of the runtime's Wasm linear memory.
func (sb *jsSandbox) MemoryBytes() int64 {
	if !sb.mu.TryLock() {
		return 0
	}
	defer sb.mu.Unlock()
	if sb.rt == nil || sb.rt.Mem() == nil {
		return 0
	}
	defer func() { _ = recover() }()
	return int64(sb.rt.Mem().Size())
}

// Call implements sandbox.
func (sb *jsSandbox) Call(kind string, input any) (json.RawMessage, error) {
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.rt == nil {
		return nil, errSandboxStopped
	}
	sb.watch.start(sb.budget, sb.wallLimit)
	reply, err := sb.invokeLocked(kind, string(payload))
	if timeout := sb.watch.stop(kind, input); timeout != nil {
		sb.teardownLocked()
		return nil, timeout
	}
	if err != nil {
		sb.teardownLocked()
		return nil, err
	}
	return decodeEnvelope([]byte(reply))
}

// invokeLocked calls __dynappDispatch. An error means the runtime is
// unusable.
func (sb *jsSandbox) invokeLocked(kind, payload string) (reply string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			reply, err = "", fmt.Errorf("%w: %v", ErrSandboxCrashed, recovered)
		}
	}()
	jsContext := sb.rt.Context()
	kindValue := jsContext.NewString(kind)
	defer kindValue.Free()
	payloadValue := jsContext.NewString(payload)
	defer payloadValue.Free()
	value, err := jsContext.Global().InvokeJS("__dynappDispatch", kindValue, payloadValue)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrSandboxCrashed, err)
	}
	if value.IsPromise() {
		// Await hands the promise to js_std_await, which frees it; freeing
		// it again here would corrupt the QuickJS heap.
		awaited, awaitErr := value.Await()
		if awaitErr != nil {
			// finish/fail never reject, so this is a runtime failure.
			return "", fmt.Errorf("%w: %v", ErrSandboxCrashed, awaitErr)
		}
		value = awaited
	}
	defer value.Free()
	return value.String(), nil
}
