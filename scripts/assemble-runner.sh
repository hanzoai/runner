#!/usr/bin/env bash
# Private implementation of native-runner.nix. Only stage files from its
# declared inputs. Never execute a staged binary or use a registry here.
set -euo pipefail
umask 022
export LC_ALL=C
case "$arch:$(uname -sm)" in
  "amd64:Linux x86_64") machine="Advanced Micro Devices X86-64" ;;
  "arm64:Linux aarch64") machine=AArch64 ;;
  *) echo "native Linux runner architecture required" >&2; exit 1 ;;
esac
[[ $version == 1.0.6 && $revision =~ ^[0-9a-f]{40}$ && $inputsHash =~ ^[0-9a-f]{64}$ ]]
for tool in "$goTree/bin/go" "$goTree/bin/gofmt"; do test -x "$tool"; done
[[ $(head -n1 "$goTree/VERSION") == go1.27.5 ]]
for file in "$runnerBin" "$spaBin" "$cliBin" "$goTree/bin/go" "$goTree/bin/gofmt"; do
  [[ -f $file && ! -L $file ]]
  [[ $(readelf -h "$file" | sed -n 's/^ *Machine: *//p') == "$machine" ]]
done

# Nix supplies the transitive closure, never a directory scan of the store.
storeDir=$(dirname "$runnerEnv")
root=$PWD/rootfs
mkdir "$root"
cp -a "$runnerEnv"/. "$root/"
chmod 0755 "$root"
# buildEnv sometimes collapses a directory with a single provider to
# a symlink. Materialize just the parent directories we need to modify.
for d in bin usr usr/bin usr/local usr/local/bin lib64 etc etc/hanzo etc/hanzo/pq-zap-tls; do
  path=$root/$d
  if [[ -L $path ]]; then
    src=$(readlink -e "$path")
    [[ -d $src && $src == "$storeDir/"* ]]
    unlink "$path"
    mkdir "$path"
    cp -a "$src"/. "$path/"
  fi
  mkdir -p "$path"
  chmod 0755 "$path"
done
[[ -z $(ls -A "$root/etc/hanzo/pq-zap-tls") ]]
for f in bin/hanzo-runner-init bin/tini bin/bash bin/env; do test -x "$root/$f"; done
mkdir -p "$root/nix/store"
grep -Fxq "$runnerEnv" "$paths"
while IFS= read -r sp; do
  [[ $sp == "$storeDir/$(basename "$sp")" && $(basename "$sp") =~ ^[a-z0-9]{32}-[A-Za-z0-9+._?=-]+$ ]]
  cp -a "$sp" "$root/nix/store/"
done < "$paths"

cd "$root"
mkdir -p work data tmp var/tmp run/hanzo-broker opt/hostedtoolcache \
  home/sandbox/.local/bin home/sandbox/.cache/act home/sandbox/.config
chmod 1777 tmp var/tmp work data run/hanzo-broker
ln -s /opt/hostedtoolcache home/sandbox/.cache/act/tool_cache
if [[ $arch == amd64 ]]; then
  test -e lib/ld-linux-x86-64.so.2
  ln -sfn /lib/ld-linux-x86-64.so.2 lib64/ld-linux-x86-64.so.2
fi
ln -sfn /bin/env usr/bin/env
ln -sfn /bin/bash bin/sh
printf '%s\n' "$version" > etc/runner-version
cp -a "$goTree" usr/local/go
# Restore the distribution modes after the immutable Nix store import.
chmod -R u+w usr/local/go
for tool in go gofmt; do
  ln -sfn "/usr/local/go/bin/$tool" "usr/local/bin/$tool"
  ln -sfn "/usr/local/go/bin/$tool" "bin/$tool"
done
install -m 0755 "$runnerBin" bin/runner
install -m 0755 "$spaBin" bin/spa
install -m 0755 "$cliBin" bin/hanzo
ln -s /bin/runner bin/hanzo-runner
for tool in runner spa hanzo hanzo-runner; do ln -s "/bin/$tool" "usr/local/bin/$tool"; done

# Encode the Dockerfile's chown in tar metadata without chown, fakeroot
# or a nested namespace. GNU format supports long Nix store names.
archive=$root/../layer.tar
flags=(--format=gnu --sort=name --numeric-owner --mtime=@1 --hard-dereference)
find . -mindepth 1 -maxdepth 1 ! -name work ! -name data ! -name opt ! -name home -printf '%f\0' |
  sort -z | tar "${flags[@]}" --owner=0 --group=0 -cf "$archive" --null -T -
tar "${flags[@]}" --owner=0 --group=0 --no-recursion -rf "$archive" home opt
tar "${flags[@]}" --owner=1000 --group=1000 -rf "$archive" work data opt/hostedtoolcache home/sandbox
cd ..
mkdir "$out"
mkdir -p "$out/blobs/sha256"
digest() { sha256sum "$1" | cut -d' ' -f1; }
blob() {
  local hash size
  hash=$(digest "$1")
  size=$(stat -c%s "$1")
  mv "$1" "$out/blobs/sha256/$hash"
  jq -cn --arg type "application/vnd.oci.image.$2" --arg hash "sha256:$hash" --argjson size "$size" \
    '{mediaType:$type,digest:$hash,size:$size}'
}
diff=$(digest layer.tar)
gzip -n -1 < layer.tar > layer.gz
layer=$(blob layer.gz layer.v1.tar+gzip)
jq -cS --arg arch "$arch" --arg diff "sha256:$diff" \
  '{created:"1970-01-01T00:00:01Z",architecture:$arch,os:"linux",config:.,rootfs:{type:"layers",diff_ids:[$diff]}}' \
  "$configFile" > config.json
config=$(blob config.json config.v1+json)
jq -cnS --argjson config "$config" --argjson layer "$layer" --arg rev "$revision" \
  --arg version "$version" --arg inputs "sha256:$inputsHash" \
  '{schemaVersion:2,mediaType:"application/vnd.oci.image.manifest.v1+json",config:$config,layers:[$layer],
    annotations:{"org.opencontainers.image.revision":$rev,"org.opencontainers.image.version":$version,
                 "ai.hanzo.runner.inputs":$inputs}}' > manifest.json
manifest=$(blob manifest.json manifest.v1+json)
jq -cnS --argjson manifest "$manifest" --arg arch "$arch" \
  '{schemaVersion:2,mediaType:"application/vnd.oci.image.index.v1+json",
    manifests:[$manifest+{platform:{os:"linux",architecture:$arch}}]}' > "$out/index.json"
echo '{"imageLayoutVersion":"1.0.0"}' > "$out/oci-layout"
