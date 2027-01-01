#!/bin/sh
# A downloaded program such as Node or rustc names these libraries and carries no
# path to them. Open each the way it does, from a program that knows none.
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cat >"$tmp/main.c" <<'C'
#include <dlfcn.h>
#include <stdio.h>
int main(void) {
  const char *names[] = {"libstdc++.so.6", "libgcc_s.so.1", "libatomic.so.1", "libz.so.1"};
  for (int i = 0; i < 4; i++)
    if (!dlopen(names[i], RTLD_NOW)) {
      fprintf(stderr, "%s\n", dlerror());
      return 1;
    }
  return 0;
}
C
cc "$tmp/main.c" -o "$tmp/main"
"$tmp/main"
