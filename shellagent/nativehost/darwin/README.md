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

When called from a user gesture in a windowed app, a root element request
with `navigationUI: "hide"` uses AppKit view fullscreen on the current
display. This avoids the menu and title bar that WebKit fullscreen Spaces
reveal on hover. Other elements and ordinary fullscreen requests use WebKit.

Provide a visible exit control that calls `document.exitFullscreen()`.
Control-Command-F also exits the borderless presentation. The bridge exposes
`document.fullscreenElement` and emits `fullscreenchange` during presentation.
WebKit's CSS `:fullscreen` pseudo-class does not apply to this native mode.

Run `./test-fullscreen.sh` in a logged-in Mac session. It briefly takes over
one display, checks the actual system presentation options and window style,
and verifies restoration after exit.
