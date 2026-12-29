#!/usr/bin/env bash
# Offline structural checks. Does not boot, publish or trust the fake image.
set -euo pipefail
export LC_ALL=C
repo=$(cd "$(dirname "$0")"/.. && pwd)
sh -n "$repo/scripts/test-native-image.sh"
if command -v nix-instantiate >/dev/null; then
  nix-instantiate --parse "$repo/scripts/native-runner.nix" >/dev/null
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
export configFile=$repo/scripts/runner-config.json
export version=$(cat "$repo/runner.version")
export revision=$(printf '%040d' 1)
export inputsHash=$(printf '%064d' 2)

# Exact Dockerfile final-stage configuration, including the environment order.
awk '/^FROM scratch/{stage=1} stage{print}' "$repo/Dockerfile" >final
sed -n '/^ENV /,/^$/p' final | sed -E 's/^ENV //;s/^[ ]+//;s/ \\$//;/^$/d' >env
diff -u env <(jq -r '.Env[]' "$configFile")
sed -n '/^LABEL /,/^$/p' final | sed -E 's/^LABEL //;s/^[ ]+//;s/ \\$//;s/="(.*)"$/=\1/;/^$/d' | sort >labels
diff -u labels <(jq -r '.Labels | to_entries[] | .key+"="+.value' "$configFile"|sort)
for pair in USER:User WORKDIR:WorkingDir ENTRYPOINT:Entrypoint CMD:Cmd; do
  value=$(sed -n "s/^${pair%:*} //p" final)
  case "$value" in
    \[*) value=$(jq -c . <<<"$value") ;;
  esac
  [[ -n $value && $value == "$(jq -cr ".${pair#*:}" "$configFile")" ]]
done

case $(uname -m) in
  x86_64) export arch=amd64; other=arm64 ;;
  aarch64) export arch=arm64; other=amd64 ;;
  *) exit 1 ;;
esac
export runnerEnv=$tmp/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-runner-env
export paths=$tmp/store-paths
export goTree=$tmp/go
export runnerBin=$tmp/runner spaBin=$tmp/spa cliBin=$tmp/hanzo
init=$tmp/store/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-init
mkdir -p "$runnerEnv"/{bin,etc,lib} "$init/usr/local/bin" "$goTree/bin"
ln -s "$init/usr" "$runnerEnv/usr"
printf '%s\n' "$runnerEnv" "$init" > "$paths"
printf 'go1.27.1\n' > "$goTree/VERSION"
# Use a host ELF fixture only for header validation. It is never run.
for file in "$runnerBin" "$spaBin" "$cliBin" "$goTree/bin/go" "$goTree/bin/gofmt" \
  "$runnerEnv"/bin/{tini,env,bash} "$runnerEnv/lib/ld-linux-x86-64.so.2"; do
  cp /bin/true "$file"
done
cp "$repo/scripts/hanzo-runner-init.sh" "$runnerEnv/bin/hanzo-runner-init"
chmod +x "$runnerEnv/bin/hanzo-runner-init"
ln -s /bin/hanzo-runner-init "$init/usr/local/bin/hanzo-runner-init"
assemble() (
  mkdir "$1"
  cd "$1"
  out="$PWD/result" bash "$repo/scripts/assemble-runner.sh"
)
assemble first
touch -d @12345678 "$runnerBin" "$goTree"/bin/*
assemble second
diff -qr first/result second/result
cd first/result
verify() {
  local f=blobs/sha256/$(jq -r '.digest|split(":")[1]' <<<"$1")
  [[ $(stat -c%s "$f") == "$(jq -r .size <<<"$1")" ]] || return 1
  [[ $(sha256sum "$f"|cut -d' ' -f1) == "${f##*/}" ]] || return 1
  echo "$f"
}
jq -e --arg a "$arch" '.manifests|length==1 and .[0].platform=={architecture:$a,os:"linux"}' index.json >/dev/null
manifest=$(verify "$(jq -c '.manifests[0]' index.json)")
check_binding() {
  jq -e --arg rev "$1" --arg version "$2" --arg hash "sha256:$3" '
    .annotations == {"org.opencontainers.image.revision":$rev,
                     "org.opencontainers.image.version":$version,
                     "ai.hanzo.runner.inputs":$hash} and
    .schemaVersion == 2 and .mediaType == "application/vnd.oci.image.manifest.v1+json" and
    (.layers | length == 1)' "$manifest" >/dev/null
}
check_binding "$revision" "$version" "$inputsHash"
if check_binding "$revision" "different" "$inputsHash" ||
   check_binding "$revision" "$version" "$(printf '%064d' 3)" ||
   check_binding "$(printf '%040d' 2)" "$version" "$inputsHash"; then exit 1; fi
config=$(verify "$(jq -c '.config' "$manifest")")
layer=$(verify "$(jq -c '.layers[0]' "$manifest")")
diff -u <(jq -S . "$configFile") <(jq -S '.config' "$config")
[[ $(gzip -cd "$layer"|sha256sum|cut -d' ' -f1) == "$(jq -r '.rootfs.diff_ids[0]|split(":")[1]' "$config")" ]]
tar --numeric-owner -tzvf "$layer" > "$tmp/list"
for d in 'home/sandbox/' 'opt/hostedtoolcache/' 'work/' 'data/'; do
  grep -F " $d" "$tmp/list"|grep -F '1000/1000' >/dev/null
done
grep -Eq '^drwxrwxrwt 0/0.* run/hanzo-broker/$' "$tmp/list"
grep -F ' home/sandbox/.cache/act/tool_cache -> /opt/hostedtoolcache' "$tmp/list" >/dev/null
grep -F ' usr/local/bin/hanzo-runner -> /bin/hanzo-runner' "$tmp/list" >/dev/null
for b in runner spa hanzo; do
  tar -xzOf "$layer" "bin/$b"|cmp - "$tmp/$b"
done
tar -xzOf "$layer" bin/hanzo-runner-init|cmp - "$repo/scripts/hanzo-runner-init.sh"
tar -xzOf "$layer" etc/runner-version|cmp - "$repo/runner.version"
cd "$tmp"
mkdir -p "$runnerEnv/etc/hanzo/pq-zap-tls"
touch "$runnerEnv/etc/hanzo/pq-zap-tls/fixture"
if assemble bundledIdentity; then exit 1; fi
rm "$runnerEnv/etc/hanzo/pq-zap-tls/fixture"
cp "$runnerBin" "$tmp/good"
echo invalid > "$runnerBin"
if assemble badBinary; then exit 1; fi
mv "$tmp/good" "$runnerBin"
if arch=$other assemble wrongArch; then exit 1; fi
echo 'go1.26' > "$goTree/VERSION"
if assemble wrongVersion; then exit 1; fi
echo 'ok: native runner OCI metadata, layer, identities, links and deterministic bytes'
