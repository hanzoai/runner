#!/usr/bin/env bash
# Mandatory locked-cache test on the Factory native builder. No downloads.
set -euo pipefail
cd "$(dirname "$0")"/..
hash=$(jq -er '.nodes.nixpkgs.locked.narHash' flake.lock)
source=$(nix-store --print-fixed-path --recursive sha256 "$hash" source)
[[ -d $source/pkgs ]] || { echo "locked nixpkgs absent from local store" >&2; exit 1; }
nix-store --check-validity "$source"
[[ $(nix-instantiate --eval --strict --readonly-mode --restrict-eval -I "$(pwd -P)" -I "$source" --option allow-import-from-derivation false \
  --arg source "$source" scripts/test-native-eval.nix) == true ]]
echo 'ok: locked native candidate evaluation and input refusal for Linux amd64 + arm64'
