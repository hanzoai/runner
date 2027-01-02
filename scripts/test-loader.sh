#!/bin/sh
# Load the same bare library names a downloaded toolchain or browser sees.
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cat >"$tmp/main.c" <<'C'
#include <dlfcn.h>
#include <stdio.h>
#include <string.h>
int main(int argc, char **argv) {
  for (int i = 1; i < argc; i++) {
    const char *name = strrchr(argv[i], '/');
    if (!dlopen(name ? name + 1 : argv[i], RTLD_NOW)) {
      fprintf(stderr, "%s\n", dlerror());
      return 1;
    }
  }
  return 0;
}
C
cc "$tmp/main.c" -o "$tmp/main"
# Newer Playwright revisions also link expat and udev directly.
"$tmp/main" libstdc++.so.6 libgcc_s.so.1 libatomic.so.1 libz.so.1 \
  libexpat.so.1 libudev.so.1 "$LD_LIBRARY_PATH"/*.so*

# Only the final offline image has the unmodified Playwright browser mounted.
# No credentials or network, no changes to job browser settings.
if [ "$#" -ne 0 ]; then
  test "$#" -eq 1
  test -s "$FONTCONFIG_FILE"
  ldd "$1" >"$tmp/deps"
  if grep 'not found' "$tmp/deps"; then exit 1; fi
  HOME="$tmp" timeout 60 "$1" --headless --no-sandbox --disable-dev-shm-usage \
    --screenshot="$tmp/page.png" 'data:text/html,<h1>Hanzo</h1>'
  test -s "$tmp/page.png"
fi
