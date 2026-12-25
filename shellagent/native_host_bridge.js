// DynApp native host page bridge (docs/native-host.md in the dynapp repo).
// The host injects this into the top-level document before any page script
// runs. The agent serves it, so app bundles do not change with the bridge.
(() => {
  "use strict";
  const config = __DYNAPP_NATIVE_HOST_CONFIG__;
  if (window.top !== window || location.origin !== config.origin || window.__DYNAPP_NATIVE_HOST__) return;

  // Android's WebView injects `dynappNativeHost` only into frames of the
  // installed origin; its replies arrive as message events on the same object.
  const androidChannel = config.platform === "android" ? window.dynappNativeHost : null;
  if (config.platform === "android" && !androidChannel) return;
  // WebKitGTK exposes script message handlers to every frame and does not
  // say which frame posted, so the Linux host wraps this script with a
  // per-launch token that only the top-level app document can see.
  const linuxToken = config.platform === "linux" && typeof __dynappHostToken === "string" ? __dynappHostToken : "";
  if (config.platform === "linux" && !linuxToken) return;
  const post = config.platform === "windows"
    ? (message) => window.chrome.webview.postMessage(JSON.stringify({ dynappNativeHost: 1, ...message }))
    : config.platform === "linux"
      ? (message) => window.webkit.messageHandlers.dynappNativeHost.postMessage(JSON.stringify({ dynappNativeHost: 1, ...message, hostToken: linuxToken }))
      : androidChannel
        ? (message) => androidChannel.postMessage(JSON.stringify({ dynappNativeHost: 1, ...message }))
        : (message) => window.webkit.messageHandlers.dynappNativeHost.postMessage({ dynappNativeHost: 1, ...message });

  const toBase64 = (bytes) => {
    if (typeof bytes.toBase64 === "function") return bytes.toBase64();
    let text = "";
    for (let index = 0; index < bytes.length; index += 0x8000) {
      text += String.fromCharCode.apply(null, bytes.subarray(index, index + 0x8000));
    }
    return btoa(text);
  };
  const fromBase64 = (text) => {
    if (typeof Uint8Array.fromBase64 === "function") return Uint8Array.fromBase64(text).buffer;
    const decoded = atob(text);
    const bytes = new Uint8Array(decoded.length);
    for (let index = 0; index < decoded.length; index += 1) bytes[index] = decoded.charCodeAt(index);
    return bytes.buffer;
  };

  // The agent encodes one batch off the Mac UI thread. Restore independent
  // ArrayBuffers so a listener can transfer a packet without detaching others.
  function deliverUDPBatch(socket, text) {
    const data = fromBase64(text.slice(5));
    if (!data.byteLength || data.byteLength > 96 * 1024) return false;
    const view = new DataView(data);
    const frames = [];
    for (let offset = 0; offset < data.byteLength;) {
      if (offset + 4 > data.byteLength || frames.length >= 32) return false;
      const size = view.getUint32(offset);
      offset += 4;
      if (size < 8 || size > data.byteLength - offset || view.getUint32(offset) !== 0x44464231) return false;
      frames.push(data.slice(offset, offset + size));
      offset += size;
    }
    for (const frame of frames) {
      if (socket.readyState !== 1) break;
      socket.emit("message", { type: "message", data: frame });
    }
    return true;
  }

  const sockets = new Map();
  const reviews = new Map();
  let nextId = 0;
  // The host keeps its socket table across reloads, so ids must not repeat
  // between page loads: a reused id would be ignored (macOS) or would receive
  // the previous page's agent frames (Windows).
  const pageId = (() => {
    const bytes = new Uint8Array(8);
    if (window.crypto?.getRandomValues) window.crypto.getRandomValues(bytes);
    else for (let index = 0; index < bytes.length; index += 1) bytes[index] = Math.floor(Math.random() * 256);
    return Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("");
  })();

  // WebSocket-shaped agent connection. The PWA Shell uses it as the "native"
  // carrier of the local environment.
  class NativeAgentSocket {
    constructor() {
      this.readyState = 0;
      this.binaryType = "arraybuffer";
      this.firstSend = true;
      this.onopen = null;
      this.onmessage = null;
      this.onerror = null;
      this.onclose = null;
      this.listeners = new Map();
      this.sid = `s${pageId}-${++nextId}`;
      sockets.set(this.sid, this);
      post({ op: "open", sid: this.sid });
    }

    addEventListener(type, listener, options) {
      if (typeof listener !== "function") return;
      const entries = this.listeners.get(type) ?? [];
      entries.push({ listener, once: Boolean(options && typeof options === "object" && options.once) });
      this.listeners.set(type, entries);
    }

    removeEventListener(type, listener) {
      const entries = this.listeners.get(type);
      if (entries) this.listeners.set(type, entries.filter((entry) => entry.listener !== listener));
    }

    emit(type, event) {
      const handler = this[`on${type}`];
      if (typeof handler === "function") {
        try { handler.call(this, event); } catch (error) { setTimeout(() => { throw error; }); }
      }
      for (const entry of [...(this.listeners.get(type) ?? [])]) {
        if (entry.once) this.removeEventListener(type, entry.listener);
        try { entry.listener.call(this, event); } catch (error) { setTimeout(() => { throw error; }); }
      }
    }

    send(data) {
      if (this.readyState !== 1) throw new Error("The DynApp agent connection is not open");
      if (this.firstSend) {
        this.firstSend = false;
        if (config.platform === "macos" && typeof data === "string") {
          try {
            const hello = JSON.parse(data);
            if (hello?.type === "hello" && hello.protocol === 2) {
              data = JSON.stringify({ ...hello, nativeUDPBatch: true });
            }
          } catch { /* Pass non-protocol sockets through unchanged. */ }
        }
      }
      if (typeof data === "string") {
        post({ op: "send", sid: this.sid, text: data });
        return;
      }
      let bytes;
      if (data instanceof ArrayBuffer) bytes = new Uint8Array(data);
      else if (ArrayBuffer.isView(data)) bytes = new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
      else throw new TypeError("DynApp agent frames must be strings or bytes");
      post({ op: "send", sid: this.sid, binary: toBase64(bytes) });
    }

    close(code = 1000, reason = "") {
      if (this.readyState >= 2) return;
      this.readyState = 2;
      post({ op: "close", sid: this.sid, code: Number(code) || 1000, reason: String(reason || "") });
    }
  }

  // Host calls that answer with {rid, event: "result", value | error}.
  const calls = new Map();
  const callHost = (op, payload = {}) => new Promise((resolve, reject) => {
    const rid = `c${pageId}-${++nextId}`;
    calls.set(rid, { resolve, reject });
    post({ op, rid, ...payload });
  });

  // Automation (docs/native-automation.md): while a coding agent is allowed
  // to drive this app, console output and uncaught errors go to the agent.
  // The hooks are installed only once automation is on, so the Web Inspector
  // shows the page's own call sites otherwise.
  let automation = false;
  let consoleHooked = false;
  let consoleQueue = [];
  let consoleTimer = 0;
  const describeArgument = (value) => {
    if (typeof value === "string") return value;
    // Duck-typed, so errors from other frames are described too.
    if (value instanceof Error || (value && typeof value === "object" && typeof value.message === "string" && "stack" in value)) {
      // WebKit's stack has no message line; V8's starts with it.
      const head = `${value.name}: ${value.message}`;
      const stack = String(value.stack || "");
      return stack.startsWith(head) ? stack : stack ? `${head}\n${stack}` : head;
    }
    if (typeof value === "function") return `[Function ${value.name || "anonymous"}]`;
    if (typeof Element !== "undefined" && value instanceof Element) return `<${value.tagName.toLowerCase()}${value.id ? `#${value.id}` : ""}>`;
    try {
      const text = JSON.stringify(value);
      return text === undefined ? String(value) : text;
    } catch {
      return String(value);
    }
  };
  const flushConsole = () => {
    consoleTimer = 0;
    const entries = consoleQueue;
    consoleQueue = [];
    if (entries.length) post({ op: "console", entries });
  };
  const captureConsole = (level, source, values) => {
    if (!automation) return;
    let text = "";
    try { text = values.map(describeArgument).join(" "); } catch { text = "[unprintable]"; }
    consoleQueue.push({ level, source, text: text.slice(0, 8000), time: Date.now() });
    if (consoleQueue.length >= 100) flushConsole();
    else if (!consoleTimer) consoleTimer = setTimeout(flushConsole, 50);
  };
  const hookConsole = () => {
    if (consoleHooked || typeof console !== "object" || !console) return;
    consoleHooked = true;
    for (const level of ["log", "info", "warn", "error", "debug"]) {
      const original = console[level];
      if (typeof original !== "function") continue;
      console[level] = function (...values) {
        captureConsole(level, "console", values);
        return original.apply(this, values);
      };
    }
    window.addEventListener?.("error", (event) => {
      // Opaque cross-origin errors carry no information.
      if (!event.error && event.message === "Script error.") return;
      const where = event.filename ? `(${event.filename}:${event.lineno}:${event.colno})` : "";
      captureConsole("error", "exception", [event.error ?? event.message, where].filter(Boolean));
    });
    window.addEventListener?.("unhandledrejection", (event) => {
      captureConsole("error", "rejection", ["Unhandled rejection:", event.reason]);
    });
  };
  const setAutomation = (enabled) => {
    automation = Boolean(enabled);
    if (automation) hookConsole();
  };
  if (config.automation === true || window.__DYNAPP_NATIVE_AUTOMATION__ === true) setAutomation(true);

  const deliver = (message) => {
    if (!message || typeof message !== "object") return;
    if (message.event === "automation") {
      setAutomation(message.enabled);
      return;
    }
    if (message.event === "result") {
      const pending = calls.get(message.rid);
      if (!pending) return;
      calls.delete(message.rid);
      if (message.error) pending.reject(new Error(String(message.error)));
      else pending.resolve(message.value);
      return;
    }
    if (message.event === "review") {
      const pending = reviews.get(message.rid);
      if (!pending) return;
      reviews.delete(message.rid);
      if (message.error) pending.reject(new Error(String(message.error)));
      else pending.resolve({ changed: Boolean(message.changed) });
      return;
    }
    if (message.event === "drop") {
      window.dispatchEvent(new CustomEvent("dynappnativedrop", {
        detail: { paths: Array.isArray(message.paths) ? message.paths.map(String) : [], x: Number(message.x), y: Number(message.y) },
      }));
      return;
    }
    const socket = sockets.get(message.sid);
    if (!socket) return;
    switch (message.event) {
      case "open":
        if (socket.readyState !== 0) return;
        socket.readyState = 1;
        socket.emit("open", { type: "open" });
        return;
      case "message":
        if (socket.readyState !== 1) return;
        if (config.platform === "macos" && typeof message.text === "string" && message.text.startsWith("DUB1:")) {
          try { if (deliverUDPBatch(socket, message.text)) return; } catch { /* Invalid Base64. */ }
          socket.invalidUDPBatches = (socket.invalidUDPBatches ?? 0) + 1;
          if (socket.invalidUDPBatches === 1) window.console?.warn?.("DynApp dropped an invalid native UDP batch");
          return;
        }
        socket.emit("message", { type: "message", data: typeof message.binary === "string" ? fromBase64(message.binary) : String(message.text ?? "") });
        return;
      case "error":
        socket.emit("error", { type: "error", error: new Error(String(message.error || "The DynApp agent connection failed")) });
        return;
      case "close": {
        sockets.delete(socket.sid);
        socket.readyState = 3;
        const code = Number(message.code) || 1006;
        socket.emit("close", { type: "close", code, reason: String(message.reason || ""), wasClean: code === 1000 });
        return;
      }
      default:
    }
  };

  // Release this page's agent connections when it goes away; otherwise they
  // stay open in the host until the app quits.
  window.addEventListener?.("pagehide", () => {
    for (const socket of sockets.values()) socket.close(1001, "Page unloaded");
    sockets.clear();
  });

  Object.defineProperty(window, "__dynappNativeHostDeliver", { value: deliver });
  if (androidChannel) {
    androidChannel.addEventListener("message", (event) => {
      try { deliver(JSON.parse(String(event.data))); } catch { /* malformed host frame */ }
    });
    installAndroidWebApis();
  }

  // Android's WebView has no Notification API and denies clipboard reads.
  // The host provides both with a per-app prompt, as a browser would.
  function installAndroidWebApis() {
    let notificationPermission = "default";
    class HostNotification {
      constructor(title, options = {}) {
        this.title = String(title ?? "");
        this.body = String(options?.body ?? "");
        this.tag = String(options?.tag ?? "");
        this.onclick = null;
        this.onclose = null;
        this.onerror = null;
        this.onshow = null;
        if (notificationPermission !== "granted") return;
        post({ op: "notify", title: this.title, body: this.body, tag: this.tag, silent: Boolean(options?.silent) });
      }
      static get permission() { return notificationPermission; }
      static requestPermission(callback) {
        return callHost("notificationPermission").then((value) => {
          notificationPermission = value === "granted" || value === "denied" ? value : "default";
          if (typeof callback === "function") callback(notificationPermission);
          return notificationPermission;
        });
      }
      close() {}
      addEventListener() {}
      removeEventListener() {}
    }
    Object.defineProperty(window, "Notification", { value: HostNotification, configurable: true, writable: true });
    void callHost("notificationPermission", { query: true }).then((value) => {
      if (value === "granted" || value === "denied") notificationPermission = value;
    }, () => {});
    installAudioOutputs();
    const clipboard = window.navigator?.clipboard;
    if (clipboard) {
      Object.defineProperty(clipboard, "readText", {
        value: () => callHost("clipboardReadText").then((value) => String(value ?? "")),
        configurable: true,
      });
      // WebView refuses writes; the host writes while the page still has a
      // user gesture, the same rule browsers apply.
      const nativeWrite = typeof clipboard.writeText === "function" ? clipboard.writeText.bind(clipboard) : null;
      Object.defineProperty(clipboard, "writeText", {
        value: async (text) => {
          const active = window.navigator?.userActivation?.isActive !== false;
          try {
            if (nativeWrite) return await nativeWrite(text);
          } catch (error) {
            if (!active) throw error;
          }
          if (!active) throw new DOMException("Clipboard writes need a user gesture", "NotAllowedError");
          await callHost("clipboardWriteText", { text: String(text ?? "") });
        },
        configurable: true,
      });
    }
  }
  // Android picks the earpiece for calls inside a WebView; Chrome picks the
  // loudspeaker. The host does what Chrome does and lists both routes as
  // audio outputs, so a page switches with the standard setSinkId().
  function installAudioOutputs() {
    const media = window.navigator?.mediaDevices;
    if (!media || typeof media.enumerateDevices !== "function") return;
    const hostIds = new Set();
    const listDevices = media.enumerateDevices.bind(media);
    Object.defineProperty(media, "enumerateDevices", {
      value: async () => {
        const devices = await listDevices();
        let outputs = [];
        try {
          // A host without routes never answers this op.
          outputs = await Promise.race([
            callHost("audioOutputs"),
            new Promise((resolve) => setTimeout(() => resolve([]), 1000)),
          ]);
        } catch { /* no routes to offer */ }
        if (!Array.isArray(outputs) || !outputs.length) return devices;
        const routes = outputs.map((output) => {
          const deviceId = `dynapp-${String(output.id)}`;
          hostIds.add(deviceId);
          const info = { deviceId, groupId: "dynapp-host", kind: "audiooutput", label: String(output.label || output.id) };
          return { ...info, toJSON: () => info };
        });
        // The host's routes replace the WebView's single "default" output.
        return [...devices.filter((device) => device.kind !== "audiooutput"), ...routes];
      },
      configurable: true,
    });
    const route = (owner) => {
      const nativeSet = owner?.prototype?.setSinkId;
      if (!owner?.prototype) return;
      Object.defineProperty(owner.prototype, "setSinkId", {
        value: function setSinkId(sinkId) {
          const id = typeof sinkId === "string" ? sinkId : "";
          if (hostIds.has(id)) return callHost("audioOutput", { id: id.slice("dynapp-".length) }).then(() => undefined);
          if (id === "") return callHost("audioOutput", { id: "" }).then(() => undefined);
          if (typeof nativeSet === "function") return nativeSet.call(this, sinkId);
          return Promise.reject(new DOMException("The requested audio output was not found", "NotFoundError"));
        },
        configurable: true,
        writable: true,
      });
    };
    route(window.AudioContext);
    route(window.HTMLMediaElement);
  }

  Object.defineProperty(window, "__DYNAPP_NATIVE_HOST__", {
    value: Object.freeze({
      version: config.version,
      platform: config.platform,
      storeId: config.storeId,
      origin: config.origin,
      // Only a host that implements window controls advertises them. Linux has
      // its own property so older runtimes retain the complete GTK header.
      ...(window.__DYNAPP_NATIVE_TITLEBAR__ === true ? {
        [config.platform === "linux" ? "linuxTitlebar" : "titlebar"]: Object.freeze({
          setEnabled: (enabled) => post({ op: "titlebar", enabled: Boolean(enabled) }),
          drag: () => post({ op: "titlebarDrag" }),
          toggleMaximize: () => post({ op: "titlebarZoom" }),
        }),
      } : {}),
      // Only updated Windows hosts register the additional-objects receiver.
      ...(config.platform === "windows" && window.__DYNAPP_WINDOWS_FILE_DROP__ === true
        && typeof window.chrome?.webview?.postMessageWithAdditionalObjects === "function" ? {
        resolveDroppedFiles: (files) => new Promise((resolve, reject) => {
          const rid = `d${pageId}-${++nextId}`;
          const timer = setTimeout(() => {
            calls.delete(rid);
            reject(new Error("Native file drop timed out"));
          }, 20000); // Allow the native host to reconnect after an agent restart.
          calls.set(rid, {
            resolve: (value) => { clearTimeout(timer); resolve(value); },
            reject: (error) => { clearTimeout(timer); reject(error); },
          });
          try {
            window.chrome.webview.postMessageWithAdditionalObjects(
              JSON.stringify({ dynappNativeHost: 1, op: "dropFiles", rid }), files);
          } catch (error) {
            calls.delete(rid);
            clearTimeout(timer);
            reject(error);
          }
        }),
      } : {}),
      openAgentSocket: () => new NativeAgentSocket(),
      reviewPermissions: () => new Promise((resolve, reject) => {
        const rid = `r${pageId}-${++nextId}`;
        reviews.set(rid, { resolve, reject });
        post({ op: "review", rid });
      }),
    }),
  });
})();
