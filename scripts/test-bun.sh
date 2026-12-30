#!/bin/sh
# Exercise the guest's actual tools without fetching any package.
set -eu
root=${1-}
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
export HOME="$scratch" COREPACK_ENABLE_NETWORK=0
cd "$scratch"
for tool in bun bunx node npm pnpm yarn corepack; do
  test -x "$root/bin/$tool"
done
case "$("$root/bin/node" --version)" in
  v22.*) ;;
  *) exit 1 ;;
esac
"$root/bin/corepack" enable --install-directory "$scratch" pnpm yarn
test -x "$scratch/pnpm"
test -x "$scratch/yarn"
# A shadow binary earlier on the job PATH must fail the check.
for tool in bun bunx; do
  test "$(command -v "$tool")" = "$root/bin/$tool"
done
test "$(bun --version)" = 1.3.9
mkdir -p node_modules/.bin
ln -s "$root/bin/node" node_modules/.bin/runner-node
test "$(bunx --no-install runner-node --version)" = "$("$root/bin/node" --version)"
printf '%s\n' 'const arch: string = process.arch' 'console.log(arch)' > smoke.ts
case "$(uname -m):$("$root/bin/node" -p process.arch):$(bun run smoke.ts)" in
  x86_64:x64:x64|aarch64:arm64:arm64) ;;
  *) exit 1 ;;
esac
echo 'ok: native Bun 1.3.9, TypeScript, Node 22 and Corepack'
