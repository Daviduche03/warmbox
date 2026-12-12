# Booting an OS from an ISO

`warmbox image import` turns an installer ISO you supply into a named
warmbox image that boots in the browser console like any other desktop:

```sh
warmbox image import ~/Downloads/debian-12-amd64-netinst.iso --name debian
warmbox create --image debian          # opens the console
```

Phase 1 boots the ISO **raw**: QEMU firmware (OVMF) boots the installer
from the CD, you install to the image's persistent `disk.raw`, and later
boots go straight to the installed system. The ISO and the installed
disk live side by side in `~/.warmbox/images/debian/` (`install.iso`,
`disk.raw`, `meta.json`); one VM at a time may use an image, because
the disk is shared state.

## Import

```sh
warmbox image import <file|url> --name NAME [--disk-size 20G]
                               [--firmware auto|efi|bios] [--sha256 HEX]
```

Import probes the ISO (El Torito catalog + EFI boot image) to detect
architecture and firmware needs, refuses unbootable files and
cross-architecture ISOs, and creates a sparse target disk (default
20 GiB logical; only written bytes cost real space). URLs are
downloaded once with checksum verification when `--sha256` is given.
Import never overwrites an existing image directory.

## What works

| | Linux / QEMU | macOS / vfkit |
|---|---|---|
| x86_64 ISO | yes (KVM) | no — refuses (VZ is arm64-only) |
| aarch64 ISO | yes (KVM) | EFI stub only; browser console unsupported |
| BIOS ISO | yes (SeaBIOS) | no |
| EFI ISO | yes (OVMF pflash; secure-boot pair opt-in via `secure_boot` meta) | stub; boot enumeration unproven |
| Installer networking | yes — user-mode NAT (DHCP/DNS/NAT), same as every guest | yes (VZ NAT) |
| Browser console + keyboard | yes — QEMU host VNC into the existing noVNC bridge; keys go to emulated USB HID, bypassing the guest-TigerVNC keyboard limitation in [limitations.md](limitations.md) | no — vfkit has no framebuffer stream; use its `--gui` window |

Boot order is automatic: a disk with a boot signature boots from disk;
an empty disk boots the CD. Force one with `boot: install|installed`
in the image's `meta.json`, or `--boot-phase` where supported.

## What does not work in raw mode

A stock OS knows nothing about warmbox, so managed features are absent
and the API refuses them rather than hanging:

- **Agent API** (`exec`, files, runs, sessions, input): `409 raw_no_agent`.
- **Volumes**: `--volume` with an ISO image is refused — `disk.raw` is
  the persistent layer.
- **Snapshots / checkpoint / hibernate**: refused (the disk is shared
  and persistent; restoring old RAM against it is corruption-prone).
  Pause/resume still works.
- **Warm pool**: an ISO default image is refused by the pool.
- **Egress policy**: unenforceable on a stock OS (nothing honours the
  warmbox proxy settings), so create is refused when a policy is set.
  Traffic still never leaves the userspace NAT — the
  [CVE-2026-99999](limitations.md) boundary holds.

Windows ISOs are unsupported in phase 1 (WinPE needs a virtio driver
disk for the target, Win11 needs Secure Boot + TPM). Linux installers
are the supported target.

## Rules

- **Bring your own ISO.** warmbox never bundles or redistributes OS
  images: imports are `publish: false` by construction, image packs
  refuse ISO images, and the pull endpoint will not serve them. You
  are responsible for your right to use the ISO.
- Arch must match the host (x86_64 ISO on x86_64 Linux, aarch64 on
  aarch64). No silent emulation fallback.
- Networking stays QEMU user-mode (`-netdev user`) — never tap or
  vhost-net, for the same host-kernel reason as every other guest.
- EFI variable state is per-image and persistent (`efi-vars.fd`):
  an installer that writes a boot entry gets it back on reboot.
  On Linux it is an OVMF VARS blob; on macOS vfkit uses its own
  format — never copy one to the other.
- Storage: ISO size once + installed bytes on a sparse disk. On a
  small VPS, pull the ISO by URL at import time; there is no room
  for a local ISO catalog.
