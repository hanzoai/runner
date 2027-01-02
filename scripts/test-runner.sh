#!/bin/sh
# Supply-chain, zero-vendor, zero-git-runner, zero-plaintext-HTTP, zero-.svc,
# and behavioral entrypoint gate for hanzoai/runner (oci.hanzo.ai/hanzoai/runner).
set -eu

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
root=$(CDPATH= cd -- "$script_dir/.." && pwd)
export PATH="/nix/var/nix/profiles/default/bin:${HOME:-/root}/.nix-profile/bin:${PATH}"

failures=0
fail() {
  printf 'FAIL: %s\n' "$*" >&2
  failures=$((failures + 1))
}

echo "== hanzoai/runner unified native Hanzo OS runner checks =="

# 1. Zero vendor/ or third_party/ directories.
for forbidden_dir in vendor third_party; do
  found=$(find "$root" -not -path '*/.git/*' -type d -name "$forbidden_dir" 2>/dev/null || true)
  if [ -n "$found" ]; then
    fail "forbidden vendored directory present: $found"
  fi
done
echo "ok: zero vendor/ and zero third_party/ directories"

# 2. Semver version file.
ver=$(tr -d ' \t\r\n' < "$root/runner.version")
case "$ver" in
  [0-9]*.[0-9]*.[0-9]*) echo "ok: runner.version is valid semver ($ver)" ;;
  *) fail "runner.version '$ver' is not valid semver" ;;
esac

# 3. Dockerfile & Nix supply-chain audit: zero legacy git-runner, actions-runner,
#    doctl, helm, apt-get, curl/wget binary downloads, plain HTTP, or .svc DNS.
plain_http="http""://"
svc_cluster=".svc.cluster"".local"
svc_hanzo=".hanzo"".svc"
legacy_git_runner="git""-runner"

for forbidden in \
  "actions/actions-runner" \
  "doctl" \
  "get.helm.sh" \
  "kubernetes-helm" \
  "catthehacker" \
  "apt-get" \
  "curl " \
  "wget " \
  "docker:28-dind" \
  "$legacy_git_runner" \
  "$plain_http" \
  "$svc_cluster" \
  "$svc_hanzo"; do
  if grep -Fq "$forbidden" "$root/Dockerfile" "$root/hanzo.yml" "$root/flake.nix" "$root/scripts/rust-toolchain.nix" "$root/scripts/test-rust.sh" "$root/LLM.md"; then
    fail "forbidden legacy/insecure token '$forbidden' found in Dockerfile, hanzo.yml, flake.nix, or LLM.md"
  fi
done
echo "ok: runner build and documentation files pass zero-git-runner/zero-vendor/zero-HTTP/zero-.svc audit"

# 4. Required sovereign components in Dockerfile, hanzo.yml, and flake.nix.
grep -Fq "repo: oci.hanzo.ai/hanzoai/runner" "$root/hanzo.yml" || fail "hanzo.yml must publish oci.hanzo.ai/hanzoai/runner"
grep -Fq "platforms: [linux/amd64, linux/arm64]" "$root/hanzo.yml" || fail "hanzo.yml must target linux/amd64 and linux/arm64"
grep -Eq "^      wait: 'true'$" "$root/.hanzo/workflows/cicd.yml" || fail "release must wait for the published runner image"
grep -Fq "FROM scratch" "$root/Dockerfile" || fail "Dockerfile final stage must be FROM scratch"
grep -Fq "/rootfs/bin/runner" "$root/Dockerfile" || fail "Dockerfile must build /rootfs/bin/runner directly from repo source"
grep -Fq "ENTRYPOINT [\"/bin/tini\", \"--\", \"/bin/hanzo-runner-init\"]" "$root/Dockerfile" || fail "Dockerfile must use tini + /bin/hanzo-runner-init"
grep -Fq "https://oci.zt" "$root/flake.nix" || fail "flake.nix must configure Pure-PQ https://oci.zt mirror"
sh -n "$root/scripts/test-rust.sh" || fail "invalid toolchain smoke test"
sh -n "$root/scripts/test-vm-tools.sh" || fail "invalid VM tool smoke test"
grep -Fq 'sh ${./scripts/test-vm-tools.sh} "$out"' "$root/flake.nix" || fail "Nix must execute the VM tool checks"
grep -Fq 'sh /tmp/test-vm-tools.sh' "$root/Dockerfile" || fail "final image must test VM tools"
bash -n "$root/scripts/git-retry.sh" || fail "invalid git retry wrapper"
grep -Fq 'install -m 0755 scripts/git-retry.sh /rootfs/usr/local/bin/git' "$root/Dockerfile" || fail "image must install the git retry wrapper"
grep -Fq 'version = "1.3.9";' "$root/scripts/bun.nix" || fail "runner must pin Bun 1.3.9"
grep -Fq 'LD_LIBRARY_PATH=/lib/loader' "$root/Dockerfile" || fail "Dockerfile must name /lib/loader for downloaded toolchains"
bash -n "$root/scripts/hanzo-test-postgres.sh" || fail "invalid isolated PostgreSQL helper"
sh -n "$root/scripts/test-postgres.sh" || fail "invalid PostgreSQL smoke test"
grep -Fq 'sh ${./scripts/test-postgres.sh} "$out"' "$root/flake.nix" || fail "runnerEnv must exercise PostgreSQL"
grep -Fq 'sh /tmp/test-postgres.sh' "$root/Dockerfile" || fail "final image must test PostgreSQL"
sh -n "$root/scripts/test-desktop.sh" || fail "invalid desktop library test"
grep -Fq 'bash ${./scripts/test-desktop.sh}' "$root/flake.nix" || fail "Nix must link a program against the desktop libraries"
grep -Fq 'sh /tmp/test-desktop.sh' "$root/Dockerfile" || fail "final image must test the desktop libraries"
sh -n "$root/scripts/test-loader.sh" || fail "invalid loader test"
grep -Fq 'sh ${./scripts/test-loader.sh}' "$root/flake.nix" || fail "runnerEnv must open the loader libraries"
grep -Fq 'sh /tmp/test-loader.sh' "$root/Dockerfile" || fail "final image must open the loader libraries"
sh -n "$root/scripts/test-configure.sh" || fail "invalid configure test"
grep -Fq 'sh /tmp/test-configure.sh' "$root/Dockerfile" || fail "final image must build against bison, flex and zlib"
sh -n "$root/scripts/test-cache.sh" || fail "invalid tool and action cache test"
if grep -q 'setup-bun' "$root/scripts/actions.txt"; then
  fail "the image must bundle Bun without a setup action"
fi
grep -Fq 'sh /tmp/test-cache.sh' "$root/Dockerfile" || fail "final image must test the tool and action caches"
[ "$(grep -c 'sha256 = "[0-9a-f]\{64\}";' "$root/scripts/bun.nix")" = 2 ] || fail "Bun 1.3.9 must be pinned by SHA-256 digest for both platforms in scripts/bun.nix"
grep -Fq 'version = "1.100.1";' "$root/scripts/rust-toolchain.nix" || fail "runner must pin Rust 1.100.1"
grep -Fq 'sh ${./scripts/test-rust.sh}' "$root/flake.nix" || fail "runnerEnv must test the installed compiler"
grep -Fq 'sh /tmp/test-rust.sh 1.100.1 "$host" x86_64-pc-windows-gnu x86_64-apple-darwin aarch64-apple-darwin' "$root/Dockerfile" || fail "final image must compile all supported Rust targets"
grep -Fxq 'FROM golang:1.27.5-bookworm AS go-builder' "$root/Dockerfile" || fail "Go builder must match bundled Go"
grep -Fxq 'go 1.27.5' "$root/go.mod" || fail "Runner Go directive must match the builder"
grep -Fq 'test "$(GOTOOLCHAIN=local go env GOVERSION)" = go1.27.5' "$root/Dockerfile" || fail "final image must verify bundled Go"
grep -Fq 'GOPATH=/home/sandbox/go' "$root/Dockerfile" || fail "Dockerfile must export writable GOPATH"
grep -Fq 'GOCACHE=/home/sandbox/.cache/go-build' "$root/Dockerfile" || fail "Dockerfile must export writable GOCACHE"
grep -Fq '/usr/local/go/bin' "$root/Dockerfile" || fail "Dockerfile must place /usr/local/go/bin on PATH"
if grep -Eq '^[[:space:]]+go$' "$root/flake.nix"; then
  fail "flake.nix must not duplicate nixpkgs go alongside bundled Go 1.27.5"
fi
grep -Eq '^[[:space:]]+uv$' "$root/flake.nix" || fail "flake.nix must require uv unconditionally"
grep -Eq '^[[:space:]]+yq-go$' "$root/flake.nix" || fail "flake.nix must require yq-go unconditionally"

if command -v nix-instantiate >/dev/null 2>&1; then
  if nix-instantiate --parse "$root/flake.nix" >/dev/null; then
    echo "ok: nix-instantiate --parse flake.nix"
    nix-instantiate --parse "$root/scripts/rust-toolchain.nix" >/dev/null || fail "invalid Rust toolchain expression"
  else
    fail "nix-instantiate --parse flake.nix failed"
  fi
fi

# 5. Syntax & behavioral tests for /bin/hanzo-runner-init.
runner_init="$root/scripts/hanzo-runner-init.sh"
sh -n "$runner_init"
echo "ok: sh -n scripts/hanzo-runner-init.sh"

for forbidden in "$plain_http" "$svc_cluster" "$svc_hanzo" "$legacy_git_runner"; do
  if grep -Fq "$forbidden" "$runner_init"; then
    fail "scripts/hanzo-runner-init.sh contains forbidden token '$forbidden'"
  fi
done
if grep -Eq '^[[:space:]]*sleep[[:space:]]+[0-9"$]' "$runner_init"; then
  fail "scripts/hanzo-runner-init.sh must not contain sleep-based polling loops"
fi
echo "ok: zero sleep-based polling loops in scripts/hanzo-runner-init.sh"

rtmp=$(mktemp -d "${TMPDIR:-/tmp}/test-hanzo-runner.XXXXXX") || exit 1
trap 'rm -rf "$rtmp"' EXIT HUP INT TERM
mkdir -p "$rtmp/bin" "$rtmp/work" "$rtmp/data" "$rtmp/tmp" "$rtmp/home" "$rtmp/pq"
if grep -Eq 'set -[a-z]*x|git config --global|oauth2:|cat /run/secrets' "$root/Dockerfile"; then
  fail "image builds must keep credentials out of logs, URLs and layers"
fi
# Exercise Git's host matching and read-only helper with an isolated fixture.
(
  cd "$rtmp"
  export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL="$rtmp/gitconfig" GIT_TERMINAL_PROMPT=0
  sed "s|/run/secrets/GIT_AUTH_TOKEN|$rtmp/fixture|g" "$root/scripts/gitconfig" > "$GIT_CONFIG_GLOBAL"
  printf 'fixture' > fixture
  for host in factory.hanzo.ai git.hanzo.ai; do
    printf 'url=https://%s/hanzoai/runner.git\n\n' "$host" | git credential fill | grep -qx 'password=fixture' || exit 1
  done
  if git config --get-urlmatch credential.helper https://factory.hanzo.ai.invalid/repo >/dev/null; then
    exit 1
  fi
  test -z "$(git credential-hanzo-build store </dev/null)"
) || fail "build Git config must only answer requests from Hanzo Factory"

printf 'SYS-CA\n' > "$rtmp/sys-ca.crt"
printf 'PQ-CA\n' > "$rtmp/pq/ca.crt"

cat > "$rtmp/bin/runner" <<'MOCK'
#!/bin/sh
set -eu
if [ "${1:-}" = "register" ]; then
  printf '%s\n' "${HANZO_RUNNER_BROKER:-}" > "${MOCK_OUT:?}.register"
  printf '{"uuid":"u-1"}\n' > .runner
  exit 0
fi
printf 'SUB=%s ARGS=%s BROKER=%s LABELS=%s GOFLAGS=%s JOBS=%s CMAKE=%s CLANG=%s\n' "${1:-}" "$*" "${HANZO_RUNNER_BROKER:-}" "${RUNNER_LABELS:-}" "${GOFLAGS:-}" "${CARGO_BUILD_JOBS:-}" "${CMAKE_BUILD_PARALLEL_LEVEL:-}" "${LIBCLANG_PATH:-}" > "${MOCK_OUT:?}"
exit 0
MOCK
chmod 0755 "$rtmp/bin/runner"

# Run the entrypoint as a guest, isolated from the hosting runner's broker,
# credentials, state, and build flags. Only each case supplies endpoints.
run_init() {
  env -i PATH="$PATH" HOME="$rtmp/home" TMPDIR="$rtmp/tmp" \
    HANZO_WORK_DIR="$rtmp/work" HANZO_DATA_DIR="$rtmp/data" \
    HANZO_RUNNER_BIN="$rtmp/bin/runner" "$@"
}

# PQ CA trust + CD explicit command execution + writable Go dirs
go_env=$(
  run_init SSL_CERT_FILE="$rtmp/sys-ca.crt" HANZO_PQ_CA_CERT="$rtmp/pq/ca.crt" \
    sh "$runner_init" sh -c 'test -w "$GOPATH" && test -w "$GOCACHE" && printf "%s|%s\n" "$GOPATH" "$GOCACHE" && cat "$SSL_CERT_FILE"'
)
case "$go_env" in
  *"$rtmp/home/go|$rtmp/home/.cache/go-build"*SYS-CA*PQ-CA*)
    echo "ok: PQ ZAP TLS CA bundle merged and writable GOPATH/GOCACHE initialized" ;;
  *) fail "PQ ZAP TLS CA merge or GOPATH/GOCACHE initialization failed" ;;
esac

# Direct oci-push subcommand dispatch
run_init MOCK_OUT="$rtmp/oci.out" \
  sh "$runner_init" oci-push --image oci.hanzo.ai/hanzoai/demo:1.0.0 --file /bin/sh:/bin/sh
grep -Fq "SUB=oci-push" "$rtmp/oci.out" || fail "oci-push subcommand dispatch failed"
echo "ok: native runner oci-push subcommand dispatch verified"

# CI runner execution (:host labels + --once ephemeral + bounded GOFLAGS/CARGO_BUILD_JOBS)
run_init MOCK_OUT="$rtmp/ci.out" \
  RUNNER_INSTANCE_URL="https://factory.hanzo.ai" \
  HANZO_RUNNER_BROKER="https://broker.zt" \
  RUNNER_LABELS="hanzo-build-linux-amd64,ubuntu-latest:host" \
  RUNNER_EPHEMERAL="true" \
  sh "$runner_init"
grep -Fq "BROKER=https://broker.zt" "$rtmp/ci.out" || fail "CI broker did not match the fixture"
grep -Fq "LABELS=hanzo-build-linux-amd64:host,ubuntu-latest:host" "$rtmp/ci.out" || fail "CI :host label normalization failed"
grep -Fq -- "--once" "$rtmp/ci.out" || fail "CI ephemeral --once flag missing"
grep -Fq "GOFLAGS=-p=2 JOBS=2" "$rtmp/ci.out" || fail "bounded GOFLAGS/CARGO_BUILD_JOBS defaults missing"
grep -Fq "CMAKE=2 CLANG=/lib" "$rtmp/ci.out" || fail "native Cargo build settings missing"
echo "ok: CI runner auto-detection and :host native VM execution verified"

# Broker UDS path allows Go inotify waitForBroker to await sidecar socket bind (no pre-register sleep loop)
mkdir -p "$rtmp/brokerdir"
run_init MOCK_OUT="$rtmp/ci_uds.out" HANZO_DATA_DIR="$rtmp/data-uds" \
  RUNNER_INSTANCE_URL="https://factory.hanzo.ai" \
  HANZO_RUNNER_BROKER="zap+unix://$rtmp/brokerdir/broker.sock" \
  RUNNER_LABELS="linux-amd64" \
  RUNNER_EPHEMERAL="true" \
  sh "$runner_init"
grep -Fxq "zap+unix://$rtmp/brokerdir/broker.sock" "$rtmp/ci_uds.out.register" || fail "broker UDS handoff to runner register failed"
grep -Fq "BROKER=zap+unix://$rtmp/brokerdir/broker.sock" "$rtmp/ci_uds.out" || fail "broker UDS handoff to runner daemon failed"
echo "ok: broker UDS handoff lets Go inotify waitForBroker await sidecar bind"

# Direct Native Hanzo IAM execution (zero broker sidecar, zero K8s Secret)
run_init MOCK_OUT="$rtmp/ci_iam.out" HANZO_DATA_DIR="$rtmp/data-iam" \
  RUNNER_INSTANCE_URL="https://factory.hanzo.ai" \
  HANZO_IAM_ISSUER="https://hanzo.ai" \
  HANZO_IAM_ASSERTION="eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJydW5uZXIifQ.sig" \
  RUNNER_LABELS="linux-amd64" \
  RUNNER_EPHEMERAL="true" \
  sh "$runner_init"
grep -Fq "BROKER= " "$rtmp/ci_iam.out" || fail "Native IAM direct mode unexpectedly set HANZO_RUNNER_BROKER"
grep -Fq -- "--once" "$rtmp/ci_iam.out" || fail "Native IAM direct mode missing --once"
echo "ok: direct Native Hanzo IAM auth runs with zero broker sidecar"

# A failure for the wrong reason is a broken fixture.
expect_refusal() {
  reason=$1
  shift
  if run_init "$@" 2>"$rtmp/refusal" || ! grep -Fq "$reason" "$rtmp/refusal"; then
    fail "expected refusal: $reason"
  fi
}
# Invalid VM labels stop before registration, including empty lists.
expect_refusal "no runner labels" MOCK_OUT="$rtmp/invalid.out" HANZO_DATA_DIR="$rtmp/invalid" \
  RUNNER_INSTANCE_URL="https://factory.hanzo.ai" HANZO_RUNNER_BROKER="https://broker.zt" \
  RUNNER_LABELS=" , " sh "$runner_init"
expect_refusal "invalid runner label" MOCK_OUT="$rtmp/invalid.out" HANZO_DATA_DIR="$rtmp/invalid" \
  RUNNER_INSTANCE_URL="https://factory.hanzo.ai" HANZO_RUNNER_BROKER="https://broker.zt" \
  RUNNER_LABELS="linux:other:host" sh "$runner_init"
expect_refusal "unsupported executor" MOCK_OUT="$rtmp/invalid.out" HANZO_DATA_DIR="$rtmp/invalid" \
  RUNNER_INSTANCE_URL="https://factory.hanzo.ai" HANZO_RUNNER_BROKER="https://broker.zt" \
  RUNNER_LABELS="linux:host,linux:other" sh "$runner_init"
[ ! -e "$rtmp/invalid.out.register" ] && [ ! -e "$rtmp/invalid.out" ] || fail "invalid labels reached the runner"

expect_refusal "HANZO_RUNNER_BROKER refuses plaintext HTTP" \
  HANZO_RUNNER_BROKER="${plain_http}127.0.0.1:8099" sh "$runner_init" true
expect_refusal "RUNNER_INSTANCE_URL refuses plaintext HTTP" \
  RUNNER_INSTANCE_URL="${plain_http}factory.zt" sh "$runner_init" true
expect_refusal "HANZO_IAM_ISSUER refuses plaintext HTTP" \
  RUNNER_INSTANCE_URL="https://factory.hanzo.ai" HANZO_IAM_ISSUER="${plain_http}hanzo.ai" HANZO_IAM_ASSERTION="eyJ.eyJ.sig" sh "$runner_init"
expect_refusal "HANZO_OCI_REGISTRY refuses legacy Kubernetes internal DNS" \
  HANZO_OCI_REGISTRY="https://oci${svc_cluster}" sh "$runner_init" true
expect_refusal "HANZO_RUNNER_BROKER must not be set alongside direct IAM" \
  RUNNER_INSTANCE_URL="https://factory.hanzo.ai" HANZO_RUNNER_BROKER="https://broker.zt" HANZO_IAM_ASSERTION="eyJ.eyJ.sig" sh "$runner_init"

# The CLI and SPA are built from named commits, never a moving branch.
for arg in SPA_REF HANZO_CLI_REF; do
  grep -Eq "^ARG $arg=[0-9a-f]{40}$" "$root/Dockerfile" || fail "$arg must be a commit"
done

# git-retry: a stub stands for git and answers 502 once.
mkdir -p "$rtmp/retry"
sed "s|^real=/bin/git\$|real=$rtmp/retry/git|" "$root/scripts/git-retry.sh" >"$rtmp/retry/wrapper"
cat >"$rtmp/retry/git" <<'MOCK'
#!/bin/sh
echo x >>"$CALLS"
[ "$(wc -l <"$CALLS")" -gt 1 ] && { echo answer; exit 0; }
echo 'half'
echo 'fatal: The requested URL returned error: 502' >&2
exit 128
MOCK
printf '#!/bin/sh\n' >"$rtmp/retry/sleep"
chmod 0755 "$rtmp/retry/git" "$rtmp/retry/sleep"
retried() {
  : >"$rtmp/retry/calls"
  out=$(CALLS="$rtmp/retry/calls" PATH="$rtmp/retry:$PATH" bash "$rtmp/retry/wrapper" "$@" 2>/dev/null) || :
  echo "$(($(wc -l <"$rtmp/retry/calls"))) $out"
}
for cmd in "fetch origin" "-c protocol.version=2 clone url" "ls-remote url" "submodule --quiet update --init"; do
  test "$(retried $cmd)" = "2 answer" || fail "git $cmd must be repeated after a 502, printing one answer"
done
for cmd in "push origin main" "fetch --stdin origin" "submodule foreach true"; do
  test "$(retried $cmd)" = "1 half" || fail "git $cmd must run once"
done

if [ "$failures" -ne 0 ]; then
  printf 'FAILED: %d check(s) failed\n' "$failures" >&2
  exit 1
fi
echo "PASS: all hanzoai/runner checks passed"
