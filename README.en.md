# devlease

**Share iOS simulators and Android emulators across AI agents and developers on one machine.**

[Русский](README.md) · [Installation](#installation) · [Quick start](#quick-start) · [Examples](examples/) · [Documentation](#documentation)

[![CI](https://github.com/plasticfiresam/devlease/actions/workflows/ci.yml/badge.svg)](https://github.com/plasticfiresam/devlease/actions/workflows/ci.yml)
[![Latest release](https://img.shields.io/github/v/release/plasticfiresam/devlease)](https://github.com/plasticfiresam/devlease/releases/latest)
[![MIT](https://img.shields.io/badge/license-MIT-green)](LICENSE)

Two agents start testing at once. One reinstalls the app on an iPhone while the other is taking
a screenshot on it. Giving every agent its own simulator avoids the conflict but fills up the disk.

`devlease` leases each device to one caller at a time. If every matching device is busy,
the next request waits in a queue. No server required.

```mermaid
sequenceDiagram
    participant A as Agent A
    participant D as devlease
    participant B as Agent B
    A->>D: I need an iPhone for 20 minutes
    D-->>A: iPhone available, starting tests
    B->>D: I need the same iPhone
    D-->>B: Queued
    A->>D: Tests finished after 3 minutes
    D-->>B: iPhone available, ready to start
```

## Installation

Only the `devlease` executable is needed at runtime; it includes SQLite and the dashboard.
For iOS, use macOS with Xcode. For Android, install the Android SDK.

### Homebrew

The [formula](https://github.com/plasticfiresam/homebrew-tap) installs a prebuilt binary
for macOS or Linux. You don't need Go or a C compiler.

```sh
brew install plasticfiresam/tap/devlease
devlease --help
```

### Prebuilt binary

Open **Assets** in the [latest release](https://github.com/plasticfiresam/devlease/releases/latest).
Download `SHA256SUMS` and one archive for your system into an empty directory.
You don't need Go or a C compiler.

| System | `uname -sm` | Archive suffix |
| --- | --- | --- |
| macOS, Apple Silicon | `Darwin arm64` | `darwin-arm64.tar.gz` |
| macOS, Intel | `Darwin x86_64` | `darwin-amd64.tar.gz` |
| Linux, ARM64 | `Linux aarch64` | `linux-arm64.tar.gz` |
| Linux, Intel or AMD | `Linux x86_64` | `linux-amd64.tar.gz` |

In the download directory, verify the checksum and install the binary:

```sh
shasum -a 256 --check --ignore-missing SHA256SUMS &&
  tar -xzf devlease-*.tar.gz devlease &&
  mkdir -p "$HOME/.local/bin" &&
  install -m 755 devlease "$HOME/.local/bin/devlease"
```

Add `$HOME/.local/bin` to `PATH` and run `devlease --help`.
On Linux you can use `sha256sum` instead of `shasum -a 256`.

### From source

With Go 1.24+ and a C compiler (SQLite via cgo), run from the repository root:

```sh
go install .
```

Add `$(go env GOPATH)/bin` to `PATH` unless you set `GOBIN`.

### Upgrading

Before upgrading, finish active leases, stop the service and back up `DEVLEASE_DIR`.
For Homebrew installations, run `brew upgrade devlease`. Check `command -v devlease`
and the path used by your hook. If using a LaunchAgent, run `devlease service install` with
the new executable and your previous port. Only the Go version is supported. Do not run
two different services on the same registry.

## Quick start

**1. Check your devices.** No manual registration required.

```sh
devlease status
```

`free` means the device is available to lease. For a busy device, you'll see the lease number,
who holds it and how much time is left.

**2. Run your app.** If your project requires a hook, [verify interception](docs/agents.en.md#verify-the-hook)
in a separate tool call first. The examples below use Flutter. Pick one command and run it from
your app's root directory.

iOS:

```sh
devlease run --kind ios --profile phone --ttl 20m --boot -- \
  sh -c 'flutter run -d "$DEVLEASE_SERIAL"'
```

Android:

```sh
devlease run --kind android --ttl 20m --boot -- \
  sh -c 'flutter run -d "$DEVLEASE_SERIAL"'
```

`run` leases a device, `--boot` starts it and Flutter gets its identifier through
`DEVLEASE_SERIAL`. The single quotes make the shell expand the variable **after** acquisition.

**3. Check that the device was released.** When Flutter exits, `run` releases the device and
shuts it down. If the 20 minutes run out first, `run` stops the command. Run `devlease status`:
the device should be `free` unless the next caller in the queue has already leased it.

> Apps, accounts and data persist across leases. Before testing a clean install, check whether
> the package is already installed on the leased device.

## Everyday tasks

| Task | What to use |
| --- | --- |
| Pick a tablet or OS version | `--profile tablet`, `--os 27.0` for iOS or `--os 35` for Android |
| Limit queue time | `--wait 5m`, separate from the lease duration `--ttl` |
| Run several commands manually | `devlease acquire --kind android --ttl 15m --boot` |
| Renew or end a manual lease | `devlease renew 42 --ttl 10m` or `devlease release 42` |
| Request a missing model | [`request-device` example](docs/cli.en.md#new-device) |
| Inspect recent runs | `devlease history --limit 10` |

Replace `42` with the `lease` number returned by `acquire`. Use the `serial` field to target the
device. A manual lease without `--pid` lasts until you release it or it expires.

## AI agents and integrations

Add the [devlease skill](skills/devlease/SKILL.md) to your agent. It explains how to select a
device, wait in the queue and release the lease. Claude Code can also check Bash commands with
a `PreToolUse` hook. This registration does not apply to Codex.

- [Set up and verify the hook](docs/agents.en.md)
- [Flutter](examples/flutter/) and [React Native](examples/react-native/) tasks for Make and mise

## Web dashboard

```sh
devlease serve
```

Open [127.0.0.1:7788](http://127.0.0.1:7788) to see devices, leases, the queue, memory use and
free disk space. Lease availability (Free/Leased/Cleanup pending) is separate from actual runtime
(Running/Off/Unknown). Runtime discovery refreshes in the background about every 30 seconds;
failed or stale observations are Unknown, not Off.

Start or shut down a free device, or open **Apps** on a running free device to search installed
apps and uninstall a user app after confirming its exact ID, device and data loss. System and
unclassified apps are protected. Controls never end a lease; leased devices and pending cleanup
are blocked. A manual start leaves the device running and free, subject to normal idle shutdown.
[CLI app commands](docs/cli.en.md#installed-apps) provide the same safeguards.

Approve device requests or clean caches for Xcode, Gradle and other tools.
On macOS, `devlease service install` starts the dashboard automatically at login.

## Configuration

By default, you can lease two devices per platform at once for up to 30 minutes each.
Creating a ninth iOS simulator or a fifth Android emulator requires approval. With less than
20 GB of free disk space, every new device needs approval.

While running, `devlease serve` shuts down booted pool devices after more than an hour without
a lease, **including devices started manually**. Configure [idle shutdown](docs/configuration.en.md#idle-shutdown)
and [memory sampling](docs/configuration.en.md#memory-monitoring) in `~/.devlease/config.yaml`.

`devlease config` shows registry settings. For example, to allow three concurrent iOS leases:

```sh
devlease config limit_ios 3
```

## Documentation

- [Commands and exit codes](docs/cli.en.md) · [Settings and environment variables](docs/configuration.en.md)
- [AI agents and hooks](docs/agents.en.md) · [Lease history](docs/history.en.md)
- [Troubleshooting](docs/troubleshooting.en.md) · [How devlease works](docs/architecture.en.md)

## Development

The tests exercise the CLI, hook and web service against fake devices. No mobile SDKs required.

```sh
golangci-lint fmt
golangci-lint run
go test -race ./...
go build -o devlease .
python3 -m unittest discover -s tests -v
```

Use `golangci-lint` v2.16.0 as in CI. It runs gofumpt and goimports and checks error handling,
function complexity and Go doc comments. Only tests need Python 3.11+. For coverage and resources:

```sh
report=$(mktemp)
python3 scripts/check_coverage.py --output "$report"
go tool cover -func="$report"
go build -trimpath -o devlease .
python3 scripts/check_resources.py --binary ./devlease
```

CI requires at least 90% Go statement coverage on each OS. The combined profile includes
Go tests with `-race` and CLI, hook and HTTP integration contracts. Linux CI adds `--browser`
for Chrome tests (install the `web/` dependencies first when running locally).
Hook latency and memory measurements use uninstrumented builds. If the PR target or previous
`main` revision already contains Go, CI compares medians against that binary (limit 1.5×).
Otherwise it reports standalone measurements. Locally, add `--baseline-binary /path/to/previous` to compare.

Rebuild the executable after updating the packaged page.

To edit the dashboard, install [Bun](https://bun.sh/). In `web/`, run
`bun install --frozen-lockfile` and `bun run build`. Keep the generated
`internal/devlease/dashboard.html` with the sources: installation and runtime need
neither Node.js, Bun nor a CDN. Run `bun test` in `web/` to exercise the page in Chrome.

### Releases

After CI passes, push a new tag such as `v1.2.3`. The [release workflow](.github/workflows/release.yml)
builds and checks the archives on all four platforms, creates a GitHub Release and attaches
`SHA256SUMS` and the `devlease.rb` formula. Do not create the release manually first.
For a preview without publishing, choose **Actions → release → Run workflow**.
The version `0.0.0` archives and metadata will be available as workflow artifacts.

After publication, the [homebrew workflow](.github/workflows/homebrew.yml) copies `devlease.rb`
from the latest stable release to `Formula/devlease.rb` in `plasticfiresam/homebrew-tap`.
To sync again, choose **Actions → homebrew → Run workflow** on `main`. No new release is
needed. If the formula is unchanged, the workflow skips the commit.

The `HOMEBREW_TAP` Actions variable selects the tap repository. An SSH deploy key grants
write access only to that tap. Its private key is stored in the `HOMEBREW_TAP_DEPLOY_KEY`
secret in `devlease`. Without the variable, the workflow skips synchronization.

License: [MIT](LICENSE).
