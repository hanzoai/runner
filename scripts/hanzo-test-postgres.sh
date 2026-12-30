#!/usr/bin/env bash
# Supply one test process with its own Unix-socket-only database.
set -euo pipefail
if [[ $# -lt 2 || ! $1 =~ ^[A-Z][A-Z0-9_]*_TEST_POSTGRES_DSN$ ]]; then
    echo "usage: hanzo-test-postgres APP_TEST_POSTGRES_DSN command [args ...]" >&2
    exit 64
fi
var=$1
shift
role=$(id -un)
[[ $EUID != 0 && $role =~ ^[A-Za-z_][A-Za-z0-9_-]*$ ]] || {
    echo "Postgres tests need an unprivileged named user" >&2
    exit 1
}
scratch=$(mktemp -d /tmp/hanzo-pg.XXXXXXXX)
data=$scratch/data
# Never use connection details, preloads or a data directory from the job.
pg() {
    env -i PATH="$PATH" HOME="$scratch" LC_ALL=C "$@"
}
cleanup() {
    local rc=$?
    trap - EXIT HUP INT TERM
    if [[ -s $data/postmaster.pid ]]; then
        if ! pg pg_ctl -D "$data" -w -t 30 -m fast stop >/dev/null; then
            echo "PostgreSQL did not stop cleanly. Preserving $scratch" >&2
            exit 1
        fi
    fi
    rm -rf -- "$scratch"
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

pg initdb -D "$data" --no-locale --encoding=UTF8 --no-sync \
    -c dynamic_shared_memory_type=mmap -c shared_buffers=16MB -c max_connections=24 \
    --auth-local=peer --auth-host=reject --username="$role" >/dev/null
pg pg_ctl -D "$data" -w -t 30 -l "$scratch/server.log" \
    -o "-c listen_addresses='' -c port=5432 -c unix_socket_directories=$scratch -c unix_socket_permissions=0700" \
    start >/dev/null
# pgx also honors libpq variables that are absent from a URI. Keep all
# clients in the test on this socket, including plain psql.
for key in "${!PG@}"; do
    case "$key" in
        PGHOST*|PGPORT|PGUSER|PGDATABASE|PGSERVICE*|PGOPTIONS|PGDATA|PGPASS*|PGSSL*|PGTARGETSESSIONATTRS|PGREQUIREAUTH|PGCHANNELBINDING|PGGSSENCMODE) unset "$key" ;;
    esac
done
export PGHOST="$scratch" PGPORT=5432 PGUSER="$role" PGDATABASE=postgres
export "$var=postgres://$role@/postgres?host=$scratch&port=5432"
"$@"
