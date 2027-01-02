# syntax=docker/dockerfile:1
# Unified Native Hanzo OS Runner (oci.hanzo.ai/hanzoai/runner) for hanzo-vm.
#
# 100% sovereign supply chain:
#   - Reproducible Nix store closure locked to hanzoai/os nixpkgs (flake.lock)
#   - First-party hanzoai/runner compiled directly from this repo's source with
#     github.com/hanzoai/act zero-Docker native hanzo-vm (:host) executor,
#     Pure-PQ ZAP broker, and native Pure-PQ OCI v2 image pusher (`runner oci-push`)
#   - First-party hanzoai/cli (`hanzo`) and hanzoai/spa (`spa`) compiled from source
#   - Go 1.27.5 toolchain + Rust 1.100.1 + CMake/Perl/Clang/libclang + Node 22 + Python/uv + Bun/pnpm
#   - Zero unverified binary downloads, zero Docker daemon, zero plain HTTP, zero .svc

FROM golang:1.27.5-bookworm AS go-builder

ARG SPA_REPO=https://github.com/hanzoai/spa.git
ARG SPA_REF=00eef707a0ae46b0c03ecdfa53acaefcf382561e
ARG SPA_VERSION=v1.4.13-4-g00eef70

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
    git init -q /tmp/spa; \
    git -C /tmp/spa fetch -q --depth 1 "${SPA_REPO}" "${SPA_REF}"; \
    git -C /tmp/spa checkout -q FETCH_HEAD; \
    (cd /tmp/spa && GOWORK=off go build -trimpath -ldflags="-s -w -X main.version=${SPA_VERSION}" -o /out/spa .); \
    rm -rf /tmp/spa

FROM nixos/nix:2.28.5 AS nix-builder

ARG HANZO_CLI_REPO=https://factory.hanzo.ai/hanzoai/cli.git
ARG HANZO_CLI_REF=b18771935ae36edcef65671426182f01a7e9bfbc

WORKDIR /build
COPY flake.nix flake.lock runner.version ./
COPY scripts ./scripts
COPY --from=go-builder /out/runner /tmp/out/runner
COPY --from=go-builder /out/spa /tmp/out/spa
COPY --from=go-builder /usr/local/go /tmp/out/go
ARG TARGETARCH

# Materialize the reproducible Hanzo OS Runner Nix environment + full store closure,
# install first-party runner/spa and Go 1.27.5, and compile first-party hanzo CLI.
RUN --mount=type=secret,id=GIT_AUTH_TOKEN,required=false \
    --mount=type=bind,source=scripts/gitconfig,target=/run/hanzo.gitconfig \
    set -eu; \
    export GIT_CONFIG_GLOBAL=/run/hanzo.gitconfig; \
    printf 'experimental-features = nix-command flakes\nfilter-syscalls = false\n' >> /etc/nix/nix.conf; \
    nix build --no-link --print-out-paths .#runnerEnv > /tmp/env-path; \
    env_path="$(cat /tmp/env-path)"; \
    mkdir -p /rootfs/nix/store \
      /rootfs/bin \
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
    nix path-info -r "$env_path" | while IFS= read -r sp; do \
      cp -a "$sp" /rootfs/nix/store/; \
    done; \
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
    export PATH="$env_path/bin:$PATH" \
           LIBCLANG_PATH="$env_path/lib" \
           PKG_CONFIG_PATH="$env_path/lib/pkgconfig:$env_path/share/pkgconfig" \
           SSL_CERT_FILE="$env_path/etc/ssl/certs/ca-bundle.crt" \
           GIT_SSL_CAINFO="$env_path/etc/ssl/certs/ca-bundle.crt" \
           CARGO_BUILD_JOBS=2 \
           CMAKE_BUILD_PARALLEL_LEVEL=2; \
    git init -q /tmp/hanzo-cli; \
    git -C /tmp/hanzo-cli fetch -q --depth 1 "${HANZO_CLI_REPO}" "${HANZO_CLI_REF}"; \
    git -C /tmp/hanzo-cli checkout -q FETCH_HEAD; \
    (cd /tmp/hanzo-cli && cargo build --release --bin hanzo && install -m 0755 target/release/hanzo /rootfs/bin/hanzo); \
    ln -sf /bin/hanzo /rootfs/usr/local/bin/hanzo; \
    install -m 0755 scripts/git-retry.sh /rootfs/usr/local/bin/git; \
    case "$TARGETARCH" in amd64) tool=x64 ;; arm64) tool=arm64 ;; *) exit 1 ;; esac; \
    gover="$(GOTOOLCHAIN=local /tmp/out/go/bin/go env GOVERSION)"; \
    mkdir -p "/rootfs/opt/hostedtoolcache/go/${gover#go}"; \
    ln -s /usr/local/go "/rootfs/opt/hostedtoolcache/go/${gover#go}/$tool"; \
    touch "/rootfs/opt/hostedtoolcache/go/${gover#go}/$tool.complete"; \
    ln -sf /opt/hostedtoolcache /rootfs/home/sandbox/.cache/act/tool_cache; \
    rm -rf /tmp/hanzo-cli /tmp/out; \
    chmod 1777 /rootfs/tmp /rootfs/var/tmp /rootfs/work /rootfs/data /rootfs/run/hanzo-broker; \
    chown -R 1000:1000 /rootfs/opt/hostedtoolcache /rootfs/work /rootfs/data /rootfs/home/sandbox

FROM scratch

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
    LD_LIBRARY_PATH=/lib/foreign \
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
    set -eu; \
    case "$TARGETARCH" in \
      amd64) host=x86_64-unknown-linux-gnu ;; \
      arm64) host=aarch64-unknown-linux-gnu ;; \
      *) exit 1 ;; \
    esac; \
    test "$(GOTOOLCHAIN=local go env GOVERSION)" = go1.27.5; \
    test "$(bun --version)" = 1.3.9; \
    test -f "$RUNNER_TOOL_CACHE/go/1.27.5/$( [ "$TARGETARCH" = amd64 ] && echo x64 || echo arm64 ).complete"; \
    test "$(command -v git)" = /usr/local/bin/git; \
    git --version; \
    sh /tmp/test-vm-tools.sh; \
    sh /tmp/test-postgres.sh; \
    sh /tmp/test-desktop.sh; \
    sh /tmp/test-rust.sh 1.100.1 "$host" x86_64-pc-windows-gnu x86_64-apple-darwin aarch64-apple-darwin

ENTRYPOINT ["/bin/tini", "--", "/bin/hanzo-runner-init"]
CMD ["sleep", "infinity"]
