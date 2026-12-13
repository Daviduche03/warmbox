#!/bin/sh
# Build the warmbox guest image and extract its boot artifacts.
#
#   ./deploy/guest/build.sh
#
# This is the *engine*, not the usual way to build. Prefer
# `warmbox image build <name>`, which reads the image's config from
# deploy/images/ and sets exactly the variables below from it — including
# META_JSON, the run-time contract. Running this by hand still works and still
# writes a meta.json, but you have to keep the flags in sync with the registry
# yourself.
#
# Produces, in $WARMBOX_HOME (default ~/.warmbox):
#   vmlinux             uncompressed arm64 kernel        (vfkit needs a raw Image)
#   rootfs.squashfs     read-only rootfs base             (overlay boot)
#   initramfs-overlay   boot initramfs that layers a tmpfs overlay on the base
#
# The legacy all-RAM initramfs.zst and Alpine initramfs-virt are built inside
# the docker image but no longer extracted or shipped: the daemon boots only
# the overlay pair above, and packs carry nothing else.
#
# Overlay boot is the recommended path: a single read-only squashfs base is
# shared by every VM and writes go to a tmpfs overlay in RAM, so there is no
# per-VM disk copy and RAM stays low. See deploy/guest/overlay-init.
#
# Env:
#   BROWSER       none|netsurf|epiphany|firefox|chromium   (default chromium)
#   DESKTOP       none|xfce|lxqt                           (default xfce)
#                 none = no X server at all, for a screenless image: requires
#                 HEADLESS=1 and pairs with THEME=default BROWSER=none.
#   THEME         default|win11|ambiance                    (default win11;
#                 ambiance pairs with DESKTOP=lxqt)
#   VARIANT       output suffix for parallel images, e.g. lxqt-ambiance.
#                 Empty (default) writes the classic filenames; set VARIANT to
#                 keep 3 images side by side:
#                   DESKTOP=xfce THEME=win11 VARIANT=xfce    -> rootfs-xfce.squashfs ...
#                   DESKTOP=lxqt THEME=ambiance VARIANT=lxqt -> rootfs-lxqt.squashfs ...
#                 Point a daemon at a variant with
#                 --squash/--overlay-initrd/--disk/--boot-initrd/--image flags
#                 (or a separate --workdir).
#   HEADLESS      0|1 (default 0). 1 builds an image with no screen: /init
#                 skips Xvnc and the desktop session and reports ready off the
#                 agent port, and the image's meta.json says "headless": true
#                 so the daemon and dashboard know not to offer a screen.
#                 Requires VARIANT — the built-in image has nowhere to record
#                 it. Try:  HEADLESS=1 VARIANT=headless ./deploy/guest/build.sh
#   TOOLCHAIN    0|1 (default 0). 1 bakes git, a Node and pnpm, Python and a
#                 C/C++ compiler into the guest.
#   IMAGE         docker image tag                          (default warmbox-guest:latest)
#   WARMBOX_HOME  output directory                          (default ~/.warmbox)
#   PLATFORM      docker build platform                     (default linux/arm64)

set -eu

here=$(cd "$(dirname "$0")" && pwd)
BROWSER="${BROWSER:-chromium}"
DESKTOP="${DESKTOP:-xfce}"
THEME="${THEME:-win11}"
VARIANT="${VARIANT:-}"
HEADLESS="${HEADLESS:-0}"
TOOLCHAIN="${TOOLCHAIN:-0}"
IMAGE="${IMAGE:-warmbox-guest:latest}"
WARMBOX_HOME="${WARMBOX_HOME:-$HOME/.warmbox}"
# A variant is written as a named image at images/<variant>/ (boot it with
# --image <variant>); without one it writes the built-in image at the top level.
SUB=""
[ -n "$VARIANT" ] && SUB="images/$VARIANT"
OUTDIR="$WARMBOX_HOME${SUB:+/$SUB}"
PLATFORM="${PLATFORM:-linux/arm64}"
# Floor size of a volume. Volumes are grow-only, so this is the smallest a
# volume can be; request larger with `warmbox volume create --size`.
VOLUME_BASE_SIZE="${VOLUME_BASE_SIZE:-2G}"

# A headless image must be a named one: meta.json is what tells the daemon the
# image has no screen, and only named images carry a meta.json.
if [ "$HEADLESS" = "1" ] && [ -z "$VARIANT" ]; then
    echo "==> HEADLESS=1 needs a VARIANT — the built-in image cannot record it." >&2
    echo "    try: HEADLESS=1 VARIANT=headless ./deploy/guest/build.sh" >&2
    exit 1
fi

# DESKTOP=none installs no X server, so there is no display stack for /init to
# skip and nothing to theme or browse in. Refuse it here: built by hand, the
# result would boot to an Xvnc that is not there. `warmbox image build` sets all
# three together from deploy/images/, so this only catches a hand-run invocation.
if [ "$DESKTOP" = "none" ]; then
    if [ "$HEADLESS" != "1" ]; then
        echo "==> DESKTOP=none has no X server: add HEADLESS=1 for an image with no screen" >&2
        exit 1
    fi
    if [ "$THEME" != "default" ] || [ "$BROWSER" != "none" ]; then
        echo "==> DESKTOP=none pairs with THEME=default BROWSER=none (got THEME=$THEME BROWSER=$BROWSER)" >&2
        exit 1
    fi
fi

echo "==> building $IMAGE (BROWSER=$BROWSER, DESKTOP=$DESKTOP, THEME=$THEME, headless=$HEADLESS, toolchain=$TOOLCHAIN, platform=$PLATFORM, variant=${VARIANT:-default})"
docker build --platform "$PLATFORM" -t "$IMAGE" \
    --build-arg "BROWSER=$BROWSER" \
    --build-arg "DESKTOP=$DESKTOP" \
    --build-arg "HEADLESS=$HEADLESS" \
    --build-arg "THEME=$THEME" \
    --build-arg "TOOLCHAIN=$TOOLCHAIN" "$here"

mkdir -p "$OUTDIR"

echo "==> extracting kernel + initramfs"
cid=$(docker create --platform "$PLATFORM" "$IMAGE")
trap 'docker rm -f "$cid" >/dev/null 2>&1 || true' EXIT INT TERM

# initramfs.zst / initramfs-virt are no longer extracted to OUTDIR: the
# daemon boots only initramfs-overlay + rootfs.squashfs, and image packs no
# longer carry them. The overlay initrd is built below from the exported
# tree's stashed /boot/initramfs-virt.

tmpvmlinuz=$(mktemp /tmp/vmlinuz-XXXXXX)
docker cp "$cid:/boot/vmlinuz-virt" "$tmpvmlinuz"
# LC_ALL=C: BSD tr on macOS chokes on locales when scanning kernel bytes.
LC_ALL=C "$here/extract-vmlinux" "$tmpvmlinuz" > "$OUTDIR/vmlinux"
rm -f "$tmpvmlinuz"

echo "==> building rootfs.squashfs + initramfs-overlay"
tmptar=$(mktemp /tmp/wb-rootfs-XXXXXX)
docker export "$cid" -o "$tmptar"
docker run --rm \
    -e VOLUME_BASE_SIZE="$VOLUME_BASE_SIZE" \
    -e SUB="$SUB" \
    -v "$WARMBOX_HOME:/host" \
    -v "$here:/guest:ro" \
    -v "$tmptar:/rootfs.tar:ro" \
    alpine:3.22 sh -c '
        set -e
        # Installing the tools is the one step here that needs the network, and
        # a transient failure used to surface as a bare exit status with no
        # output at all. Retry, then say why.
        for attempt in 1 2 3; do
            apk add --no-cache squashfs-tools cpio gzip zstd kmod e2fsprogs e2fsprogs-extra >/tmp/apk.log 2>&1 && break
            if [ "$attempt" = 3 ]; then
                echo "apk add failed after three attempts:" >&2
                cat /tmp/apk.log >&2
                exit 1
            fi
            sleep 3
        done

        D="/host${SUB:+/$SUB}"
        mkdir -p "$D"

        rm -rf /rootfs && mkdir -p /rootfs
        tar -C /rootfs -xf /rootfs.tar
        # The all-RAM initramfs is redundant in the read-only base.
        rm -f /rootfs/initramfs.zst
        # The boot artifacts (kernel, stock boot initramfs, maps/config) are
        # extracted from the image itself above — the squashfs base does not
        # need a second copy of them. Stash initramfs-virt outside the tree
        # first: the overlay initrd below is built from it.
        cp /rootfs/boot/initramfs-virt /tmp/initramfs-virt.stash
        rm -rf /rootfs/boot/dtbs-virt /rootfs/boot/System.map* \
               /rootfs/boot/config-* /rootfs/boot/vmlinuz-virt \
               /rootfs/boot/initramfs-virt

        # --- read-only squashfs base ---
        # zstd level 19 (all processors is the mksquashfs default on pthread
        # builds; an explicit "-processors 0" is rejected by some versions):
        # build time is acceptable here and the on-disk format (what the
        # kernel decompresses at boot) is identical — only encoder settings
        # differ. Measured (host zstd, binary payloads): at the default
        # 128K block size level 19 is ~15% smaller than level 3 with no
        # measurable decompression penalty — the block-capped window is
        # what costs time at high levels, and 128K caps it — while whole-
        # file compression does show a level-19 penalty. Do not lower the
        # level for boot speed; do not raise the block size either (1M
        # blocks buy ~8% size but make every first-touch of a file
        # decompress up to 1MB). Re-measure before revisiting either.
        mksquashfs /rootfs "$D/rootfs.squashfs" \
            -comp zstd -Xcompression-level 19 \
            -noappend -all-root -no-progress -quiet

        # --- base volume image (cloned for each new persistent volume) ---
        if [ ! -f /host/volume-base.img ]; then
            truncate -s "${VOLUME_BASE_SIZE:-2G}" /host/volume-base.img
            mke2fs -F -t ext4 -q -m 0 /host/volume-base.img
        fi
        # The base is shared by every image, but it travels inside an image
        # archive so a fresh install can create volumes without a second
        # download. Hard-link it (same filesystem) instead of copying it per
        # image; a filesystem that refuses the link gets a copy.
        ln -f /host/volume-base.img "$D/volume-base.img" 2>/dev/null || \
            cp /host/volume-base.img "$D/volume-base.img"

        # --- overlay boot initramfs ---
        krel=$(ls /rootfs/lib/modules | head -1)
        rm -rf /initrd && mkdir -p /initrd && cd /initrd
        zcat /tmp/initramfs-virt.stash | cpio -idm --quiet

        # Add the modules the base boot needs that the stock initramfs lacks.
        # Missing ones are built into the kernel, so skip rather than fail.
        # virtio_blk is normally already in the stock tree; copying it anyway
        # keeps this list self-contained for the prune below. virtio_pci —
        # the other module overlay-init modprobes — is built in
        # (modules.builtin), so it needs no .ko at all.
        for m in virtio_blk overlay squashfs ext4 jbd2 mbcache crc16; do
            src=$(find /rootfs/lib/modules -name "$m.ko.gz" | head -1)
            [ -n "$src" ] || { echo "note: module $m not found (built-in?)" >&2; continue; }
            rel=".${src#/rootfs}"
            mkdir -p "$(dirname "$rel")"
            cp "$src" "$rel"
        done

        # busybox modprobe does not read gzipped modules; store plain .ko.
        find lib/modules -name "*.ko.gz" -exec gunzip -f {} \;

        # Prune the stock tree to what overlay-init loads before switch_root:
        # virtio_blk (the squashfs device) plus squashfs/overlay/ext4 and
        # ext4 dependencies. The closure is seeded with all seven names
        # (verified against modules.dep: ext4 -> crc16+mbcache+jbd2, the
        # rest have no deps) and then walked over modules.dep anyway, so a
        # future kernel that gains a dependency is kept rather than dropped.
        # Everything else the stock initramfs carries (SCSI/USB/NVMe/DRM/…
        # — measured 169 of 176 modules, ~15MB uncompressed) is loaded only
        # after switch_root, from the squashfs copy that the Dockerfile
        # prune already keeps; shipping it here too only slowed the kernel
        # initramfs decompress on every boot. This seed set is the pre-root
        # subset of the Dockerfile KEEP list — keep the two in sync.
        moddir="lib/modules/$krel"
        keeping=$(mktemp); newdeps=$(mktemp); union=$(mktemp); allmod=$(mktemp)
        for m in virtio_blk overlay squashfs ext4 jbd2 mbcache crc16; do
            f=$(find "$moddir" -name "$m.ko" | head -1)
            # modules.dep keys are relative to the module dir; keep the
            # seeds in the same form so the closure walk and the delete
            # loop below compare like with like (as in the Dockerfile).
            [ -n "$f" ] && printf "%s\n" "$f" | sed "s#^$moddir/##" >> "$keeping"
        done
        [ -s "$keeping" ] || { echo "ERROR: no pre-root modules found under $moddir" >&2; exit 1; }
        sort -u "$keeping" > "$keeping.u" && mv "$keeping.u" "$keeping"
        iter=0
        while [ $iter -lt 32 ]; do
            iter=$((iter+1)); : > "$newdeps"
            while IFS= read -r K; do
                grep "^$K:" "$moddir/modules.dep" 2>/dev/null | head -1 | sed "s/^[^:]*: *//" | tr " " "\n"
            done < "$keeping" | grep -v "^$" | sort -u > "$newdeps" || true
            sort -u "$keeping" "$newdeps" > "$union"
            cmp -s "$keeping" "$union" && break
            mv "$union" "$keeping"
        done
        find "$moddir/kernel" -type f -name "*.ko" > "$allmod"
        while IFS= read -r F; do
            rel=$(printf "%s\n" "$F" | sed "s#^$moddir/##")
            grep -qxF "$rel" "$keeping" || rm -f "$F"
        done < "$allmod"
        # Fail the build here rather than ship an initrd that cannot mount
        # its root: every seed must have survived the prune.
        for m in virtio_blk overlay squashfs ext4 jbd2 mbcache crc16; do
            find "$moddir" -name "$m.ko" | grep -q . || { echo "ERROR: pruned pre-root module $m" >&2; exit 1; }
        done
        depmod -b /initrd "$krel" >/dev/null 2>&1 || true

        # Drop the stock tree binaries that busybox replaces, and their libraries.
        # overlay-init resolves modprobe to the busybox applet (bin/ is
        # first on the PATH it sets and bin/modprobe -> busybox), so the real kmod
        # binary is never run — yet it alone dragged in libcrypto (4.5MB
        # uncompressed, the single largest file in the initramfs) plus
        # libzstd/liblzma/libz. apk, nlplug-findfs (the mkinitfs findfs
        # helper; overlay-init mounts /dev/vda and /dev/vdb directly) and
        # the cryptsetup/devmapper chain behind nlplug-findfs are likewise
        # never called before switch_root. Verified by NEEDED closure:
        # busybox needs only musl, and the e2fs trio copied below needs
        # none of these either. (This whole block is a single-quoted
        # string for the container shell: no apostrophes in comments.)
        rm -f bin/kmod sbin/modprobe sbin/apk sbin/nlplug-findfs
        rm -f usr/lib/libkmod.so* usr/lib/libcrypto.so* usr/lib/libssl.so*
        rm -f usr/lib/libcryptsetup.so* usr/lib/libdevmapper.so*
        rm -f usr/lib/libjson-c.so* usr/lib/libapk.so*
        rm -f usr/lib/libzstd.so* usr/lib/liblzma.so* usr/lib/libz.so*
        rm -rf etc/apk lib/mdev media .modloop

        # e2fs tools so the boot initramfs can fsck and grow a volume before it
        # is mounted (no host-side resize needed).
        for b in e2fsck resize2fs dumpe2fs; do
            bin=$(command -v "$b")
            mkdir -p "/initrd$(dirname "$bin")"
            cp "$bin" "/initrd$bin"
            ldd "$bin" | grep -oE "/[^ ]+\.so[^ ]*" | while read -r lib; do
                dest="/initrd$lib"
                # The stock tree may already carry this library, often as
                # a symlink (libblkid.so.1 -> libblkid.so.1.1.0). Copying
                # over it dereferences the link and stores the target
                # twice (measured: ~330KB of duplicates); skip it, and
                # preserve symlinks for libraries copied fresh.
                if [ -e "$dest" ] || [ -L "$dest" ]; then
                    continue
                fi
                mkdir -p "$(dirname "$dest")"
                if [ -L "$lib" ]; then
                    ln -s "$(readlink "$lib")" "$dest"
                else
                    cp "$lib" "$dest" 2>/dev/null || true
                fi
            done
        done

        cp /guest/overlay-init init
        chmod +x init
        # cat and awk are on this list because overlay-init calls them
        # (the /proc/cmdline scan, the dumpe2fs size check) but the stock
        # tree shipped no links for them — busybox has the applets, the
        # symlinks were simply missing, so those calls silently failed.
        for a in sh mount mkdir modprobe sleep switch_root find cat awk; do
            [ -e "bin/$a" ] || ln -sf busybox "bin/$a"
        done
        [ -e bin/sh ] || ln -sf busybox bin/sh

        find . | cpio -o -H newc --quiet | zstd -19 -T0 -f --quiet -o "$D/initramfs-overlay"

        # Post-build assertion: the squashfs on disk must contain the /init we
        # just staged. mksquashfs has silently left a previous rootfs.squashfs
        # in place when the target already existed, which then boots a stale
        # guest (this cost a whole debugging session: wave-2 init with broken
        # DHCP kept booting after wave-3 fixed it). Fail the build instead.
        want=$(md5sum /guest/init | cut -d" " -f1)
        got=$(unsquashfs -cat "$D/rootfs.squashfs" init 2>/dev/null | md5sum | cut -d" " -f1)
        [ "$want" = "$got" ] || {
            echo "ERROR: $D/rootfs.squashfs does not contain the current init" >&2
            echo "       (expected $want, got $got)" >&2
            exit 1
        }
    '
rm -f "$tmptar"

# meta.json is the image's run-time contract: the daemon reads it to decide
# sizing, whether there is a screen, and which agent contract the guest speaks.
# `warmbox image build` renders it from the registry and hands it over as
# META_JSON, so there is exactly one writer and one source. Running this script
# by hand falls back to deriving what it can from the flags above.
if [ -n "${META_JSON:-}" ]; then
  printf '%s\n' "$META_JSON" > "$OUTDIR/meta.json"
  echo "==> wrote $OUTDIR/meta.json (from the image config)"
elif [ "$HEADLESS" = "1" ]; then
  cat > "$OUTDIR/meta.json" <<'EOF'
{
  "headless": true
}
EOF
  echo "==> wrote $OUTDIR/meta.json (headless)"
elif [ -f "$OUTDIR/meta.json" ] && grep -q '"headless"[[:space:]]*:[[:space:]]*true' "$OUTDIR/meta.json"; then
  # Rebuilt without HEADLESS: this rootfs has no marker, so an inherited claim
  # that it does would be a lie the daemon acts on. Only that claim is dropped —
  # a hand-written meta.json (gpu/mem/cpus overrides) is left alone.
  rm -f "$OUTDIR/meta.json"
  echo "==> removed stale $OUTDIR/meta.json (this build is not headless)"
fi

ls -lh "$OUTDIR/vmlinux" "$OUTDIR/rootfs.squashfs" \
    "$OUTDIR/initramfs-overlay" "$WARMBOX_HOME/volume-base.img" 2>/dev/null || true
if [ -n "$VARIANT" ]; then
  if [ "$HEADLESS" = "1" ]; then
    echo "==> done. headless variant '$VARIANT'. boot it with: warmbox create --image $VARIANT"
  else
    echo "==> done. variant image '$VARIANT'. boot it with: warmbox create --image $VARIANT"
  fi
else
  echo "==> done. built-in image. run: warmbox service install --pool 1"
fi
