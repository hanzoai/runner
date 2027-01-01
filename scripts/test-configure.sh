#!/bin/sh
# What a plain ./configure && make asks for: zlib found with no flags, bison and flex.
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cat >"$tmp/main.c" <<'C'
#include <string.h>
#include <zlib.h>
int main(void) { return strcmp(zlibVersion(), ZLIB_VERSION) != 0; }
C
cc "$tmp/main.c" -o "$tmp/main" -lz
"$tmp/main"
pkg-config --exists --print-errors zlib
printf '%%%%\ns: ;\n' >"$tmp/grammar.y"
bison -o "$tmp/grammar.c" "$tmp/grammar.y"
printf '%%%%\n' >"$tmp/scan.l"
flex -o "$tmp/scan.c" "$tmp/scan.l"
echo 'ok: zlib, bison and flex'
