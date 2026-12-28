# syntax=docker/dockerfile:1
# Unified Native Hanzo OS Runner (oci.hanzo.ai/hanzoai/runner) for hanzo-vm.
#
# 100% sovereign supply chain:
#   - Reproducible Nix store closure locked to hanzoai/os nixpkgs (flake.lock)
#   - First-party hanzoai/git-runner compiled from source with github.com/hanzoai/act
#     zero-Docker native hanzo-vm (:host) executor & Pure-PQ ZAP broker
#   - First-party hanzoai/cli (`hanzo`) compiled from source
#   - Zero third-party binary downloads, zero Docker daemon, zero plain HTTP, zero .svc

FROM nixos/nix:2.28.5 AS nix-builder

ARG GIT_RUNNER_REPO=https://factory.hanzo.ai/hanzoai/git-runner.git
ARG GIT_RUNNER_REF=main
ARG HANZO_CLI_REPO=https://factory.hanzo.ai/hanzoai/cli.git
ARG HANZO_CLI_REF=main

WORKDIR /build
COPY flake.nix flake.lock runner.version ./
COPY scripts ./scripts

# Materialize the reproducible Hanzo OS Runner Nix environment + full store closure,
# and compile first-party git-runner (linked with hanzoai/act native VM executor)
# and hanzo CLI directly from Hanzo Factory source using the pinned Nix toolchains.
RUN --mount=type=secret,id=GIT_AUTH_TOKEN,required=false \
    set -eux; \
    printf 'experimental-features = nix-command flakes\nfilter-syscalls = false\n' >> /etc/nix/nix.conf; \
    nix build --no-link --print-out-paths .#runnerEnv > /tmp/env-path; \
    env_path="$(cat /tmp/env-path)"; \
    mkdir -p /rootfs/nix/store \
      /rootfs/bin \
      /rootfs/usr/bin \
      /rootfs/usr/local/bin \
      /rootfs/work \
      /rootfs/data \
      /rootfs/tmp \
      /rootfs/var/tmp \
      /rootfs/run/hanzo-broker \
      /rootfs/etc/hanzo/pq-zap-tls \
      /rootfs/home/sandbox/.local/bin \
      /rootfs/home/sandbox/.cache \
      /rootfs/home/sandbox/.config; \
    nix path-info -r "$env_path" | while IFS= read -r sp; do \
      cp -a "$sp" /rootfs/nix/store/; \
    done; \
    cp -a "$env_path"/* /rootfs/; \
    ln -sf /bin/env /rootfs/usr/bin/env; \
    ln -sf /bin/bash /rootfs/bin/sh; \
    cp runner.version /rootfs/etc/runner-version; \
    export PATH="$env_path/bin:$PATH" \
           SSL_CERT_FILE="$env_path/etc/ssl/certs/ca-bundle.crt" \
           GIT_SSL_CAINFO="$env_path/etc/ssl/certs/ca-bundle.crt" \
           CGO_ENABLED=0 \
           GOFLAGS=-mod=readonly \
           GONOSUMDB="github.com/hanzoai/*,hanzo.ai/*,github.com/zap-proto/*,zap-proto.io/*"; \
    if [ -s /run/secrets/GIT_AUTH_TOKEN ]; then \
      tok="$(cat /run/secrets/GIT_AUTH_TOKEN)"; \
      git config --global "url.https://oauth2:${tok}@factory.hanzo.ai/.insteadOf" "https://factory.hanzo.ai/"; \
      git config --global "url.https://oauth2:${tok}@git.hanzo.ai/.insteadOf" "https://git.hanzo.ai/"; \
    fi; \
    git clone --depth 1 --branch "${GIT_RUNNER_REF}" "${GIT_RUNNER_REPO}" /tmp/git-runner; \
    (cd /tmp/git-runner && go build -trimpath -ldflags="-s -w" -o /rootfs/bin/git-runner .); \
    ln -sf /bin/git-runner /rootfs/bin/hanzo-runner; \
    ln -sf /bin/git-runner /rootfs/usr/local/bin/git-runner; \
    ln -sf /bin/hanzo-runner /rootfs/usr/local/bin/hanzo-runner; \
    git clone --depth 1 --branch "${HANZO_CLI_REF}" "${HANZO_CLI_REPO}" /tmp/hanzo-cli; \
    (cd /tmp/hanzo-cli && cargo build --release --bin hanzo && install -m 0755 target/release/hanzo /rootfs/bin/hanzo); \
    ln -sf /bin/hanzo /rootfs/usr/local/bin/hanzo; \
    rm -rf /tmp/git-runner /tmp/hanzo-cli /root/.gitconfig; \
    chmod 1777 /rootfs/tmp /rootfs/var/tmp /rootfs/work /rootfs/data /rootfs/run/hanzo-broker; \
    chown -R 1000:1000 /rootfs/work /rootfs/data /rootfs/home/sandbox

FROM scratch

COPY --from=nix-builder /rootfs/ /

ENV PATH=/home/sandbox/.local/bin:/usr/local/bin:/bin \
    HOME=/home/sandbox \
    HANZO_WORK_DIR=/work \
    HANZO_DATA_DIR=/data \
    HANZO_VM_RUNTIME=hanzo-vm \
    HANZO_OCI_REGISTRY=https://oci.zt \
    HANZO_PQ_CA_CERT=/etc/hanzo/pq-zap-tls/ca.crt \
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
      org.opencontainers.image.licenses="MIT OR Apache-2.0" \
      ai.hanzo.os.class="runner" \
      ai.hanzo.vm.runtime="hanzo-vm"

USER 1000:1000
WORKDIR /work

ENTRYPOINT ["/bin/tini", "--", "/bin/hanzo-runner-init"]
CMD ["sleep", "infinity"]
