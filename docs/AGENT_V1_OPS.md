# easyvm-agent v1 — the minimal core op set

**`exec` is the escape hatch; a dedicated op must earn its place.** A command channel can already do
almost anything with `exec`. So a dedicated op stays ONLY if it is clearly better than `exec` on one
of these axes:

1. **structured JSON back** — the host parses no text;
2. **no shell needed** — works where `sh`/`cmd` is absent or misbehaving;
3. **cross-OS normalisation** — the host needs no per-OS branching;
4. **otherwise the host would need per-OS command knowledge** to do it at all.

Anything that is just "a command with a nicer name" is deleted. That is the whole point of v1.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## The core (this is the entire v1 vocabulary)

### Control
- `ping` — `{}`. Liveness.
- `info` — `{version, protocol, os, arch, privileged, ops}`. **`os`/`arch` matter**: the host picks the
  shell / command dialect from them. `ops` lists what this build supports.

### Execute
- `exec` — `{shell|argv, cwd?, env?, timeout?, capture-output?}` → `{pid}` (async).
- `exec-status` — `{pid}` → `{exited, exitcode|signal, out-data, err-data, truncated-flags}`.
- `job` — `{job, wait?}` → `{state, code, stdout, stderr}` (blocking wait on the guest's clock).
- `kill` — `{job}` → kill the whole process tree.

> `exec`/`exec-status` are QGA-shaped (async + poll); `job`/`job{wait}` are easyvm's blocking pair. Both
> exist because callers differ; both are one round trip each.

### Files
Simple ops (the 95% case — a config file, a log, a bootstrap script):
- `file-get` — `{path, offset?, count?}` → `{buf-b64, eof}`.
- `file-put` — `{path, buf-b64, mode?, append?}` → `{wrote}`.
- `file-stat` — `{path}` → `{size, mode, mtime, is_dir, symlink}`.
- `file-list` — `{path}` → `[{name, size, mode, is_dir, symlink}]`.

Streaming ops (ONLY for >64 MiB or resume — a frame is capped at 64 MiB):
- `file-open` / `file-read` / `file-write` / `file-seek` / `file-flush` / `file-close`, with an integer
  `handle` so two transfers cannot collide.

### Power
- `shutdown` — `{mode: halt|powerdown|reboot}`. Answers first, then acts.

### One query that earns its place
- `network-get-interfaces` — `[{name, hardware-address, ip-addresses:[{ip-address, type, prefix}]}]`.
  **This is the only query kept**, because Go's `net.Interfaces()` returns the SAME structure on all six
  platforms with no shell and no parsing — doing it with `exec` would mean `ip addr` vs `ifconfig` vs
  `netstat` vs Windows `ipconfig` and four parsers in the host. That is exactly axis 3 + 4.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## Deleted (use `exec` / `file-put` instead)

These were in an earlier draft and are GONE, because `exec` does them and the host already knows the
one-line command:

| deleted op | replaced by |
| --- | --- |
| `get-osinfo` | `exec "cat /etc/os-release"` / `uname -a` / Windows registry — `info.os` already gives the family |
| `get-host-name` | `exec hostname` |
| `get-timezone` | `exec "cat /etc/timezone"` / `timedatectl` |
| `get-users` | `exec who` / `w` |
| `set-user-password` | `exec "usermod -p ..."` / `chpasswd` (or `file-put` the hash) |
| `get-fsinfo` | `exec "df -h"` |
| `get-disks` | `exec lsblk` / `diskutil list` |
| `get-cpustats` | `exec "vmstat 1 2"` / `top -bn1` |
| `get-load` | `exec "cat /proc/loadavg"` / `uptime` |
| `ssh-*-authorized-keys` | `file-put ~user/.ssh/authorized_keys` (mode 0600) |
| `get-time` / `set-time` | `exec date` / `exec "date -s ..."` — unless a caller needs ns precision |

The trade this accepts: the HOST carries a small per-OS command table for the few queries it actually
uses. That is a better place for it than an agent op that is only ever `exec` with a different name.
When a real caller needs one of these as STRUCTURED data, add that ONE op back — by demand, not up
front.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## Per-OS glue (still only this)

The core is pure Go; the only OS-specific code is a handful of named functions:

| function | Linux/Android | BSD | illumos | Windows | macOS |
|---|---|---|---|---|---|
| `defaultShell()` | `/bin/sh` / `/system/bin/sh` | `/bin/sh` | `/bin/sh` | `%COMSPEC% /d /s /c` | `/bin/sh` |
| `killTree(job)` | `kill(-pgid)` | `kill(-pgid)` | `kill(-pgid)` | Job Object / `taskkill /T` | `kill(-pgid)` |
| `shutdownCmd(mode)` | `systemctl`/`poweroff` | `shutdown -p` | `shutdown -i5` | `InitiateSystemShutdownExW` | `shutdown -h` |

That is the WHOLE per-OS surface for v1. No a11y, no capture, no audio, no system-info parsers.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## Concurrency contract

`servePort` handles each request in its own goroutine and writes replies under one lock, matched to
requests by `id` — so a blocking `job{wait}` or a large `file-put` does NOT stall a `ping` or a `exec`
sent on the same connection. An in-flight cap (`maxInFlight`) is the backpressure that stops a flood
from spawning unbounded goroutines/processes inside the guest.
