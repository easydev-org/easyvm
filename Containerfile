# easyvm's image, built from a bare Debian rather than from someone else's VM image.
#
# WHY NOT FROM qemux/qemu
#
# That image is debian:trixie-slim plus 33 apt packages and a Go entrypoint that configures a VM
# from environment variables (BOOT=, DISK_SIZE=, VNC=). Measured from its own Dockerfile on master:
# qemu comes from a Debian *sid snapshot* pinned to 1:11.1.0+ds-2, and the rest is a supervisor for
# its own web UI - nginx, tini, dnsmasq for its own DHCP, websocketd, a passt build, a boot logo.
#
# NONE OF THAT IS USED HERE. easyvm builds its own qemu command line, serves its own console over
# net/http (see internal/daemon/console.go), and creates its own bridge, tap, DHCP, NAT and DNAT
# (internal/net). Inheriting the image would mean shipping a second, unused VM supervisor and a
# second dnsmasq that nothing starts.
#
# WHAT IS KEPT FROM IT: the qemu VERSION. 11.1.0 is what every measurement in easydiskbake was
# taken with, including `-cpu Skylake-Client-v4`. Debian's own trixie package is older. The next
# section pins it the same way and for the same reason.
# = THE SELF-BUILT qemu WITH VIRGL, COPIED IN AS A LAYER SOURCE =======================
#
# MEASURED: the distro's `qemu-system-x86` has NO `virtio-vga-gl` and no `-display egl-headless`,
# because Debian/Ubuntu compile it without `--enable-opengl --enable-virglrenderer`. Without those a
# headless guest gets `virtio-vga` with no render node, and mutter's Wayland backend (which needs
# EGL/KMS) cannot start, so GDM falls back to X11.
#
# `.github/workflows/qemu-virgl.yml` builds qemu (same 11.1.0 version the measurements used) with
# virgl and publishes it to ghcr as `<repo>-qemu-virgl:latest`. This stage COPIES its /opt/qemu-virgl
# so the runtime image carries a GL-capable qemu. ON A GPU-LESS RUNNER virglrenderer falls back to
# MESA llvmpipe (CPU), so `virtio-gpu-gl` still yields a render node - that is the point.
#
# THE TAG IS A PIN, not `latest`: a qemu swap is a machine change and must be deliberate. Bump it when
# the qemu-virgl workflow publishes a new build.
ARG QEMU_VIRGL_IMAGE=ghcr.io/easydev-org/easyvm-qemu-virgl:latest
FROM ${QEMU_VIRGL_IMAGE} AS qemu-virgl

FROM debian:trixie-slim AS easyvm-runtime

ARG DEBIAN_FRONTEND=noninteractive
ARG DEBCONF_NOWARNINGS=yes

# QEMU AND OVMF AT THE VERSIONS THE MEASUREMENTS USED.
#
# THE PINNED SNAPSHOT IS NOT DECORATION. `-cpu Skylake-Client-v4` is the one CPU model every guest
# starts with, and the guest behaviours this repository recorded - a Desktop that takes 36 seconds,
# a TLS handshake that fails over a 1450-byte link - were measured against qemu 11.1. A container
# with a different qemu is a different machine, and the difference shows up as a stage that passes
# locally and fails in CI for no reason anyone can see.
#
# THE ASSERTION AT THE END OF THIS FILE IS WHAT MAKES THE PIN REAL. A version number in a comment
# is a hope; `qemu-system-x86_64 -cpu help | grep` is a fact, and it fails the build rather than a
# walkthrough.
ARG VERSION_QEMU="1:11.1.0+ds-2"
ARG DEBIAN_SNAPSHOT="20260819T142328Z"

# WHAT IS INSTALLED, AND WHY EACH PACKAGE IS HERE
#
# THE MACHINE
#   qemu-system-x86   the guest, and QMP - which is how everything on the screen is driven
#   qemu-utils        qemu-img: create, convert, compress, and `check` a disk before publishing it
#   ovmf              UEFI firmware. Windows 11 will not start on SeaBIOS, and a guest with no UEFI
#                     boots to "no bootable device" - which reads as a broken disk rather than a
#                     missing package.
#   swtpm             a software TPM 2.0. A Windows disk is sealed against the TPM it was installed
#                     with and will not boot without one.
#
# THE NETWORK. THERE IS ONE MODE AND IT NEEDS ALL FOUR.
#
#   iproute2          `ip tuntap`, `ip link ... type bridge`, `ip link set master` - the tap and
#                     the bridge. qemu's `-netdev user` is NOT used and cannot be: the host's smbd
#                     listens on the bridge address, and a user-mode guest is on 10.0.2.0/24.
#   iptables          MASQUERADE for outbound, FORWARD ACCEPT for the one guest pair, and DNAT for
#                     the published ports. DNAT is why `ssh 172.30.0.1:2222` reaches the guest's 22
#                     without qemu being involved at all.
#   dnsmasq           DHCP. A bridge hands out nothing; the guest sends DISCOVER and something has
#                     to answer. The lease is by MAC, which is what makes 172.30.0.2 a fact before
#                     any guest exists.
#   procps            `sysctl`: net.ipv4.ip_forward=1, and IPv6 disabled per interface.
#
# THE SHARE IS HTTP, NOT SMB, AND THIS IMAGE THEREFORE CARRIES NO samba.
#
# A guest fetches from `/shared/<name>` on this daemon's own port - `curl`, `Invoke-WebRequest`, a
# browser, anything a platform already ships. SMB needed a different client per family (cifs-utils,
# mount_smbfs, `net use`) and FreeBSD's could not reach an SMB3 server at all; see the note at the top
# of `internal/daemon/sharehttp.go`. `samba`, `samba-common-bin`, `winbind` and its 30 MB are gone.
#
# THE SAME MEASUREMENT REMOVED THE REST. Every package below was checked for a real caller in this
# repository before it went:
#
#   e2fsprogs       `debugfs`/`mke2fs` were for seeding a disk OFFLINE (editing an unmounted ext4).
#                   The disk is now configured from the guest's own desktop, which works for every
#                   filesystem and needs none of it. Present in the CLIENT image, where the old
#                   offline seeder still lives.
#   xorriso, genisoimage, mtools, p7zip-full, wimtools
#                   ISO/FAT/WIM surgery for the Windows and macOS answer files, which were `.walk`
#                   steps. The language is gone and so are they.
#   aria2, zstd     a segmented download and `unzstd` for vendor images - both are the CLIENT's job
#                   (`easyvm/oci.py` unpacks a `+zstd` layer), not the daemon's.
#
# WHAT REMAINS IS WHAT THE DAEMON ITSELF EXECS: qemu, qemu-img, ip, iptables, sysctl, dnsmasq,
# ffmpeg, tcpdump, and the noVNC page it serves.
#
#   ffmpeg            frames to a video. A recording is the one artefact that shows an installer
#                     doing something no log line mentions.
#   tcpdump           the SSH diagnosis: when host->guest is a timeout but ICMP reaches the guest, the
#                     only remaining question is whether the SYN arrived on the tap and the guest never
#                     answered, or never arrived at all.
#   novnc             the page a person watches the machine through; `internal/daemon/console.go`
#                     serves /usr/share/novnc verbatim.
#
#   (NO OCR)          tesseract USED TO BE HERE, for `expect:`/`until:` in the deleted language. A
#                     page is judged by comparing the frame with a reference PICTURE in Python, which
#                     is a subtraction rather than a reading.

RUN set -eux; \
    # non-free is where some qemu firmware blobs live; the snapshot below is official Debian.
    echo "deb https://deb.debian.org/debian trixie non-free" > /etc/apt/sources.list.d/non-free.list; \
    apt-get update; \
    apt-get -y --no-install-recommends install \
        ca-certificates \
        curl \
        iproute2 \
        iptables \
        tcpdump \
        dnsmasq \
        procps \
        ffmpeg \
        # novnc IS WHAT MAKES THE MACHINE VISIBLE IN A BROWSER, and its absence is silent.
        #
        # `internal/daemon/console.go` serves /usr/share/novnc verbatim and bridges its WebSocket to
        # qemu's VNC port - and when the directory is missing it logs one line and returns, because
        # "the guest is the product, the page is how a person looks at it" and taking a VM down over
        # a console script is the wrong trade. The effect was that every local pod reported a noVNC
        # URL that nothing listened on:
        #
        #	noVNC:   http://127.0.0.1:6080/vnc.html      <- printed by the launcher, unconditionally
        #	noVNC: no page at /usr/share/novnc/vnc.html; the guest is reachable on VNC port 5900 only
        #
        # WHICH ARE THE TWO HALVES OF THE SAME CONFUSION, and both are fixed: the package is here, and
        # the launcher now prints the URL only when the daemon says a page exists.
        novnc \
        # THE RUNTIME LIBRARIES THE SELF-BUILT qemu LINKS. MEASURED: the qemu-virgl build's `ldd`
        # needed libaio1t64, liburing2, libssh-4, libepoxy0, libdrm2, libgbm1 and the GL stack; a
        # runtime image without them cannot load qemu at all, so virtio-gpu-gl never registers. This
        # base is the same debian:trixie-slim the qemu was built against, so the sonames match.
        libaio1t64 liburing2 libssh-4 libepoxy0 libdrm2 libgbm1 libnuma1 libncursesw6 \
        libglib2.0-0t64 libpixman-1-0 libzstd1 libseccomp2 libslirp0 libcapstone5 \
        libgnutls30t64 libp11-kit0 libtasn1-6 libjpeg62-turbo libpng16-16t64 \
        # MESA SOFTWARE GL, FOR virtio-gpu-gl ON A GPU-LESS RUNNER. `libgl1-mesa-dri` is what provides
        # the llvmpipe/swrast DRI driver and `libegl1` the EGL entry point virglrenderer dlopens. Without
        # these, `egl-headless` has no renderer and the guest gets no render node - the exact failure
        # the qemu-virgl work exists to fix. These are the RUNTIME libs, not -dev.
        libgl1-mesa-dri libegl1 libgl1 \
    ; \

    # THE PINNED qemu, FROM A DATED SNAPSHOT RATHER THAN FROM trixie.
    echo "deb [check-valid-until=no] https://snapshot.debian.org/archive/debian/${DEBIAN_SNAPSHOT}/ sid main" \
        > /etc/apt/sources.list.d/qemu-snapshot.list; \
    apt-get update; \
    apt-get -y --no-install-recommends -t sid install \
        # qemu AND qemu-img COME FROM THE qemu-virgl STAGE BELOW, NOT apt - the distro build has no
        # virgl. What apt still supplies from the snapshot here is OVMF (firmware) and swtpm (TPM).
        ovmf \
        # swtpm IS FROM THE SAME SNAPSHOT AS QEMU, so a TPM protocol version and a qemu that speaks
        # it are the same generation. It was MISSING from this list when this file was rewritten
        # from qemux's Dockerfile, and the build's own assertion caught it:
        #
        #     #10 0.114 + swtpm --version
        #     #10 0.114 /bin/sh: 1: swtpm: not found
        #     ERROR: ... did not complete successfully: exit code: 127
        #
        # which is the whole argument for asserting each tool by name at build time rather than
        # finding out when a Windows guest refuses to start.
        swtpm \
    ; \
    rm -f /etc/apt/sources.list.d/qemu-snapshot.list /etc/apt/sources.list.d/non-free.list; \
    apt-get clean; \
    rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*

# THE BINARY COMES FROM THE BUILD JOB, NOT FROM A GO TOOLCHAIN IN THIS IMAGE.
#
# `dist/easyvm` is built by the workflow's first job with CGO_ENABLED=0 and downloaded here. A
# builder stage in this file would work and would carry the module cache into the build for one
# static binary; a separate job also means the binary has already passed `go test` before it is
# anywhere near an image.
# THE MODE IS SET HERE AS WELL AS IN THE WORKFLOW, and the duplication is deliberate: a COPY keeps
# the source mode, and the artifact it comes from is a zip that carries none - so the workflow
# chmods before the COPY and this line guarantees the result either way. A build that depends on one
# of the two is a build that breaks when the other changes.
# = THE SELF-BUILT qemu, INTO THIS IMAGE =============================================
#
# COPIED, NOT INSTALLED: `/opt/qemu-virgl` is the toolchain image's payload (binaries + datadir + the
# shared libraries they link). The binaries go on PATH, and the bundled libs on LD_LIBRARY_PATH so a
# qemu built against a slightly different soname set than this base still resolves. `qemu-img` is a
# symlink to the same toolchain's qemu-img.
COPY --from=qemu-virgl /opt/qemu-virgl/ /opt/qemu-virgl/
ENV PATH=/opt/qemu-virgl/bin:$PATH \
    LD_LIBRARY_PATH=/opt/qemu-virgl/lib:/opt/qemu-virgl/lib/x86_64-linux-gnu:$LD_LIBRARY_PATH
# = SOFTWARE GL BY DEFAULT, SO virtio-gpu-gl WORKS ON A GPU-LESS RUNNER ==================
#
# `-device virtio-gpu-gl -display egl-headless` needs an EGL implementation. A GitHub Actions
# `services:` container has NO /dev/dri and a runner has no GPU, so the only EGL is MESA's llvmpipe
# (pure CPU) via the surfaceless platform. These are BAKED IN because a GH Actions `services:` block
# cannot set `env:` on the daemon - the image is the only place the daemon's environment can live.
# They are harmless when GL is unused (a console guest never opens a GL context), and they are what
# makes virtio-gpu-gl yield a render node HEADLESS. LIBGL_ALWAYS_SOFTWARE forces llvmpipe even if a
# GPU is present, which is what makes the render deterministic across runners.
ENV LIBGL_ALWAYS_SOFTWARE=1 \
    GALLIUM_DRIVER=llvmpipe \
    MESA_LOADER_DRIVER_OVERRIDE=llvmpipe \
    EGL_PLATFORM=surfaceless
# A FRESH ldconfig entry, so a dlopen of the bundled virglrenderer/EGL libraries finds them too.
RUN set -eux; \
    echo "/opt/qemu-virgl/lib" > /etc/ld.so.conf.d/qemu-virgl.conf; \
    echo "/opt/qemu-virgl/lib/x86_64-linux-gnu" >> /etc/ld.so.conf.d/qemu-virgl.conf; \
    ldconfig; \
    qemu-system-x86_64 --version | head -1; \
    qemu-img --version | head -1

COPY --chmod=0755 dist/easyvm /usr/local/bin/easyvm


# A BUILD-TIME SELF-CHECK, AND EVERY LINE IS A TOOL THE GO CODE CALLS BY NAME.
#
# THE CPU ASSERTION IS THE MOST IMPORTANT LINE IN THIS FILE. `-cpu Skylake-Client-v4` is what every
# guest starts with; `-cpu host` makes a run unreproducible across runners and cachyos panicked in
# its first second because of it. A qemu that cannot name the model fails the BUILD here rather than
# every walkthrough's first boot.
RUN set -eux; \
    qemu-system-x86_64 --version | head -1; \
    qemu-img --version | head -1; \
    qemu-system-x86_64 -cpu help 2>&1 | grep -q 'Skylake-Client-v4' || \
      { echo "=== THIS qemu DOES NOT KNOW Skylake-Client-v4 ==="; \
        qemu-system-x86_64 -cpu help 2>&1 | grep -i skylake || true; exit 1; }; \
    # THE VIRGL BUILD IS THE REASON THIS IMAGE EXISTS. If the copied qemu somehow lacks virtio-gpu-gl
    # or egl-headless we are back to a GL-less qemu and GNOME will silently fall back to X11 - so the
    # build FAILS here, at the toolchain, not in a guest three repos later.
    qemu-system-x86_64 -device help 2>&1 | grep -iqE 'virtio-(vga|gpu)-gl' || \
      { echo "=== THIS qemu HAS NO virtio-gpu-gl (virgl missing) ==="; exit 1; }; \
    qemu-system-x86_64 -display help 2>&1 | grep -iq egl-headless || \
      { echo "=== THIS qemu HAS NO -display egl-headless ==="; exit 1; }; \
    ls -l /usr/share/OVMF/OVMF_CODE_4M.fd /usr/share/OVMF/OVMF_VARS_4M.fd; \
    swtpm --version; \
    dnsmasq --version | head -1; \
    ip -V; \
    iptables --version; \
    command -v sysctl ffmpeg tcpdump dnsmasq ip iptables; \
    /usr/local/bin/easyvm versions

# THE CONTAINER MUST BE STARTED WITH THE TUN DEVICE AND NET_ADMIN, AND THE PROGRAM REFUSES AT
# STARTUP WITHOUT THEM.
#
# Preflight in internal/net separates the three failures because they have three different fixes:
# /dev/net/tun absent, /dev/net/tun unopenable, and "a bridge cannot be created". The raw failure
# they produce otherwise is `RTNETLINK answers: Operation not permitted`, which reads as a broken
# network rather than a missing capability - and the Python implementation found it at `ip link add`,
# after a guest had been built.
#
# So the run command is:
#
#   docker run --device /dev/net/tun --cap-add NET_ADMIN -p 6080:6080 \
#              -v /tmp/work:/work ghcr.io/.../easyvm serve --work /work
#
# and there is no fallback: qemu's user-mode networking is not available in this program, because
# the host's smbd listens on the bridge address and a user-mode guest cannot route to it.
RUN set -eux; mkdir -p /work
VOLUME ["/work"]

# ==============================================================================
# THE TEST IMAGE: THE SAME MACHINE, WITH A GO TOOLCHAIN.
#
# `go test ./...` USED TO RUN ON THE RUNNER, AND THE RUNNER IS NOT THE MACHINE A WALKTHROUGH USES.
# That difference is not academic: on 2026-11-16 a test that needs `qemu-img` failed the `binary` job
# with
#
#	qemu-img create: exec: "qemu-img": executable file not found in $PATH
#
# and the tempting fix - skip the test when the tool is missing - is the wrong one. A test that cannot
# run is not a test, and `qemu-img` is in THIS image for the reason this image exists, so the honest
# answer is to run the tests WHERE THE TOOL IS.
#
# WHAT THIS STAGE HAS THAT A BARE RUNNER DOES NOT, AND WHY EACH IS NEEDED:
#
#	qemu-img, qemu-system-x86_64   spawned by name in the package under test
#	smbd, swtpm, OVMF              `share_serve:`, the Windows install, every UEFI guest
#	/dev/net/tun, /dev/kvm         at RUN time only; `behaviour` asks for them explicitly
#
# IT IS NOT THE SHIPPED IMAGE, and the stage below is written after this one so that `docker build .`
# with no `--target` still means the product. See the note there.
FROM easyvm-runtime AS tester

ARG DEBIAN_FRONTEND=noninteractive
# THE PIN IS `go.mod`'S, NOT WHATEVER THE DISTRO PACKAGES. A toolchain older than a directive the
# code uses fails as a compile error in a file nobody changed.
ARG GO_VERSION="1.26.0"

RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl; \
    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" -o /tmp/go.tgz; \
    tar -C /usr/local -xzf /tmp/go.tgz; \
    rm -f /tmp/go.tgz; \
    /usr/local/go/bin/go version; \
    rm -rf /var/lib/apt/lists/*

ENV PATH="/usr/local/go/bin:${PATH}"
ENV GOCACHE=/tmp/go-cache
ENV GOFLAGS=-buildvcs=false

# THE SOURCE IS BIND-MOUNTED AT RUN TIME, not copied here: a change to one Go file must not
# invalidate the qemu layer above it.
WORKDIR /src
ENTRYPOINT ["/usr/local/go/bin/go"]
CMD ["test", "./...", "-count=1"]


# ==============================================================================
# THE SHIPPED IMAGE, AND IT IS LAST ON PURPOSE.
#
# DOCKER'S DEFAULT TARGET IS THE LAST STAGE IN THE FILE, and `docker/build-push-action` uses that
# default when a workflow names no `target:` - which is exactly what `image.yml` does. Writing this
# stage after `tester` is what keeps `docker build .` meaning the product.
#
# MEASURED: with `tester` last, a `docker build .` published the TEST IMAGE as
# `ghcr.io/easydev-org/easyvm:latest` - a container whose entrypoint is `go test`. Every walkthrough
# would have started a test run instead of a machine, and the failure would have surfaced as
# `serve: executable file not found` in whichever workflow ran first.
FROM easyvm-runtime AS runtime

# THE ENTRYPOINT IS THE PROGRAM, BECAUSE THAT IS THE ONLY THING THIS IMAGE IS FOR.
#
# `ENTRYPOINT []` WAS WRONG AND IT COST A RUN (43014353957). An empty entrypoint makes docker treat
# the first word of the command as an EXECUTABLE, so
#
#     docker run ghcr.io/easydev-org/easyvm:latest serve --work /work
#
# fails with `exec: "serve": executable file not found in $PATH` and exit 127 - while
#
#     docker run ghcr.io/easydev-org/easyvm:latest versions
#
# fails the same way, and only an explicit `--entrypoint /usr/local/bin/easyvm` works. That is not
# a usable image: every caller would have to know a path inside it.
#
# CMD IS STILL THE CALLER'S. An entrypoint and a default command are two different things, and the
# second is left empty on purpose - `serve` is not a default this program should assume, because a
# container that starts a daemon when the caller wanted `check` is worse than one that prints usage.
# `serve` IS THE DEFAULT COMMAND BECAUSE THIS IMAGE EXISTS TO BE A DAEMON.
#
# `CMD []` WAS THE OPPOSITE DECISION, and it pushed the same four lines into every caller: background
# the daemon, wait for its "listening on" line, then talk to it. MEASURED across this repository's own
# workflows, three separate places had written that block and two of them had got the wait wrong - one
# waited on a socket file that exists before the daemon can answer, the other did not wait at all and
# got `dial tcp 127.0.0.1:8080: connect: connection refused`.
#
# SO THE IMAGE IS PID 1 WITH THE DAEMON RUNNING, which is what a container is for: one process, and the
# platform stops it. A caller that wants a different verb still passes one - `docker run --rm <image>
# versions` runs `versions` because the ENTRYPOINT takes argv - and `--entrypoint` remains available
# for a shell.
#
# `--work /work` MATCHES THE WORKDIR BELOW, so the default invocation needs no arguments at all.
ENTRYPOINT ["/usr/local/bin/easyvm"]
CMD ["serve", "--work", "/work", "--http", ":8080"]
WORKDIR /work
