# easyvm-agent

A minimal, dependency-free HTTP agent that runs **inside** a microvm appliance so a host-side script
can edit a disk image attached to that guest. It is the in-guest half of an easyeditfs-style editor.

> Why not `qemu-guest-agent`? On Linux it is a 549 kB C binary and fine. On **FreeBSD and NetBSD it is
> a Python program**: `pkg install qemu-guest-agent` drags in `python3` + `glib` (~1.5 GiB unpacked,
> measured), and leaving a UFS dirty on shutdown made the published disk unbootable. This is one static
> Go binary, a handful of endpoints, no dependencies, identical on **Linux, FreeBSD and NetBSD**.

## Endpoints

| method | path | body / query | returns |
|---|---|---|---|
| GET  | `/healthz` | — | `{ok, uid}` |
| POST | `/exec` | `{argv:[...]\|sh:"...", timeout}` | `{code, stdout, stderr}` |
| GET  | `/files?path=` | — | `{entries:[{name,size,mode,is_dir,symlink}]}` |
| GET  | `/file?path=` | — | the file bytes |
| PUT  | `/file?path=` | raw bytes | `{wrote, path}` |
| DELETE | `/file?path=` | — | `{removed}` |
| POST | `/shutdown` | — | `{ok}` then powers off |

All mutating calls require `X-Agent-Token` (set from `$AGENT_TOKEN`; empty disables the check, for a
hand-run agent on a laptop — the launch path always sets one).

## Transport: qemu user-mode network

No privileges, no guest configuration, and it works on all three OSes. qemu hands the guest a fixed
`10.0.2.15` and forwards a host port to a guest port:

```
-netdev user,id=n0,hostfwd=tcp:127.0.0.1:47591-:47590 -device virtio-net-device,netdev=n0
```

The forward binds **127.0.0.1 on the host**, so only the launching process can reach the agent; that
local binding is the security boundary, and the token is defence in depth.

## Build

```
make            # ./easyvm-agent for the host
make all        # linux, freebsd, netbsd, openbsd, dragonfly, solaris, illumos amd64 -> dist/
```

Static (`CGO_ENABLED=0`), no runtime dependencies, ~6 MB. (Exception: Go links openbsd, solaris and
illumos against the system libc — `libc.so`/`libpthread.so` on openbsd, `libc.so`/`libsocket.so`/
`libsendfile.so` on solaris/illumos — because Go's linker uses external linking on those GOOS values.
Those are base-system libraries, present on every target of that OS, so the binary still runs there.)

## Run (inside the appliance)

```
AGENT_TOKEN=secret easyvm-agent -port 47590
```

It must run **as root** — it exists to run `mount`, `mkfs`, `newfs`, `zpool`, `chroot` on the target
disk. Install it to start at boot:

- **Linux (systemd)**: `easyvm-agent.service` with `User=root`, `Restart=always`,
  `WantedBy=multi-user.target`. See `init/easyvm-agent.service`.
- **FreeBSD / NetBSD (rc.d)**: `init/easyvm_agent` with `rcvar`, started by `rc`. See `init/`.

`AGENT_PORT` and `AGENT_TOKEN` are read from the environment; the appliance image sets them.

## Scope

Deliberately tiny: the operations an appliance needs to edit another disk. No RPC framework, no shell
interpreter, no job scheduling — those belong in a full worker (see `easydev-org/easyworker`), not in
a guest agent that must be a few megabytes on three operating systems.