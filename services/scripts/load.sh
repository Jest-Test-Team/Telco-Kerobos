#!/bin/sh
# Load and timing runs, apart from the tests: scripts/load.sh [duration rate] | scripts/load.sh timing
# Starts its own PostgreSQL (port 55434) and removes it afterwards.
set -eu
cd "$(dirname "$0")/.."
export PGPORT=${TG_LOAD_PGPORT:-55434} TG_PGDATA=$PWD/.local/pg-load
scripts/pg-start.sh >/dev/null
trap 'scripts/pg-stop.sh >/dev/null' EXIT
export TELCOGUARD_TEST_DATABASE_URL="postgres://postgres@127.0.0.1:$PGPORT/telcoguard?sslmode=disable"
export GOTOOLCHAIN=${GOTOOLCHAIN:-go1.27.5}
uptime
if [ "${1:-}" = timing ]; then
	TG_TIMING=1 go test -tags 'demo load' -count=1 -v -run '^TestTiming$' ./internal/processes | grep -v '"msg":"request"'
else
	TG_LOAD_DURATION=${1:-60s} TG_LOAD_RATE=${2:-100} go test -tags 'demo load' -count=1 -v -timeout 60m -run '^TestLoad$' ./internal/processes
fi
uptime
