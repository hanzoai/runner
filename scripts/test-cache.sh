#!/bin/sh
# What a job's setup steps look for is in the image, so none of it is downloaded.
set -eu
case "$(uname -m)" in
  x86_64) arch=x64 ;;
  aarch64) arch=arm64 ;;
  *) exit 1 ;;
esac
tools=${RUNNER_TOOL_CACHE:?}

# setup-go and preinstalled Go on PATH (matches hanzoai/ci go_runtime detection)
go=$tools/go/1.27.5/$arch
test -f "$go.complete"
test "$(GOTOOLCHAIN=local "$go/bin/go" env GOVERSION)" = go1.27.5
go version | grep -Fq 'go1.27.5'
test "$(go env GOVERSION)" = go1.27.5
test -d "${GOPATH:?}" && test -w "$GOPATH"
test -d "${GOCACHE:?}" && test -w "$GOCACHE"

# Core pre-baked toolchains on PATH for non-root runner user
for tool in uv gcc jq yq git; do
  command -v "$tool" >/dev/null
  "$tool" --version >/dev/null
done

# setup-node; corepack writes its shims beside node
for node in "$tools"/node/22.*/"$arch"; do
  test -f "$node.complete"
  test -w "$node/bin"
  "$node/bin/node" --version | grep -q '^v22\.'
  PATH=$node/bin:$PATH npm --version >/dev/null
done

# bun and setup-bun
test "$(bun --version)" = 1.3.9
test "$(bunx --version)" = 1.3.9
test "$("$HOME/.bun/bin/bun" --version)" = 1.3.9

# The actions, where the runner looks: the SHA-256 of what `uses:` says.
while read -r uses commit; do
  dir=$HOME/.cache/act/$(printf '%s' "$uses" | sha256sum | cut -d' ' -f1)
  ref=${uses##*@}
  test -w "$dir"
  at=$(git -C "$dir" rev-parse --verify --quiet "refs/tags/$ref^{commit}" ||
    git -C "$dir" rev-parse --verify --quiet "refs/remotes/origin/$ref^{commit}")
  test "$at" = "$commit"
done <"$(dirname "$0")/actions.txt"
echo 'ok: tool cache and action cache'
