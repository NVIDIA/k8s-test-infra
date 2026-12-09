# Copyright 2026 NVIDIA CORPORATION
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Release builds resolve dependencies through NVIDIA's Artifactory rather than
# the public proxy. The credential is a short-lived bearer token, so it arrives
# as a BuildKit secret: a --build-arg would be recorded in image history, and
# the GOAUTH helper the runner writes does not cross into a build stage on its
# own. GOPROXY carries no credential, so it is an ordinary build arg.
#
# Both default to the public path, so `docker build` with no arguments still
# works. The publish workflow overrides GOPROXY and mounts the secret.
ARG GOLANG_VERSION=1.27.4
FROM golang:${GOLANG_VERSION}-bookworm AS builder
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY} \
    GOSUMDB=sum.golang.org \
    GONOPROXY=none \
    GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
# The mount lasts only for this RUN; the later build steps read the module cache
# it populates and need no credential.
RUN --mount=type=secret,id=goauth,mode=0500 \
    if [ -f /run/secrets/goauth ]; then export GOAUTH=/run/secrets/goauth; fi; \
    go mod download
COPY api/ api/
COPY pkg/ pkg/
COPY cmd/ cmd/
COPY internal/ internal/
COPY shims/ shims/
COPY Makefile ./
RUN cd pkg/gpu/mocknvml && make clean && make
RUN cd shims/libcuda && make clean && make
RUN cd shims/libibmock && make clean && make
RUN cd shims/libmockfs && make clean && make

RUN make build

# The NVIDIA Container Toolkit binaries the node daemon installs on each node
# (MEP-0006): the runtime, its CDI hook and nvidia-ctk, taken from the toolkit's
# own image. Its rpm tree is built on CentOS 7, so the binaries need glibc 2.17
# or later on the host. Pinned by the multi-architecture index digest.
FROM nvcr.io/nvidia/k8s/container-toolkit:v1.20.2@sha256:58b5a82a618b531747e7c287c91a6c9f346de108fb935050ce356acdacbbc57d AS container-toolkit

# lldpd for the node's LLDP neighbors (docs/components/node-daemon.md#lldp-neighbors).
# The release is a contract with readers' lldpcli, and bookworm's 1.0.16 can't
# talk to the 1.0.18 that Ubuntu 24.04 ships, so the image builds 1.0.18 from
# Debian trixie's source package, which apt verifies against trixie's signed
# Release file, on the runtime's own bookworm base. No SNMP or XML: only
# libevent, libcap and libbsd, about 2 MB. It takes trixie's current
# revision of 1.0.18, so a Debian update of the package doesn't break the
# build, and fails if trixie moves to another release.
FROM debian:trixie-slim AS lldpd-source
ARG LLDPD_VERSION=1.0.18
RUN set -eux; \
    sed -i 's/^Types: deb$/Types: deb deb-src/' /etc/apt/sources.list.d/debian.sources; \
    apt-get update; \
    apt-get install -y --no-install-recommends dpkg-dev; \
    mkdir /work; cd /work; \
    apt-get source --only-source lldpd/trixie; \
    mv "lldpd-${LLDPD_VERSION}" /src

FROM debian:bookworm-slim AS lldpd
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends gcc libc6-dev make pkg-config libevent-dev libcap-dev libbsd-dev
COPY --from=lldpd-source /src /src
WORKDIR /src
RUN set -eux; \
    ./configure --prefix=/usr --sysconfdir=/etc --localstatedir=/var \
        --without-snmp --without-xml --without-readline --without-seccomp \
        --with-privsep-user=_lldpd --with-privsep-group=_lldpd --with-privsep-chroot=/run/lldpd \
        --disable-shared --enable-static; \
    make -j"$(nproc)"; \
    make install DESTDIR=/out; \
    install -D -m 0644 debian/copyright /out/usr/share/doc/lldpd/copyright; \
    /out/usr/sbin/lldpd -v

# rdma-core for the verbs and InfiniBand tools and the mlx5 provider. bookworm
# ships 44, whose libmlx5 predates ConnectX-9 (15b3:1025, first listed in
# 54.0), so libibverbs drops a ConnectX-9 it cannot match to a provider and
# ibv_devinfo lists none of the ConnectX-9 on a vrnvl72 node. 55.0 is the last
# release before 56.0, from which libibmad sends SMPs only through a port with
# its SM enabled: a multi-plane InfiniBand port has its SM disabled and leaves
# that to SMI plane devices Mokka doesn't render yet (#1553), so iblinkinfo,
# ibnetdiscover and sminfo would fail on gb300. This builds the pinned upstream
# release on the runtime's own bookworm base, so the tools keep bookworm's
# glibc floor: the node agent injects them into workload pods, where they run
# on the workload image's glibc (build/bundle-ib-tools.sh). The tag is signed
# by the rdma-core maintainers; the checksum pins the release tarball. No
# pyverbs, man pages or static libraries.
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS rdma-core
ARG RDMA_CORE_VERSION=55.0
ARG RDMA_CORE_SHA256=6f8b97267807cdae54845f542ee3d75de80fdc24fe2632f5db1573ecef132d0f
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl gcc libc6-dev cmake ninja-build \
        pkg-config python3 libnl-3-dev libnl-route-3-dev; \
    curl -fsSL -o /tmp/rdma-core.tar.gz \
        "https://github.com/linux-rdma/rdma-core/releases/download/v${RDMA_CORE_VERSION}/rdma-core-${RDMA_CORE_VERSION}.tar.gz"; \
    echo "${RDMA_CORE_SHA256}  /tmp/rdma-core.tar.gz" | sha256sum -c -; \
    mkdir /src; \
    tar -xzf /tmp/rdma-core.tar.gz -C /src --strip-components=1; \
    cmake -S /src -B /build -GNinja -DCMAKE_BUILD_TYPE=Release \
        -DCMAKE_INSTALL_PREFIX=/usr -DCMAKE_INSTALL_LIBDIR="lib/$(gcc -print-multiarch)" \
        -DCMAKE_INSTALL_SYSCONFDIR=/etc -DCMAKE_INSTALL_RUNDIR=/run \
        -DNO_PYVERBS=1 -DNO_MAN_PAGES=1 -DENABLE_STATIC=0; \
    ninja -C /build; \
    DESTDIR=/out ninja -C /build install; \
    # Only the tools, libraries, providers and their config reach the image:
    # no headers, service units, udev rules or module options. \
    rm -rf /out/usr/include /out/usr/lib/*/pkgconfig /out/usr/lib/systemd /out/usr/lib/sysusers.d \
        /out/usr/lib/udev /out/etc/init.d /out/etc/modprobe.d; \
    for f in /src/COPYING.*; do install -D -m 0644 "$f" "/out/usr/share/doc/rdma-core/$(basename "$f")"; done; \
    LD_LIBRARY_PATH="/out/usr/lib/$(gcc -print-multiarch)" /out/usr/sbin/ibstat -V

# Every nvidia-smi the image ships, one per driver branch, each in a directory
# named after the driver it came from (/out/<version>/nvidia-smi). A real node's
# nvidia-smi always comes with its driver, and the NVML field ids and NVLink
# count it reads changed between branches, so the node agent stages the one
# matching the profile's driver (internal/agent/gpudriver/nvidia_smi.go).
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS nvidia-smi
ARG TARGETARCH
# 580 from NVIDIA's CUDA repository (Ubuntu 22.04: glibc 2.35, runs on
# bookworm). It renders the full GB200/GB300 NVLink5 surface (`nvlink
# -e/-info/-gLowPwrInfo/-gLWidth`). 580.65.06-0ubuntu1 is the only
# nvidia-utils-580 there that ships the binary (later 580.x are transitional
# dummies) and matches the 580 profiles' driver_version. See
# NVIDIA/k8s-test-infra#371.
ARG NVIDIA_SMI_580_PACKAGE=nvidia-utils-580=580.65.06-0ubuntu1
# 615 from Canonical's archive. NVIDIA's CUDA repositories carry no 615
# nvidia-utils package yet; Canonical's does, repackaging the binaries of
# NVIDIA's 615.71.09 installer (the arm64 nvidia-smi is byte-identical to the
# installer's), in a 640 KB package instead of the whole driver. The checksums
# pin the bytes, so any source will do; the first that serves them wins.
# Ubuntu has superseded the package with a transitional one (0ubuntu0.22.04.2
# depends on nvidia-utils-620-server), so the archive pools no longer carry it.
# snapshot.ubuntu.com keeps it for amd64; Launchpad keeps it for both, when it
# is up. {deb} is the package's file name.
ARG NVIDIA_SMI_615_PACKAGE=nvidia-utils-615-server_615.71.09-0ubuntu0.22.04.1
ARG NVIDIA_SMI_615_URLS="https://snapshot.ubuntu.com/ubuntu/20261201T000000Z/pool/multiverse/n/nvidia-graphics-drivers-615-server/{deb} https://launchpad.net/ubuntu/+archive/primary/+files/{deb}"
ARG NVIDIA_SMI_615_SHA256_AMD64=9294fabc15010dee248244fb6b4fd7f2dc093fab65508428c86ef404ad3a731e
ARG NVIDIA_SMI_615_SHA256_ARM64=b1646aad3b9acb1439c3b6ea94de8c8946b631ee9edb962ea5e5ea2b29c85b5a
# When no package source answers, nvidia-smi comes from NVIDIA's own 615.71.09
# installer: the same binary (identical sections and build id; only the RPATH
# patched below differs), in a 390 MB download. The installer is never run: its
# zstd payload is unpacked directly. Only arm64 needs this fallback, since
# snapshot.ubuntu.com does not serve ports; an architecture with no installer
# checksum pinned skips it. {arch} is aarch64 or x86_64.
ARG NVIDIA_SMI_615_INSTALLER_URL="https://download.nvidia.com/XFree86/Linux-{arch}/615.71.09/NVIDIA-Linux-{arch}-615.71.09.run"
ARG NVIDIA_SMI_615_INSTALLER_SHA256_ARM64=21b7a442113b7057e69cf65a2d8f4d0d8705ec2a0d67ed906fbb1177810e8163
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl gnupg2 patchelf zstd; \
    # stage <extracted package root> <driver version>
    stage() { install -D -m 0755 "$1/usr/bin/nvidia-smi" "/out/$2/nvidia-smi"; }; \
    # Map TARGETARCH to NVIDIA's repository path: amd64 -> x86_64, arm64 -> sbsa.
    repo_arch=$(case "${TARGETARCH}" in arm64) echo sbsa;; *) echo x86_64;; esac); \
    repo="https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2204/${repo_arch}"; \
    curl -fsSL "${repo}/3bf863cc.pub" | gpg --dearmor -o /usr/share/keyrings/nvidia.gpg; \
    echo "deb [signed-by=/usr/share/keyrings/nvidia.gpg] ${repo} /" > /etc/apt/sources.list.d/nvidia.list; \
    apt-get update; \
    cd /tmp; \
    apt-get download "${NVIDIA_SMI_580_PACKAGE}"; \
    dpkg-deb -x /tmp/nvidia-utils-580_*.deb /tmp/580; \
    version="${NVIDIA_SMI_580_PACKAGE#*=}"; \
    stage /tmp/580 "${version%%-*}"; \
    case "${TARGETARCH}" in \
      amd64) sha256="${NVIDIA_SMI_615_SHA256_AMD64}"; run_arch=x86_64; run_sha256= ;; \
      arm64) sha256="${NVIDIA_SMI_615_SHA256_ARM64}"; run_arch=aarch64; run_sha256="${NVIDIA_SMI_615_INSTALLER_SHA256_ARM64}" ;; \
      *) echo "no 615 nvidia-smi pinned for ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    deb="${NVIDIA_SMI_615_PACKAGE}_${TARGETARCH}.deb"; \
    got=; \
    for url in ${NVIDIA_SMI_615_URLS}; do \
      url=$(echo "${url}" | sed "s|{deb}|${deb}|"); \
      if curl -fsSL --connect-timeout 20 --max-time 300 -o "/tmp/${deb}" "${url}" \
          && echo "${sha256}  /tmp/${deb}" | sha256sum -c -; then got="${url}"; break; fi; \
      echo "nvidia-smi 615: ${url} did not serve the pinned package; trying the next source" >&2; \
      rm -f "/tmp/${deb}"; \
    done; \
    if [ -n "${got}" ]; then \
      dpkg-deb -x "/tmp/${deb}" /tmp/615; \
    elif [ -n "${run_sha256}" ]; then \
      url=$(echo "${NVIDIA_SMI_615_INSTALLER_URL}" | sed "s|{arch}|${run_arch}|g"); \
      echo "nvidia-smi 615: no package source answered; using ${url}" >&2; \
      curl -fsSL --connect-timeout 20 --max-time 1200 -o /tmp/615.run "${url}"; \
      echo "${run_sha256}  /tmp/615.run" | sha256sum -c -; \
      # A makeself archive: a shell header whose skip= line gives the line
      # the compressed payload starts on.
      skip=$(head -n 20 /tmp/615.run | sed -n 's/^skip=//p'); \
      mkdir -p /tmp/615/usr/bin; \
      tail -n +"${skip}" /tmp/615.run | zstd -dc | tar -x -C /tmp/615/usr/bin nvidia-smi; \
      rm -f /tmp/615.run; \
    else \
      echo "no source served ${deb} with the pinned checksum" >&2; exit 1; \
    fi; \
    version="${NVIDIA_SMI_615_PACKAGE#*_}"; \
    stage /tmp/615 "${version%%-*}"; \
    # Set RPATH so nvidia-smi finds libs relative to its own location
    # ($ORIGIN/../lib64). This makes it work in every mount context:
    # /run/nvidia/driver/usr/bin/, /var/lib/nvml-mock/driver/usr/bin/, and
    # CDI-injected /usr/bin/.
    for smi in /out/*/nvidia-smi; do patchelf --set-rpath '$ORIGIN/../lib64' "${smi}"; done

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
ARG TARGETARCH
COPY --from=nvidia-smi /out/ /usr/local/libexec/nvml-mock/nvidia-smi/
COPY --from=container-toolkit \
    /artifacts/rpm/usr/bin/nvidia-container-runtime \
    /artifacts/rpm/usr/bin/nvidia-ctk \
    /artifacts/rpm/usr/bin/nvidia-cdi-hook \
    /usr/local/libexec/nvml-mock/container-toolkit/
COPY --from=container-toolkit /licenses/LICENSE /usr/local/libexec/nvml-mock/container-toolkit/LICENSE
COPY --from=builder /src/pkg/gpu/mocknvml/libnvidia-ml.so.* /usr/local/lib/
COPY --from=builder /src/shims/libcuda/libcuda.so.* /usr/local/lib/
COPY --from=builder /src/shims/libibmock/libibmocksys.so.* /usr/local/lib/
COPY --from=builder /src/shims/libibmock/libibmockumad.so.* /usr/local/lib/
COPY --from=builder /src/shims/libibmock/libibmockverbs.so.* /usr/local/lib/
COPY --from=builder /src/shims/libmockfs/libmockfs.so.* /usr/local/lib/
COPY --from=builder /src/dist/nri-plugin /usr/local/bin/nri-plugin
COPY --from=builder /src/dist/nvml-mock-ctl /usr/local/bin/nvml-mock-ctl
COPY --from=builder /src/dist/check-fabric     /usr/local/bin/check-fabric
COPY --from=builder /src/dist/node-agent /usr/local/bin/node-agent
COPY --from=builder /src/dist/mokka-kubelet-helper /usr/local/bin/mokka-kubelet-helper
# Static: the node agent installs it on the node, and the container runtime
# runs it there, outside this image.
COPY --from=builder /src/dist/mokka-procfs-hook /usr/local/bin/mokka-procfs-hook
COPY --from=builder /src/dist/nvidia-imex-shim /usr/local/bin/nvidia-imex-shim
COPY --from=lldpd /out/usr/sbin/lldpd /out/usr/sbin/lldpcli /usr/sbin/
COPY --from=lldpd /out/usr/share/doc/lldpd/copyright /usr/share/doc/lldpd/copyright
COPY --from=rdma-core /out/ /
# Build-time only: it needs ldd and patchelf, both purged from the final image.
COPY deployments/nvml-mock/build/bundle-ib-tools.sh /usr/local/bin/bundle-ib-tools.sh
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates patchelf \
        pciutils \
        kmod \
        libnl-3-200 libnl-route-3-200 \
        libevent-2.1-7 libcap2 libbsd0; \
    # lldpd drops privileges to _lldpd in a chroot at /run/lldpd. \
    useradd --system --user-group --home-dir /run/lldpd --shell /usr/sbin/nologin _lldpd; \
    mkdir -p /run/lldpd; \
    # libibverbs prints "couldn't open config directory '/etc/libibverbs.d'"
    # when the dir is missing. The rdma-core stage ships .driver files there,
    # but keep an explicit mkdir as a belt-and-braces guarantee so the
    # warning never appears even if the providers are dropped. \
    mkdir -p /etc/libibverbs.d; \
    # The nvidia-smi on the image's own PATH is the oldest bundled one, as a
    # bare `docker run` gets. In the DaemonSet the node agent points it at the
    # one it stages for the profile's driver.
    ln -s "$(ls -d /usr/local/libexec/nvml-mock/nvidia-smi/*/nvidia-smi | sort -V | head -n 1)" \
        /usr/local/bin/nvidia-smi; \
    # The InfiniBand CLI tools get the same RPATH treatment as nvidia-smi: the node
    # agent's infiniband simulator relocates them into the node overlay, where
    # their libibmad/libibumad/libibverbs/libnl dependencies are not on any
    # default search path. The script stages that closure next to them and bakes
    # in the RPATH. Injected containers therefore run them straight from a
    # minimal image that ships no IB libraries at all.
    # See NVIDIA/k8s-test-infra#438.
    sh /usr/local/bin/bundle-ib-tools.sh; \
    # The loader reaches /usr/local/lib only through ld.so.cache, which apt's
    # triggers happen to rebuild in this layer. Do it explicitly so a client
    # that dlopens libnvidia-ml.so.1, nvidia-smi included, keeps resolving it
    # if these apt steps ever move or go away.
    ldconfig; \
    rm -rf /var/lib/apt/lists/*; \
    # ca-certificates stays: the node agent verifies NVIDIA's TLS certificate
    # when it downloads IMEX (the IMEXDownload feature gate).
    apt-get purge -y --auto-remove patchelf
