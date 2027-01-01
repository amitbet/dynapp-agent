# DynApp Agent

Install this on a machine so [DynApps](https://dynapp.io) can use it. It runs
as a Windows service, a macOS LaunchAgent, or a Linux daemon. Hosted apps talk
to it for local files, network, processes, and other approved capabilities.
Without it an app still renders, but those local features stay off.

## Install

macOS or Linux:

```sh
curl -fsSL https://raw.githubusercontent.com/amitbet/dynapp-agent/main/scripts/install.sh | sh
```

That downloads the latest GitHub release into `/usr/local/bin`. Debian and Ubuntu use apt when it is present.
On Linux, run it from a terminal as your normal user. The installer uses
`sudo` for package installation and starts the agent as a systemd user
service. In Dyner, select **Check native apps** after setup. If you installed as root or without a
systemd user session, run `dynapp-shell-agent install && dynapp-shell-agent start`
from your Linux user session.
Native desktop apps on Linux run in `dynapp-app-host`, a separate binary.
With apt on a desktop (when `DISPLAY` or `WAYLAND_DISPLAY` is set) the script
installs the `dynapp-app-host` package too (`DYNAPP_APP_HOST=1` forces it,
`DYNAPP_APP_HOST=0` skips it). Otherwise the script installs only the agent,
and the agent downloads the host itself, with the same checksum and signature
checks as its own updates, the first time it sees a desktop session: next to
itself when it may write there, else in `~/.local/share/dynapp/bin`. Endpoint
protection treats a downloaded script that fetches further programs as a
dropper, so the script stays out of it. Headless machines never get the host
or GUI libraries.

macOS, Homebrew:

Trust the tap first. Homebrew 6 requires this for third-party taps.

```sh
brew tap amitbet/dynapp-agent https://github.com/amitbet/dynapp-agent
brew trust amitbet/dynapp-agent
brew install dynapp-shell-agent
```

Debian or Ubuntu, apt:

```sh
echo "deb [trusted=yes] https://amitbet.github.io/dynapp-agent/deb ./" | sudo tee /etc/apt/sources.list.d/dynapp-agent.list
sudo apt update
sudo apt install dynapp-shell-agent
# on a desktop, for native apps (pulls in GTK 3 and WebKitGTK 4.1):
sudo apt install dynapp-app-host
```

The package keeps itself current. The agent runs as your user and cannot
replace a binary dpkg owns, so `dynapp-agent-upgrade.timer` (root, at boot and
hourly) runs apt for `dynapp-shell-agent` and `dynapp-app-host` only, from
`/etc/apt/sources.list.d/dynapp-agent.list` (the package adds that file when it
was installed from a downloaded `.deb`). The running agent notices the new
binary within a minute and restarts into it, after open bridges close as with
any update. To upgrade right away, run
`sudo systemctl start dynapp-agent-upgrade.service`; `dynapp-shell-agent update`
prints that command when a newer release exists. Running native apps keep the
old app host until they are reopened.

Windows, PowerShell (elevated; installs into `C:\Program Files\DynApp` and the machine PATH):

```powershell
irm https://raw.githubusercontent.com/amitbet/dynapp-agent/main/scripts/install.ps1 | iex
```

Windows, PowerShell for the current user only (no Administrator, no machine
service, no SmartScreen prompt; installs into `%LOCALAPPDATA%\Programs\DynApp`
and starts at sign-in):

```powershell
irm https://raw.githubusercontent.com/amitbet/dynapp-agent/main/scripts/install-user.ps1 | iex
```

Native desktop apps are on by default. The older `install-native-apps.ps1`
wrapper still works and installs the same thing.

The per-user installers replace an existing machine service automatically
(one UAC prompt, via `scripts/remove-service.ps1`), because both would serve the
same local port.

To remove the per-user agent (no Administrator):

```powershell
irm https://raw.githubusercontent.com/amitbet/dynapp-agent/main/scripts/uninstall-user.ps1 | iex
```

It stops the agent and native app windows and removes the sign-in start, the
`dynapp://` handler, the PATH entry, the native-apps setting, native app
shortcuts, and the program files. Pairings, grants, and app data are kept; set
`$env:DYNAPP_REMOVE_DATA = '1'` first to delete them too. `uninstall.ps1` does
the same and then also removes a machine service if one is installed (one UAC
prompt).

Windows, winget (portable package `AmitBet.DynAppShellAgent`):

```powershell
irm https://raw.githubusercontent.com/amitbet/dynapp-agent/main/scripts/install-winget.ps1 | iex
```

From a clone, `winget install --manifest winget` uses the same files. Add `--scope machine` if you will register the Windows service. The package is not in the public winget community source, so `winget install AmitBet.DynAppShellAgent` without `--manifest` will not resolve.

Then start it as an OS service:

```sh
dynapp-shell-agent install
dynapp-shell-agent start
```

On Windows run those from an elevated prompt after the download.

The binary is still named `dynapp-shell-agent`. Apps keep using the existing
PWA Shell injectables; this process has no app UI. A loopback settings page
reuses Dyner's workspace and remote-environment panels.

Related repositories: [`amitbet/dynapp`](https://github.com/amitbet/dynapp)
(apps and PWA Shell) and [`amitbet/dyner`](https://github.com/amitbet/dyner)
(catalog and hosting).

## Layout

The binary is `package main` at the repository root (`go run .`). Protocol,
handshake, RPC, and settings stay in `shellagent`. Feature implementations sit
in subpackages so the orchestrator does not own filesystem, process, desktop,
and network details:

| Package | Role |
| --- | --- |
| `shellagent` | Server, handshake, RPC, settings, registration, LAN, relay, updater |
| `shellagent/fs` | Local files, zip, watch, desktop open/trash/terminal |
| `shellagent/proc` | Process and PTY set |
| `shellagent/rdp` | RDP bridge |
| `shellagent/connect` | HTTP `connect` allowlist |
| `shellagent/catalog` | Permission catalog |
| `shellagent/netfiles` | FTP/SFTP |
| `shellagent/assoc` | File associations and hosted-app open |
| `shellagent/desktop` | Tray, hotkeys, screen capture, native drop targets, file-promise, Chromium PWA |
| `shellagent/apphost` | Node runtime, source snapshots, runnable zips |
| `shellagent/hosted` | Hosted DynApp servers: install store, QuickJS and Wasm sandboxes, host APIs, loopback and public HTTP, media tools |
| `shellagent/imaging` | Image decode, orientation, resize and encode (pure Go, optional TurboJPEG) |
| `wasmserver/`, `wasmserver-rust/` | SDKs for hosted servers written in Go and Rust (Wasm ABI v1) |
| `internal/agentutil` | Shared argument and path helpers |

`main.go` imports `github.com/amitbet/dynapp-agent/shellagent`.
Release ldflags stamp `shellagent.AgentVersion` and `shellagent.AgentRepository`.

## Release

CI on `main` builds signed `dynapp-shell-agent` binaries for macOS, Windows,
and Linux (amd64 and arm64) and attaches them to a GitHub release when the
signing secrets are configured. Pull requests only run tests. Without those
secrets, `main` still runs tests and skips the publish.

A successful push to `main` patch-bumps the latest `v*` tag (first release is
`0.1.0`) and publishes:

- `darwin-amd64` / `darwin-arm64` (CGO, codesigned)
- `linux-amd64` / `linux-arm64`
- `windows-amd64` / `windows-arm64`
- `dynapp-app-host-<version>-linux-amd64` / `-linux-arm64`, the Linux native
  app host (CGO with GTK 3 and WebKitGTK 4.1, built on Ubuntu 22.04)

Each release also uploads `.deb` packages (`dynapp-shell-agent` and
`dynapp-app-host`), publishes an apt repo and winget
manifests to GitHub Pages, and updates `Formula/dynapp-shell-agent.rb` plus
`winget/`. You can still stamp a version yourself:

```sh
# from the Actions tab, or:
gh workflow run release
# or an explicit version:
git tag v0.1.0 && git push origin v0.1.0
```

## Run

### File clipboard on macOS

Remote clipboard files are downloaded when Finder pastes them. The agent
publishes local placeholder URLs and registers an `NSFilePresenter` for each
file. Finder's coordinated background copy waits for the completed contents;
the clipboard itself returns immediately, keeping Finder's file list responsive.
A native progress window shows downloaded bytes and percentage, even when the
hosted app is behind Finder. Closing that window hides it without cancelling
the transfer. Completed files remain available for repeated pastes until the
clipboard offer is replaced. Failed transfers remove the placeholder so Finder
cannot copy an empty or partially downloaded file.

Apps may publish macOS promises with `sizeUnknown: true`, then call
`clipboard.setPromiseSize` with the active promise ID and exact byte count
before finishing. The progress window stays indeterminate until that metadata
arrives. `clipboard.finishPromise` accepts an optional `{error: "message"}`
argument to fail a transfer and remove its partial file. Known-size promises
keep their existing behavior on all platforms.

Apps that read these URLs must use macOS file coordination to receive the
downloaded contents. A raw filesystem read does not trigger a download.

### Native file dragging on macOS

Apps with `drag.files` can start a native Finder drag with file promises. The
agent creates placeholder URLs under its temporary directory and asks the app
for each file only after another macOS app accepts the drop. Apps stream bytes
with the same size, chunk, status, and completion operations used by clipboard
promises. Cancelling the drag removes promises that never started.

### Agent listener

The agent starts a loopback HTTP/WebSocket endpoint on port 9011 for local PWA
services, plus a certificate-pinned WebTransport listener for direct LAN
access. Once enrolled, it also polls Dyner for short-lived browser ICE offers.
Successful off-LAN WebRTC sessions carry control, unordered UDP datagrams,
dedicated TCP/RDP streams, and large file streams directly.

The LAN listener starts QUIC packets at 1200 bytes, the protocol minimum, and
lets path MTU discovery grow them. Larger first packets do not fit 1280-byte
MTU links such as Tailscale once IP and UDP headers are added, which made
direct connections over those links time out.

A LAN listener on `0.0.0.0` binds one UDP socket per local IPv4 address,
rescanned every 15 seconds, rather than one wildcard socket. A wildcard socket
lets the OS pick each reply's source and route; when a VPN route covers the
machine's own subnet (a Tailscale peer advertises the home network and this
machine accepts routes), replies to LAN browsers leave through the tunnel
from the tunnel address, and browsers, which use connected UDP sockets, drop
them. A socket bound to the LAN address replies from that address, and
Windows' strong host model sends it out the interface that owns it. On macOS
and Linux the reply can still follow the VPN route.

The listener uses UDP on the agent port (9011 by default), so a host firewall
must allow it inbound. The agent settings page checks both problems while the
listener is in LAN mode (`networkPath` in `/api/settings/remote-environments`):

- **Firewall (Windows):** inbound rules for the agent executable or its UDP
  port. Dismissing Windows' "allow this app?" prompt creates a Block rule,
  and Block beats Allow. **Allow through the firewall**
  (`POST /api/settings/network/firewall`) shows the UAC prompt on that
  machine, disables the agent's inbound UDP Block rules, and adds one Allow
  rule, `DynApp agent LAN`, for the agent's UDP port from `LocalSubnet` and
  `100.64.0.0/10` on every profile.
- **Routes (Windows, macOS, Linux):** for each private local subnet, the
  interface the OS would route a neighbour through (`Find-NetRoute`,
  `route -n get`, `ip route get`). Another interface, usually Tailscale, is
  reported with `tailscale set --accept-routes=false` as the fix when this
  machine is on that network.

An `http.request` asked for `binaryReply` with `acceptEncoding: ["gzip"]` gets
large text, JSON, XML, JavaScript and SVG bodies gzipped (feature
`httpReplyGzip`), with `bodyEncoding: "gzip"` and the decoded size in
`bodyBytes`. Bodies under 1 KiB, already-encoded upstream responses,
compressed types and bodies that shrink by less than a tenth are sent as is.

The WSS relay is the fallback, and it is opened on demand rather than held
open: enabling relay only permits it. A browser that cannot reach this machine
directly posts to `/api/v1/remote-environments/:environment/relay-requests`,
the next five-second sync reports `relayRequested`, and the agent dials the
relay then. The socket closes again once no request has arrived and no session
has used it for 90 seconds, so an idle machine holds no relay connection.
The loopback endpoint also serves health, native launcher control, and settings.
Sign in to Dyner once from the agent's settings page. The running agent
automatically registers this hostname as an account environment and starts
syncing access grants. The default listener is loopback-only. Existing account
credentials also enroll the agent automatically at startup.
Dyner records access decisions for remote environments. Owners can approve
their own requests from a native app, and review requests from other people
under **Permissions** on dynapp.io.

```sh
go run .
```

Expose the same listener on the LAN with one flag or env var (no address
required). The default name is still this hostname:

```sh
dynapp-shell-agent --enable-lan
# or
DYNAPP_ENABLE_LAN=1 dynapp-shell-agent
```

Install, start, and stop it as an OS service:

```sh
dynapp-shell-agent install
dynapp-shell-agent start
dynapp-shell-agent stop
dynapp-shell-agent uninstall
```

Installation is a separate explicit action; development and tests never install
an OS service.

Optional overrides, all defaulted when omitted:

| Flag / env | Default |
| --- | --- |
| `--address` | `127.0.0.1:9011` |
| `--dyner-url`, `DYNER_BASE_URL`, `DYNAPP_DYNER_URL` | hosted Dyner (`https://dynapp.io`) |
| `--state-dir` | `~/Library/Application Support/DynApp/shell-agent` (macOS) |
| `--enable-lan`, `DYNAPP_ENABLE_LAN` | off (loopback only) |
| `--relay` | off |
| `--device-credential` | created automatically from the signed-in Dyner account |
| `DYNAPP_DYNER_TOKEN` | Electron `dyner/auth.json` if present |

Settings UI: `http://127.0.0.1:9011/settings`

On Windows the settings page suggests switching the listener to LAN when
every connected network is one Windows marks Private (or a domain network).
The agent reads this with `Get-NetConnectionProfile` (cached for 30 s) and
reports it as `network` in `GET /api/settings/remote-environments`. It never
switches on its own; a Public network suppresses the suggestion.

Runtime logs are appended to `logs/agent.log` beneath the state directory. An
interactive launch also mirrors them to stdout. If the default UDP/TCP port is
already occupied on a first no-argument launch, the agent selects an available
loopback port, persists it, and registers that endpoint with Dyner so the PWA
Shell can still present it as **This machine**.

## Native desktop apps

The agent can install a hosted DynApp as a native desktop app with its own
Dock or taskbar entry, window, and web storage
([contract](https://github.com/amitbet/dynapp/blob/main/docs/native-host.md)).
Dyner calls the authority-only `apps` RPC methods `nativeSupport`,
`listNative`, `installNative`, `uninstallNative`, and `launchNative`.
Native apps are on by default wherever the platform supports them;
`DYNAPP_NATIVE_APPS=0` in the agent's environment or `"nativeAppsDisabled": true`
in its config turns them off.

- **macOS:** each app is `~/Applications/DynApp/<Name>.app`, an ad-hoc signed
  bundle around the committed Swift host in `shellagent/nativehost/darwin/`.
  The host connects to `<stateDir>/native-host.sock`; the agent only accepts
  the host executable inside the bundle it installed, with the cdhash it
  recorded. Rebuild the host only for real changes (see its README): a new
  binary makes installed apps ask macOS for camera, microphone, and Local
  Network access again.
- **Windows:** each app gets Start menu and desktop shortcuts that run
  `dynapp-shell-agent.exe app --id <owner/slug>` in a WebView2 window with its
  own AppUserModelID. It needs the Microsoft Edge WebView2 Runtime. The
  [Windows test plan](docs/native-apps-windows-test.md) lists what to verify
  after host changes.
- **Linux:** each app gets a launcher entry
  `~/.local/share/applications/io.dynapp.app.<owner>.<slug>.desktop` that runs
  `dynapp-app-host`, a separate GTK 3 / WebKitGTK 4.1 binary
  (`cmd/dynapp-app-host`, `shellagent/linuxhost/`). The agent stays pure Go,
  so headless machines need no GUI libraries. Each app is its own
  `GtkApplication` whose ID is also the `.desktop` name, Wayland `app_id` and
  X11 `WM_CLASS`, so it gets its own dock entry and a second launch focuses
  the running window. The host connects to `<stateDir>/native-host.sock`; the
  agent checks `SO_PEERCRED` (same user) and `/proc/<pid>/exe` (the host
  binary). It needs a graphical session: a systemd user agent reads `DISPLAY`/`WAYLAND_DISPLAY` from
  `systemctl --user show-environment`. An agent started at login before the
  desktop is ready keeps retrying (2 s backoff, up to once a minute) and opens
  `native-host.sock` once the session appears; Dyner's native-app calls also
  open it on demand. Without a host, the agent downloads
  the signed release asset when it sees a desktop session; a host next to the
  agent or in `~/.local/share/dynapp/bin` is replaced with the matching
  release at agent start. apt updates the packaged one. `DYNAPP_APP_HOST=<path>`
  uses that host and turns the downloads off. The shared title bar reserves room for the GTK window
  buttons and menu. Native automation is not yet available on Linux.
  On an X11 desktop without a compositing manager (common over VNC), the
  host sets `WEBKIT_DISABLE_COMPOSITING_MODE=1` and
  `WEBKIT_DISABLE_DMABUF_RENDERER=1` before WebKit starts. WebKit's GPU path
  leaves stale pixels when another window uncovers a DynApp there. Software
  rendering has no WebGL. Set either variable yourself to override the choice.
  While `WEBKIT_DISABLE_DMABUF_RENDERER` is set, the host also turns off
  WebCodecs video (`VideoDecoder`): on WebKitGTK 2.54 the first decoder probe
  aborts the web process without the DMA-BUF renderer. After three
  web-process crashes within a minute the host stops reloading and shows a
  message; Reload tries again.

macOS bundle icons use the hosted maskable PNG and the macOS rounded icon
grid, keeping the glyph at its original size to match Chrome-installed PWAs.
Older hosts without a maskable PNG fall back to the ordinary PNG. Reinstall
an existing app from Dyner after updating the agent to refresh its icon.

Linux installs list the manifest's `launch.fileTypes` as `MimeType=` in the
app's `.desktop` entry, defining `application/x-dynapp-<owner>-<slug>-<ext>`
in `~/.local/share/mime/packages/` for extensions without a declared MIME
type. Like Windows, they never change the user's default apps. Web data lives
in `~/.local/share/dynapp/native/<owner>/<slug>/webkit` and stays after
uninstall; `host.log` sits beside it.

Test the Linux host on a desktop or under Xvfb:

```sh
CGO_ENABLED=1 go build -tags webkitgtk -o /tmp/dynapp-app-host ./cmd/dynapp-app-host
DYNAPP_APP_HOST=/tmp/dynapp-app-host DYNAPP_SHEET_SCREENSHOT=/tmp \
  dbus-run-session -- xvfb-run -a go test -tags nativee2e -run TestNativeLinux -v ./shellagent/
```

Windows installs register the manifest's `launch.fileTypes` in **Open with**
and **Settings > Apps > Default apps**, using per-user, owner-scoped ProgIDs
and the app's name and icon. Windows keeps the user's current defaults; choose
an app as default through Windows. File opens launch or focus the native app
and pass paths through the authenticated agent channel; `externalOpen.files`
must be granted. Reinstall an app after an agent update to refresh these
registrations. Uninstall removes its shortcuts and registrations while keeping
WebView2 data and other apps' associations.

The page bridge (`shellagent/native_host_bridge.js`) is served by the agent,
so bridge changes ship with agent releases and never rewrite app bundles.
Permissions an installed app has not been granted are asked in its own window
and can be reviewed from its **Permissions…** menu item; Dyner → Permissions
lists the same grants. On Windows, new requests and permission reviews use
one native checklist with risk levels and descriptions. Reviews preserve
existing selections; very-high-risk groups start unchecked in new requests.

The Windows native host reconnects its control channel after an agent restart
(and also on the next file drop or permissions request). This is independent of the PWA
Shell's reconnecting app sockets: the window stays open, startup files are not
replayed, and the agent authenticates the installed app again before accepting
new drops.

### Automation for coding agents

`dynapp-shell-agent native …` (and `dynapp-shell-agent native mcp` for MCP
clients such as Codex and Claude Code) lets a coding agent on this computer
drive an installed native app: run JavaScript in the page, read its console,
take screenshots, click and type with real input events, navigate and resize
the window. It is off for every app until the user allows it in the app's own
window, and it is reachable only through a user-only local socket. See
[docs/native-automation.md](docs/native-automation.md).

`go test -tags nativee2e -run 'TestNativeApp|TestNativePermissionSheet' ./shellagent/`
installs real bundles under a temporary home on macOS and drives them end to
end. `DYNAPP_PWA_SHELL_CONTENT=<dynapp>/apps/pwa-shell/content` adds a run
against the real PWA Shell runtime, and `DYNAPP_SHEET_SCREENSHOT=<dir>` saves
the permission sheet as a PNG.

## Starting from the browser (`dynapp://start`)

Release builds register the `dynapp://` URL scheme for the signed-in user
(macOS: a background launcher bundle in the state directory; Windows: HKCU, or
HKLM for the machine service). `dynapp-shell-agent open-url dynapp://start`
starts the installed agent when none answers on `127.0.0.1:9011`: the launchd
job on macOS, the service or a per-user `--background` agent on Windows. The
URL accepts no other action and grants nothing. Dyner opens it from its
**Start DynApp** button. Set `DYNAPP_REGISTER_URL_HANDLER=1` to register from a
development build.

## Windows updates without a helper copy

Windows releases use the GUI executable subsystem. Opening an associated
file, desktop shortcut, or `dynapp://` link never allocates a terminal window.
Command-line invocations attach to the parent terminal and preserve redirected
input/output. Development builds can use `go build -ldflags="-H=windowsgui"`
to exercise the same startup behavior.
PowerShell scripts should pipe GUI executable calls to `Out-Host` (display)
or `Out-String` (capture) so PowerShell waits for completion; the installers
already do this.

Behavior-based antivirus (for example Bitdefender Advanced Threat Defense)
blocks an unsigned service that starts an unsigned copy of itself, which is
what the original update helper does. Windows agents now avoid that:

- The machine service sets its own recovery actions (restart after 5 s, 5 s,
  then 60 s; also for non-crash failures) at every start. When Windows confirms
  them, an update renames the running `.exe`, moves the new one into place, and
  exits with a failure code so the Service Control Manager restarts the
  service from the new file.
- A per-user agent replaces itself the same way and starts the installed
  `.exe` again.
- Without confirmed recovery actions the original helper route is used. A
  helper that exits within 5 seconds of starting (blocked) cancels the update
  and the agent keeps serving.
- An update that did not complete is not retried for 12 hours
  (`update-attempt.json` in the state directory).

## Linux Chromium PWA shortcuts

On container/webtop desktops, Chromium writes PWA `.desktop` files without
`--no-sandbox`, so the shortcut exits immediately. When the agent is running
inside a container it watches `~/Desktop` and
`~/.local/share/applications` and inserts `--no-sandbox` into those `Exec=`
lines.

## Tray and global shortcuts

The hosted PWA Shell exposes `appShell.tray` and `appShell.globalShortcut`
through the local agent. Apps declare `tray.manage` and `globalShortcut` in
`backendPermissions`; the agent enforces the approved grant before launching
a helper or handling a command.

Each authenticated app connection owns a native helper, tray icon, and up to
64 hotkeys. Windows service installs launch the helper in the active WTS user
session using that user's token and environment. Interactive Windows launches
use the current session. macOS uses the existing per-user LaunchAgent and
requires a CGO build with AppKit and Carbon. A root LaunchDaemon is not a
supported macOS UI host. Linux and macOS builds with CGO disabled omit these
capabilities from their advertised list.

Coding-agent CLIs (`codex`, `claude`) run the same way. The Windows service
detects them, checks their sign-in, and starts sessions with the active
user's token and environment, resolving the CLI from that user's PATH. Session
workspaces live under the user's `%LOCALAPPDATA%\DynApp\agent-workspaces`.
As LocalSystem they would see the machine PATH (often an older npm install),
SYSTEM's profile, and no sign-in.

The helper runs the same binary in a private mode. Its loopback connection
uses a random single-use credential delivered through the child environment,
not its command line. It cannot invoke privileged agent operations. Normal
disconnect, permission revocation, shutdown, and parent failure close the
channel and remove native resources. Apps re-register after reconnecting.
Multiple app windows have separate helpers, matching the Electron contract;
the OS rejects conflicting exclusive hotkeys.

Apps declaring `drop.files` can register a DOM-aligned native drop target
through the PWA Shell. The helper accepts `dropTarget.arm` bounds for a
short-lived, non-activating overlay and emits exact paths from AppKit file URLs
on macOS or `CF_HDROP` on Windows. It hides on drop, drag exit, disarm, lease
expiry, or app disconnect. The target is local-only because browser screen
coordinates do not map to a remote desktop. Linux builds do not advertise the
capability.

Menus support normal items, separators, checkboxes, radio groups, and nested
submenus. Menus are limited to 128 items and five submenu levels. Icons use
the generic DynApp symbol. `setTitle` displays text on macOS and is a no-op on
Windows. `displayBalloon` uses a Windows balloon or a macOS notification,
subject to the user's notification settings. macOS notification text is
passed as arguments to the system notification command.

Run the native lifecycle smoke test in a signed-in desktop session:

```sh
go build -o /tmp/dynapp-shell-agent .
node ./scripts/smoke-native-presentation.mjs /tmp/dynapp-shell-agent
```

This creates temporary tray icons, checks real OS hotkey conflicts across two
helper processes, and verifies that disconnect releases the registrations.
Windows service-to-user launch still needs verification on a Windows service
install; cross-compilation alone cannot exercise the WTS hand-off.

## Desktop screenshots

Hosted apps declare `screen.capture` and call `appShell.screen.listDisplays()`
or `appShell.screen.capture({ displayId, region })`. The helper captures PNG
bytes on the interactive desktop: ScreenCaptureKit on macOS 14+ (with Screen
Recording permission) and GDI on Windows. Captures are capped at 32 megapixels
and 8 MiB encoded. Region coordinates are device pixels inside the selected
display. Linux and macOS builds with CGO disabled omit this capability.

## Browser sessions

Hosted apps declare `browser.session` and call `appShell.browser.open()` to
browse from this machine: a headless Chrome, Chromium, Edge or Brave loads
pages here and the app shows its screen and sends input. Each app gets its own
profile under the agent state directory. See
[docs/browser-sessions.md](docs/browser-sessions.md).

## Self-updates

Release builds poll this GitHub repository at startup and once per hour. They
select the binary for the current OS and CPU, download it into the agent state
directory, and verify the release's SHA-256 sidecar before using it.

To update now instead of waiting for the hourly check, run:

```sh
dynapp-shell-agent --update          # or: dynapp-shell-agent update
dynapp-shell-agent --update --force  # close open bridges instead of waiting
```

It asks the agent running on `--address` (default `127.0.0.1:9011`) to check
GitHub, prints whether it is up to date, and otherwise waits until the new
version answers on `/healthz`. It works the same for service, per-user, and
LaunchAgent installs, and skips the backoff after an unfinished attempt.

Like the hourly check, a requested update waits for open TCP, UDP and RDP
bridges (remote sessions, port forwards) to close, for up to 2 hours, because
they live inside the agent process. The command says when it is waiting, how
many bridges are open, and when the update applies anyway. `--force` closes
them and applies the update now, and also ends a wait that is already running.

The request is `POST /api/settings/update` with a JSON body (`{"force": true}`
to force), under the same loopback, Origin and CSRF rules as the other
settings endpoints. `GET /api/settings/update` reports `updating`,
`activeBridges`, `waitingForBridges` and `bridgeWaitUntil`. Agents older
than 0.1.72 do not have it; restart those and they update at startup.

The macOS release binaries are signed with the persistent `DynApp Local
Signing` identity and carry the stable identifier
`com.amitbet.dynapp.shell-agent`. The updater verifies that signature before it
stages the update. Keep the signing `.p12` backed up. Replacing it creates a new
macOS code requirement and can make previously granted permissions appear lost.

The agent counts TCP, UDP, and RDP bridges across local and relay sessions. It
does not replace itself while any bridge is active, for up to two hours after
the update is staged. After that it proceeds even if bridges remain. Once it
decides to replace itself, it rejects new bridge opens and stops the listener.
A service install then starts a detached helper: that helper stops/unloads the
job so KeepAlive cannot respawn the old binary, replaces the installed file
(following Homebrew symlinks into the keg), and starts the new service.
Interactive Unix builds exec the new binary in the same process instead.

Development builds do not poll because they carry the `dev` version. Use
`--no-self-update` to disable checks for a release build, or
`--update-repository owner/repository` to point at another GitHub repository.

Foreground agents on macOS/Linux and per-user Windows agents stay alive after
the HTTP listener closes until the updater has replaced the executable and
execed or started its replacement.
Service installations with recovery configured replace the file before exiting
so Windows can restart them. The macOS service helper still starts before
shutdown and takes care of unloading, replacement, and reloading.
Older foreground/per-user agents affected by the shutdown race may need a one-time manual
upgrade: the broken updater can exit before it installs its own fix. Update
failures and retry backoff are recorded in `logs/agent.log` in the state directory.

`enroll` and `configure-lan` remain available for scripted setups. They are not
required for the default path above.

Installing the service with LAN mode or Internet access enabled also
provisions the inbound firewall permission for the agent. Windows allows
inbound UDP to the agent executable on every port and network profile, since
the QUIC listener and ICE hole punching both answer on UDP, and refreshes the
rule at each service start so a machine that enabled LAN mode after install
is covered. macOS adds the signed executable to Application Firewall.
Uninstalling removes the rule when the platform supports it. Loopback-only
installs do not change firewall settings.

## Hosted DynApp servers

The agent can install and run **hosted DynApp servers**: store packages whose
`app.json` has a `server` block and whose code is one open JavaScript file
or, with `"runtime": "wasm"`, one WASI preview 1 WebAssembly module (write
those in Go with [`wasmserver`](wasmserver/) or in Rust with
[`wasmserver-rust`](wasmserver-rust/)). Each runs in its own sandbox on
wazero (JavaScript through `github.com/fastschema/qjs`; 128 MB by default,
up to 1024 MB with `server.memoryMB`, one call at a time) and listens on a stable loopback port
(9100–9199) as a regular Phase 3a DynApp-aware server: serverkit descriptor
and challenge, server-scoped tokens, `servers.list/verify`, mesh and relay
access all work unchanged. The agent records each running server in its
discovery registry with source `"hosted"`.

Installs live in `<stateDir>/hosted-servers/<owner>/<app>/` (`install.json`,
`code/`, `data/`, `config.json`, `logs/server.log`). Enabled installs start
with the agent and stop with it. Servers update to Dyner's latest revision
on their own unless their auto-update setting is off or the revision
expands permissions. Expanded permissions require a manual update. Management is RPC service `hostedServers`
(`list`, `install`, `update`, `uninstall`, `start`, `stop`, `restart`,
`setEnabled`, `setAutoUpdate`, `logs`, `getConfig`, `setConfig`, `status`), gated by the
very-high permission `servers.manage` and never available to shared (scoped)
sockets.

With `server.jobs`, short background batches can schedule their next run.
HTTPS downloads share the app download writer and use private blob storage,
the server's destination list and its quota. Assistant skills scope tools.
Servers can resolve user-owned images, request structured answers and
validate results. An additional `server.agent.submit` grant lets authenticated
POST handlers queue a turn for the caller.

Every server gets `host.crypto` without a permission: SHA-256, HMAC-SHA256,
PBKDF2-SHA256 or -SHA512 (100 000–2 000 000 iterations), AES-256-GCM, P-256 ECIES
`seal`/`open` with `sealKeyPair`, and `timingSafeEqual`, all on base64
values of at most 1 MiB. Crypto time does not count against the 10 s
JavaScript budget. Request handlers see `ctx.user.authTime` and
`ctx.user.amr` when the caller's identity token carries Dyner's step-up
`auth_time`/`amr` claims (`serverkit.Identity.AuthTime`/`AMR` for Go
servers).

From 0.1.138 a server can also open a public HTTP listener for clients it
authenticates itself (`server.http`, optionally on the LAN, with
WebSockets), serve static web assets from zip archives (`server.assets`),
read owner-chosen folders (`server.files`), run host ffprobe/ffmpeg
including progressive and HLS transcodes (`server.media`), resize images
on the host (`image.resize`, with an optional bundled TurboJPEG), and
return file, blob, asset or transcode bodies that the agent streams with
Range support. WebSocket paths in `server.websocket` also upgrade on the
DynApp-token listener, and browser apps reach them through their agent
connection with `appShell.servers.websocket` (`servers.websocketOpen`,
`websocketSend`, `websocketClose`, relayed as `rpc-event` frames).

For native fragmented MP4 playback, call `media.remuxPlan` with a transcode
body using `output: "hls-remux"`, container and segment format `mp4`, both
codecs `copy`, and explicit, distinct zero-based video and audio stream
indexes from the probe. This requires the same file grants and
`server.media` transcode permission as HLS. Use the returned
durations in seconds for the playlist and the same body with segment index
-1 for initialization or a zero-based media index for streaming. The agent
indexes two-track AVC/AAC MP4 (video 0, audio 1) and Matroska with
selected AVC or HEVC Main/Main 10 video and AAC-LC audio, including 5.1.
Matroska preserves the selected tracks and skips other audio, video and
subtitle tracks. Check player codec and channel support before requesting
copy, and deliver compatible subtitles separately. Matroska supports
fixed, Xiph and EBML AAC lacing, with a two-second indexing budget,
600,000 selected packets and a 24 MiB/60 second limit per fragment.
HEVC clean random access (CRA) cuts retain leading pictures in decode
order for continuous playback. Playlist and audio boundaries follow CRA
presentation times. Players can skip leading pictures on random access.
Files with ambiguous timing or changing video parameters fall back.

During library scans, `media.indexKeyframes` accepts `{files: [{path, size, modified}]}`
in batches of up to 128. The JavaScript helper takes the files array directly.
Size in bytes and modification time in Unix milliseconds are deduplication hints.
The call returns the newly queued count. One background worker per server
opens authorized files and writes versioned indexes under its private data
directory. Existing `server.files` and `server.media` transcode grants apply.
Playback checks file identity, size, mtime, stream indexes and the checksum.
The cache holds keyframe clocks and, for supported MKV tracks, sample offsets
for native fragment cuts. The default track pair is precomputed. Other
pairs retain live planning. Old entries are pruned near 2 GiB. A timeout
during live planning also queues a background retry for the next play.

For audio conversion, request `hls-audio` from the same planner with
the selected video stream copied (stream 0 for MP4) and an explicit
audio stream encoded as AAC. The agent cuts at source keyframes and
seeks using that index. This path uses
the existing FFmpeg job lifecycle. If planning fails, select the ordinary
encoder before issuing the playlist.

Real-time servers can declare `server.tick` (`{hz}` 1–60) for a fixed-rate
`onTick` hook that drops late ticks and can pause until the next request or
WebSocket event, exchange binary WebSocket frames (base64 on the wire) and
fan one frame out with `ws.sendMany`, and raise their memory limit with
`server.memoryMB` (128–1024). Wasm modules may use exception handling
(C++ built with wasi-sdk `-fwasm-exceptions`). Capability names:
`server.tick`, `ws.binary`. See "Real-time servers" in
[docs/hosted-servers.md](docs/hosted-servers.md).

### Running a server package locally (`hosted-dev`)

`cmd/hosted-dev` installs and runs one server package from a local
directory through the same `shellagent/hosted` code path the agent uses
(manifest validation, compatibility check, install layout, Wasm/QuickJS
sandbox, host ops, `server.assets`, the loopback serverkit listener and the
`server.http` public listener), without Dyner or a running agent:

```sh
go run ./cmd/hosted-dev -package ../my-server -state /tmp/my-server-state \
  -config mediaFolders=/srv/media -config ffmpegPath=/usr/bin/ffmpeg [-lan]
```

- `-package` is a directory with `app.json` and `content/` (the entry file
  and `server.assets` archives). The store id is `updates.storeId`, else
  `local/<id>`.
- Installing grants every permission the manifest declares (printed at
  start), as an owner-approved install does. `-config key=value` (repeatable)
  sets owner configuration, including the owner-only `paths` folder grants
  (comma-separated or repeated) and `ffmpegPath`. A grant matches the path
  spelling the server uses or its resolved real path: on macOS, grant
  `/tmp/media` if clients will type `/tmp/media` (it resolves to
  `/private/tmp/media`).
- `-state` defaults to a new temporary directory. Running again with the
  same `-state` reinstalls over the previous install and keeps `data/`, the
  ports and the configuration.
- It prints the loopback serverkit port and the public port, streams the
  server log to stdout, logs every sandbox call slower than `-slow`
  (default 2 s; request, hook and isolated-jobs calls) and prints the
  request runtime's memory and request counters every `-stats` interval.
  `-lan` also binds the public listener on LAN addresses for packages with
  `server.http.lan`. `-agent-version` defaults to the package's
  `minAgentVersion`; `-port-low`/`-port-high` pick the loopback range
  (default 19100–19199, away from an installed agent's 9100–9199).
- Ctrl-C stops the server, its jobs, WebSockets and any ffmpeg processes.

The installed agent is not involved: use a separate `-state` directory, never
the agent's own state directory.

See [docs/hosted-servers.md](docs/hosted-servers.md) for the sandbox API,
the sealed-value format, limits, the HTTP surface and the extension points for secret scanning and the
agent-based assistant.

## Verified contract

The Go integration test executes the protocol that the PWA client uses:

- local `hello` authentication and local-environment descriptor;
- remote-environment protocol v2 negotiation, with a v1 compatibility path;
- filesystem `home`, `roots`, `list`, `stat`, text/base64/chunk reads and
  writes, `mkdir`, `copy`, `move`, `remove`, trash, open/open-with, ZIP,
  recursive watch snapshots, `dirSize`, and `diskUsage`;
- collected and managed streaming process lifecycle, stdin, signals, and exit;
- capability-gated TCP and specialized RDP bridges, including a modern-first
  TLS 1.0/RSA-CBC and TLS-security fallback for legacy Windows RDP hosts;
- LAN UDP bridges over QUIC datagrams, raw TCP/RDP bridge streams, and
  independent streams for large filesystem chunks;
- rejection of a non-local handshake.

Run it with:

```sh
go test ./...
go vet ./...
go build -o dynapp-shell-agent .
```

On Windows, build with CGo and a C++ toolchain enabled to include the native
OLE clipboard provider. A `CGO_ENABLED=0` build keeps the older eager file
clipboard fallback.

The sibling DynApp repository still runs `tests/go-shell-agent-compat.test.mjs`:
it starts this agent and exercises it through the JavaScript PWA client. That
is the cross-runtime parity test for the implemented transport.

## Parity status

The reusable privileged providers used by current hosted apps are implemented:

| Service family | Status |
| --- | --- |
| Local environment filesystem and `execFile` protocol | Implemented and integration-tested |
| Protocol v2 direct access over authenticated LAN WebTransport | Implemented and integration-tested |
| Local `net.tcp.connect` bridge protocol | Implemented and integration-tested |
| Browser sessions (`browser.session`) | Implemented and tested against real Chrome |
| Native binary remote frames / binary write frames | Implemented and integration-tested |
| Pairing-bound browser keys, TLS/WebTransport reliable streams, origin binding, and revocation | Implemented and integration-tested |
| LAN QUIC datagrams, raw bridge streams, and separate large-file streams | Implemented and integration-tested |
| Dyner credential storage and non-interactive enrollment | Implemented and tested |
| Dyner device-authenticated relay-ticket retrieval | Implemented and tested |
| Account relay WebSocket lifecycle, paired-browser session isolation, and E2EE | Implemented and integration-tested |
| Browser-to-agent off-LAN WebRTC/ICE with datagrams, raw streams, and WSS fallback | Implemented and integration-tested |
| Workspace persistence/sync and app updates | PWA/Dyner-owned and already tested outside the agent |
| Managed streaming processes (`stdin`, stdout/stderr events, signal/close) | Implemented and integration-tested |
| Codex and Claude agent sessions with app MCP tools | Implemented and fixture-tested |
| Secrets, file search, calendar, HTTP, FTP/SFTP, durable sessions, system services | Implemented and focused-tested. HTTP fetches require the app's declared `connect` origins or path prefixes. |
| OS file-association launcher fallback and queued delivery | Implemented and focused-tested |
| Local app drafts, DyMaker handoff, and loopback live preview | Implemented and focused-tested. First Edit installs Node.js LTS into the agent state directory when the machine has no `node`/`npm`. |
| Agent-backed lazy clipboard promises, including explicit destination requests from hosted apps | Implemented and focused-tested; Windows uses an OLE `IDataObject` with streamed `FileContents` |
| Window/tray/global-shortcut/screen-capture presentation | Tray, hotkeys, and PNG screenshots on Windows/macOS; Electron `window.manage` retained |

Browser-native outbound file drag cannot be reproduced by a headless process;
`startDrag()` remains a feature probe returning `false`, and Commander uses its
existing download fallback.

On macOS, native installs register `launch.fileTypes` from the app manifest.
Finder and **Open With** launches are delivered to the hosted app through
`appShell.takeExternalOpenData` / `onExternalOpen`, including files received
before the page loads. The authenticated host queues paths only for its own
installed app and only when `externalOpen.files` is granted. After an agent
update that changes the macOS host, reinstall the native app from Dyner to
refresh its bundle and document declarations; its web data is retained.

For local macOS UDP bridges, the agent-served page script opts into
`nativeUDPBatch` in its protocol 2 hello. The agent sends a `DUB1:` text
record containing one Base64 string of length-prefixed binary messages
(32-bit big-endian lengths). It flushes after 2 ms, 32 packets, 96 KiB,
or before the next non-batched message. The existing launcher forwards text
unchanged. The page emits a separate binary message for each packet in order.
Older page scripts continue receiving individual messages. Quit and reopen
the app after updating the agent to load the new script.

Windows native app hosts resolve dropped files through WebView2's native File
objects, gated by the app's `drop.files` grant. This avoids the browser drop
overlay and filename lookup. Restart native app windows after an agent update
to use the updated host. Pipe-based command helpers (including FFmpeg) run
without allocating console windows; PTY and explicit terminal launches retain
their existing behavior.

HTTP proxy request bodies are capped at 10 MiB. The `httpBinaryBody` hello feature
advertises raw HTTP uploads through binary RPC frames: pass the bytes as the
frame body and omit the HTTP options `body` field. Text bodies remain supported.
The request timeout remains capped at 60 seconds; destination allowlists are enforced on every redirect hop.
