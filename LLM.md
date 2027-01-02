# Hanzo OS Unified Native Runner — `oci.hanzo.ai/hanzoai/runner`

One reproducible Native Hanzo OS execution image and Go daemon/CLI (`runner`,
`github.com/hanzoai/runner`, `linux/amd64` + `linux/arm64`) running directly
inside `hanzo-vm` (`/dev/kvm`, Kubernetes `RuntimeClass` `vm` with handler
`hanzo-vm`) for CI, CD/GitOps, Native OCI v2 Image Builds, and Agentic Sandboxes.

## Architecture

The supply chain check opens the checkout root before walking it. The image test requires Bun’s browser build to emit a metafile with its entry point.

Site checks use the image’s Chromium via `CHROME_PATH` with a new profile in the worker VM. Fontconfig reads DejaVu from the image and writes its cache in the job home.

- **Sovereign Supply Chain**: Built `FROM scratch` over a locked Hanzo OS Nix
  store closure (`flake.nix` / `flake.lock`, identical `nixos-25.05` revision as
  `hanzoai/os/sandbox/default.nix`) plus first-party local source compilation of
  `runner` (`main.go` + `internal/`, linked with `github.com/hanzoai/act`
  zero-Docker native VM `:host` executor), plus first-party `hanzoai/cli`
  (`hanzo`) and `hanzoai/spa` (`spa`) compiled from pinned commits and Bun
  1.3.9 pinned by SHA-256 in `scripts/bun.nix`. Zero vendored directories and zero unverified
  binary downloads.
- **Nothing to download at job start**: Go 1.27.5 (single copy from
  `go-builder` at `/usr/local/go`, with writable `GOPATH=/home/sandbox/go` and
  `GOCACHE=/home/sandbox/.cache/go-build`, no duplicate nixpkgs Go) and Node 22
  are in the tool cache `setup-go` and `setup-node` read, and the actions of
  `scripts/actions.txt` are in the action cache, each ref set to the commit
  recorded beside it, wherever upstream has moved it since; editing that file
  takes a newer one. A single-use runner uses them without asking their origin.
  Go 1.27.5, Bun 1.3.9, `uv`, `jq`, `yq`, `git`, `gcc`, Rust, Cargo, CMake,
  Ninja, bison and flex are verified offline on `PATH` for non-root `uid=1000`.
  The final image builds and tests TypeScript offline. All Bun entry points resolve to the same file.
  The same offline check runs with a fresh ramfs home. Its cache links only the image’s actions and tools.
- **C builds**: `CPATH=/lib/devel/include` and `LIBRARY_PATH=/lib/devel/lib`
  hold zlib's headers and library, so a plain `./configure && make` finds
  them. `pkg-config` knows zlib too.
- **Outages**: registration, declaration, the claim and the reports are made
  again for about twelve minutes while the issuer or Hanzo Factory does not
  answer or answers with 429 or a server fault. A pod's registration is made
  again only while its broker has sent nothing to Factory, and a host broker's
  not at all. A single-use runner tries its log seal for 150 seconds first, so
  the outcome arrives before Factory fails a task silent for ten minutes. A
  refusal is final at once, but for IAM's 400 to a broker, which is asked again
  for a minute while IAM's replicas are replaced (not at a host's registration).
  A claim whose answer was lost gets its task only from a Factory that sends a
  task again, which is deployed before this runner.
- **Pure-PQ ZAP & Native `.zt` Only**:
  - Build steps mount `scripts/gitconfig` read-only. Git reads the existing
    build secret on demand for the two Hanzo origins without logging it or
    persisting it in a URL or image layer.
  - **Direct Native Hanzo IAM Auth (1.0.7+, zero broker sidecar)**: CI runner
    pods run as a single container (`automountServiceAccountToken=false`, zero
    K8s Secrets). `AccountFromEnv()` loads the job-scoped org runner assertion
    from `HANZO_IAM_ASSERTION`, immediately calls `os.Unsetenv("HANZO_IAM_ASSERTION")`
    so child workflow steps never inherit it, and exchanges it with
    `HANZO_IAM_ISSUER` (RFC 7523 `jwt-bearer`) for short-lived 10m
    `scope=runner` access tokens across the full job lifetime. Legacy
    `HANZO_RUNNER_BROKER` (`zap+unix:///run/hanzo-broker/broker.sock`) remains
    supported solely as a rolling-upgrade fallback.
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
  - Bun 1.3.9 is the SHA256-pinned release in `scripts/bun.nix`. Go and Node 22
    are linked into the tool cache, so `actions/setup-go` and `actions/setup-node`
    find them without a download.
  - `/usr/local/bin/git` repeats `clone`, `fetch`, `ls-remote` and `submodule
    update` on 502, 503 and 504, with waits. It never repeats a push or a
    command reading stdin. The clones made for `uses:` are go-git inside
    `github.com/hanzoai/act` (`common/git`, `runner/action_cache.go`), out of reach.
  - The Dockerfile builds the CLI and SPA from pinned commits.
  - The pinned image provides CMake, Perl and libclang for Rust native dependencies.
  - `LD_LIBRARY_PATH=/lib/loader` holds libstdc++, libgcc_s, libatomic and zlib
    alone, for programs a job downloads (Node, a `rustup` toolchain). The image
    has no `sudo`: a job runs without privileges.
    CMake inherits Cargo's job limit unless the job supplies a tighter limit.
  - Node tests use the locked `mke2fs` and its config, `systemctl`, `nft` and
    `unshare` clients. The image build checks them offline as the job user.
    The smoke test uses an ext4 dry run on a scratch file and version queries.
    No host system bus, block devices or extra privileges are needed.
  - Run database tests with `hanzo-test-postgres APP_TEST_POSTGRES_DSN command args...`.
    The pinned PostgreSQL 17 server starts on demand, accepts only the job
    user over a private Unix socket and shuts down when the command exits.
    The image build checks peer login, error propagation and cleanup offline.
    No SQL credentials or external database are needed.
  - `pkg-config` finds WebKitGTK 4.1, GTK 3, libsoup 3, ALSA and D-Bus for the
    desktop app. The image build links and runs a program against them offline.
  - Auto-detects mounted read-only `/cache` (`GOMODCACHE=/cache/gomod`,
    `PNPM_STORE_PATH=/cache/pnpm`).
- **Workloads, One Image (`/bin/hanzo-runner-init` under `tini`)**:
  1. **CI (`hanzo-ci`)**: Auto-detects `RUNNER_INSTANCE_URL` / `RUNNER_URL` /
     `HANZO_IAM_ISSUER` + `HANZO_IAM_ASSERTION` (direct Native Hanzo IAM, zero
     sidecar) or legacy `HANZO_RUNNER_BROKER` / `RUNNER_REGISTRATION_TOKEN`,
     normalizes labels to `:host` native `hanzo-vm` execution, registers in
     `/data`, and runs `runner daemon`.
  2. **OCI Builds, CD & GitOps (`hanzo-build` / `hanzo-cd`)**: Runs
     `runner oci-push`, `kubectl`, `skopeo`, `git`, `openssh`, `jq`, and `zstd`
     over Pure-PQ `https://oci.zt`.
  3. **Agentic Sandboxes (`/v1/dev`, `/v1/agent`, `hanzo dev`)**: Ships `hanzo`,
     `go`, `rustc`, `cargo`, `nodejs_22`, `python3`, `uv`, `gcc`, `gnumake`,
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
