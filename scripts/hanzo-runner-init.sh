#!/bin/sh
# Unified Native Hanzo OS Runner entrypoint (/bin/hanzo-runner-init).
#
# Runs as PID 1's direct child under tini inside a native hanzo-vm microVM and
# powers all execution workloads from one sovereign Hanzo OS closure:
#   1. CI (hanzo-ci): detects Factory runner env or runner subcommands,
#      wires Pure-PQ CA trust + zap+unix:///run/hanzo-broker/broker.sock,
#      enforces :host native VM execution (zero Docker), and execs runner.
#   2. CD, OCI Builds & GitOps (hanzo-cd / hanzo-build): runs runner oci-push,
#      kubectl, skopeo against Pure-PQ https://oci.zt, git, openssh.
#   3. Agentic Sandboxes (/v1/dev, /v1/agent, hanzo dev): prepares writable
#      /data, /work, /tmp for uid=1000 and idles cleanly on `sleep infinity`.
set -eu

fail() {
  printf 'hanzo-runner-init: error: %s\n' "$*" >&2
  exit 1
}

# A managed machine submits to the VM. It must not run an image command.
for path in /etc/hanzo/cloud-build /etc/systemd/system/hanzo-vm-k3s.service \
  /etc/systemd/system/hanzo-host-tune.service /Library/LaunchAgents/ai.hanzo.hanzod.plist; do
  if [ -e "$path" ] || [ -L "$path" ]; then
    fail "host execution disabled. Use hanzo build --cloud or hanzo test --cloud"
  fi
done

reject_insecure_endpoint() {
  var_name=$1
  var_val=$2
  [ -n "$var_val" ] || return 0
  case "$var_val" in
    http:*|HTTP:*)
      fail "$var_name refuses plaintext HTTP ($var_val); use Pure-PQ TLS https:// or zap+unix://"
      ;;
  esac
  case "$var_val" in
    *.[s]vc|*.[s]vc/*|*.[s]vc:*|*.[s]vc.*)
      fail "$var_name refuses legacy Kubernetes internal DNS ($var_val); use native .zt"
      ;;
  esac
}

# 1. Pure-PQ ZAP & TLS CA trust + bounded build defaults + /cache detection.
export HANZO_VM_RUNTIME="${HANZO_VM_RUNTIME:-hanzo-vm}"
export HANZO_OCI_REGISTRY="${HANZO_OCI_REGISTRY:-https://oci.zt}"
export HANZO_PQ_CA_CERT="${HANZO_PQ_CA_CERT:-/etc/hanzo/pq-zap-tls/ca.crt}"
export SSL_CERT_DIR="${SSL_CERT_DIR:-/etc/ssl/certs:/etc/hanzo/pq-zap-tls}"
export RUNNER_TOOL_CACHE="${RUNNER_TOOL_CACHE:-/opt/hostedtoolcache}"
export PKG_CONFIG_PATH="${PKG_CONFIG_PATH:-/lib/pkgconfig:/share/pkgconfig}"
export GOFLAGS="${GOFLAGS:--p=2}"
export CARGO_BUILD_JOBS="${CARGO_BUILD_JOBS:-2}"
export CMAKE_BUILD_PARALLEL_LEVEL="${CMAKE_BUILD_PARALLEL_LEVEL:-$CARGO_BUILD_JOBS}"
export LIBCLANG_PATH="${LIBCLANG_PATH:-/lib}"

if [ -d /cache/gomod ]; then
  export GOMODCACHE="${GOMODCACHE:-/cache/gomod}"
fi
if [ -d /cache/cargo ]; then
  export CARGO_HOME="${CARGO_HOME:-/cache/cargo}"
fi
if [ -d /cache/pnpm ]; then
  export PNPM_STORE_DIR="${PNPM_STORE_DIR:-/cache/pnpm}"
  export PNPM_STORE_PATH="${PNPM_STORE_PATH:-/cache/pnpm}"
fi

base_ca="${SSL_CERT_FILE:-/etc/ssl/certs/ca-bundle.crt}"
if [ -r "$HANZO_PQ_CA_CERT" ]; then
  merged_ca="${TMPDIR:-/tmp}/hanzo-pq-ca-bundle.crt"
  if [ -r "$base_ca" ] && [ "$base_ca" != "$HANZO_PQ_CA_CERT" ]; then
    cat "$base_ca" "$HANZO_PQ_CA_CERT" > "$merged_ca"
  else
    cat "$HANZO_PQ_CA_CERT" > "$merged_ca"
  fi
  chmod 0644 "$merged_ca" 2>/dev/null || true
  export SSL_CERT_FILE="$merged_ca"
  export GIT_SSL_CAINFO="$merged_ca"
  export CURL_CA_BUNDLE="$merged_ca"
  export REQUESTS_CA_BUNDLE="$merged_ca"
  export NODE_EXTRA_CA_CERTS="$HANZO_PQ_CA_CERT"
elif [ -r "$base_ca" ]; then
  export SSL_CERT_FILE="$base_ca"
  export GIT_SSL_CAINFO="${GIT_SSL_CAINFO:-$base_ca}"
fi

# 2. Enforce zero plain HTTP and zero .svc DNS across all configured endpoints.
reject_insecure_endpoint "HANZO_OCI_REGISTRY" "${HANZO_OCI_REGISTRY:-}"
reject_insecure_endpoint "RUNNER_INSTANCE_URL" "${RUNNER_INSTANCE_URL:-}"
reject_insecure_endpoint "RUNNER_URL" "${RUNNER_URL:-}"
reject_insecure_endpoint "HANZO_RUNNER_BROKER" "${HANZO_RUNNER_BROKER:-}"

# 3. Ensure writable workspace, state, and temp directories for non-root uid=1000.
export HOME="${HOME:-/home/sandbox}"
export GOPATH="${GOPATH:-${HOME}/go}"
export GOCACHE="${GOCACHE:-${HOME}/.cache/go-build}"
for d in \
  "${TMPDIR:-/tmp}" \
  "${HANZO_WORK_DIR:-/work}" \
  "${HANZO_DATA_DIR:-/data}" \
  "${HOME}/.local/bin" \
  "${GOPATH}/bin" \
  "${GOCACHE}" \
  "${HOME}/.cache" \
  "${HOME}/.config"; do
  if [ ! -d "$d" ]; then
    mkdir -p "$d" 2>/dev/null || true
  fi
done

# A ramfs job has a fresh home. Keep its work and new cache entries there,
# and expose only the actions and tools baked into this job's VM image.
if [ "$HOME" = "${HANZO_WORK_DIR:-/work}/.home" ]; then
  mkdir -p "$HOME/.cache/act" "$HOME/.bun/bin"
  for action in /home/sandbox/.cache/act/*; do
    [ -d "$action" ] || continue
    dest="$HOME/.cache/act/${action##*/}"
    [ -e "$dest" ] || ln -s "$action" "$dest"
  done
  [ -e "$HOME/.bun/bin/bun" ] || ln -s /bin/bun "$HOME/.bun/bin/bun"
fi

resolve_runner() {
  if [ -n "${HANZO_RUNNER_BIN:-}" ] && [ -x "${HANZO_RUNNER_BIN}" ]; then
    printf '%s\n' "${HANZO_RUNNER_BIN}"
    return 0
  fi
  for candidate in \
    "$(command -v runner 2>/dev/null || true)" \
    /usr/local/bin/runner \
    /bin/runner \
    /run/hanzo-bin/runner \
    "${HOME}/.local/bin/runner"; do
    if [ -n "$candidate" ] && [ -x "$candidate" ]; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done
  fail "runner binary not found on PATH, /usr/local/bin/runner, /bin/runner, or /run/hanzo-bin/runner"
}

normalize_host_labels() {
  set -f
  raw_labels=$1
  out=""
  old_ifs=$IFS
  IFS=','
  for item in $raw_labels; do
    IFS=$old_ifs
    trimmed=$(printf '%s' "$item" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
    [ -n "$trimmed" ] || continue
    case "$trimmed" in
      :*|*:*:*)
        fail "invalid runner label '$trimmed'"
        ;;
      *:docker*|*:podman*)
        fail "container-in-container label '$trimmed' is forbidden on hanzo-vm; use :host native execution"
        ;;
      *:host)
        entry="$trimmed"
        ;;
      *:*)
        fail "unsupported executor in label '$trimmed'; only :host native hanzo-vm execution is permitted"
        ;;
      *)
        entry="${trimmed}:host"
        ;;
    esac
    if [ -z "$out" ]; then
      out="$entry"
    else
      out="${out},${entry}"
    fi
  done
  IFS=$old_ifs
  printf '%s\n' "$out"
}

# 4. Direct runner subcommand or explicit CD/OCI/GitOps/command execution.
if [ "$#" -gt 0 ]; then
  case "$1" in
    runner|hanzo-runner)
      shift
      runner_bin=$(resolve_runner)
      exec "$runner_bin" "$@"
      ;;
    broker|register|daemon|exec|oci-push|cache-server|generate-config)
      if [ "$1" = "broker" ]; then
        export HANZO_RUNNER_BROKER_ADDR="${HANZO_RUNNER_BROKER_ADDR:-zap+unix:///run/hanzo-broker/broker.sock}"
        reject_insecure_endpoint "HANZO_RUNNER_BROKER_ADDR" "$HANZO_RUNNER_BROKER_ADDR"
      fi
      runner_bin=$(resolve_runner)
      exec "$runner_bin" "$@"
      ;;
  esac

  case "$*" in
    "sleep infinity"|"/bin/sleep infinity") ;;
    *) exec "$@" ;;
  esac
fi

# 5. Auto-detect Factory CI runner mode vs. interactive /v1/dev & /v1/agent sandbox.
if [ -n "${RUNNER_INSTANCE_URL:-}${RUNNER_URL:-}${HANZO_RUNNER_BROKER:-}${RUNNER_LABELS:-}${RUNNER_REGISTRATION_TOKEN:-}${HANZO_IAM_ASSERTION:-}" ]; then
  export RUNNER_INSTANCE_URL="${RUNNER_INSTANCE_URL:-${RUNNER_URL:-}}"
  export RUNNER_URL="${RUNNER_URL:-${RUNNER_INSTANCE_URL:-}}"
  [ -n "$RUNNER_INSTANCE_URL" ] || fail "RUNNER_INSTANCE_URL (or RUNNER_URL) is required in CI runner mode"
  reject_insecure_endpoint "RUNNER_INSTANCE_URL" "$RUNNER_INSTANCE_URL"

  if [ -n "${HANZO_IAM_ISSUER:-}" ]; then
    reject_insecure_endpoint "HANZO_IAM_ISSUER" "$HANZO_IAM_ISSUER"
  fi

  if [ -z "${RUNNER_REGISTRATION_TOKEN:-}" ] && [ -z "${HANZO_IAM_ASSERTION:-}" ]; then
    export HANZO_RUNNER_BROKER="${HANZO_RUNNER_BROKER:-zap+unix:///run/hanzo-broker/broker.sock}"
  fi
  if [ -n "${HANZO_RUNNER_BROKER:-}" ]; then
    if [ -n "${RUNNER_REGISTRATION_TOKEN:-}" ] || [ -n "${HANZO_IAM_ASSERTION:-}" ] || [ -n "${HANZO_IAM_ISSUER:-}" ]; then
      fail "HANZO_RUNNER_BROKER must not be set alongside direct IAM or registration credentials"
    fi
    reject_insecure_endpoint "HANZO_RUNNER_BROKER" "$HANZO_RUNNER_BROKER"
    case "$HANZO_RUNNER_BROKER" in
      zap+unix:///*|unix:///*|https://*) ;;
      *)
        fail "HANZO_RUNNER_BROKER ($HANZO_RUNNER_BROKER) must use zap+unix:///path or Pure-PQ https://"
        ;;
    esac
  fi

  raw_labels=${RUNNER_LABELS:-}
  if [ -z "$raw_labels" ]; then
    arch_tag=$(uname -m)
    case "$arch_tag" in
      x86_64) arch_tag=amd64 ;;
      aarch64) arch_tag=arm64 ;;
    esac
    raw_labels="linux-${arch_tag}"
  fi
  RUNNER_LABELS=$(normalize_host_labels "$raw_labels") || exit 1
  [ -n "$RUNNER_LABELS" ] || fail "no runner labels"
  export RUNNER_LABELS
  export RUNNER_NAME="${RUNNER_NAME:-$(hostname 2>/dev/null || echo hanzo-runner)}"

  sock_path=""
  case "${HANZO_RUNNER_BROKER:-}" in
    zap+unix:///*) sock_path="${HANZO_RUNNER_BROKER#zap+unix://}" ;;
    unix:///*)     sock_path="${HANZO_RUNNER_BROKER#unix://}" ;;
  esac
  if [ -n "$sock_path" ]; then
    sock_dir=$(dirname "$sock_path")
    [ -d "$sock_dir" ] || fail "broker ZAP unix socket directory $sock_dir does not exist"
  fi

  runner_bin=$(resolve_runner)
  data_dir="${HANZO_DATA_DIR:-/data}"
  mkdir -p "$data_dir"
  cd "$data_dir"

  state_file="${RUNNER_STATE_FILE:-.runner}"
  if [ ! -s "$state_file" ]; then
    set -- register \
      --instance "$RUNNER_INSTANCE_URL" \
      --name "$RUNNER_NAME" \
      --labels "$RUNNER_LABELS" \
      --no-interactive
    if [ -n "${CONFIG_FILE:-}" ]; then
      set -- "$@" --config "$CONFIG_FILE"
    fi
    if [ -n "${RUNNER_OWNER:-}" ]; then
      set -- "$@" --owner "$RUNNER_OWNER"
    fi
    case "${RUNNER_EPHEMERAL:-}" in
      1|true|TRUE|yes|YES) set -- "$@" --ephemeral ;;
    esac

    "$runner_bin" "$@" || fail "failed to register runner"
  fi

  set -- daemon
  if [ -n "${CONFIG_FILE:-}" ]; then
    set -- "$@" --config "$CONFIG_FILE"
  fi
  case "${RUNNER_ONCE:-}${RUNNER_EPHEMERAL:-}" in
    *1*|*true*|*TRUE*|*yes*|*YES*) set -- "$@" --once ;;
  esac
  exec "$runner_bin" "$@"
fi

# 6. Interactive Agentic Sandbox (/v1/dev, /v1/agent) idle session.
exec sleep infinity
