#!/bin/sh
# Starts a throwaway PostgreSQL 17 on 127.0.0.1 only. Simulation data; no password (trust) on loopback.
# Usage: scripts/pg-start.sh            (PGPORT and TG_PGDATA override 55432 and .local/pg)
set -eu
cd "$(dirname "$0")/.."
BIN=${PG_BIN:-/opt/homebrew/opt/postgresql@17/bin}
PORT=${PGPORT:-55432}
DATA=${TG_PGDATA:-$PWD/.local/pg}
[ -x "$BIN/initdb" ] || { echo "postgresql@17 not found in $BIN (brew install postgresql@17, or set PG_BIN)" >&2; exit 1; }
mkdir -p "$(dirname "$DATA")"
if [ ! -f "$DATA/PG_VERSION" ]; then
	"$BIN/initdb" -D "$DATA" -U postgres --auth=trust --no-locale -E UTF8 >/dev/null
fi
if ! "$BIN/pg_ctl" -D "$DATA" status >/dev/null 2>&1; then
	"$BIN/pg_ctl" -D "$DATA" -l "$DATA/server.log" -w \
		-o "-p $PORT -h 127.0.0.1 -k '' -c max_connections=300" start >/dev/null
fi
if [ "$("$BIN/psql" -h 127.0.0.1 -p "$PORT" -U postgres -Atc "select 1 from pg_database where datname='telcoguard'" postgres)" != 1 ]; then
	"$BIN/createdb" -h 127.0.0.1 -p "$PORT" -U postgres telcoguard
fi
echo "export TELCOGUARD_DATABASE_URL='postgres://postgres@127.0.0.1:$PORT/telcoguard?sslmode=disable'"
