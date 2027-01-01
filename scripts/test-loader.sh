#!/bin/sh
# A downloaded program such as Node names the C++ runtime and carries no path to
# it. Open both libraries the way it does, from a program that knows neither.
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cat >"$tmp/main.c" <<'C'
#include <dlfcn.h>
#include <stdio.h>
int main(void) {
  const char *names[] = {"libstdc++.so.6", "libgcc_s.so.1"};
  for (int i = 0; i < 2; i++)
    if (!dlopen(names[i], RTLD_NOW)) {
      fprintf(stderr, "%s\n", dlerror());
      return 1;
    }
  return 0;
}
C
cc "$tmp/main.c" -o "$tmp/main"
"$tmp/main"
