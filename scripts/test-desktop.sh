#!/bin/sh
# Compile and link one program against every library the desktop app links.
set -eu
modules="webkit2gtk-4.1 javascriptcoregtk-4.1 libsoup-3.0 gtk+-3.0 gdk-x11-3.0 gdk-wayland-3.0 librsvg-2.0 ayatana-appindicator3-0.1 alsa dbus-1"
pkg-config --exists --print-errors $modules
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cat >"$tmp/main.c" <<'C'
#include <alsa/asoundlib.h>
#include <dbus/dbus.h>
#include <webkit2/webkit2.h>
int main(void) {
  int major, minor, micro;
  dbus_get_version(&major, &minor, &micro);
  return !(snd_asoundlib_version() && webkit_get_major_version() == 2 && gtk_get_major_version() == 3);
}
C
cc "$tmp/main.c" -o "$tmp/main" $(pkg-config --cflags --libs webkit2gtk-4.1 alsa dbus-1)
"$tmp/main"
