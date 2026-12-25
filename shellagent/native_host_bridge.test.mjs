// Runs the native host page bridge in a fake page: node --test shellagent/
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";

const template = readFileSync(new URL("./native_host_bridge.js", import.meta.url), "utf8");
const origin = "https://amitbet-notes.dynapp.io";
// Objects made inside the vm context have that context's prototypes.
const plain = (value) => JSON.parse(JSON.stringify(value));

function page({ platform = "macos", pageOrigin = origin, top = true, nativeFileDrop = false, nativeTitlebar = false, additionalObjects = true, console: pageConsole } = {}) {
  const posted = [];
  const events = [];
  const listeners = {};
  const window = {
    addEventListener(type, listener) { (listeners[type] ??= []).push(listener); },
    location: { origin: pageOrigin },
    btoa, atob, setTimeout, clearTimeout,
    console: pageConsole,
    __DYNAPP_WINDOWS_FILE_DROP__: nativeFileDrop,
    CustomEvent: class CustomEvent { constructor(type, init) { this.type = type; this.detail = init?.detail; } },
    dispatchEvent(event) { events.push(event); },
    webkit: { messageHandlers: { dynappNativeHost: { postMessage: (message) => posted.push(message) } } },
    chrome: { webview: { postMessage: (message) => posted.push(JSON.parse(message)) } },
  };
  if (additionalObjects) window.chrome.webview.postMessageWithAdditionalObjects = (message, files) => {
    posted.push({ ...JSON.parse(message), files });
  };
  if (platform === "android") {
    const replyListeners = [];
    window.dynappNativeHost = {
      postMessage: (message) => posted.push(JSON.parse(message)),
      addEventListener: (type, listener) => { if (type === "message") replyListeners.push(listener); },
      reply: (message) => { for (const listener of replyListeners) listener({ data: JSON.stringify(message) }); },
    };
  }
  if (platform === "android") {
    window.DOMException = class DOMException extends Error { constructor(message, name) { super(message); this.name = name; } };
    window.navigator = {
      userActivation: { isActive: true },
      clipboard: { readText: async () => "", writeText: async () => { throw new Error("Write permission denied."); } },
      mediaDevices: {
        enumerateDevices: async () => [
          { deviceId: "mic1", kind: "audioinput", label: "Bottom" },
          { deviceId: "default", kind: "audiooutput", label: "" },
        ],
      },
    };
    window.AudioContext = class AudioContext {};
    window.HTMLMediaElement = class HTMLMediaElement {};
  }
  window.__DYNAPP_NATIVE_TITLEBAR__ = nativeTitlebar;
  window.window = window;
  window.top = top ? window : {};
  const config = JSON.stringify({ version: 1, platform, storeId: "amit-bet/notes", origin });
  vm.runInNewContext(template.replace("__DYNAPP_NATIVE_HOST_CONFIG__", config), window);
  const fire = (type) => { for (const listener of listeners[type] ?? []) listener({ type }); };
  return { window, posted, events, listeners, fire, host: window.__DYNAPP_NATIVE_HOST__, deliver: window.__dynappNativeHostDeliver };
}

test("the bridge installs only in the app's own top-level document", () => {
  assert.equal(page().host.storeId, "amit-bet/notes");
  assert.equal(page({ pageOrigin: "https://evil.example" }).host, undefined);
  assert.equal(page({ top: false }).host, undefined);
  const { host } = page();
  assert.equal(Object.isFrozen(host), true);
});

test("an agent socket opens, carries text and binary frames, and closes", () => {
  const { host, posted, deliver } = page();
  const socket = host.openAgentSocket();
  const opened = [];
  const received = [];
  let closed = null;
  socket.addEventListener("open", () => opened.push(true), { once: true });
  socket.addEventListener("message", (event) => received.push(event.data));
  socket.onclose = (event) => { closed = event; };
  assert.deepEqual(plain(posted[0]), { dynappNativeHost: 1, op: "open", sid: socket.sid });
  assert.throws(() => socket.send("too early"), /not open/);
  deliver({ sid: socket.sid, event: "open" });
  deliver({ sid: socket.sid, event: "open" });
  assert.equal(socket.readyState, 1);
  assert.equal(opened.length, 1);
  socket.send('{"type":"hello"}');
  socket.send(new Uint8Array([0, 1, 255]));
  assert.deepEqual(plain(posted[1]), { dynappNativeHost: 1, op: "send", sid: socket.sid, text: '{"type":"hello"}' });
  assert.equal(posted[2].binary, Buffer.from([0, 1, 255]).toString("base64"));
  deliver({ sid: socket.sid, event: "message", text: '{"type":"pong"}' });
  deliver({ sid: socket.sid, event: "message", binary: Buffer.from([7, 8]).toString("base64") });
  assert.equal(received[0], '{"type":"pong"}');
  assert.deepEqual([...new Uint8Array(received[1])], [7, 8]);
  deliver({ sid: socket.sid, event: "close", code: 1012, reason: "Permissions changed" });
  assert.equal(socket.readyState, 3);
  assert.equal(closed.code, 1012);
  assert.equal(closed.reason, "Permissions changed");
  deliver({ sid: socket.sid, event: "message", text: "late" });
  assert.equal(received.length, 2);
});

test("reviewPermissions resolves from the host answer", async () => {
  const { host, posted, deliver } = page();
  const pending = host.reviewPermissions();
  const request = posted.at(-1);
  assert.equal(request.op, "review");
  deliver({ rid: request.rid, event: "review", changed: true });
  assert.deepEqual(plain(await pending), { changed: true });
  const failed = host.reviewPermissions();
  deliver({ rid: posted.at(-1).rid, event: "review", error: "The DynApp agent is not running" });
  await assert.rejects(failed, /not running/);
});

test("host drops become dynappnativedrop events", () => {
  const { events, deliver } = page();
  deliver({ event: "drop", paths: ["/Users/me/a.txt"], x: 12, y: 34 });
  assert.equal(events[0].type, "dynappnativedrop");
  assert.deepEqual(plain(events[0].detail), { paths: ["/Users/me/a.txt"], x: 12, y: 34 });
});

test("the Windows bridge posts JSON strings through chrome.webview", () => {
  const { host, posted } = page({ platform: "windows" });
  const socket = host.openAgentSocket();
  assert.deepEqual(plain(posted[0]), { dynappNativeHost: 1, op: "open", sid: socket.sid });
});

test("socket ids differ between page loads so a reload cannot reuse the old page's connection", () => {
  const first = page().host.openAgentSocket();
  const second = page().host.openAgentSocket();
  assert.notEqual(first.sid, second.sid);
});

test("pagehide closes the page's open agent sockets", () => {
  const { host, posted, deliver, fire } = page();
  const open = host.openAgentSocket();
  const pending = host.openAgentSocket();
  const done = host.openAgentSocket();
  deliver({ sid: open.sid, event: "open" });
  deliver({ sid: done.sid, event: "close", code: 1000 });
  fire("pagehide");
  const closes = posted.filter((message) => message.op === "close").map((message) => message.sid);
  assert.deepEqual(closes.sort(), [open.sid, pending.sid].sort());
});

test("android posts strings to the injected host object and takes replies from it", () => {
  const { window, host, posted } = page({ platform: "android" });
  assert.equal(host.platform, "android");
  const socket = host.openAgentSocket();
  assert.deepEqual(plain(posted.at(-1)), { dynappNativeHost: 1, op: "open", sid: socket.sid });
  const received = [];
  socket.addEventListener("message", (event) => received.push(event.data));
  window.dynappNativeHost.reply({ sid: socket.sid, event: "open" });
  window.dynappNativeHost.reply({ sid: socket.sid, event: "message", text: "hi" });
  assert.equal(socket.readyState, 1);
  assert.deepEqual(received, ["hi"]);
});

test("android does not install the bridge without the origin-scoped host object", () => {
  const listeners = {};
  const window = { addEventListener(type, listener) { (listeners[type] ??= []).push(listener); }, location: { origin } };
  window.window = window;
  window.top = window;
  const config = JSON.stringify({ version: 1, platform: "android", storeId: "amit-bet/notes", origin });
  vm.runInNewContext(template.replace("__DYNAPP_NATIVE_HOST_CONFIG__", config), window);
  assert.equal(window.__DYNAPP_NATIVE_HOST__, undefined);
});

test("android provides Notification and clipboard reads through the host", async () => {
  const { window, posted } = page({ platform: "android" });
  const query = posted.find((message) => message.op === "notificationPermission");
  assert.equal(query.query, true);
  window.dynappNativeHost.reply({ rid: query.rid, event: "result", value: "default" });
  const permission = window.Notification.requestPermission();
  const ask = posted.at(-1);
  assert.equal(ask.op, "notificationPermission");
  assert.equal(ask.query, undefined);
  window.dynappNativeHost.reply({ rid: ask.rid, event: "result", value: "granted" });
  assert.equal(await permission, "granted");
  assert.equal(window.Notification.permission, "granted");
  new window.Notification("Done", { body: "Export finished", tag: "export" });
  assert.deepEqual(plain(posted.at(-1)), { dynappNativeHost: 1, op: "notify", title: "Done", body: "Export finished", tag: "export", silent: false });

  const text = window.navigator.clipboard.readText();
  const read = posted.at(-1);
  assert.equal(read.op, "clipboardReadText");
  window.dynappNativeHost.reply({ rid: read.rid, event: "result", error: "Clipboard access was not allowed" });
  await assert.rejects(text, /not allowed/);
});

test("android notifications stay silent until the host grants them", () => {
  const { window, posted } = page({ platform: "android" });
  new window.Notification("Early");
  assert.equal(posted.some((message) => message.op === "notify"), false);
});

test("android clipboard writes fall back to the host only during a user gesture", async () => {
  const { window, posted } = page({ platform: "android" });
  const write = window.navigator.clipboard.writeText("copied");
  await new Promise((resolve) => setTimeout(resolve, 0));
  const request = posted.at(-1);
  assert.equal(request.op, "clipboardWriteText");
  assert.equal(request.text, "copied");
  window.dynappNativeHost.reply({ rid: request.rid, event: "result", value: true });
  await write;
  window.navigator.userActivation.isActive = false;
  await assert.rejects(window.navigator.clipboard.writeText("sneaky"), /Write permission denied/);
  assert.equal(posted.filter((message) => message.op === "clipboardWriteText").length, 1);
});


test("android lists the host's speaker routes as audio outputs and switches them with setSinkId", async () => {
  const { window, posted } = page({ platform: "android" });
  const tick = () => new Promise((resolve) => setTimeout(resolve, 0));
  const listing = window.navigator.mediaDevices.enumerateDevices();
  await tick();
  const ask = posted.at(-1);
  assert.equal(ask.op, "audioOutputs");
  window.dynappNativeHost.reply({ rid: ask.rid, event: "result", value: [{ id: "speaker", label: "Speaker" }, { id: "earpiece", label: "Earpiece" }] });
  const devices = plain(await listing);
  assert.deepEqual(devices.map((device) => `${device.kind}:${device.deviceId}`), ["audioinput:mic1", "audiooutput:dynapp-speaker", "audiooutput:dynapp-earpiece"]);

  const switched = new window.AudioContext().setSinkId("dynapp-earpiece");
  const pick = posted.at(-1);
  assert.deepEqual({ op: pick.op, id: pick.id }, { op: "audioOutput", id: "earpiece" });
  window.dynappNativeHost.reply({ rid: pick.rid, event: "result", value: true });
  assert.equal(await switched, undefined);
  await assert.rejects(new window.HTMLMediaElement().setSinkId("someone-else"), /not found/);
});

test("android hosts without speaker routes leave the device list alone", async () => {
  const { window, posted } = page({ platform: "android" });
  const listing = window.navigator.mediaDevices.enumerateDevices();
  await new Promise((resolve) => setTimeout(resolve, 0));
  window.dynappNativeHost.reply({ rid: posted.at(-1).rid, event: "result", value: [] });
  assert.equal((await listing).filter((device) => device.kind === "audiooutput").length, 1);
});

test("Windows forwards dropped File objects to the host and resolves exact paths", async () => {
  const { host, posted, deliver } = page({ platform: "windows", nativeFileDrop: true });
  const files = [{ name: "same.mkv" }, { name: "same.mkv" }];
  const pending = host.resolveDroppedFiles(files);
  const request = posted.at(-1);
  assert.equal(request.op, "dropFiles");
  assert.equal(request.files, files);
  deliver({ rid: request.rid, event: "result", value: ["C:\\one\\same.mkv", "C:\\two\\same.mkv"] });
  assert.deepEqual(await pending, ["C:\\one\\same.mkv", "C:\\two\\same.mkv"]);
  const denied = host.resolveDroppedFiles(files);
  deliver({ rid: posted.at(-1).rid, event: "result", error: "drop.files permission is required" });
  await assert.rejects(denied, /permission is required/);
});

test("Windows file resolution requires both the updated host and WebView2 API", () => {
  assert.equal(page({ platform: "windows" }).host.resolveDroppedFiles, undefined);
  assert.equal(page({ platform: "windows", nativeFileDrop: true, additionalObjects: false }).host.resolveDroppedFiles, undefined);
  assert.equal(page().host.resolveDroppedFiles, undefined);
});


test("titlebar support is advertised by the installed host and sends narrow commands", () => {
  assert.equal(page().host.titlebar, undefined);
  for (const platform of ["windows", "macos"]) {
    const { host, posted } = page({ platform, nativeTitlebar: true });
    assert.equal(Object.isFrozen(host.titlebar), true);
    host.titlebar.setEnabled(true);
    host.titlebar.drag();
    host.titlebar.toggleMaximize();
    assert.deepEqual(posted.map(x => x.op), ["titlebar", "titlebarDrag", "titlebarZoom"]);
    assert.equal(posted[0].enabled, true);
  }
});

test("automation forwards console output only while it is enabled", async () => {
  const printed = [];
  const pageConsole = { log: (...values) => printed.push(values), warn() {}, error() {}, info() {}, debug() {} };
  const original = pageConsole.log;
  const { window, posted, listeners, deliver } = page({ console: pageConsole });
  assert.equal(window.console.log, original, "the console is untouched until automation is on");
  deliver({ event: "automation", enabled: true });
  window.console.log("hello", { a: 1 });
  for (const listener of listeners.error ?? []) listener({ message: "Script error.", error: null });
  const failure = new Error("boom");
  failure.stack = "f@https://amitbet-notes.dynapp.io/app.js:1:2";
  for (const listener of listeners.error ?? []) listener({ message: "boom", error: failure, filename: "app.js", lineno: 1, colno: 2 });
  await new Promise((resolve) => setTimeout(resolve, 80));
  assert.deepEqual(printed, [["hello", { a: 1 }]], "the page still sees its own console");
  const batches = posted.filter((message) => message.op === "console");
  assert.equal(batches.length, 1);
  const entries = plain(batches[0].entries);
  assert.equal(entries.length, 2, "opaque cross-origin errors are skipped");
  assert.deepEqual(entries.map(({ level, source, text }) => ({ level, source, text })), [
    { level: "log", source: "console", text: 'hello {"a":1}' },
    { level: "error", source: "exception", text: "Error: boom\nf@https://amitbet-notes.dynapp.io/app.js:1:2 (app.js:1:2)" },
  ]);
  deliver({ event: "automation", enabled: false });
  window.console.log("quiet");
  await new Promise((resolve) => setTimeout(resolve, 80));
  assert.equal(posted.filter((message) => message.op === "console").length, 1);
});

test("Mac v2 sockets opt in and deliver independent UDP records in order", () => {
  const { host, posted, deliver } = page();
  const socket = host.openAgentSocket();
  const sid = socket.sid;
  deliver({ sid, event: "open" });
  socket.send(JSON.stringify({ type: "hello", protocol: 2, id: "a" }));
  assert.deepEqual(JSON.parse(posted[1].text), { type: "hello", protocol: 2, id: "a", nativeUDPBatch: true });
  const received = [];
  socket.onmessage = event => received.push(event.data);
  const frame = n => Buffer.from([68, 70, 66, 49, 0, 0, 0, 2, 123, 125, n]);
  const record = n => Buffer.concat([Buffer.from([0, 0, 0, 11]), frame(n)]);
  const batch = (...parts) => deliver({ sid, event: "message", text: "DUB1:" + Buffer.concat(parts).toString("base64") });
  batch(record(1), record(2).subarray(0, 7));
  assert.equal(received.length, 0);
  assert.equal(socket.invalidUDPBatches, 1);
  batch(record(0), record(255));
  deliver({ sid, event: "message", text: "next" });
  assert.deepEqual(received.map(item => typeof item === "string" ? item : Buffer.from(item)), [frame(0), frame(255), "next"]);
  socket.onmessage = () => socket.close();
  batch(record(1), record(2));
  assert.equal(posted.filter(p => p.op === "close").length, 1);
});

test("Windows page bridge leaves v2 hello unchanged", () => {
  const { host, posted, deliver } = page({platform: "windows"});
  const socket = host.openAgentSocket();
  deliver({ sid: socket.sid, event: "open" });
  const hello = JSON.stringify({ type: "hello", protocol: 2 });
  socket.send(hello);
  assert.equal(posted.at(-1).text, hello);
});
