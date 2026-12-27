#!/bin/sh
# Stops the throwaway PostgreSQL and deletes its data. Usage: scripts/pg-stop.sh [--keep]
set -eu
cd "$(dirname "$0")/.."
BIN=${PG_BIN:-/opt/homebrew/opt/postgresql@17/bin}
DATA=${TG_PGDATA:-$PWD/.local/pg}
[ -f "$DATA/PG_VERSION" ] || { echo "nothing to stop"; exit 0; }
"$BIN/pg_ctl" -D "$DATA" -m fast -w stop >/dev/null 2>&1 || true
if [ "${1:-}" != --keep ]; then
	rm -rf "$DATA"
fi
echo stopped
