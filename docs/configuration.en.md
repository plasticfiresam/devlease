# Configuring devlease

[devlease](../README.en.md) · [Русский](configuration.md)

Upgrade the CLI and service together. Restart the service after upgrading: older processes
do not respect the shared delay between failed shutdown attempts.

Settings apply to all clients sharing a registry. Changes are stored in SQLite.
Show all values, read one setting and change it:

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
**Queue** lists waiters, **Requests** lists device requests and **History** shows recent
completed leases. Cache sizes load when you first open **Caches**. **Top processes** shows
memory use across the whole machine.

The visible page requests state three seconds after the last response. Polling pauses while
the tab is hidden. On failure, the last snapshot stays visible with a warning.

Tabs share one memory and process sample for five seconds. Disk usage is refreshed every 30 seconds,
and devices are rescanned every minute. `Rescan devices` forces an immediate rescan.

Use `devlease serve --port 8080` to override the port for one session. On macOS, install the dashboard as a LaunchAgent instead of running it in the foreground:

```sh
devlease service install --port 7788
```

The service captures the port, `PATH`, registry directory and SDK environment at installation. Reinstall after changing them. Logs go to `server.log` in the registry directory. Remove the service with `devlease service uninstall`.
