#!/bin/sh
# Only run clients in read-only modes. Use explicit paths to catch a missing
# tool in the assembled image even if the Nix builder has it on PATH.
set -eu
root=${1-}
for tool in systemctl nft unshare flock setpriv; do
  "$root/bin/$tool" --version >/dev/null
done
test -s "$root/etc/mke2fs.conf"
scratch=$(mktemp -d)
trap 'rm -f "$scratch/fs.img"; rmdir "$scratch"' EXIT
truncate -s 16M "$scratch/fs.img"
MKE2FS_CONFIG="$root/etc/mke2fs.conf" "$root/bin/mke2fs" -q -n -t ext4 -F "$scratch/fs.img"
echo 'ok: systemctl, nft, unshare, flock, setpriv and ext4 dry run'
