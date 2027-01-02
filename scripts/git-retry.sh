#!/bin/bash
# git, waiting out a Factory that answers 502, 503 or 504. Only reads are
# repeated: a push whose answer was lost may already have landed.
real=/bin/git
verb=
sub=
stdin=
skip=0
for a in "$@"; do
  if [ "$skip" = 1 ]; then skip=0; continue; fi
  case "$a" in
    --stdin) stdin=1 ;;
    -c|-C) [ -n "$verb" ] || skip=1 ;;
    -*) ;;
    *)
      if [ -z "$verb" ]; then verb=$a
      elif [ -z "$sub" ]; then sub=$a
      fi ;;
  esac
done
# A second attempt has lost what the first read from stdin. git runs a
# submodule's fetch and clone itself, not through here, so the update that
# starts them is what is repeated.
case "$verb${stdin:+ stdin}" in
  clone|fetch|ls-remote) ;;
  submodule) [ "$sub" = update ] || exec "$real" "$@" ;;
  *) exec "$real" "$@" ;;
esac
err=$(mktemp) || exec "$real" "$@"
out=$(mktemp) || exec "$real" "$@"
trap 'rm -f "$err" "$out"' EXIT
# stdout is held back until the attempt succeeds, so a caller never reads half
# an answer twice.
for wait in 5 15 45 90 last; do
  "$real" "$@" >"$out" 2> >(tee "$err" >&2)
  status=$?
  wait "$!" 2>/dev/null
  if [ "$status" = 0 ] || [ "$wait" = last ] ||
     ! grep -Eq 'returned error: 50[234]' "$err"; then
    cat "$out"
    exit "$status"
  fi
  echo "git $verb: the server answered 502, 503 or 504; trying again in ${wait}s" >&2
  sleep "$wait"
done
