# warmbox guest image — a minimal arm64 Linux desktop that boots under vfkit.
#
# Build (arm64 host):
#   docker build --platform linux/arm64 -t warmbox-guest:latest \
#     --build-arg BROWSER=epiphany deploy/guest
#
# BROWSER may be: none | netsurf | epiphany | firefox | chromium
# DESKTOP may be: none | xfce | lxqt   (none = no X at all, for a headless image)
# THEME may be: default | win11 | ambiance (ambiance pairs with lxqt)
# TOOLCHAIN may be: 0 | 1 (default 0). 1 bakes in git, a Node and pnpm, Python
# and a C/C++ compiler: an image meant to run code, not to be looked at.
# The resulting image contains /initramfs.zst (the whole rootfs, zstd) and
# /boot/vmlinuz-virt (compressed kernel). See `warmbox setup` for extraction.
#
# Compression: the initramfs is zstd, not gzip. The kernel has CONFIG_RD_ZSTD=y
# and decompresses zstd several times faster than gzip -9, which is most of the
# cold-boot time. We keep the file named *.zst so the format is obvious.
#
# NOTE: pinned to Alpine 3.22 on purpose. Alpine 3.24 ships gdk-pixbuf 2.44,
# which routes SVG icons through glycin (bwrap-sandboxed loaders). That sandbox
# fails inside a minimal microVM and aborts GTK apps (xfce4-panel, xfdesktop).
# 3.22 uses gdk-pixbuf 2.42 + the classic librsvg pixbuf loader.

FROM golang:1.25-alpine AS agentbuild
WORKDIR /src
COPY agent/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /warmbox-agent .

# voxl — the default console streamer (H.264 over a WebSocket, decoded by
# WebCodecs). Built from the published crate rather than a git clone so the
# image carries an exact, checksum-verified version; its build script bundles
# the browser client, so esbuild and clang (for bindgen over x264.h) are
# build-time only.
#
# This is the one dependency that needs a C toolchain, which is why it is its
# own stage: the build tools stay out of the runtime image.
FROM alpine:3.22 AS voxlbuild
ARG VOXL_VERSION=0.4.1
RUN apk add --no-cache \
        rust cargo pkgconf musl-dev linux-headers \
        clang20 clang20-dev clang20-libclang llvm20-dev \
        x264-dev libyuv libyuv-dev opus-dev pulseaudio-dev libxcb-dev esbuild
ENV LIBCLANG_PATH=/usr/lib/llvm20/lib
# Strip the release binary: voxl is copied into the guest verbatim, and the
# symbol table is dead weight there (measured in the tens of MB).
ENV CARGO_PROFILE_RELEASE_STRIP=true
# Alpine ships libyuv's headers (libyuv-dev) and its shared object (libyuv),
# but no pkg-config file — and voxl's build script asks pkg-config for it, so
# the build would stop at "The file libyuv.pc needs to be installed". This is
# that file, describing exactly what the two packages install.
RUN printf '%s\n' \
        'prefix=/usr' \
        'exec_prefix=${prefix}' \
        'libdir=${exec_prefix}/lib' \
        'includedir=${prefix}/include' \
        'Name: libyuv' \
        'Description: YUV scaling and conversion' \
        'Version: 0' \
        'Libs: -L${libdir} -lyuv' \
        'Cflags: -I${includedir}' \
        > /usr/lib/pkgconfig/libyuv.pc
RUN cargo install voxl-server --version "${VOXL_VERSION}" --locked --root /voxl

# A directory that is empty for a headless image, so the final stage can copy
# it unconditionally: a screenless guest has nothing to stream and should not
# carry the encoder.
FROM alpine:3.22 AS voxlstage
ARG DESKTOP=xfce
COPY --from=voxlbuild /voxl/bin/voxl /usr/local/bin/voxl
RUN set -eux; \
    mkdir -p /out; \
    if [ "${DESKTOP}" != "none" ]; then mv /usr/local/bin/voxl /out/voxl; fi

FROM alpine:3.22

ARG BROWSER=chromium
ARG DESKTOP=xfce
ARG THEME=default

# What every image needs: kernel modules, the shell tools the agent and its
# users reach for, and the compressor the final step packs with. dbus and the
# X tools (xdotool screenshots/keymap plumbing) live in the DESKTOP!=none
# branch below: a headless image never starts a session bus or drives a
# screen, so carrying them there is pure dead weight.
RUN set -eux; \
    apk add --no-cache \
        iproute2 socat bash procps coreutils \
        kmod linux-virt \
        darkhttpd \
        curl zstd \
        dropbear

# The screen: TigerVNC plus the X plumbing both session layers share, then the
# session itself — XFCE (default) or LXQt-Ambiance, so squashfs/overlay/VNC
# stay identical across images. DESKTOP=none installs none of it: a screenless
# image has no X to run, and this is most of an image's weight.
RUN set -eux; \
    case "${DESKTOP}" in \
        none) ;; \
        xfce|lxqt) \
            apk add --no-cache \
                tigervnc \
                xsetroot xdpyinfo xprop xmessage \
                dbus dbus-x11 \
                imagemagick setxkbmap xdotool xkbcomp xkeyboard-config xwd \
                adwaita-icon-theme hicolor-icon-theme \
                shared-mime-info gdk-pixbuf \
                font-misc-misc font-dejavu; \
            if [ "${DESKTOP}" = "xfce" ]; then \
                # Explicit component list, deliberately NOT the xfce4 meta
                # package: the meta hard-depends on tumbler, whose thumbnailer
                # chain (libgepub -> webkit2gtk -> gstreamer/ffmpeg/...) is
                # ~160 packages of dead weight for a VM desktop. Verified with
                # `apk add --simulate`: this list resolves to exactly the meta
                # world minus the tumbler subtree. No component depends on
                # tumbler itself (thumbnails degrade gracefully without it).
                apk add --no-cache \
                    exo garcon libxfce4ui libxfce4util libxfce4windowing \
                    thunar thunar-volman xfce4-appfinder xfce4-panel \
                    xfce4-power-manager xfce4-session xfce4-settings \
                    xfconf xfdesktop xfwm4 xfce4-terminal; \
                # THEME=win11 pins IconThemeName=Adwaita (xsettings), so it
                # needs no Papirus at all. Any other xfce theme has no
                # xsettings icon override, so keep Papirus but only the
                # sizes a panel/desktop actually requests (48x48 + symbolic).
                if [ "${THEME}" != "win11" ]; then \
                    apk add --no-cache papirus-icon-theme; \
                    for icondir in /usr/share/icons/Papirus /usr/share/icons/Papirus-Dark; do \
                        [ -d "$icondir" ] || continue; \
                        for sizedir in "$icondir"/*/; do \
                            case "$sizedir" in */48x48/|*/symbolic/) ;; *) rm -rf "$sizedir" ;; esac; \
                        done; \
                    done; \
                    gtk-update-icon-cache -qtf /usr/share/icons/Papirus 2>/dev/null || true; \
                    gtk-update-icon-cache -qtf /usr/share/icons/Papirus-Dark 2>/dev/null || true; \
                fi; \
            else \
                apk add --no-cache papirus-icon-theme \
                    lxqt-desktop qterminal \
                    kvantum lxqt-themes obconf-qt; \
            fi ;; \
        *) echo "unknown DESKTOP=${DESKTOP}" >&2; exit 1 ;; \
    esac

# Optional browser.
RUN set -eux; \
    case "${BROWSER}" in \
        none) ;; \
        netsurf)   apk add --no-cache netsurf ;; \
        epiphany)  apk add --no-cache epiphany ;; \
        firefox)   apk add --no-cache firefox ;; \
        chromium)  apk add --no-cache chromium ;; \
        *) echo "unknown BROWSER=${BROWSER}" >&2; exit 1 ;; \
    esac

# Optional developer toolchain: git, a Node and pnpm, Python and a C/C++
# compiler. It is a separate layer because it is most of an image's weight, and
# because an image meant to run code should not cost a desktop image's
# download. The versions are the ones the guest is tested with, pinned in the
# image rather than left to whatever the repository's apk index has that day.
ARG TOOLCHAIN=0
RUN set -eux; \
    if [ "$TOOLCHAIN" = "1" ]; then \
        apk add --no-cache \
            git \
            nodejs npm \
            python3 py3-pip \
            build-base \
            linux-headers \
            curl \
            tailscale; \
        npm install -g pnpm@11.1.1; \
        pnpm --version; \
        node --version; \
        curl -fsSL https://opencode.ai/v2/install | bash -s -- --version 2.0.32; \
        mv /root/.opencode/bin/opencode /usr/local/bin/opencode; \
        opencode --version; \
        tailscaled --version; \
        rm -rf /root/.npm /root/.opencode; \
        mkdir -p /etc/warmbox && echo "toolchain" > /etc/warmbox/toolchain; \
    fi

# Chromium is the browser that actually works in this microVM: it runs with
# --no-sandbox (bubblewrap/user-namespaces are blocked by the kernel) and
# --disable-gpu (no GPU in the VM). Patch its launcher so the app menu, links
# and exo-open all get the working flags with Chromium's real hicolor icon, and
# make it XFCE's preferred browser.
RUN set -eux; \
    if command -v chromium >/dev/null 2>&1; then \
        sed -i 's|^Exec=/usr/bin/chromium-browser|Exec=/usr/bin/chromium-browser --no-sandbox --disable-gpu --disable-dev-shm-usage|' /usr/share/applications/chromium.desktop; \
        rm -f /usr/share/applications/xfce4-web-browser.desktop; \
        if [ -f /etc/xdg/xfce4/helpers.rc ]; then \
            sed -i 's/^WebBrowser=.*/WebBrowser=chromium/' /etc/xdg/xfce4/helpers.rc; \
        fi; \
        update-desktop-database /usr/share/applications 2>/dev/null || true; \
    fi

# warmbox-app: a tiny /opt/apps convention that turns a directory + app.json
# into a menu entry. Apps land on the writable volume, so they persist and
# clone with the machine. A sample app ships baked in.
COPY apps /apps
RUN set -eux; \
    install -m 0755 /apps/warmbox-app /usr/local/bin/warmbox-app; \
    /usr/local/bin/warmbox-app install /apps/sample; \
    /usr/local/bin/warmbox-app install /apps/dashboard; \
    rm -rf /apps

# Win11 hand-rolled theme (THEME=win11, xfce only): see below.
# Ambiance theme (THEME=ambiance, lxqt): warm dark Lubuntu-style panel +
# openbox decorations + Kvantum bridge + Papirus icons. Ships as
# themes/ambiance/ (lxqt.conf, openbox/rc.xml, kvantum theme, autostart).
COPY themes /themes
RUN set -eux; \
    if [ "${DESKTOP}" != "none" ] && [ "${THEME}" = "ambiance" ]; then \
        mkdir -p /etc/xdg/lxqt /etc/xdg/openbox \
                  /usr/share/Kvantum /etc/xdg/autostart; \
        cp -r /themes/ambiance/lxqt/* /etc/xdg/lxqt/ 2>/dev/null || true; \
        cp /themes/ambiance/openbox/rc.xml /etc/xdg/openbox/rc.xml 2>/dev/null || true; \
        cp -r /themes/ambiance/Kvantum/* /usr/share/Kvantum/ 2>/dev/null || true; \
        cp /themes/ambiance/autostart/*.desktop /etc/xdg/autostart/ 2>/dev/null || true; \
        install -m 0755 /themes/ambiance/autostart/wallpaper.sh /usr/local/bin/warmbox-wallpaper.sh; \
        gtk-update-icon-cache -qtf /usr/share/icons/Papirus 2>/dev/null || true; \
    fi; \
    if [ "${DESKTOP}" != "none" ] && [ "${THEME}" = "win11" ]; then \
        apk add --no-cache xfce4-whiskermenu-plugin xfce4-docklike-plugin; \
        # GTK + window-manager themes. The GTK theme imports Adwaita (GTK's
        # built-in resource) so every widget still renders, then overrides the
        # palette for the Fluent flat look. \
        mkdir -p /usr/share/themes/Win11/gtk-3.0 /usr/share/themes/Win11/xfwm4; \
        cp /themes/win11/gtk-3.0/* /usr/share/themes/Win11/gtk-3.0/; \
        cp /themes/win11/xfwm4/* /usr/share/themes/Win11/xfwm4/; \
        # Wallpaper + start-button icon (registered in the hicolor icon theme). \
        mkdir -p /usr/share/backgrounds \
                 /usr/share/icons/hicolor/48x48/apps; \
        cp /themes/win11/wallpaper.png /usr/share/backgrounds/warmbox-win11.png; \
        cp /themes/win11/start.png /usr/share/icons/hicolor/48x48/apps/warmbox-start.png; \
        # System-wide XFCE defaults: panel layout, theme pick, window-manager
        # behavior, desktop (wallpaper), and start menu. \
        mkdir -p /etc/xdg/xfce4/panel \
                 /etc/xdg/xfce4/xfconf/xfce-perchannel-xml \
                 /etc/xdg/autostart; \
        cp /themes/win11/panel/default.xml /etc/xdg/xfce4/panel/default.xml; \
        cp /themes/win11/panel/docklike.rc /etc/xdg/xfce4/panel/docklike.rc; \
        cp /themes/win11/xfconf/*.xml /etc/xdg/xfce4/xfconf/xfce-perchannel-xml/; \
        # Session autostart applies the wallpaper to whatever monitor the VNC
        # display reports (name is unpredictable under Xvnc). \
        install -m 0755 /themes/win11/wallpaper.sh /usr/local/bin/warmbox-wallpaper.sh; \
        cp /themes/win11/autostart/*.desktop /etc/xdg/autostart/; \
        gtk-update-icon-cache -qtf /usr/share/icons/hicolor 2>/dev/null || true; \
    fi; \
    rm -rf /themes

COPY --from=agentbuild /warmbox-agent /usr/local/bin/warmbox-agent
COPY --from=voxlstage /out/ /usr/local/bin/
COPY init /init
RUN chmod +x /init /usr/local/bin/warmbox-agent

# voxl's runtime libraries: x264 for the encoder, libyuv to convert the frame,
# Opus and the PulseAudio client because the binary links them (it runs with
# --audio-enabled=false — the guest has no sound device).
RUN set -eux; \
    if [ "${DESKTOP}" != "none" ]; then \
        apk add --no-cache x264-libs libyuv opus libpulse libxcb; \
    fi

# HEADLESS=1 marks the image as one with no screen: /init reads this file and
# skips Xvnc and the desktop session, reporting ready off the agent port
# instead. It is a file inside the image rather than a cmdline flag from the
# host on purpose — the image then boots correctly under a daemon that has
# never heard of headless, and no host/guest version has to be paired.
# Deliberately last-ish so a normal build never re-runs the heavy layers.
ARG HEADLESS=0
RUN if [ "$HEADLESS" = "1" ]; then \
        mkdir -p /etc/warmbox && \
        echo "headless" > /etc/warmbox/headless; \
    fi

# Regenerate caches that the GUI stack needs at runtime.
RUN update-mime-database /usr/share/mime 2>/dev/null || true
RUN (gdk-pixbuf-query-loaders --update-cache 2>/dev/null || \
     gdk-pixbuf-query-loaders > /usr/lib/gdk-pixbuf-2.0/2.10.0/loaders.cache 2>/dev/null || true)
RUN gtk-update-icon-cache -qtf /usr/share/icons/hicolor 2>/dev/null || true
RUN gtk-update-icon-cache -qtf /usr/share/icons/Adwaita 2>/dev/null || true

# Slim the rootfs: drop docs/man/info and translations (the image runs under the
# C locale), plus apk metadata and build scratch. Trims the initramfs and the
# amount of memory the kernel must decompress into RAM.
# Also drop autostarts that make no sense in a headless VM (power management,
# keyring) — they only produce warnings and startup work.
RUN set -eux; \
    rm -rf \
        /usr/share/man \
        /usr/share/doc \
        /usr/share/info \
        /usr/share/locale/* \
        /var/cache/apk/* \
        /tmp/* \
        /root/.cache; \
    rm -f \
        /etc/xdg/autostart/xfce4-power-manager.desktop \
        /etc/xdg/autostart/gnome-keyring-pkcs11.desktop \
        /etc/xdg/autostart/gnome-keyring-secrets.desktop \
        /usr/bin/vncserver; \
    # Mesa: Xvnc renders in software and Chromium runs --disable-gpu, so the
    # only GL drivers that ever load here are the swrast frontends (backed by
    # the shared libgallium, which stays). Every other *_dri.so — radeonsi,
    # nouveau, virtio_gpu, ... — is hardware GL for GPUs this VM does not have.
    if [ -d /usr/lib/dri ]; then \
        for f in /usr/lib/dri/*_dri.so; do \
            case "$f" in */swrast_dri.so|*/kms_swrast_dri.so) ;; *) rm -f "$f" ;; esac; \
        done; \
    fi

# Kernel modules: prune /lib/modules to the closure of what boot and the
# guest actually load. linux-virt ships ~900 modules; this VM needs the
# virtio/storage/fs/input set below plus everything they depend on, resolved
# by walking modules.dep (the same edges modprobe would follow — doing it
# from the file, not `modprobe --show-depends`, because modprobe resolves
# against the BUILD host's kernel release, not this tree's). Conservative by
# construction: the closure over-approximates, built-in modules with no .ko
# (e.g. virtio_pci) are no-ops, every seeded file is asserted present after
# pruning, and depmod regenerates the index against the pruned tree — a
# mistake fails the build here instead of shipping a VM with no NIC.
# Keep this list in sync with the modprobe calls in /init and overlay-init,
# and with the pre-root seed set build.sh prunes the overlay initramfs to
# (virtio_blk/squashfs/overlay/ext4 + ext4's deps; virtio_pci is built in).
RUN set -eu; \
    # af_packet: CONFIG_PACKET=m on the 6.12.121 Alpine virt kernel (it was
    # built in on 6.12.112). busybox udhcpc opens an AF_PACKET socket, so if
    # this module is pruned away DHCP fails with
    # "socket(AF_PACKET,2,8): Address family not supported by protocol" and
    # the guest never gets an address. Keep it and load it before udhcpc.
    KEEP="overlay squashfs ext4 jbd2 mbcache crc16 af_packet virtio_blk virtio_net virtio-rng virtio-gpu drm virtio_input evdev tun fuse virtiofs virtio_pci"; \
    for kdir in /lib/modules/*/; do \
        krel=$(basename "$kdir"); \
        moddir="/lib/modules/$krel"; \
        depmod "$krel"; \
        seeds=$(mktemp); keeping=$(mktemp); newdeps=$(mktemp); union=$(mktemp); allf=$(mktemp); \
        for m in $KEEP; do \
            f=$(find "$moddir" \( -name "$m.ko" -o -name "$m.ko.gz" -o -name "$m.ko.xz" \) | head -1); \
            [ -n "$f" ] || continue; \
            printf '%s\n' "$f" | sed "s#^$moddir/##" >> "$seeds"; \
        done; \
        [ -s "$seeds" ] || { echo "ERROR: no keep-list modules found under $moddir" >&2; exit 1; }; \
        sort -u "$seeds" > "$keeping"; \
        iter=0; \
        while [ $iter -lt 32 ]; do \
            iter=$((iter+1)); \
            : > "$newdeps"; \
            while IFS= read -r K; do \
                grep "^$K:" "$moddir/modules.dep" 2>/dev/null | head -1 | sed 's/^[^:]*: *//' | tr ' ' '\n'; \
            done < "$keeping" | grep -v '^$' | sort -u > "$newdeps" || true; \
            sort -u "$keeping" "$newdeps" > "$union"; \
            cmp -s "$keeping" "$union" && break; \
            mv "$union" "$keeping"; \
        done; \
        find "$moddir/kernel" -type f \( -name '*.ko' -o -name '*.ko.gz' -o -name '*.ko.xz' \) > "$allf"; \
        while IFS= read -r F; do \
            rel=$(printf '%s\n' "$F" | sed "s#^$moddir/##"); \
            grep -qxF "$rel" "$keeping" || rm -f "$F"; \
        done < "$allf"; \
        depmod "$krel"; \
        while IFS= read -r S; do \
            [ -f "$moddir/$S" ] || { echo "ERROR: pruned keep-list module $S" >&2; exit 1; }; \
        done < "$seeds"; \
        echo "modules pruned ($krel): $(find "$moddir/kernel" -name '*.ko*' | wc -l) kept"; \
    done

# Pack the entire rootfs as a zstd-compressed cpio initramfs.
RUN set -eux; \
    cd /; \
    find . -xdev \
        \( -path ./proc -o -path ./sys -o -path ./dev -o -path ./tmp \) -prune -o -print \
    | cpio -o -H newc --quiet \
    | zstd -19 -T0 --quiet -o /initramfs.zst; \
    ls -lh /initramfs.zst /boot/vmlinuz-virt
