# Contributing

## Development loop

```sh
go test ./...
go vet ./...
go build -o dynapp-shell-agent .
```

On Windows, build with CGo and a C++ toolchain to include the native OLE
clipboard provider. `CGO_ENABLED=0` keeps the older eager file clipboard
fallback. macOS tray, hotkeys, and ScreenCaptureKit need a CGO build.

Native tray/hotkey smoke test in a signed-in desktop session:

```sh
go build -o /tmp/dynapp-shell-agent .
node ./scripts/smoke-native-presentation.mjs /tmp/dynapp-shell-agent
```

Native macOS file-clipboard regression tests use a private pasteboard and
temporary files. They check deferred reads, progress, UI queue responsiveness,
repeat pastes, failed downloads, and clipboard replacement during a copy:

```sh
clang -fobjc-arc -framework AppKit scripts/test-file-promises-darwin.m -o /tmp/test-file-promises
/tmp/test-file-promises
```

Every push runs the Go tests. A successful push to `main` also patch-bumps
the latest `v*` tag and publishes signed binaries for macOS, Windows, and
Linux when the signing secrets below are set. Without them, CI stays green
and skips the publish. You can still run **Release** from the Actions tab,
or push a `v*.*.*` tag. Each release also uploads `.deb` packages, publishes
an apt repo and winget manifests to GitHub Pages, and updates
`Formula/dynapp-shell-agent.rb` plus `winget/`.

Each macOS, Linux and Windows target ships the official libjpeg-turbo
TurboJPEG library beside the agent (the only place `shellagent/imaging`
loads it from). `scripts/package-turbojpeg.sh` pins version 3.2.0 and the
SHA-256 of each upstream artifact. A release has, per target:

- `dynapp-shell-agent-<v>-<os>-<arch>[.exe]`: the bare binary, as before
- `dynapp-shell-agent-<v>-<os>-<arch>.tar.gz` (`.zip` on Windows): the
  agent, `libturbojpeg.dylib`/`libturbojpeg.so`/`turbojpeg.dll`,
  `licenses/libjpeg-turbo/` and `THIRD-PARTY-NOTICES.md`, used by Homebrew,
  winget, the `.deb` and the install scripts
- `dynapp-shell-agent-<v>-<os>-<arch>.<library>`: the library alone, which
  the self-updater installs and rolls back together with the binary

To check a target locally (macOS needs a signed or ad-hoc-signed agent and
library):

```sh
scripts/package-turbojpeg.sh darwin arm64 /tmp/tj
codesign --force --sign - --identifier com.amitbet.dynapp.shell-agent.turbojpeg /tmp/tj/libturbojpeg.dylib
go build -o /tmp/dynapp-shell-agent . && codesign --force --sign - /tmp/dynapp-shell-agent
scripts/package-release.sh /tmp/dynapp-shell-agent darwin arm64 0.0.0 /tmp/release /tmp/tj
scripts/verify-release-archive.sh /tmp/release/dynapp-shell-agent-0.0.0-darwin-arm64.tar.gz darwin arm64
```

Release signing uses these repository secrets:

- `RELEASE_SIGNING_KEY` — Ed25519 private key; every asset gets a `.sig`
- `MACOS_CODESIGN_P12_BASE64` / `MACOS_CODESIGN_P12_PASSWORD` — persistent
  `DynApp Local Signing` identity for macOS binaries; the TurboJPEG dylib is
  signed with it under `com.amitbet.dynapp.shell-agent.turbojpeg`

Do not commit tokens, keys, or personal paths.

## License

The repository owner has not yet chosen a license. Until a `LICENSE` file
exists, contributions are accepted on the understanding that they will be
licensed under whatever open-source license the owner selects.
