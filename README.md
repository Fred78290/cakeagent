# cakeagent
[![Build](https://github.com/Fred78290/cakeagent/actions/workflows/linux.yaml/badge.svg)](https://github.com/Fred78290/cakeagent/actions/workflows/linux.yaml)
[![Publish Wiki](https://github.com/Fred78290/cakeagent/actions/workflows/publish-wiki.yaml/badge.svg)](https://github.com/Fred78290/cakeagent/actions/workflows/publish-wiki.yaml)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL%20v3-blue.svg)](LICENSE)

**cakeagent** is a lightweight gRPC agent that runs *inside* a virtual machine and exposes guest-management operations to the outside world: system telemetry, command execution, an interactive shell/TTY, VirtioFS mounting, disk resizing, graceful shutdown, and TCP/UDP network tunneling / port-forwarding.

It is the guest-side counterpart installed and driven by the [Caker](https://github.com/Fred78290/caker) project, which uses it to remotely control and introspect the VMs it manages — but the gRPC contract is generic enough to be used by any host-side client, and a reference client (`testagent`) is included.

Documentation: see the [wiki](https://github.com/Fred78290/cakeagent/wiki) (sources in [`wiki/`](wiki), French and English).

## How it works

```mermaid
flowchart LR
    Host["Host process\n(Caker, testagent, ...)"]
    Agent["cakeagent serve\n(in guest)"]
    Host -- "gRPC calls\n(TLS/mTLS or insecure)" --> Agent
    Agent -- "streaming responses\n(shell, tunnel, events)" --> Host
    Host <-. "vsock / virtio-serial / tcp / unix" .-> Agent
```

- The agent binds a **gRPC server** inside the guest and the host connects to it over one of several transports (see [Transports](#transports--addressing)).
- Every RPC is defined once, in [`proto/agent.proto`](proto/agent.proto), and implemented twice — once in Go, once in Swift — so host tooling gets identical behavior regardless of the guest OS.
- Optional mutual TLS secures the channel; an insecure mode is available for local development.

## Two implementations, one contract

| Platform | Language | Entry point | Role |
|---|---|---|---|
| Linux guests | Go | [`linux/main.go`](linux/main.go) → `cakeagent` | Primary Linux agent, built for `linux/amd64` and `linux/arm64` |
| macOS guests | Swift | `darwin/Sources/CakeAgent` → `cakeagent` | Primary macOS agent (code-signed, notarized, shipped as a universal binary / `.pkg`) |
| Client library | Swift | `darwin/Sources/CakeAgentLib` | Shared gRPC client used by `testagent` and by host tooling |
| Reference client | Swift | `darwin/Sources/TestAgent` → `testagent` | CLI used to exercise every RPC against either agent implementation |

Both agents implement the same `CakeAgentService` gRPC contract, so a host can talk to a Linux or macOS guest the same way.

## Features (gRPC surface)

Defined in [`proto/agent.proto`](proto/agent.proto):

| RPC | Kind | Purpose |
|---|---|---|
| `Ping` | unary | Connectivity check / round-trip latency |
| `Info` | unary | Memory, disk, per-core CPU, network, OS/host, process count |
| `CurrentUsage` | server-streaming | Live CPU/memory usage sampled at a given frequency |
| `Run` | unary | Execute a command, return exit code + stdout/stderr once complete |
| `Execute` | bidi-streaming | Interactive shell, or a command, with streamed input/output and an optional resizable terminal; can run as a given guest user (see below) |
| `Mount` / `Umount` | unary | Mount/unmount VirtioFS shares by name, target, uid/gid, read-only, early-boot |
| `ResizeDisk` | unary | Grow the guest disk to use all available space |
| `Shutdown` | unary | Gracefully power off the guest |
| `Tunnel` | bidi-streaming | Bidirectional TCP/UDP tunnel between host and guest network |
| `Events` | server-streaming | Stream of tunnel port-forward add/remove events |

### Running as another guest user

`ExecuteRequest`'s `command` and `shell` both carry a `user`. On Linux, an agent running as root starts the process as
that account: its uid, gid and supplementary groups, `HOME`/`USER`/`LOGNAME`/`SHELL`, `XDG_RUNTIME_DIR`, and ownership
of the terminal. When the seamless compositor runs for that user, the process also gets the compositor's environment, so
a graphical program started from that shell opens on the host. An empty `user` keeps the agent's own account. The macOS
and Windows agents ignore it. On the client side, `CakeAgentHelper`'s `exec`/`shell` and the execute stream take an
optional `user`.

## Seamless windows (Linux guests)

The agent ships and runs `caker-seamlessd`, a headless Wayland compositor that streams every window of the guest to
the macOS host over vsock (Caker shows each one as a native window). The compositor is a static binary embedded in
the Linux agent (built by `scripts/build-seamlessd.sh`, see `.github/workflows/seamlessd.yaml`), so the guest needs
nothing but the agent: the XKB data the compositor builds its keymap from is embedded too and installed beside it
(`/usr/libexec/caker/xkb`), used only when the guest has no `xkb-data` / `xkeyboard-config` of its own.

```sh
# run the compositor next to the agent, as the guest's first regular user (or --seamless-user)
cakeagent service install --seamless --seamless-layout=fr ...

cakeagent seamless install                      # write the embedded compositor to /usr/libexec/caker/
cakeagent seamless run                          # foreground supervisor: starts it as the user, restarts it
cakeagent seamless status [--json]              # installed? running? exit status 1 when it is not
cakeagent seamless version [--json]             # compositor version: embedded, installed, running (exit status 1 when they differ)
cakeagent seamless apps [--json]                # .desktop applications of the guest
cakeagent seamless launch --desktop org.gnome.gedit
cakeagent seamless launch -- foot               # any program, as the user, with WAYLAND_DISPLAY & co.
cakeagent seamless env                          # the environment applications need
```

The agent runs as root but the compositor and the applications run as the user (Wayland clients, D-Bus and audio
live in the user's runtime directory; `loginctl enable-linger` makes `/run/user/<uid>` exist without a login).
`--seamless-layout` is the layout the compositor starts with; from protocol 5 the host sends the layout of the keyboard that shows the windows, which replaces it. Keys travel by position. A development build without the
embedded compositor installs the one named by `$CAKER_SEAMLESSD`, or found on `PATH`.

## Transports & addressing

The `--listen` / `--connect` address is a URL whose scheme selects the transport:

| Scheme | Example | Notes |
|---|---|---|
| `vsock` | `vsock://any:5000`, `vsock://host:5000`, `vsock://<cid>:5000` | Default. `any`/`host`/`hypervisor` are well-known context IDs; otherwise a numeric CID |
| `virtio` | `virtio://<port-name>` | Listens on `/dev/virtio-ports/<port-name>` (virtio-serial), used when vsock isn't available |
| `tcp` | `tcp://127.0.0.1:5010` | Plain TCP, mainly for local development (default on Windows builds) |
| `unix` | `unix:///path/to/agent.sock` | Unix domain socket |

On Windows, `tcp://` and `vsock://` listening are supported by the Go agent build (`virtio://` and `unix://` are not). `vsock://` needs the virtio-win `viosock` driver in the guest, whose Winsock provider the agent talks to (the address family is read from the driver, 40 by default), and a vsock device on the VM.

On Windows, `cakeagent service install` registers a service that the Service Control Manager starts as `cakeagent serve …`; `serve` answers the SCM when it is started that way, and runs in front when started from a console.

## Display size (Windows guests)

When `HKLM\SOFTWARE\Caker\FollowDisplaySize` is `1` (Caker's installer sets it when the guest has Caker's virtio GPU
driver), the service keeps a hidden `cakeagent display-watch` helper running in the logged-on user's session, as that
user: only a process in the user's session can query and change the display. The helper finds the virtio GPU in the
display list, reads the size the host asks for through the driver every second, and applies it with
`ChangeDisplaySettingsEx` when that request changes, so a resolution the user picks isn't undone. A refused size is
retried for a few seconds, then the closest listed mode is used. The helper also makes the virtio GPU the only display on
the desktop, so windows and the taskbar don't land on the firmware framebuffer display that the host doesn't show; set
`HKLM\SOFTWARE\Caker\KeepBasicDisplay` to `1` to keep it. The helper logs to `C:\ProgramData\caker\display.log`; when the helper
starts and the log is already over 512 KiB, it is renamed to `display.log.old` (a running helper keeps writing past that size). It only works while a user is logged on.

Security: pass `--ca-cert`, `--tls-cert` and `--tls-key` to require mutual TLS; omit them (or pass `--insecure` on the Swift client) to run without transport security — intended for local/dev use only.

## Repository layout

- [`Package.swift`](Package.swift) — SwiftPM manifest, products `cakeagent`, `testagent`, `CakeAgentLib`
- [`darwin/Sources/CakeAgent`](darwin/Sources/CakeAgent) — Swift agent server (macOS)
- [`darwin/Sources/CakeAgentLib`](darwin/Sources/CakeAgentLib) — shared gRPC client library
- [`darwin/Sources/TestAgent`](darwin/Sources/TestAgent) — `testagent` gRPC test CLI
- [`darwin/Tests`](darwin/Tests) — Swift unit tests
- [`linux/main.go`](linux/main.go) — Go CLI and agent server (Linux/Windows)
- [`linux/pkg`](linux/pkg) — server implementation: `cakeagent` gRPC service, `mount`, `tunnel`, `resize`, `serialport`, `event`, `seamless` (Linux compositor supervisor), `display` (Windows display size), `utils`, plus the Windows `Execute` and vsock listener
- [`linux/service`](linux/service) — OS service installation (systemd/OpenRC on Linux, launchd on Darwin)
- [`linux/console`](linux/console) — PTY/console handling for `Execute`
- [`proto/agent.proto`](proto/agent.proto) — gRPC contract; `proto/generate.sh` regenerates stubs
- [`scripts/`](scripts) — local run scripts for both agents and `testagent`; `build-seamlessd.sh` and `seamlessd.Dockerfile` build the seamless compositor
- [`tests/`](tests) — standalone Go/Swift clients used to validate the RPC surface end-to-end
- [`.ci/`](.ci) — macOS signing, packaging (`.pkg`) and notarization scripts used by the release workflow
- `_artifacts/` (not committed) — build output: `cakeagent-{linux,darwin}-{amd64,arm64}`, `cakeagent-windows-{amd64,arm64}.exe`

## Prerequisites

- macOS 13+ for Darwin builds (Swift 5.10+, via Xcode/Swift toolchain)
- Go 1.26+ for Linux and Windows builds (see [`linux/go.mod`](linux/go.mod))
- `protoc` for gRPC stub regeneration

## Build

### Darwin (Swift)

From the repository root:

```bash
swift build
```

Generated binaries:

- `./.build/debug/cakeagent`
- `./.build/debug/testagent`

### Linux / Windows (Go)

```bash
cd linux
go build
```

Generated binary:

- `linux/cakeagent`

The Go module cross-compiles for `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, and `windows/{amd64,arm64}` (see [`.ci/build.sh`](.ci/build.sh)), but the code-signed, notarized macOS binary shipped in releases is the Swift build.

## Quick start

```bash
./scripts/cakeagent-darwin.sh      # Start Swift agent (TLS)
./scripts/cakeagent-linux.sh       # Start Go agent (TLS)
./scripts/runagent-insecure.sh     # Start Swift agent (insecure)
./scripts/testagent.sh             # Run Swift test client
./scripts/testagent-insecure.sh    # ... against an insecure agent
./scripts/testagent-linux.sh       # ... over a unix socket, against a running VM
```

These scripts expect certificates under `~/.cake/agent/` (`ca.pem`, `server.pem`/`server.key`, `client.pem`/`client.key`) — adjust paths as needed.

## `cakeagent` CLI (Linux / Windows / Go)

```
cakeagent
├── serve                                    start the gRPC server
├── version                                  display version information
├── update [--check] [--force]               install the latest GitHub release and restart the service
├── infos [--json]                           display system information
├── cpu-usage [--json]                       display continuous CPU usage
├── ping [message] [--json]                  round-trip ping test
├── mount <name:target[,opts...]>... [--json] mount VirtioFS endpoints
├── seamless …                               seamless windows compositor (Linux only, see above)
├── display-watch                            hidden, Windows only: run by the service in the user's session
└── service
    ├── install                              install as a system service (systemd/OpenRC) and start it
    ├── remove                               remove the system service
    ├── start                                start the installed service
    ├── stop                                 stop the installed service
    └── restart                              restart the installed service
```

Global flags: `--log-level` (`panic|debug|info|warning|error|fatal`), `--log-format` (`text|json`).

`serve` / `service install` flags:

| Flag | Default | Description |
|---|---|---|
| `--listen` | Linux/macOS: `vsock://any:5000`<br>Windows: `tcp://127.0.0.1:5000` (use `vsock://any:5000` to be reachable from the host) | Listen address (see [Transports](#transports--addressing)) |
| `--ca-cert` | — | CA certificate for mTLS |
| `--tls-cert` | — | Server TLS certificate |
| `--tls-key` | — | Server private key |
| `--timeout` | `120s` | Request timeout (`0s` = no timeout) |
| `--tick` | `1s` | Tick event interval |
| `--mount` (`service install` only) | — | Repeatable `name:target[,opts...]` mount to configure at install time |
| `--seamless` (Linux, `serve`/`service install`) | `false` | Run the seamless windows compositor next to the agent |
| `--seamless-user`, `--seamless-port`, `--seamless-layout`, `--seamless-binary` (Linux) | first regular user, `5100`, —, `/usr/libexec/caker/caker-seamlessd` | Compositor account, host vsock port, XKB layout and binary path |

`update` compares the running version with the [latest release](https://github.com/Fred78290/cakeagent/releases/latest), downloads `cakeagent-<os>-<arch>`, checks its size, SHA-256 digest and version, replaces the executable it was started from and restarts the service. An agent that already runs the latest release is left alone unless `--force` is given, a newer one is never downgraded, and `--check` only reports what is available. Run it as root (administrator on Windows):

```bash
sudo cakeagent update
```

It can be run from a shell opened through the agent: the restart closes that shell, and completes without it.

`mount` string format: `name:target[,uid=X,gid=Y,ro,early]`, e.g.:

```bash
cakeagent mount share:/mnt/share
cakeagent mount data:/data,uid=1000,gid=1000
cakeagent mount config:/etc/config,ro,early share:/mnt/share,uid=1000
```

`mount`/`umount` operations are not supported on Windows builds.

On Windows, `Execute` (shell and exec) starts PowerShell 7 (`pwsh.exe`) when installed, Windows PowerShell otherwise, and `cmd.exe` as a last resort. With a terminal size the command runs under a pseudo console (ConPTY, Windows 10 1809 or later), so stderr is merged into stdout as on a Unix pty; without one it gets plain pipes.

Example:

```bash
cd linux
./cakeagent serve \
  --listen=tcp://127.0.0.1:5010 \
  --ca-cert="$HOME/.cake/agent/ca.pem" \
  --tls-cert="$HOME/.cake/agent/server.pem" \
  --tls-key="$HOME/.cake/agent/server.key"
```

> Any flag can be set via an environment variable prefixed with `CAKEAGENT_` (e.g. `CAKEAGENT_LISTEN`, `CAKEAGENT_LOG_LEVEL`).

## `cakeagent` CLI (Darwin / Swift)

```
cakeagent
├── serve            start the gRPC server (launchd-managed when installed as a service)
├── version          display version information
├── infos            display system information
├── resize-disk      resize the macOS disk to use all available space
└── service
    ├── install       install as a launchd service
    ├── start         start the installed service
    └── stop          stop the installed service
```

`serve` / `service install` share the same flags as the Go CLI (`--listen`, `--ca-cert`, `--tls-cert`, `--tls-key`, `--log-level`), plus `--insecure` on `service install` to skip TLS.

Help:

```bash
swift run cakeagent --help
swift run cakeagent serve --help
```

## `testagent` CLI (Darwin / Swift)

Reference gRPC client used to exercise the agent from a host machine:

```bash
swift run testagent --help
```

Subcommands: `shell` (interactive TTY via `Execute`), `exec`, `run`, `shutdown`, `infos`, `current` (live CPU usage), `tunnel local`/`tunnel remote` (port forwarding).

## gRPC / Protobuf

The contract is defined in [`proto/agent.proto`](proto/agent.proto).

Stub regeneration:

```bash
cd proto
./generate.sh
```

This orchestrates Go generation (`proto/linux.sh`) and Swift generation (`proto/darwin.sh`).

## Tests

- Swift unit tests: `swift test`
- End-to-end RPC validation clients in [`tests/`](tests) (`test_client.go`, `test_client_swift.swift`, `test_swift_cpu.go`, `test_parser.go`) — standalone modules that exercise a running agent over gRPC.

## CI / Release

- [`.github/workflows/release.yaml`](.github/workflows/release.yaml): on push to `master` or a `v*`/`ci-build` tag, builds the Swift agent (universal binary), the Go agent for `linux`/`darwin` × `amd64`/`arm64`, and — for tagged releases — code-signs, notarizes and packages the macOS binary into a `.pkg` via [`.ci/build.sh`](.ci/build.sh) / [`.ci/create-pkg.sh`](.ci/create-pkg.sh).
- [`.github/workflows/linux.yaml`](.github/workflows/linux.yaml): builds the Go agent for `linux`/`darwin`/`windows` × `amd64`/`arm64`, embedding the seamless compositor in the Linux binaries; on a `ci-linux` tag it publishes them as a prerelease, and on a `ci-release` tag as a release (promoting the prerelease of the same commit if one exists).
- [`.github/workflows/seamlessd.yaml`](.github/workflows/seamlessd.yaml): builds the seamless compositor from [`seamlessd/`](seamlessd), called by the Linux workflow or run by hand.
- [`.cirrus.yml`](.cirrus.yml) provides additional build coverage.

## Troubleshooting

### SELinux (RHEL/Fedora/CentOS and derivatives)

`cakeagent service install` detects SELinux automatically and labels the installed binary `bin_t` via `semanage fcontext` + `restorecon`, so the service manager is normally allowed to run it. If the service still fails to start on an enforcing host, `install` logs a warning with the commands below — run them yourself rather than scripting them, since `audit2allow` generates a policy that grants *everything* it finds denied and should be reviewed before being loaded:

```bash
# See what was actually denied
ausearch -m avc -c cakeagent

# If the denials are expected, generate, review, then load a policy for them
ausearch -m avc -c 'cakeagent' --raw | audit2allow -M my-cakeagent
cat my-cakeagent.te   # review before loading
semodule -i my-cakeagent.pp
restorecon -v /usr/local/bin/cakeagent
```

## License

This project is licensed under **GNU AGPL v3**. See [`LICENSE`](LICENSE).
