# syntax=docker/dockerfile:1
# Unified Native Hanzo OS Runner (oci.hanzo.ai/hanzoai/runner) for hanzo-vm.
#
# 100% sovereign supply chain:
#   - Reproducible Nix store closure locked to hanzoai/os nixpkgs (flake.lock)
#   - First-party hanzoai/runner compiled directly from this repo's source with
#     github.com/hanzoai/act zero-Docker native hanzo-vm (:host) executor,
#     Pure-PQ ZAP broker, and native Pure-PQ OCI v2 image pusher (`runner oci-push`)
#   - First-party hanzoai/spa (`spa`) compiled from source, and the released
#     hanzoai/cli (`hanzo`) and Bun 1.3.9 binaries pinned by their SHA-256
#   - Go 1.27.5 toolchain + Rust 1.100.1 + CMake/Perl/Clang/libclang + Node 22 + Python/uv + Bun 1.3.9/pnpm
#   - bison, flex and zlib's headers and library, which a plain ./configure && make finds
#   - The tool and action caches a job's setup steps read, filled at build time
#   - Zero unverified binary downloads, zero Docker daemon, zero plain HTTP, zero .svc

# The released programs the image carries, each pinned by its SHA-256.
FROM scratch AS release-amd64
ADD --checksum=sha256:e79c7e812232f37ecd25802e54f1e39b092720b5bab2eff93c4b22ff411020ac \
    https://github.com/hanzoai/cli/releases/download/v8.6.7/hanzo-linux-amd64.tar.gz /hanzo.tar.gz
ADD --checksum=sha256:4680e80e44e32aa718560ceae85d22ecfbf2efb8f3641782e35e4b7efd65a1aa \
    https://github.com/oven-sh/bun/releases/download/bun-v1.3.9/bun-linux-x64.zip /bun.zip

FROM scratch AS release-arm64
ADD --checksum=sha256:4ce49b78f4daa4fbbde7e429ef1d5a2f901b967aaaa8e3bb7146a990a60d78b5 \
    https://github.com/hanzoai/cli/releases/download/v8.6.7/hanzo-linux-arm64.tar.gz /hanzo.tar.gz
ADD --checksum=sha256:a2c2862bcc1fd1c0b3a8dcdc8c7efb5e2acd871eb20ed2f17617884ede81c844 \
    https://github.com/oven-sh/bun/releases/download/bun-v1.3.9/bun-linux-aarch64.zip /bun.zip

FROM release-${TARGETARCH} AS release

FROM golang:1.27.5-bookworm AS go-builder

ARG SPA_REPO=https://github.com/hanzoai/spa.git
ARG SPA_REF=main
ARG SPA_VERSION=v1.4.13

WORKDIR /build
ENV GIT_TERMINAL_PROMPT=0 \
    CGO_ENABLED=0 \
    GOFLAGS="-mod=readonly -p=2" \
    GOPROXY="https://pkg.hanzo.ai/v1/packages/hanzoai/go,https://proxy.golang.org,direct" \
    GONOSUMDB="github.com/hanzoai/*,hanzo.ai/*,github.com/zap-proto/*,zap-proto.io/*"
COPY go.mod go.sum ./
RUN --mount=type=secret,id=GIT_AUTH_TOKEN,required=false \
    --mount=type=bind,source=scripts/gitconfig,target=/run/hanzo.gitconfig \
    set -eu; \
    export GIT_CONFIG_GLOBAL=/run/hanzo.gitconfig; \
    go mod download
COPY main.go ./
COPY internal ./internal
RUN --mount=type=secret,id=GIT_AUTH_TOKEN,required=false \
    --mount=type=bind,source=scripts/gitconfig,target=/run/hanzo.gitconfig \
    set -eu; \
    export GIT_CONFIG_GLOBAL=/run/hanzo.gitconfig; \
    go build -trimpath -ldflags="-s -w" -o /out/runner .; \
    git clone --depth 1 --branch "${SPA_REF}" "${SPA_REPO}" /tmp/spa; \
    (cd /tmp/spa && GOWORK=off go build -trimpath -ldflags="-s -w -X main.version=${SPA_VERSION}" -o /out/spa .); \
    rm -rf /tmp/spa

FROM nixos/nix:2.28.5 AS nix-builder

ARG TARGETARCH

WORKDIR /build
COPY flake.nix flake.lock runner.version ./
COPY scripts ./scripts
COPY --from=go-builder /out/runner /tmp/out/runner
COPY --from=go-builder /out/spa /tmp/out/spa
COPY --from=go-builder /usr/local/go /tmp/out/go
COPY --from=release / /tmp/out/

# Materialize the reproducible Hanzo OS Runner Nix environment + full store closure,
# install first-party runner/spa, the hanzo CLI, Bun and Go 1.27.5, and fill the tool and
# action caches. The store closure is dealt into eight trees, largest path first onto
# the smallest, so that the image has no layer too large to move in one request.
RUN set -eu; \
    printf 'experimental-features = nix-command flakes\nfilter-syscalls = false\n' >> /etc/nix/nix.conf; \
    nix build --no-link --print-out-paths .#runnerEnv > /tmp/env-path; \
    env_path="$(cat /tmp/env-path)"; \
    mkdir -p /layers/0/nix/store /layers/1/nix/store /layers/2/nix/store /layers/3/nix/store \
      /layers/4/nix/store /layers/5/nix/store /layers/6/nix/store /layers/7/nix/store; \
    mkdir -p /rootfs/bin \
      /rootfs/usr/bin \
      /rootfs/usr/local/bin \
      /rootfs/lib \
      /rootfs/lib64 \
      /rootfs/work \
      /rootfs/data \
      /rootfs/tmp \
      /rootfs/var/tmp \
      /rootfs/run/hanzo-broker \
      /rootfs/etc/hanzo/pq-zap-tls \
      /rootfs/opt/hostedtoolcache \
      /rootfs/home/sandbox/.local/bin \
      /rootfs/home/sandbox/.cache/act \
      /rootfs/home/sandbox/.cache \
      /rootfs/home/sandbox/.config; \
    nix path-info -r -s "$env_path" > /tmp/closure; \
    sort -k2,2nr /tmp/closure | { \
      s0=0 s1=0 s2=0 s3=0 s4=0 s5=0 s6=0 s7=0; \
      while read -r sp size; do \
        least=0; \
        for i in 1 2 3 4 5 6 7; do \
          if eval "[ \$s$i -lt \$s$least ]"; then least=$i; fi; \
        done; \
        eval "s$least=\$((s$least + size))"; \
        cp -a "$sp" "/layers/$least/nix/store/"; \
      done; \
    }; \
    cp -a "$env_path"/* /rootfs/; \
    if [ -e /rootfs/lib/ld-linux-x86-64.so.2 ]; then \
      ln -sf /lib/ld-linux-x86-64.so.2 /rootfs/lib64/ld-linux-x86-64.so.2; \
    fi; \
    ln -sf /bin/env /rootfs/usr/bin/env; \
    ln -sf /bin/bash /rootfs/bin/sh; \
    cp runner.version /rootfs/etc/runner-version; \
    rm -rf /rootfs/usr/local/go /rootfs/bin/go /rootfs/bin/gofmt /rootfs/usr/local/bin/go /rootfs/usr/local/bin/gofmt; \
    cp -a /tmp/out/go /rootfs/usr/local/go; \
    ln -sf /usr/local/go/bin/go /rootfs/usr/local/bin/go; \
    ln -sf /usr/local/go/bin/gofmt /rootfs/usr/local/bin/gofmt; \
    ln -sf /usr/local/go/bin/go /rootfs/bin/go; \
    ln -sf /usr/local/go/bin/gofmt /rootfs/bin/gofmt; \
    install -m 0755 /tmp/out/runner /rootfs/bin/runner; \
    ln -sf /bin/runner /rootfs/usr/local/bin/runner; \
    ln -sf /bin/runner /rootfs/bin/hanzo-runner; \
    ln -sf /bin/hanzo-runner /rootfs/usr/local/bin/hanzo-runner; \
    install -m 0755 /tmp/out/spa /rootfs/bin/spa; \
    ln -sf /bin/spa /rootfs/usr/local/bin/spa; \
    tar -xzf /tmp/out/hanzo.tar.gz -C /rootfs/bin hanzo; \
    chmod 0755 /rootfs/bin/hanzo; \
    ln -sf /bin/hanzo /rootfs/usr/local/bin/hanzo; \
    "$env_path/bin/unzip" -q /tmp/out/bun.zip -d /tmp/out/bun; \
    install -m 0755 /tmp/out/bun/*/bun /rootfs/bin/bun; \
    ln -sf bun /rootfs/bin/bunx; \
    mkdir -p /rootfs/home/sandbox/.bun/bin; \
    ln -s /bin/bun /rootfs/home/sandbox/.bun/bin/bun; \
    ln -sf /opt/hostedtoolcache /rootfs/home/sandbox/.cache/act/tool_cache; \
    case "$TARGETARCH" in amd64) arch=x64 ;; arm64) arch=arm64 ;; *) exit 1 ;; esac; \
    tools=/rootfs/opt/hostedtoolcache; \
    mkdir -p "$tools/go/1.27.5"; \
    ln -s /usr/local/go "$tools/go/1.27.5/$arch"; \
    : > "$tools/go/1.27.5/$arch.complete"; \
    node="$(readlink -e "$env_path/bin/node")"; \
    version="$("$node" --version)"; version="${version#v}"; \
    mkdir -p "$tools/node/$version"; \
    cp -a "${node%/bin/node}" "$tools/node/$version/$arch"; \
    chmod -R u+w "$tools/node/$version/$arch"; \
    grep -rIl '^#!/nix/store/[^ ]*/bin/node' "$tools/node/$version/$arch/lib/node_modules" | \
      while IFS= read -r script; do "$env_path/bin/sed" -i '1s|^#!.*|#!/usr/bin/env node|' "$script"; done; \
    : > "$tools/node/$version/$arch.complete"; \
    while read -r uses commit; do \
      dir="/rootfs/home/sandbox/.cache/act/$(printf '%s' "$uses" | sha256sum | cut -d' ' -f1)"; \
      GIT_TERMINAL_PROMPT=0 git clone --quiet "https://github.com/${uses%@*}.git" "$dir"; \
      git -C "$dir" cat-file -e "$commit^{commit}" 2>/dev/null || git -C "$dir" fetch --quiet origin "$commit"; \
      ref="refs/tags/${uses##*@}"; \
      git -C "$dir" show-ref --quiet --verify "$ref" || ref="refs/remotes/origin/${uses##*@}"; \
      git -C "$dir" update-ref "$ref" "$commit"; \
      git -C "$dir" checkout --quiet --detach "$commit"; \
    done < scripts/actions.txt; \
    rm -rf /tmp/out; \
    chmod 1777 /rootfs/tmp /rootfs/var/tmp /rootfs/work /rootfs/data /rootfs/run/hanzo-broker; \
    chown -R 1000:1000 /rootfs/opt/hostedtoolcache /rootfs/work /rootfs/data /rootfs/home/sandbox

FROM scratch

COPY --from=nix-builder /layers/0/ /
COPY --from=nix-builder /layers/1/ /
COPY --from=nix-builder /layers/2/ /
COPY --from=nix-builder /layers/3/ /
COPY --from=nix-builder /layers/4/ /
COPY --from=nix-builder /layers/5/ /
COPY --from=nix-builder /layers/6/ /
COPY --from=nix-builder /layers/7/ /
COPY --from=nix-builder /rootfs/ /

ENV PATH=/home/sandbox/.local/bin:/usr/local/go/bin:/usr/local/bin:/bin \
    HOME=/home/sandbox \
    HANZO_WORK_DIR=/work \
    HANZO_DATA_DIR=/data \
    HANZO_VM_RUNTIME=hanzo-vm \
    HANZO_OCI_REGISTRY=https://oci.zt \
    HANZO_PQ_CA_CERT=/etc/hanzo/pq-zap-tls/ca.crt \
    RUNNER_TOOL_CACHE=/opt/hostedtoolcache \
    PKG_CONFIG_PATH=/lib/pkgconfig:/share/pkgconfig \
    GOFLAGS=-p=2 \
    GOTOOLCHAIN=auto \
    CARGO_BUILD_JOBS=2 \
    CMAKE_BUILD_PARALLEL_LEVEL=2 \
    LIBCLANG_PATH=/lib \
    LD_LIBRARY_PATH=/lib/loader \
    CPATH=/lib/devel/include \
    LIBRARY_PATH=/lib/devel/lib \
    RUSTUP_INIT_SKIP_PATH_CHECK=yes \
    LANG=C.UTF-8 \
    LC_ALL=C.UTF-8 \
    TZ=UTC \
    SSL_CERT_FILE=/etc/ssl/certs/ca-bundle.crt \
    SSL_CERT_DIR=/etc/ssl/certs:/etc/hanzo/pq-zap-tls \
    GIT_SSL_CAINFO=/etc/ssl/certs/ca-bundle.crt \
    PIP_DISABLE_PIP_VERSION_CHECK=1 \
    NPM_CONFIG_FUND=false

LABEL org.opencontainers.image.title="Hanzo OS Unified Native Runner" \
      org.opencontainers.image.vendor="Hanzo AI" \
      org.opencontainers.image.source="https://factory.hanzo.ai/hanzoai/runner" \
      org.opencontainers.image.licenses="MIT" \
      ai.hanzo.os.class="runner" \
      ai.hanzo.vm.runtime="hanzo-vm"

USER 1000:1000
WORKDIR /work

# Verify the final scratch filesystem as the job user, after copying the Nix
# closure and replacing the Go toolchain. No build credentials or network.
ARG TARGETARCH
RUN --network=none --mount=type=bind,source=scripts/test-rust.sh,target=/tmp/test-rust.sh \
    --mount=type=bind,source=scripts/test-vm-tools.sh,target=/tmp/test-vm-tools.sh \
    --mount=type=bind,source=scripts/test-postgres.sh,target=/tmp/test-postgres.sh \
    --mount=type=bind,source=scripts/test-desktop.sh,target=/tmp/test-desktop.sh \
    --mount=type=bind,source=scripts/test-loader.sh,target=/tmp/test-loader.sh \
    --mount=type=bind,source=scripts/test-cache.sh,target=/tmp/test-cache.sh \
    --mount=type=bind,source=scripts/test-configure.sh,target=/tmp/test-configure.sh \
    --mount=type=bind,source=scripts/actions.txt,target=/tmp/actions.txt \
    set -eu; \
    case "$TARGETARCH" in \
      amd64) host=x86_64-unknown-linux-gnu ;; \
      arm64) host=aarch64-unknown-linux-gnu ;; \
      *) exit 1 ;; \
    esac; \
    test "$(GOTOOLCHAIN=local go env GOVERSION)" = go1.27.5; \
    sh /tmp/test-vm-tools.sh; \
    sh /tmp/test-postgres.sh; \
    sh /tmp/test-desktop.sh; \
    sh /tmp/test-loader.sh; \
    sh /tmp/test-cache.sh; \
    sh /tmp/test-configure.sh; \
    hanzo --version; \
    sh /tmp/test-rust.sh 1.100.1 "$host" x86_64-pc-windows-gnu x86_64-apple-darwin aarch64-apple-darwin

ENTRYPOINT ["/bin/tini", "--", "/bin/hanzo-runner-init"]
CMD ["sleep", "infinity"]
