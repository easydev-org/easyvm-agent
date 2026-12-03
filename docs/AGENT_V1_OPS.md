# easyvm-agent v1 — the op set, aligned to qemu-guest-agent (QGA)

This is the **first tier**: the ops that can be implemented in pure Go on ALL SIX platforms
(Linux, FreeBSD/NetBSD/OpenBSD, illumos, Windows, macOS, Android-rooted) with one code base and only
`switch runtime.GOOS` for the handful of per-OS details. It is the "execute / transfer files /
shutdown / query" surface — about 99% of what a pipeline actually uses.

The names and argument/return shapes mirror QGA, so a caller that already speaks QGA reads the same
document. Where an op cannot exist on a platform, it returns the SAME error a QGA built without that
feature returns (`GenericError` / "unsupported"), so the caller sees the truth, not a fake success.

The wire is the one already in `proto.go`: `{"id":N,"op":"...","auth":"...","body":{...}}` →
`{"id":N,"ok":true|false,"body":{...}|"error":{code,message}}`. Length-prefixed frames.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## 0. Handshake / control

### `ping`
No args. Returns `{}` (QGA returns an empty success). The reverse channel pings on adopt.

### `info`
No args. Returns, mirroring QGA's `GuestAgentInfo`:
```json
{"version":"v1.x","protocol":1,"os":"linux",
 "supported_commands":[{"name":"exec","enabled":true}, ...]}
```
`supported_commands` is the honest list: an op absent on this platform is ABSENT from the list, exactly
as a QGA built without a feature omits it.

### `sync` / `sync-delimited`
Echo `{"id": <int>}`. `sync-delimited` also frames its reply with a leading `0xFF` sentinel. Present so
a QGA client reconnecting after a timeout can resynchronise; over our length-prefixed transport the
frame boundary already does this, but the op exists for caller compatibility.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## 1. Time

### `get-time`
Returns `{"time": <int nanoseconds since epoch UTC>}`.
- All POSIX: `time.Now().UnixNano()`.
- Windows: same (`time.Now`); the RTC is not consulted.

### `set-time`
Args `{"time": <int ns, optional>}`. Sets system time (and, where possible, the RTC).
- Linux/BSD/illumos: `clock_settime(CLOCK_REALTIME)` (Go: `unix.ClockSettime`/`settimeofday`); RTC via
  `hwclock -w` best-effort.
- Windows: `SetSystemTime` (Go: `windows.SetSystemTime`).
- macOS: `settimeofday` (root).
- Requires root everywhere; a non-root caller gets `EPERM` as QGA would.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## 2. Power

### `shutdown`
Args `{"mode":"halt"|"powerdown"|"reboot"}` (default `powerdown`). **Answers FIRST, then acts** (like
QGA, which does not reply on success — but over our channel a reply lets the caller know the request
was accepted).
- Linux/Android: `systemctl poweroff|reboot|halt` ▸ `poweroff`/`reboot`/`halt` ▸ `reboot(2)`.
- BSD: `shutdown -p now` / `shutdown -r now` / `halt`.
- illumos: `shutdown -i5 -g0 -y` / `-i6` (reboot).
- Windows: `InitiateSystemShutdownExW` (force, reboot flag) ▸ `shutdown /s|/r /t 0 /f`.
- macOS: `shutdown -h now` / `shutdown -r now`.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## 3. Execute (the core)

### `exec`
Args (exactly QGA's, plus the shell convenience QGA lacks):
```json
{"path":"/bin/sh","arg":["-c","id -un"],"input-data":"...","capture-output":true}
   OR the easyvm shortcut:  {"shell":"id -un; uname -s"}
   optional: {"cwd":"/","env":["A=B"],"timeout":30}
```
Returns `{"pid": <int>}` immediately (async, like QGA).
- Shell default: Windows `%COMSPEC% /d /s /c`, POSIX `/bin/sh -c`, Android `/system/bin/sh -c`.
- `capture-output`: buffer stdout/stderr, each capped at 48 MiB like QGA, with `truncated` flags.
- `timeout` (easyvm extension): the child is killed (whole process tree) after N seconds, and
  `exec-status` reports `signal` for the kill.

### `exec-status`
Args `{"pid": <int>}`. Returns, exactly QGA's `GuestExecStatus`:
```json
{"exited":true,"exitcode":0,
 "out-data":"<base64 stdout>","err-data":"<base64 stderr>",
 "out-truncated":false,"err-truncated":false}
```
On abnormal termination `signal` replaces `exitcode`. Reaps the process (QGA does this).

> Together, `exec`+`exec-status` is QGA's async pair. Over our reverse channel we ALSO offer the
> easyvm `job`/`job{wait}` pair (already implemented) so a caller can block on the guest instead of
> polling — but the QGA-shaped pair is provided for compatibility.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## 4. Files (transfer + edit)

All file ops take/return a **handle** (`{"handle": <int>}`) and are 8-bit safe via base64, exactly QGA.

### `file-open`
Args `{"path":"/etc/x","mode":"r"|"w"|"a"|"rb"|...}` → `{"handle": <int>}`.

### `file-read`
Args `{"handle":<int>,"count":<int, default 4096, max 48MB>}` →
`{"count":<n>,"buf-b64":"<base64>","eof":<bool>}`.

### `file-write`
Args `{"handle":<int>,"buf-b64":"<base64>","count":<optional>}` → `{"count":<n>,"eof":<bool>}`.

### `file-seek`
Args `{"handle":<int>,"offset":<int>,"whence":<0|1|2 or "set"|"cur"|"end">}` →
`{"position":<int>,"eof":<bool>}`.

### `file-flush`
Args `{"handle":<int>}` → `{}` (fsync).

### `file-close`
Args `{"handle":<int>}` → `{}`.

- Implementation: a `map[int]*os.File` guarded by a mutex, in pure Go — identical on all six.
- Windows path quirks (`\\?\` long paths) handled by a small helper; POSIX is direct.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## 5. Query — system identity

### `get-osinfo`
Returns QGA's `GuestOSInfo`: `{"id","name","pretty-name","version","pretty-version","kernel-release",
"kernel-version","machine","variant","variant-id"}`.
- Linux/Android: `/etc/os-release` + `uname`.
- BSD: `uname -a` parsing + `/etc/os-release` if present.
- illumos: `uname -a` (`SunOS ...`).
- Windows: registry `CurrentVersion` + `RtlGetVersion`.
- macOS: `sw_vers`-equivalent via `sysctl`/`NSProcessInfo` (Go: `syscall.Sysctl`).

### `get-host-name`
`{"host-name":"..."}` — `os.Hostname()`.

### `get-timezone`
`{"zone":"UTC","offset":0}` — POSIX `TZ`/`/etc/localtime`; Windows `GetTimeZoneInformation`.

### `get-users`
Returns QGA's `GuestUser` list: `[{"user":"vmuser","login-time":<ms>,"domain":null}]`.
- POSIX: parse `who`/utmp (or `getpwent` + sessions).
- Windows: `WTSEnumerateSessions` (Go: `windows.WTSEnumerateSessions`).

### `set-user-password`
Args `{"username":"vmuser","password":"<base64>","crypted":false}`.
- Linux/BSD/illumos/macOS: `usermod -p` / `chpasswd`; crypted → write the hash directly.
- Windows: `NetUserSetInfo` (or `Set-LocalUser` via powershell fallback).

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## 6. Query — storage & network

### `get-fsinfo`
QGA's `GuestFilesystemInfo` list: `[{"name","mountpoint","type","used-bytes","total-bytes","disk"}]`.
- Linux/Android: `/proc/mounts` + `statfs`.
- BSD/illumos: `getmntinfo` (Go: `syscall.Getfsstat`, Linux-style `/proc` absent on BSD — use the
  system call).
- Windows: `GetLogicalDrives` + `GetDiskFreeSpaceEx`.
- macOS: `getmntinfo` + `statfs`.

### `get-disks`
QGA's `GuestDiskInfo` list: `[{"name","partition","dependencies","address","alias"}]`.
- Linux: `/sys/block` walk + `/dev/disk/by-id`; bus type from the device path.
- BSD/illumos: `camcontrol`/`iostat -E` parsing, or `/dev` enumeration.
- Windows: `GetLogicalDrives`/`SetupDi` for physical disks.
- macOS: `diskutil list -plist` parsing.

### `get-cpustats`
QGA `GuestCpuStats` list per CPU: `[{"cpu":0,"user":..,"system":..,"idle":..,"iowait":..}]`.
- Linux/Android: `/proc/stat`.
- BSD: `sysctl kern.cp_time`.
- illumos: `kstat`.
- Windows: `GetSystemTimes`.
- macOS: `host_statistics` (Go: `syscall.Sysctl`/mach).

### `get-load`
QGA `GuestLoadAverage`: `{"load1":..,"load5":..,"load15":..}`.
- POSIX: `getloadavg(3)` (Go: read `/proc/loadavg` on Linux, `sysctl vm.loadavg` on BSD/macOS).
- Windows: **computed** from the processor queue (QGA's Windows build computes it too); if unavailable,
  the op is `unsupported` rather than reporting zeros that mean nothing.

### `network-get-interfaces`
QGA `GuestNetworkInterface` list: `[{"name","hardware-address","ip-addresses":[{"ip-address",
"ip-address-type","prefix"}],"statistics":{...}}]`.
- All six: Go's `net.Interfaces()` + `Interface.Addrs()`; hardware address from `Interface.HardwareAddr`.
  This one is genuinely identical everywhere — Go abstracts it.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## 7. SSH authorized keys (POSIX; Windows best-effort)

### `ssh-get-authorized-keys` / `ssh-add-authorized-keys` / `ssh-remove-authorized-keys`
Args `{"username":..,"keys":[..],"reset":<bool>}` (get returns QGA's `GuestAuthorizedKeys`).
- POSIX (Linux/BSD/illumos/macOS): read/write `~user/.ssh/authorized_keys`, mode 0600.
- Windows: if OpenSSH-for-Windows is installed, the same file under
  `C:\ProgramData\ssh\administrators_authorized_keys`; otherwise `unsupported` (QGA says it is not
  implemented for other systems too).

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## 8. The per-OS glue (the only OS-specific code)

Everything above is pure Go except these small, named functions — one switch on `runtime.GOOS`:

| function | Linux/Android | BSD | illumos | Windows | macOS |
|---|---|---|---|---|---|
| `defaultShell()` | `/bin/sh` / `/system/bin/sh` | `/bin/sh` | `/bin/sh` | `%COMSPEC% /d /s /c` | `/bin/sh` |
| `killTree(pid)` | `kill(-pgid)` | `kill(-pgid)` | `kill(-pgid)` | Job Object / `taskkill /T` | `kill(-pgid)` |
| `shutdownCmd(mode)` | `systemctl`/`poweroff` | `shutdown -p` | `shutdown -i5` | `InitiateSystemShutdownExW` | `shutdown -h` |
| `setTime(ns)` | `clock_settime` | `clock_settime` | `clock_settime` | `SetSystemTime` | `settimeofday` |
| `listUsers()` | utmp/`who` | utmp | utmp | `WTSEnumerateSessions` | utmp |
| `fsInfo()` | `/proc/mounts` | `getmntinfo` | `getmntinfo` | `GetLogicalDrives` | `getmntinfo` |
| `cpuStats()` | `/proc/stat` | `kern.cp_time` | `kstat` | `GetSystemTimes` | `host_statistics` |
| `loadAvg()` | `/proc/loadavg` | `vm.loadavg` | `kstat`/`getloadavg` | computed/unsupported | `getloadavg` |
| `osInfo()` | `/etc/os-release` | `uname` | `uname` | registry | `sysctl` |

That is the WHOLE per-OS surface for tier 1. No a11y, no capture, no audio — those are out of scope.

= = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = = =

## What is deliberately OUT (tier 2/3, return `unsupported`)

- `fsfreeze*` / `fstrim` — Linux `FS_IOC_FREEZE`/`FITRIM` exist; Windows is VSS (heavy); macOS has
  none. Implement per-OS ONLY if a caller needs it; otherwise `unsupported`.
- `suspend-disk/ram/hybrid` — needs QEMU wakeup support and is fragile; not tier 1.
- `memory-blocks` — QGA is Linux-only; mirror that.
- `set-vcpus` — Linux/partial BSD only.
- `get-route`, `get-diskstats`, `get-devices` — per-OS data sources; add when needed.

For ALL of these, the op is ABSENT from `info.supported_commands` on platforms that cannot do it — the
same honesty QGA's `CONFIG_*` conditionals give it.
