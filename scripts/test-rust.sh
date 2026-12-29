#!/bin/sh
# Exercise the installed runner closure without a home directory, rustup,
# crate downloads, writable toolchain or cross linkers.
set -eu
version=${1:?expected Rust version}
host=${2:?expected host triple}
shift 2
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp" CARGO_HOME="$tmp/cargo" CARGO_NET_OFFLINE=true
cd "$tmp"
test "$(rustc --version | cut -d' ' -f2)" = "$version"
test "$(cargo --version | cut -d' ' -f2)" = "$version"
test "$(rustdoc --version | cut -d' ' -f2)" = "$version"
rustc -vV | grep -Fx "host: $host"
commit=$(rustc -vV | awk '$1 == "commit-hash:" {print substr($2, 1, 10)}')
test "${#commit}" = 10
cargo clippy -V | grep -F "($commit "
test "$(clippy-driver -V)" = "$(cargo clippy -V)"
cargo fmt --version | grep -F "($commit "
mkdir src
cat >Cargo.toml <<'TOML'
[package]
name = "runner-smoke"
version = "0.1.0"
edition = "2024"
rust-version = "1.94.1"
TOML
printf '%s\n' 'fn main() {' '    println!("runner-ok");' '}' >src/main.rs
cargo fmt --all -- --check
cargo clippy --quiet --offline -j1 --all-targets -- -D warnings
test "$(cargo run --quiet --offline -j1)" = runner-ok
for target do
  rustc --target "$target" --emit=obj src/main.rs -o "$target.o"
done
