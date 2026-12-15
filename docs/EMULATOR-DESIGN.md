# Emulator Management Design (android-control MCP)

Status: implemented on `feat/emulator-management`. Design doc for the
emulator lifecycle surface added to the android-control MCP server.

## Goal

Let the android-control MCP server create, start, stop, delete, and monitor
Android emulators on the host, alongside the existing physical-device tool
surface — with the same policy discipline (opt-in gating, no-leak
sanitisation, table-driven tests that never spawn a real emulator).

## Architecture

```
cmd/android-control/main.go
  └─ mcpserver.NewWithEmulatorManager(policy, version, adb, emulator.Manager)
       ├─ internal/mcpserver/emulator_tools.go   (tool defs + handlers, EmulatorAPI seam)
       └─ internal/emulator/                      (lifecycle package)
            ├─ profile.go    Profile schema, YAML load, defaults, validation
            ├─ runner.go     Runner interface + execRunner (host CLI seam)
            ├─ launcher.go   Launcher interface + execLauncher (detached spawn seam)
            └─ manager.go    Manager: List/Start/Stop/Create/Delete, snapshots,
                             Health, EnsureRunning (restart budget), Watch
```

### Seams (test strategy)

- `Runner` — every host CLI call (`adb`, `avdmanager`) goes through one
  interface; unit tests inject a fixture-backed fake (same pattern as the
  fake-adb seam in `internal/mcpserver`). No test spawns a process.
- `Launcher` — `StartDetached(argv, logPath)` spawns the long-lived emulator
  process with output appended to a log file; tests inject a recorder fake.
- `EmulatorAPI` (in mcpserver) — the MCP handlers depend on the interface, so
  dispatch tests use a `fakeEmu` double.
- Tagged integration test: `//go:build integration`, opt-in via
  `FAMCLAW_EMULATOR_IT=1 go test -tags integration ./internal/emulator/`.
  Skips when `emulator`/`avdmanager`/`adb` are not on PATH.

## Profile schema

Config file (path via `ANDROID_CONTROL_EMULATORS` env var):

```yaml
emulators:
  - name: dev                  # unique profile alias — only name appears in tool output
    avd: pixel_api34           # AVD name (created by `emulator.create` flows / avdmanager)
    api: 34                    # system-image API level (default 34)
    arch: x86_64               # system-image ABI (default x86_64)
    image_source: google_apis  # google_apis | google_apis_with_playstore | default
    device_profile: pixel_7    # avdmanager --device hardware profile (optional)
    ram_mb: 2048               # emulator -memory (default 2048)
    cores: 2                   # emulator -cores (default 2)
    headless: true             # -no-window -no-audio -no-boot-anim -gpu swiftshader_indirect
    console_port: 5554         # even port in 5554..5584; auto-assigned when omitted
    boot_timeout: 120          # seconds to wait for sys.boot_completed
    snapshot: clean_boot       # snapshot to load after boot (optional)
    wipe_data: false           # pass -wipe-data on start
    max_restarts: 2            # EnsureRunning budget (default 0 = off)
```

Validation (`NormalizeProfiles`): unique names, unique AVDs (one AVD per
profile), unique even console ports in the emulator range, positive
RAM/cores/boot-timeout. Defaults are applied in place; `console_port: 0`
means "assign the next free even port".

## Lifecycle operations

| Operation | Mechanism |
|---|---|
| Create AVD | `avdmanager create avd -n <avd> -k <system-image-pkg> [--device <profile>]`; idempotent (existing AVD untouched) |
| Start | detached `emulator -avd … -port … [-no-window -no-audio -no-boot-anim] -memory … -cores … [-wipe-data]`; then poll `getprop sys.boot_completed` until `1` or boot timeout; optional snapshot load + re-boot wait |
| Stop | `adb -s emulator-<port> emu kill` (refuses with `ErrNotRunning` when already down) |
| Delete AVD | `avdmanager delete avd -n <avd>` (stop first) |
| Snapshots | `adb -s … emu avd snapshot {save,load,list,delete} [name]` |
| Health | `adb devices` presence + `getprop sys.boot_completed` + `dumpsys power` screen state + last `am_anr` from `logcat -b events` |
| Auto-restart | `EnsureRunning` starts a down emulator, counting against `max_restarts` (`ErrBudgetExhausted` when spent); `Watch` polls it on a ticker for continuous crash/OOM recovery |

Emulator serials are deterministic (`emulator-<console_port>`) and carry no
device-identifying information, so they are not serial-redacted; all other
no-leak rules (credential hard-stop, result sanitisation) still apply to
every dispatch.

## MCP tool surface

Registered only when `tools.emulator: true` in the policy file (default off,
same opt-in convention as `shell`):

- `emulator.list` — JSON array of profile states (name, avd, running,
  console_port, boot_timeout, max_restarts, restarts, snapshot).
- `emulator.start` — `{name}`; idempotent while running; returns health JSON.
- `emulator.stop` — `{name}`; confirms with the profile name only.

When the policy enables the tools but no config file is provided, dispatch
returns a soft "not configured" result instead of an error.

## Wiring

`cmd/android-control/main.go` builds the manager only when
`tools.emulator` is enabled **and** `ANDROID_CONTROL_EMULATORS` points at a
readable config; otherwise the server starts exactly as before (stub mode
unchanged).

## Out of scope (v1)

- Multi-host / remote emulator farms (single host, localhost ports only).
- System-image installation (`sdkmanager` download) — operators pre-install
  the image referenced by `api`/`arch`/`image_source`.
- Persistent restart-count reset policy (counter is per-process; restarting
  the MCP server resets budgets).