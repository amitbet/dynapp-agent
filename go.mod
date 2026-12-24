module github.com/amitbet/dynapp-agent

go 1.25.0

require (
	github.com/Eyevinn/mp4ff v0.65.0
	github.com/Microsoft/go-winio v0.6.2
	github.com/aymanbagabas/go-pty v0.2.3
	github.com/ebitengine/purego v0.10.1
	github.com/fastschema/qjs v0.0.6
	github.com/fsnotify/fsnotify v1.9.0
	github.com/huin/goupnp v1.3.1
	github.com/jackpal/gateway v1.1.1
	github.com/jackpal/go-nat-pmp v1.1.0
	github.com/jchv/go-webview2 v0.0.0-20260205173254-56598839c808
	github.com/jlaffaye/ftp v0.2.0
	github.com/kardianos/service v1.2.4
	github.com/pion/ice/v4 v4.0.10
	github.com/pion/stun/v3 v3.0.0
	github.com/pion/webrtc/v4 v4.1.6
	github.com/pkg/sftp v1.13.9
	github.com/quic-go/quic-go v0.59.0
	github.com/quic-go/webtransport-go v0.10.0
	github.com/tetratelabs/wazero v1.12.1-0.20261207235831-403749ff39e0
	github.com/zalando/go-keyring v0.2.6
	golang.org/x/crypto v0.51.0
	golang.org/x/image v0.36.0
	golang.org/x/net v0.53.0
	golang.org/x/sys v0.44.0
	modernc.org/libc v1.73.4
	modernc.org/sqlite v1.53.0
	nhooyr.io/websocket v1.8.17
)

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
)

require (
	al.essio.dev/pkg/shellescape v1.5.1 // indirect
	github.com/amitbet/dynapp-agent/serverkit v0.0.0
	github.com/creack/pty v1.1.24 // indirect
	github.com/danieljoos/wincred v1.2.2 // indirect
	github.com/davecgh/go-spew v1.1.1 // indirect
	github.com/dunglas/httpsfv v1.1.0 // indirect
	github.com/godbus/dbus/v5 v5.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/hashicorp/errwrap v1.0.0 // indirect
	github.com/hashicorp/go-multierror v1.1.1 // indirect
	github.com/jchv/go-winloader v0.0.0-20250406163304-c1995be93bd1 // indirect
	github.com/kr/fs v0.1.0 // indirect
	github.com/pion/datachannel v1.5.10 // indirect
	github.com/pion/dtls/v3 v3.0.7 // indirect
	github.com/pion/interceptor v0.1.41 // indirect
	github.com/pion/logging v0.2.4 // indirect
	github.com/pion/mdns/v2 v2.0.7 // indirect
	github.com/pion/randutil v0.1.0 // indirect
	github.com/pion/rtcp v1.2.15 // indirect
	github.com/pion/rtp v1.8.23 // indirect
	github.com/pion/sctp v1.8.40 // indirect
	github.com/pion/sdp/v3 v3.0.16 // indirect
	github.com/pion/srtp/v3 v3.0.8 // indirect
	github.com/pion/transport/v3 v3.0.8 // indirect
	github.com/pion/turn/v4 v4.1.1 // indirect
	github.com/pmezard/go-difflib v1.0.0 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	github.com/stretchr/objx v0.5.2 // indirect
	github.com/stretchr/testify v1.11.1 // indirect
	github.com/u-root/u-root v0.16.0 // indirect
	github.com/wlynxg/anet v0.0.5 // indirect
	golang.org/x/sync v0.20.0 // indirect
	golang.org/x/text v0.37.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace github.com/amitbet/dynapp-agent/serverkit => ./serverkit

replace github.com/tetratelabs/wazero => github.com/amitbet/wazero v1.12.1-0.20261224224556-38c1c64a9f40
