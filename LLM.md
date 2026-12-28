# Hanzo OS Unified Native Runner — `oci.hanzo.ai/hanzoai/runner`

One reproducible Native Hanzo OS execution image (`linux/amd64`, `linux/arm64`)
running directly inside `hanzo-vm` (`/dev/kvm`, Kubernetes `RuntimeClass` `vm`
with handler `hanzo-vm`) for CI, CD/GitOps, and Agentic Coding.

## Architecture

- **Sovereign Supply Chain**: Built `FROM scratch` over a locked Hanzo OS Nix
  store closure (`flake.nix` / `flake.lock`, identical `nixos-25.05` revision as
  `hanzoai/os/sandbox/default.nix`) plus first-party source builds of
  `hanzoai/git-runner` (linked with `github.com/hanzoai/act` zero-Docker native
  VM `:host` executor) and `hanzoai/cli` (`hanzo`). Zero `actions/actions-runner`,
  zero `doctl`, zero `helm`, zero `apt-get`, zero Docker daemon, zero `vendor/`
  or `third_party/`, and zero unverified binary `curl` downloads.
- **Pure-PQ ZAP & Native `.zt` Only**:
  - Credential custody stays isolated in `git-runner broker` over
    `zap+unix:///run/hanzo-broker/broker.sock` (`HANZO_RUNNER_BROKER`).
  - OCI registry pulls and `skopeo` pushes mirror `oci.hanzo.ai` over Pure-PQ
    TLS 1.3 `https://oci.zt` (`/etc/hanzo/registries.yaml` and
    `/etc/containers/registries.conf`, `insecure = false`).
  - Trusts mounted Pure-PQ ZAP TLS roots at `/etc/hanzo/pq-zap-tls/ca.crt`
    (`HANZO_PQ_CA_CERT`, `SSL_CERT_DIR=/etc/ssl/certs:/etc/hanzo/pq-zap-tls`).
  - Plaintext HTTP and `.svc` / `.svc.cluster.local` DNS are refused fail-closed.
- **Three Workloads, One Image (`/bin/hanzo-runner-init` under `tini`)**:
  1. **CI (`hanzo-ci`)**: Auto-detects `GIT_RUNNER_URL` / `GIT_INSTANCE_URL` /
     `HANZO_RUNNER_BROKER` / `RUNNER_LABELS`, normalizes labels to `:host`
     native `hanzo-vm` execution, registers in `/data`, and runs `git-runner`.
     Also dispatches `git-runner broker` directly for the pod's broker sidecar.
  2. **CD & GitOps (`hanzo-cd` / `hanzo-build`)**: Ships `kubectl`, `skopeo`,
     `git`, `openssh`, `jq`, and `zstd` to validate manifests, copy multi-arch
     OCI images over `https://oci.zt`, and trigger GitOps sync.
  3. **Agentic Coding (`/v1/dev`, `/v1/agent`, `hanzo dev`)**: Ships `hanzo`,
     `go`, `rustc`, `cargo`, `nodejs_22`, `python3`, `uv`, `gcc`, `gnumake`,
     `pkg-config`, `ripgrep`, and `fd` as non-root `uid=1000` (`sandbox`) in
     `/work`, defaulting to `sleep infinity` when started interactively.

## Validation

```sh
sh scripts/test-runner.sh
```

## License

Dual-licensed `MIT OR Apache-2.0` (`LICENSE-MIT`, `LICENSE-APACHE`) per HIP-0137.
