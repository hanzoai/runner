#!/bin/sh
# Factory runs this inside the unpacked candidate under normal VM confinement,
# offline, without production mounts or credentials. Mount the checks beside it.
set -eu
test "$(id -u):$(id -g)" = 1000:1000
test "$PWD" = /work
test "$HOME" = /home/sandbox
test "$(cat /etc/runner-version)" = 1.0.6
test "$HANZO_VM_RUNTIME" = hanzo-vm
test "$HANZO_OCI_REGISTRY" = https://oci.zt
test "$HANZO_PQ_CA_CERT" = /etc/hanzo/pq-zap-tls/ca.crt
test -s "$SSL_CERT_FILE"
test -z "$(ls -A /etc/hanzo/pq-zap-tls)"
test "$RUNNER_TOOL_CACHE" = /opt/hostedtoolcache
test "$(readlink "$HOME/.cache/act/tool_cache")" = "$RUNNER_TOOL_CACHE"
for dir in /tmp /var/tmp /work /data /run/hanzo-broker "$HOME" "$RUNNER_TOOL_CACHE"; do
  test -w "$dir"
done
for tool in tini hanzo-runner-init runner hanzo-runner spa hanzo go gofmt; do
  test -x "/bin/$tool"
done
test "$(readlink -e /usr/local/bin/hanzo-runner)" = /bin/runner
test "$(GOTOOLCHAIN=local go env GOVERSION)" = go1.27.5
sh "$(dirname "$0")/test-vm-tools.sh"
sh "$(dirname "$0")/test-postgres.sh"
sh "$(dirname "$0")/test-desktop.sh"
sh "$(dirname "$0")/test-loader.sh"
case "$(uname -m):$(GOTOOLCHAIN=local go env GOHOSTARCH)" in
  x86_64:amd64) host=x86_64-unknown-linux-gnu ;;
  aarch64:arm64) host=aarch64-unknown-linux-gnu ;;
  *) exit 1 ;;
esac
sh "$(dirname "$0")/test-rust.sh" 1.100.1 "$host" x86_64-pc-windows-gnu x86_64-apple-darwin aarch64-apple-darwin
