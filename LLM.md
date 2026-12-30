# Hanzo OS Unified Native Runner — `oci.hanzo.ai/hanzoai/runner`

One reproducible Native Hanzo OS execution image and Go daemon/CLI (`runner`,
`github.com/hanzoai/runner`, `linux/amd64` + `linux/arm64`) running directly
inside `hanzo-vm` (`/dev/kvm`, Kubernetes `RuntimeClass` `vm` with handler
`hanzo-vm`) for CI, CD/GitOps, Native OCI v2 Image Builds, and Agentic Sandboxes.

## Architecture

- **Sovereign Supply Chain**: Built `FROM scratch` over a locked Hanzo OS Nix
  store closure (`flake.nix` / `flake.lock`, identical `nixos-25.05` revision as
  `hanzoai/os/sandbox/default.nix`) plus first-party local source compilation of
  `runner` (`main.go` + `internal/`, linked with `github.com/hanzoai/act`
  zero-Docker native VM `:host` executor) and `hanzoai/cli` (`hanzo`). Zero
  vendored directories and zero unverified binary downloads.
- **Pure-PQ ZAP & Native `.zt` Only**:
  - Build steps mount `scripts/gitconfig` read-only. Git reads the existing
    build secret on demand for the two Hanzo origins without logging it or
    persisting it in a URL or image layer.
  - Credential custody stays isolated in `runner broker` over
    `zap+unix:///run/hanzo-broker/broker.sock` (`HANZO_RUNNER_BROKER`).
  - Native pure-Go OCI Distribution v2 image/index packer & pusher
    (`runner oci-push`, `internal/pkg/ocipush`) authenticates via
    `WWW-Authenticate: Bearer` over Pure-PQ TLS 1.3 (`MLKEM1024` +
    `/etc/hanzo/pq-zap-tls/ca.crt`), auto-rewriting `oci.hanzo.ai` to
    `https://oci.zt` in-cluster with `<64 MiB` RAM.
  - Plaintext HTTP and legacy Kubernetes internal DNS are refused fail-closed.
- **Bounded Compiler Concurrency & Shared `/cache`**:
  - Defaults `GOFLAGS=-p=2` and `CARGO_BUILD_JOBS=2` when unset so guest RSS
    stays bounded inside right-sized `1–3 GiB` microVMs.
  - Rust 1.100.1, Cargo, rustfmt and Clippy use the SHA256-pinned GNU release archives in
    `scripts/rust-toolchain.nix`. Nix resolves the loader, libgcc and zlib
    in the image closure. Both Linux architectures include their native
    standard library, Windows GNU x64 and both Darwin standard libraries.
    Jobs still supply their cross linkers and platform SDKs. Check
    `rustc --print target-libdir --target "$target"` for libstd before
    attempting to install a target. The runner does not require rustup.
  - Both Linux images ship Bun 1.3.9. Nix verifies the release SHA256 for
    ARM64 and baseline x64. Node 22 runs JavaScript actions. npm, pnpm, Yarn
    and Corepack remain available for projects with pinned package managers.
    Runner 1.0.7 checks Bun and bunx on the job PATH, runs TypeScript and
    checks Node and Corepack offline on amd64 and arm64.
    Each builder evaluates both Nix targets using the locked source.
  - The pinned image provides CMake, Perl and libclang for Rust native dependencies.
    CMake inherits Cargo's job limit unless the job supplies a tighter limit.
  - Node tests use the locked `mke2fs` and its config, `systemctl`, `nft` and
    `unshare` clients. Both image paths check them offline as the job user.
    The smoke test uses an ext4 dry run on a scratch file and version queries.
    No host system bus, block devices or extra privileges are needed.
  - Run database tests with `hanzo-test-postgres APP_TEST_POSTGRES_DSN command args...`.
    The pinned PostgreSQL 17 server starts on demand, accepts only the job
    user over a private Unix socket and shuts down when the command exits.
    Both image paths check peer login, error propagation and cleanup offline.
    No SQL credentials or external database are needed.
  - `pkg-config` finds WebKitGTK 4.1, GTK 3, libsoup 3, ALSA and D-Bus for the
    desktop app. Both image paths link and run a program against them offline.
  - Auto-detects mounted read-only `/cache` (`GOMODCACHE=/cache/gomod`,
    `PNPM_STORE_PATH=/cache/pnpm`).
- **Workloads, One Image (`/bin/hanzo-runner-init` under `tini`)**:
  1. **CI (`hanzo-ci`)**: Auto-detects `RUNNER_INSTANCE_URL` / `RUNNER_URL` /
     `HANZO_RUNNER_BROKER` / `RUNNER_LABELS` / `RUNNER_REGISTRATION_TOKEN`,
     normalizes labels to `:host` native `hanzo-vm` execution, registers in
     `/data`, and runs `runner daemon`. Also dispatches `runner broker` directly
     for the pod's broker sidecar.
  2. **OCI Builds, CD & GitOps (`hanzo-build` / `hanzo-cd`)**: Runs
     `runner oci-push`, `kubectl`, `skopeo`, `git`, `openssh`, `jq`, and `zstd`
     over Pure-PQ `https://oci.zt`.
  3. **Agentic Sandboxes (`/v1/dev`, `/v1/agent`, `hanzo dev`)**: Ships `hanzo`,
     `go`, `rustc`, `cargo`, `bun`, `nodejs_22`, `python3`, `uv`, `gcc`, `gnumake`,
     `pkg-config`, `ripgrep`, and `fd` as non-root `uid=1000` (`sandbox`) in
     `/work`, defaulting to `sleep infinity` when started interactively.

## Validation

The Nix environment checks the Rust and Cargo release and compiler commit
in Clippy and rustfmt, checks formatting, lints and runs an offline crate
requiring Rust 1.94.1 and compiles an
object for every cross target.
The final image repeats this check with networking disabled as the job user
and verifies the bundled Go 1.27.5 version before publication.

Run the entrypoint checks with an isolated guest environment. Each broker needs its own registration directory so a previous case cannot skip registration.

```sh
sh scripts/test-runner.sh
go test -count=1 ./...
```

## License

MIT. Derived from act_runner: `LICENSE` is its licence and `NOTICE` names what came from where.
