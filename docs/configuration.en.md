# Configuring devlease

[devlease](../README.en.md) · [Русский](configuration.md)

Upgrade the CLI and service together. Restart the service after upgrading: older processes
do not respect the shared delay between failed shutdown attempts.

## Idle shutdown

`devlease serve` checks devices about every 30 seconds, even with the dashboard closed. It shuts
down iOS simulators and Android emulators in the pool after **more than an hour running without
a lease**. This includes manual launches and `release --keep-booted`. IDE activity and screen
input do not reset the timer. Hold an active lease to keep a device running.

Timing starts when the service first sees a booted, unleased device. A new lease, an observed
stop or a service restart resets the timer. Normal release and lease expiry still trigger
immediate shutdown.

Set the interval in whole minutes in `~/.devlease/config.yaml`. Both settings are optional:

```yaml
idle_shutdown_minutes: 90
memory_refresh_seconds: 15
```

Set `idle_shutdown_minutes: 0` to disable idle shutdown. The default is 60 minutes. Comments
(`#`) can occupy a line or follow the value after a space. The service reads the file on
every scan. If the idle setting is invalid, it skips idle shutdown and logs the reason.

## Memory monitoring

`memory_refresh_seconds` sets the minimum interval between samples in whole seconds, starting
at 1. A missing or invalid value defaults to 5 seconds. All tabs share one sample of host
memory, device memory and **Top processes**.

The service samples on the first state request after the interval elapses. Configuration
changes apply on the next request without a restart. A visible tab polls every 3 seconds;
a shorter interval does not speed up polling. No requests means no sampling.

## Registry settings

These settings apply to all clients sharing a registry and are stored in SQLite.
Show all registry values, read one setting and change it:

```sh
devlease config
devlease config limit_ios
devlease config limit_ios 3
```

## Limits

| Key | Default | Purpose |
| --- | ---: | --- |
| `max_ttl` | 1800 | Maximum lease or renewal duration in seconds |
| `limit_ios` | 2 | Concurrent iOS leases |
| `limit_android` | 2 | Concurrent Android leases |
| `max_devices_ios` | 8 | Pool size at which creating a simulator needs approval |
| `max_devices_android` | 4 | Pool size at which creating an emulator needs approval |
| `min_free_gb` | 20 | Minimum free disk space in GB for automatic creation |
| `history_retention_days` | 14 | [History](history.en.md) retention in days, from 1 to 36500 |
| `port` | 7788 | Dashboard port |

Lease and creation limits are independent. With eight simulators on the machine, the default
settings allow two concurrent leases. A ninth simulator needs [approval](cli.en.md#new-device).
Changing the threshold does not delete devices. A device still counts against the lease limit
while cleanup is pending.

## Environment variables

| Variable | Purpose |
| --- | --- |
| `DEVLEASE_DIR` | Database and lock directory. Defaults to `~/.cache/devlease`. |
| `DEVLEASE_HOLDER` | Label shown in the queue and history. Defaults to the working directory. |
| `ANDROID_HOME`, `ANDROID_SDK_ROOT` | Android SDK location, in priority order. Defaults to `~/Library/Android/sdk`. |
| `DEVLEASE_FAKE_FILE` | Fake device file for tests. Use a separate temporary `DEVLEASE_DIR`. |

The CLI, hook and dashboard must use the same registry directory. Separate directories have
independent queues and can assign the same device to different clients. Keep secrets out of
paths, labels and notes. See also [launch context](history.en.md) and [run variables](cli.en.md).

## Dashboard and login service

`devlease serve [--port 7788]` serves one page on `127.0.0.1`: every device with its state, holder,
time left and resident memory; the queue; creation requests with Approve and Reject; host memory
and disk; and the caches (Xcode DerivedData and DeviceSupport, Gradle, Android build cache, uv, npm,
unavailable simulators) with their sizes and a Clean button. A cache that its tool is using (for
example Gradle while Android Studio runs) asks for confirmation first.

The page only offers the fixed list of caches; it takes no path or command from the browser, and
POSTs need a custom header and a local `Host`.

In **Devices**, search by name, ID, holder or task, filter by platform and copy a serial.
**Power** shows observed runtime separately from **Lease**. On Android, **Assigned** is the
registry address; **Running** is the confirmed serial of a running emulator. Use **Start** or
**Shut down** on a free device. **Apps** opens the [installed apps](cli.en.md#installed-apps)
list with search and confirmed removal.
**Queue** lists waiters, **Requests** lists device requests and **History** shows recent
completed leases. Cache sizes load when you first open **Caches**. **Top processes** shows
memory use across the whole machine.

The visible page requests state three seconds after the last response. Polling pauses while
the tab is hidden. On failure, the last snapshot stays visible with a warning.

Disk usage refreshes on demand at most every 30 seconds, independently of the
[memory interval](#memory-monitoring). `Rescan devices` immediately refreshes inventory and power state.

Use `devlease serve --port 8080` to override the port for one session. `--port 0` reads the
configured port, just like omitting the flag. If the registry has `port 0`, the OS picks a
free port. The first output line shows the address.

On macOS, install the dashboard as a LaunchAgent instead of running it in the foreground:

```sh
devlease service install --port 7788
```

The service captures the port, `PATH`, registry directory and SDK environment at installation. Reinstall after changing them. Logs go to `server.log` in the registry directory. Remove the service with `devlease service uninstall`.
