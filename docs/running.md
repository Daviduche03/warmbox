# Running warmbox day to day

## Setup

`warmbox setup` installs what is missing and is safe to run again. It installs
the hypervisor for your host (`brew install vfkit`, or QEMU from your package
manager), then gets the guest image.

It downloads the published image for your architecture, verified against its
sha256 and resumable. When nothing is published for your platform it fetches the
source and builds the image locally, installing Docker first if it has to.

| Flag | What it does |
|---|---|
| `--no-install` | Report what is missing without installing it |
| `--image-url`, `--image-sha256` | Use an image archive of your own |

## The daemon

The daemon serves the dashboard and the API on `127.0.0.1:7070` by default.

Guests get a second listener on the vmnet gateway that answers nothing but the
readiness callback. The API is never reachable from the network, and guests can
still report that they booted.

```sh
warmbox service install --pool 1   # launchd on macOS (via sudo), systemd on Linux
warmbox service status             # start | stop | restart | status
```

## macOS

On macOS the daemon runs as a system **LaunchDaemon**
(`/Library/LaunchDaemons/com.warmbox.daemon.plist`), not a per-user agent. Apple
gates access to the local network behind the **Local Network** privacy setting,
and its rules (TN3179) exempt launchd *daemons* but deny per-user *agents*.
vfkit puts guests on vmnet (`192.168.64.0/24`), so a per-user agent cannot dial
its own guests — every exec, console and `warmbox connect` fails with
`no route to host`. A system daemon is exempt, so that is what warmbox installs.

Install it with sudo, once:

```sh
sudo warmbox service install --pool 1
```

It runs as **you**, not root, so it still owns `~/.warmbox` — being a launchd
daemon is what makes it exempt, and that does not depend on the uid it runs as.
`sudo` here only writes the plist and asks launchd to load it. `service status`
works without sudo; `start`, `stop` and `restart` manage the system domain and so
need it too. An install from an older version that left a per-user agent is
migrated automatically on the next `sudo warmbox service install`.

## Linux

`warmbox service install` creates a systemd unit. As root that is
`/etc/systemd/system/warmbox.service`. Otherwise it is a per-user unit under
`~/.config/systemd/user/` with lingering enabled so it starts at boot. Logs are
in the journal:

```sh
journalctl -u warmbox.service -f
```

The daemon needs `--backend qemu` on Linux, and `warmbox service install` passes
it for you.

QEMU normally asks for KVM. On a machine without it, such as a CI runner or a
container that cannot pass `/dev/kvm` through, `--accel tcg` falls back to
software emulation. That is roughly twenty times slower but it does boot.

QEMU's user-mode networking is not reachable from host to guest, so the backend
forwards a host port to each guest's VNC and agent. Everything else behaves the
same.

## Reaching it from another machine

Everything the daemon serves is plaintext: the dashboard, its session cookie,
the console and the guest API. So it binds `127.0.0.1` and refuses a network
address without a certificate.

```sh
# a tunnel needs neither TLS nor an open port
ssh -L 7070:127.0.0.1:7070 <user>@<host>

# or run it on the network, with a certificate (the service remembers it)
warmbox service install --pool 1 \
  --tls-cert /etc/letsencrypt/live/<host>/fullchain.pem \
  --tls-key  /etc/letsencrypt/live/<host>/privkey.pem

# or accept the risk knowingly
warmbox service install --pool 1 --addr 0.0.0.0:7070 --insecure
```

[remote-access.md](remote-access.md) compares Tailscale, manual TLS and an SSH
tunnel.

## Memory and the ready pool

The daemon keeps a pool of VMs that are already booted, so a new desktop does
not wait for a boot. Anything that is not the default, such as a different
image, a custom size or a volume, cold-boots in about a second (headless) —
see [Boot time](#boot-time) for measured numbers and how to read them.

Ready VMs hold RAM even when nobody is creating anything. The pool drains itself
after 15 minutes without a lease, and the next create pays a cold boot.

| Flag | What it does |
|---|---|
| `--pool-idle-timeout 30m` | Drain after 30 minutes |
| `--pool-idle-timeout 0` | Keep the pool ready forever |

## Boot time

Create → ready, measured on an M1 Mac with vfkit (Apple Virtualization),
daemon at `--pool 0`, host load 10–28:

| Boot | Time |
|---|---|
| headless, ephemeral | 0.85, 1.09, 1.10, 1.37, 1.83 s |
| headless, volume, clean | 0.76 s |
| headless, volume, first boot | 9.8 s (`e2fsck` + `resize2fs` on the new disk) |
| headless, volume, after an unclean stop | 3.3 s (same `e2fsck`, correctly) |
| desktop (xfce), ephemeral | 1.38, 1.43, 1.51, 1.74, 1.95, 2.57 s |

The guest's own console log is a timeline, because every line carries guest
uptime. A headless boot looks like this:

```
[      0.14] [warmbox] dhcp started in background (pid 447)
[      0.14] [warmbox] warmbox-agent started
[      0.14] [warmbox] dropbear started (key-only, port 22)
[      0.14] [warmbox] ready callback armed in background (headless)
[      0.59] [warmbox] id=... iface=eth0 ip=192.168.64.12
[      0.59] [warmbox] READY: port 7077 listening
[      0.68] [warmbox] reported ready to 192.168.64.1:7070
```

A desktop pays for what a headless guest does not: Xvnc, the dbus session
bus, `startxfce4` and the voxl encoder. In a measured boot those are all up
and streamable at **1.0 s** guest uptime:

```
[      0.13] [warmbox] dhcp started in background (pid 466)
[      0.50] [warmbox] dbus system bus up
[      0.83] [warmbox] Xvnc running (pid 504)
[      0.85] [warmbox] xfce4-session pid 538
[      0.96] [warmbox] voxl streaming on :6901 (H.264 over WebCodecs)
[      1.01] [warmbox] READY: port 6901 listening
[      3.37] [warmbox] wallpaper applied
```

The wallpaper is deliberately applied *after* the ready report: waiting for
xfconfd to publish backdrop paths used to add ~2.3 s to every desktop boot
and gated `create` on a decoration. The console still logs when it lands, so
if a stream's first frame shows the fallback backdrop that is this, not a
failure.

The daemon splits its own side on first readiness too:

```
desktop: vm <id> booted (launch=3ms ready=847ms)
```

`launch` is daemon work (image resolve, per-kind prep, spawning the
hypervisor); `ready` is hypervisor init plus guest boot. On this Mac `launch`
is single-digit milliseconds even under load — if it ever is not, the host is
the problem, not the guest.

The first create after a new image is unpacked is slower — 9.9 s for the
desktop image here — because the squashfs has to come in from disk the
first time. After that the host page cache serves it.

Numbers depend on the host: software emulation (no hardware virtualization)
boots in tens of seconds, and a busy host stretches the tail (one 3.15 s
outlier here at load 28). Reprovisioning on other hardware should be
measured, not assumed.

## Pause, resume and destroy

Pause stops the guest's CPUs and keeps its memory. Resume picks the session up.
Destroy is what hands the RAM back. A volume survives all three.

## Where things live

Everything is under `~/.warmbox/` unless you pass `--workdir`.

```
images/<name>/      installed guest images, each with its meta.json
volumes/            local volume disks, when not backed by a bucket
vms/<id>/            per-VM state: console log, pid, control socket
novnc/              the dashboard's VNC client assets
daemon.log          the service's output
```

## Volumes on different images

On an overlay image the volume is the writable layer. The whole machine
persists, and destroying the desktop keeps every file.

On an EFI image like Omarchy the volume is a data disk mounted at `/volume`,
flushed every couple of seconds.

Volume sizes are grow-only, and the floor is `VOLUME_BASE_SIZE`.

When volumes are in a bucket, another host attaches the same chunks from the
same bucket. Nothing is cloned or exported. `warmbox cloud show` prints where
volume bytes live.
