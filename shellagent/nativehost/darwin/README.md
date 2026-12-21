# macOS app host

`main.swift` is the window process copied into every natively installed
DynApp bundle (`~/Applications/DynApp/<Name>.app`). The agent embeds the
committed universal binary `dynapp-app-host` and writes it into each bundle.

Run `./build.sh` after changing `main.swift` and commit the new binary. The
build is reproducible, so an unchanged source produces identical bytes.

Rebuilding is not free. macOS ties camera, microphone, and Local Network
grants of the ad-hoc signed bundles to the binary's bytes, so a new binary
makes installed apps ask for those again once the agent rewrites them. Keep
behavior that may change often in the agent: the page bridge script
(`../../native_host_bridge.js`) and every capability are served by the agent at
runtime and need no host rebuild.

CI compiles the host on the macOS runner and uploads `native-macos-host` for
source validation. For an intentional host change made from another platform,
commit that artifact as `dynapp-app-host` before cutting the agent release.
Release builds continue to embed the committed bytes; a routine CI build does
not change them.

Existing bundles keep their launcher and signature through agent updates and
ordinary app launches. To get a required host update, quit the affected app
and install it again through Dyner. Replacing a bundle can also prompt for the
app's existing WebCrypto key in Keychain.

## Fullscreen navigation on macOS

A main-frame call to `requestFullscreen({navigationUI: "hide"})` requests
hidden menu bar and Dock while WebKit is fullscreen. Supply a visible way
to call `document.exitFullscreen()`. WebKit still owns entry and exit.
The host leaves ordinary fullscreen requests and the green window button
alone. The setting applies to the foreground app only.

For a local check, enter fullscreen from a windowed app on a test Mac.
Compare a default request with a request using `navigationUI: "hide"`.
After the Space transition, the former should use AppKit's auto-hide flags
and the latter should have both `.hideMenuBar` and `.hideDock`. Check the
top edge and Dock edge, then exit using the app control. Repeat with the
keyboard exit and reload. Confirm the original presentation is restored
and that switching apps still works.
