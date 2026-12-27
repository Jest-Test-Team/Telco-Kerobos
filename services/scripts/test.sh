#!/bin/sh
# All tests, with the race detector, against a real PostgreSQL 17 of its own (port 55433).
set -eu
cd "$(dirname "$0")/.."
export PGPORT=${TG_TEST_PGPORT:-55433} TG_PGDATA=$PWD/.local/pg-test
scripts/pg-start.sh >/dev/null
trap 'scripts/pg-stop.sh >/dev/null' EXIT
export TELCOGUARD_TEST_DATABASE_URL="postgres://postgres@127.0.0.1:$PGPORT/telcoguard?sslmode=disable"
export GOTOOLCHAIN=${GOTOOLCHAIN:-go1.27.5}
go vet -tags demo ./...
go vet ./...
go vet -tags 'demo load' ./internal/processes # the load run is not part of this script, but must build
go test -race -tags demo -count=1 "$@" ./...
# builds without the demo tag must not have the inbox
go test -race -count=1 -run NoDemo ./internal/api
