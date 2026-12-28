#!/bin/sh
# Supply-chain, zero-vendor, zero-plaintext-HTTP, zero-.svc, and behavioral
# entrypoint gate for hanzoai/runner (oci.hanzo.ai/hanzoai/runner).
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

# 3. Dockerfile & Nix supply-chain audit: zero legacy actions-runner, doctl,
#    helm, apt-get, curl/wget binary downloads, plain HTTP, or .svc DNS.
plain_http="http""://"
svc_cluster=".svc.cluster"".local"
svc_hanzo=".hanzo"".svc"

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
  "$plain_http" \
  "$svc_cluster" \
  "$svc_hanzo"; do
  if grep -Fq "$forbidden" "$root/Dockerfile" "$root/hanzo.yml" "$root/flake.nix"; then
    fail "forbidden legacy/insecure token '$forbidden' found in Dockerfile, hanzo.yml, or flake.nix"
  fi
done
echo "ok: Dockerfile, hanzo.yml, and flake.nix pass zero-vendor/zero-curl/zero-HTTP/zero-.svc audit"

# 4. Required sovereign components in Dockerfile, hanzo.yml, and flake.nix.
grep -Fq "repo: oci.hanzo.ai/hanzoai/runner" "$root/hanzo.yml" || fail "hanzo.yml must publish oci.hanzo.ai/hanzoai/runner"
grep -Fq "platforms: [linux/amd64, linux/arm64]" "$root/hanzo.yml" || fail "hanzo.yml must target linux/amd64 and linux/arm64"
grep -Fq "FROM scratch" "$root/Dockerfile" || fail "Dockerfile final stage must be FROM scratch"
grep -Fq "ENTRYPOINT [\"/bin/tini\", \"--\", \"/bin/hanzo-runner-init\"]" "$root/Dockerfile" || fail "Dockerfile must use tini + /bin/hanzo-runner-init"
grep -Fq "https://oci.zt" "$root/flake.nix" || fail "flake.nix must configure Pure-PQ https://oci.zt mirror"

if command -v nix-instantiate >/dev/null 2>&1; then
  if nix-instantiate --parse "$root/flake.nix" >/dev/null; then
    echo "ok: nix-instantiate --parse flake.nix"
  else
    fail "nix-instantiate --parse flake.nix failed"
  fi
fi

# 5. Syntax & behavioral tests for /bin/hanzo-runner-init.
runner_init="$root/scripts/hanzo-runner-init.sh"
sh -n "$runner_init"
echo "ok: sh -n scripts/hanzo-runner-init.sh"

if grep -Fq "$plain_http" "$runner_init" || grep -Fq "$svc_cluster" "$runner_init" || grep -Fq "$svc_hanzo" "$runner_init"; then
  fail "scripts/hanzo-runner-init.sh contains forbidden plaintext HTTP or .svc DNS"
fi

rtmp=$(mktemp -d "${TMPDIR:-/tmp}/test-hanzo-runner.XXXXXX") || exit 1
trap 'rm -rf "$rtmp"' EXIT HUP INT TERM
mkdir -p "$rtmp/bin" "$rtmp/work" "$rtmp/data" "$rtmp/tmp" "$rtmp/home" "$rtmp/pq"
printf 'SYS-CA\n' > "$rtmp/sys-ca.crt"
printf 'PQ-CA\n' > "$rtmp/pq/ca.crt"

cat > "$rtmp/bin/git-runner" <<'MOCK'
#!/bin/sh
set -eu
if [ "${1:-}" = "register" ]; then
  printf '{"uuid":"u-1"}\n' > .runner
  exit 0
fi
printf 'SUB=%s ARGS=%s BROKER=%s LABELS=%s\n' "${1:-}" "$*" "${HANZO_RUNNER_BROKER:-}" "${GIT_RUNNER_LABELS:-}" > "${MOCK_OUT:?}"
exit 0
MOCK
chmod 0755 "$rtmp/bin/git-runner"

# PQ CA trust + CD explicit command execution
merged=$(
  HOME="$rtmp/home" TMPDIR="$rtmp/tmp" HANZO_WORK_DIR="$rtmp/work" HANZO_DATA_DIR="$rtmp/data" \
  SSL_CERT_FILE="$rtmp/sys-ca.crt" HANZO_PQ_CA_CERT="$rtmp/pq/ca.crt" \
  sh "$runner_init" sh -c 'cat "$SSL_CERT_FILE"'
)
case "$merged" in
  *SYS-CA*PQ-CA*) echo "ok: PQ ZAP TLS CA bundle merged for CD/GitOps commands" ;;
  *) fail "PQ ZAP TLS CA merge failed" ;;
esac

# CI runner execution (:host labels + --once ephemeral)
MOCK_OUT="$rtmp/ci.out" HOME="$rtmp/home" TMPDIR="$rtmp/tmp" \
  HANZO_WORK_DIR="$rtmp/work" HANZO_DATA_DIR="$rtmp/data" HANZO_GIT_RUNNER_BIN="$rtmp/bin/git-runner" \
  GIT_RUNNER_URL="https://factory.hanzo.ai" \
  HANZO_RUNNER_BROKER="https://broker.zt" \
  RUNNER_LABELS="hanzo-build-linux-amd64,ubuntu-latest:host" \
  GIT_RUNNER_EPHEMERAL="true" \
  sh "$runner_init"
grep -Fq "LABELS=hanzo-build-linux-amd64:host,ubuntu-latest:host" "$rtmp/ci.out" || fail "CI :host label normalization failed"
grep -Fq -- "--once" "$rtmp/ci.out" || fail "CI ephemeral --once flag missing"
echo "ok: CI runner auto-detection and :host native VM execution verified"

# Fail-closed security checks
if HOME="$rtmp/home" TMPDIR="$rtmp/tmp" GIT_RUNNER_URL="${plain_http}factory.zt" sh "$runner_init" true 2>/dev/null; then
  fail "expected refusal for plaintext HTTP GIT_RUNNER_URL"
fi
if HOME="$rtmp/home" TMPDIR="$rtmp/tmp" HANZO_OCI_REGISTRY="https://oci${svc_cluster}" sh "$runner_init" true 2>/dev/null; then
  fail "expected refusal for .svc.cluster.local endpoint"
fi
if HOME="$rtmp/home" TMPDIR="$rtmp/tmp" HANZO_GIT_RUNNER_BIN="$rtmp/bin/git-runner" \
   GIT_RUNNER_URL="https://factory.hanzo.ai" HANZO_IAM_ASSERTION="/run/secrets/token" sh "$runner_init" 2>/dev/null; then
  fail "expected refusal when HANZO_IAM_ASSERTION leaks into runner container"
fi
echo "ok: fail-closed refusals verified"

if [ "$failures" -ne 0 ]; then
  printf 'FAILED: %d check(s) failed\n' "$failures" >&2
  exit 1
fi
echo "PASS: all hanzoai/runner checks passed"
