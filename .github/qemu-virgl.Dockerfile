# syntax=docker/dockerfile:1.7
# = qemu WITH VIRGL, BUILT FROM SOURCE, FOR A HEADLESS RUNNER =========================
#
# Debian/Ubuntu's `qemu-system-x86` is compiled without OpenGL/virglrenderer (MEASURED: no
# `virtio-vga-gl` device, no `-display egl-headless`, no libvirglrenderer dependency). This builds qemu
# 11.1.0 and virglrenderer 1.1.0 from source, x86_64 host + x86_64-softmmu target ONLY, and packages
# the result into a thin image carrying just the binaries and the shared libraries they link against.
#
# ON A GPU-LESS RUNNER virglrenderer falls back to MESA's llvmpipe (pure CPU), so a guest started with
# `-device virtio-gpu-gl -display egl-headless` gets a real `/dev/dri/renderD*` render node and can run
# a Wayland compositor (mutter/GNOME) that needs EGL/KMS. That is the whole point.

ARG QEMU_VERSION=11.1.0
ARG VIRGL_VERSION=1.1.0

# = STAGE 1: virglrenderer ===========================================================
FROM debian:trixie-slim AS virgl

ARG VIRGL_VERSION
ARG DEBIAN_FRONTEND=noninteractive

# THE BUILD TOOLS. `meson`/`ninja` because virglrenderer builds with meson, and the dev headers it
# compiles against. Keep this list to what virglrenderer's meson actually probes: libepoxy (GL),
# libdrm (render node), libgbm, and the X11/wayland bits optional (we can drop them - a headless
# render node does not need a window system).
RUN set -eux; \
    apt-get update; \
    apt-get -y --no-install-recommends install \
        ca-certificates curl xz-utils \
        build-essential meson ninja-build pkg-config python3 python3-pip; \
    apt-get -y --no-install-recommends install \
        libdrm-dev libgbm-dev libepoxy-dev libegl-dev libgl-dev \
        libvulkan-dev libva-dev libx11-dev libxext-dev; \
    rm -rf /var/lib/apt/lists/*

RUN set -eux; \
    curl -fsSL "https://gitlab.freedesktop.org/virgl/virglrenderer/-/archive/${VIRGL_VERSION}/virglrenderer-${VIRGL_VERSION}.tar.gz" \
        -o /tmp/virgl.tar.gz; \
    mkdir -p /src; tar -xzf /tmp/virgl.tar.gz -C /src; \
    cd "/src/virglrenderer-${VIRGL_VERSION}"; \
    # A HEADLESS RENDER NODE NEEDS NEITHER X11 NOR A WAYLAND SERVER; turn them off so the build does
    # not pull a display stack. `-Dvenus` (Vulkan) and `-Dvideo` are NOT needed for GL through
    # virtio-gpu and are left off to keep the surface small and the compile fast.
    meson setup build \
        --prefix=/usr --libdir=/usr/lib/x86_64-linux-gnu \
        -Dplatforms=egl -Dvenus=false -Dvideo=false -Dtests=false; \
    ninja -C build; \
    DESTDIR=/virgl-root ninja -C build install

# = STAGE 2: qemu ====================================================================
FROM debian:trixie-slim AS qemu

ARG QEMU_VERSION
ARG DEBIAN_FRONTEND=noninteractive

RUN set -eux; \
    apt-get update; \
    apt-get -y --no-install-recommends install \
        ca-certificates curl xz-utils \
        build-essential ninja-build pkg-config python3 python3-venv git; \
    rm -rf /var/lib/apt/lists/*

# THE VIRGL WE JUST BUILT, plus its headers, so `--enable-virglrenderer` links against OUR copy.
COPY --from=virgl /virgl-root/ /virgl-root/
RUN set -eux; \
    # THE HEADERS GO TO /usr/include, PRESERVING THE `virgl/` SUBDIR - qemu compiles with
    # `-I/usr/include/virgl` and includes `<virglrenderer.h>`, so the header MUST land at
    # /usr/include/virgl/virglrenderer.h. MEASURED: copying to /usr/local/include gave
    # `fatal error: virglrenderer.h: No such file or directory` at virtio-gpu-gl.c.
    cp -a /virgl-root/usr/include/. /usr/include/ 2>/dev/null || true; \
    cp -a /virgl-root/usr/lib/x86_64-linux-gnu/*.so* /usr/lib/x86_64-linux-gnu/ 2>/dev/null || true; \
    cp -a /virgl-root/usr/lib/x86_64-linux-gnu/pkgconfig/*.pc /usr/lib/x86_64-linux-gnu/pkgconfig/ 2>/dev/null || true; \
    ldconfig; \
    # PROVE the header is where qemu will look, before the compile gets that far.
    test -f /usr/include/virgl/virglrenderer.h || { echo "virglrenderer.h NOT at /usr/include/virgl"; find /virgl-root -name virglrenderer.h; exit 1; }

# THE DEV PACKAGES qemu's configure probes. Kept to what is REQUIRED plus the GL/virgl set; the
# optional ones (pulse/brlapi/xen/snappy/lzo) are dropped so a missing-or-renamed Debian package cannot
# fail the build - qemu's configure simply disables a feature we do not use. MEASURED: `libnettle-dev`
# does not exist in trixie (it is `nettle-dev`), and one wrong name fails the whole apt transaction.
RUN set -eux; \
    apt-get update; \
    apt-get -y --no-install-recommends install \
        libglib2.0-dev libpixman-1-dev zlib1g-dev libaio-dev \
        libcapstone-dev libcap-ng-dev liburing-dev \
        libepoxy-dev libegl-dev libgbm-dev libdrm-dev \
        libslirp-dev libseccomp-dev \
        libudev-dev libnuma-dev \
        libncurses-dev \
        libzstd-dev libssh-dev libgnutls28-dev nettle-dev libtasn1-6-dev libp11-kit-dev \
        libjpeg-dev libpng-dev; \
    rm -rf /var/lib/apt/lists/*

RUN set -eux; \
    curl -fsSL "https://download.qemu.org/qemu-${QEMU_VERSION}.tar.xz" -o /tmp/qemu.tar.xz; \
    mkdir -p /src; tar -xJf /tmp/qemu.tar.xz -C /src; \
    cd "/src/qemu-${QEMU_VERSION}"; \
    # THE MINIMAL SURFACE THAT STILL BOOTS THESE GUESTS: x86_64-softmmu only, no docs/tools, GL + virgl
    # ON. `--enable-opengl --enable-virglrenderer` is exactly what the distro leaves out. `--disable-*`
    # drops the targets we do not run so the compile is one target, not six.
    ./configure \
        --prefix=/usr \
        --target-list=x86_64-softmmu \
        --enable-opengl \
        --enable-virglrenderer \
        --enable-slirp \
        --enable-vnc \
        --disable-docs \
        ; \
    make -j"$(nproc)"; \
    make install DESTDIR=/qemu-root

# = STAGE 3: the THIN toolchain image =================================================
#
# Only qemu, qemu-img, the firmware datadir, and the shared libraries they link - so the runtime image
# COPYs from here and stays small. Ubuntu 24.04 is the runtime image's base, so this stage uses the
# same libc family to keep the copied binaries' sonames resolvable; the libraries qemu links against
# are bundled into /opt/qemu-virgl/lib and put on LD_LIBRARY_PATH by the runtime image.
FROM debian:trixie-slim AS toolchain

# THE RUNTIME LIBRARIES qemu LINKS, so the self-check can actually LOAD qemu and register its GL
# devices. MEASURED: without these, `ldd` showed libaio/liburing/libssh/libepoxy/libdrm/libgbm "not
# found", qemu failed to start, and `-device help` printed nothing - so virtio-gpu-gl looked absent
# though it was compiled in. THE RUNTIME IMAGE must have these too (it is the same debian:trixie-slim
# base plus its own apt), and the Containerfile installs them there.
RUN set -eux; apt-get update; \
    apt-get -y --no-install-recommends install \
        ca-certificates \
        libaio1t64 liburing2 libssh-4 libepoxy0 libdrm2 libgbm1 libnuma1 libncursesw6 \
        libglib2.0-0t64 libpixman-1-0 libzstd1 libseccomp2 libslirp0 libcapstone5 \
        libgnutls30t64 libp11-kit0 libtasn1-6 libjpeg62-turbo libpng16-16t64; \
    rm -rf /var/lib/apt/lists/*

COPY --from=qemu /qemu-root/usr/ /opt/qemu-virgl/
COPY --from=virgl /virgl-root/usr/lib/x86_64-linux-gnu/ /opt/qemu-virgl/lib/

# WHAT THIS LAYER ISING: the binaries and the datadir, under /opt/qemu-virgl. The runtime Containerfile
# COPYs /opt/qemu-virgl into itself and symlinks qemu-system-x86_64 + qemu-img onto PATH, with the
# bundled libs on LD_LIBRARY_PATH. Nothing here is a full rootfs - it is qemu as a relocatable set.
RUN set -eux; \
    ls -l /opt/qemu-virgl/bin/qemu-system-x86_64 /opt/qemu-virgl/bin/qemu-img; \
    # THE BUNDLED LIBS MUST BE FOUND OR qemu CANNOT EVEN RUN ITS `-device help`, and the virtio-gpu-gl
    # devices are only registered when GL is present. ldconfig + LD_LIBRARY_PATH here, exactly as the
    # runtime image will set them. MEASURED: without this the self-check failed though the .o objects
    # (virtio-gpu-gl.c, virtio-vga-gl.c) had all compiled.
    echo "/opt/qemu-virgl/lib" > /etc/ld.so.conf.d/q.conf; \
    echo "/opt/qemu-virgl/lib/x86_64-linux-gnu" >> /etc/ld.so.conf.d/q.conf; \
    ldconfig; \
    export LD_LIBRARY_PATH=/opt/qemu-virgl/lib:/opt/qemu-virgl/lib/x86_64-linux-gnu; \
    echo "=== ldd (full) ==="; ldd /opt/qemu-virgl/bin/qemu-system-x86_64 || true; \
    ldd /opt/qemu-virgl/bin/qemu-system-x86_64 | grep -q "not found" && { echo "=== MISSING RUNTIME LIBS ABOVE ==="; exit 1; } || true; \
    echo "=== devices with gl ==="; /opt/qemu-virgl/bin/qemu-system-x86_64 -device help 2>&1 | grep -iE "virtio-(vga|gpu)-gl" || { echo "NO gl devices"; exit 1; }; \
    /opt/qemu-virgl/bin/qemu-system-x86_64 -cpu help 2>&1 | grep -q Skylake-Client-v4 || { echo "no skylake cpu"; exit 1; }

# A marker so a `docker inspect` or a log line can say which qemu this is.
LABEL org.opencontainers.image.title="easyvm-qemu-virgl" \
      org.opencontainers.image.description="qemu-system-x86_64 built with --enable-opengl --enable-virglrenderer, x86_64-softmmu only, for headless microvm guests that need a render node"

# no ENTRYPOINT: this image is a FILE SOURCE, copied from, not run.
CMD ["/opt/qemu-virgl/bin/qemu-system-x86_64", "--version"]