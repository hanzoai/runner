#!/usr/bin/env bash
# One-shot compile only. The host supplies an authenticated local Git snapshot,
# immutable Go toolchain/module cache and fresh private writable working directory.
# No source resolution, job commands, artifact uploads or signing in this step.
set -euo pipefail
umask 077
[[ $# == 2 && $1 == /* && $2 =~ ^[0-9a-f]{40}$ ]] || {
  echo 'expected absolute local runner repository and approved full revision' >&2
  exit 1
}
repo=$1
rev=$2
[[ ${GOMODCACHE:?} == /* && -d $GOMODCACHE && ! -e runner && ! -L runner ]]
case "$(uname -sm)" in
  'Linux x86_64') arch=amd64 ;;
  'Linux aarch64') arch=arm64 ;;
  *) exit 1 ;;
esac
tmp=$(mktemp -d "$PWD/.compile.XXXXXXXX")
trap 'rm -rf -- "$tmp"' EXIT
mkdir "$tmp"/{src,home,cache,tmp}
clean=(env -i PATH="$PATH" HOME="$tmp/home" TMPDIR="$tmp/tmp" LC_ALL=C)
gitcmd=("${clean[@]}" GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
  GIT_NO_LAZY_FETCH=1 GIT_TERMINAL_PROMPT=0 GIT_ALLOW_PROTOCOL=
  git --no-replace-objects -C "$repo")
[[ $("${gitcmd[@]}" rev-parse --verify "$rev^{commit}") == "$rev" ]]
# Match the Dockerfile COPY set. No working-tree files, symlinks or submodules.
files=(go.mod go.sum main.go internal)
"${gitcmd[@]}" ls-tree -r "$rev" -- "${files[@]}" |
  awk '$1 != "100644" || $2 != "blob" { exit 1 }'
"${gitcmd[@]}" archive --format=tar "$rev" -- "${files[@]}" | tar -C "$tmp/src" -xf -
gocmd=("${clean[@]}" GOTOOLCHAIN=local GOWORK=off GOENV=off GOAUTH=off
  GOPROXY=off 'GOVCS=*:off' GOMODCACHE="$GOMODCACHE" GOCACHE="$tmp/cache"
  GOMAXPROCS=2 GOMEMLIMIT=600MiB CGO_ENABLED=0 go)
(
  cd "$tmp/src"
  [[ $("${gocmd[@]}" version) == "go version go1.27.5 linux/$arch" ]]
  "${gocmd[@]}" mod verify
  "${gocmd[@]}" build -mod=readonly -p=2 -buildvcs=false -trimpath -ldflags="-s -w" -o "$tmp/runner" .
)
# Never execute the staged binary or clobber a previous result.
ln -T "$tmp/runner" runner
sha256sum runner
