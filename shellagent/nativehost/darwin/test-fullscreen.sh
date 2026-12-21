#!/bin/sh
# Interactive macOS smoke test. Opens a temporary WKWebView on the current display.
set -eu
cd "$(dirname "$0")"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
sed '/^guard let settings = HostSettings.load()/,$d' main.swift > "$work/main.swift"
cat >> "$work/main.swift" <<'SWIFT'
let app = NSApplication.shared
app.setActivationPolicy(.regular)
let origin = URL(string: "https://fullscreen.test/")!
let host = HostController(settings: HostSettings(storeID: "test/fullscreen", origin: origin,
  startURL: origin, socketPath: "", appName: "Fullscreen test"))
let original = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 800, height: 600),
  styleMask: [.titled, .resizable, .closable], backing: .buffered, defer: false)
host.window = original
original.center()
original.makeKeyAndOrderFront(nil)
app.activate(ignoringOtherApps: true)
host.loadPage(bootstrap: "void 0", url: URL(string: "about:blank")!)
let view = host.webView!
view.loadHTMLString("""
  <body style="background:#21314a;color:white;text-align:center" onclick="
    document.documentElement.requestFullscreen({navigationUI:'hide'}).then(() => {
      if (document.fullscreenElement === document.documentElement) document.title = 'entered';
    })"><h2>Checking fullscreen and exit</h2></body>
  """, baseURL: origin)
func check(_ ok: Bool, _ message: String) {
  if !ok { print("FAIL: " + message); exit(1) }
}
DispatchQueue.main.asyncAfter(deadline: .now() + 1) {
  for type: NSEvent.EventType in [.leftMouseDown, .leftMouseUp] {
    original.sendEvent(NSEvent.mouseEvent(with: type, location: NSPoint(x: 400, y: 300),
      modifierFlags: [], timestamp: ProcessInfo.processInfo.systemUptime,
      windowNumber: original.windowNumber, context: nil, eventNumber: 1, clickCount: 1, pressure: 1)!)
  }
}
DispatchQueue.main.asyncAfter(deadline: .now() + 2) {
  check(view.title == "entered" && view.isInFullScreenMode, "root request failed")
  check(view.window?.styleMask == .borderless, "unexpected title bar")
  check(app.currentSystemPresentationOptions.isSuperset(of: [.hideMenuBar, .hideDock]), "system UI still enabled")
  view.evaluateJavaScript("document.exitFullscreen().then(() => { if (!document.fullscreenElement) document.title = 'exited'; }); void 0")
}
DispatchQueue.main.asyncAfter(deadline: .now() + 3) {
  check(view.title == "exited" && view.window === original && original.isKeyWindow, "window was not restored")
  check(!app.presentationOptions.contains(.hideMenuBar), "menu was not restored")
  print("Fullscreen presentation and exit passed")
  exit(0)
}
app.run()
SWIFT
xcrun swiftc "$work/main.swift" -o "$work/test"
"$work/test"
