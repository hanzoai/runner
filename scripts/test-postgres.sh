#!/bin/sh
# Exercise the assembled runner after the full closure has been copied.
set -eu
tool="${1-}/bin/hanzo-test-postgres"
scratch=$(mktemp -d)
trap 'rm -f "$scratch/path"; rmdir "$scratch"' EXIT
if "$tool" PATH true 2>/dev/null; then
    echo 'Unexpectedly accepted a non-test variable' >&2
    exit 1
fi
rc=0
PGHOSTADDR=192.0.2.1 PGPORT=1 PGSERVICE=unused PGDATA=/nonexistent \
    CHECK_TEST_POSTGRES_DSN=unused "$tool" CHECK_TEST_POSTGRES_DSN sh -eu -c '
        test -S "$PGHOST/.s.PGSQL.5432"
        test "$(stat -c %a "$PGHOST")" = 700
        echo "$PGHOST" >"$1"
        listen=$(psql "$CHECK_TEST_POSTGRES_DSN" -XAtw -v ON_ERROR_STOP=1 -c "show listen_addresses")
        test -z "$listen"
        test "$(psql -XAtw -v ON_ERROR_STOP=1 -c "select inet_server_addr() is null")" = t
        exit 23
    ' sh "$scratch/path" || rc=$?
test "$rc" = 23
test -s "$scratch/path"
test ! -e "$(cat "$scratch/path")"
echo 'ok: private PostgreSQL socket, peer login, failure propagation and teardown'
