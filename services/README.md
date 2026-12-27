# TelcoGuard services

The v1 core with simulated providers. Nothing here reaches a real operator, sends a message or makes outside traffic
while running. The design is in `../docs/`; the contract is `../docs/api/openapi.yaml`.

## Run it

You need Go 1.27 (`GOTOOLCHAIN=go1.27.5` fetches it) and PostgreSQL 17 (`brew install postgresql@17`, or set `PG_BIN`
to its `bin` directory). From `services/`:

```sh
export GOTOOLCHAIN=go1.27.5
scripts/pg-start.sh                      # throwaway PostgreSQL 17 on 127.0.0.1:55432
export TELCOGUARD_DATABASE_URL='postgres://postgres@127.0.0.1:55432/telcoguard?sslmode=disable'
go run -tags demo ./cmd/telcoguard migrate
go run -tags demo ./cmd/telcoguard demo-seed
go run -tags demo ./cmd/telcoguard serve --config config/demo.yaml
scripts/pg-stop.sh                       # when done; deletes the data (--keep keeps it)
```

- The API listens on `127.0.0.1:8080`.
- `demo-seed` writes `.local/demo-keys.json` (mode 0600, ignored by git): tenants `demo-a` and `demo-b`, each with a
  key `full` (every tenant scope) and a key `no-results` (the same without `results:read`), for the audiences
  `routekit` and `demo-shop`. Running it again replaces the keys and the file. It takes `--config` too, and
  `base_url` follows `listen` there.
- `.local/keys/` holds the generated master and signing keys. Delete `.local/` only together with the database.
- `TELCOGUARD_DATABASE_URL` is the administrator URL, used by `migrate` and `demo-seed`. `serve` derives two
  restricted logins from it (`telcoguard_app`, under row-level security, and `telcoguard_worker`) and refuses to
  run as anything more powerful. The scripts use `trust` authentication, on loopback only.
- A build without `-tags demo` has no demo inbox (404) and no `demo-seed`.

The process refuses to start with `production: true`, `TELCOGUARD_PRODUCTION` or a non-mock `TELCOGUARD_ENV`, an
environment or provider mode other than `mock`, a provider address other than `inproc`, or a listen or database
address that is not loopback.

## Test it

```sh
scripts/test.sh                          # starts and removes its own PostgreSQL on port 55433
scripts/test.sh -run TestBT -v           # extra arguments go to `go test`
```

The script runs `go vet` with and without the demo tag, then `go test -race -tags demo ./...`, then the no-demo
test. To use a running server instead, set `TELCOGUARD_TEST_DATABASE_URL` to a superuser URL and call `go test`.
Each test gets its own database, so packages and tests run in parallel. Database tests are never skipped.

Tests control time through `tg.clock()`, the only time the schema and the service read: a test database replaces
its body with a row the test sets, and the fake operator is handed the same time. The 2 s, 3 s, 5 s and 8 s
provider time limits are measured in real time against providers that never answer. There is no clock control
over HTTP.

## Demo behaviour

Use numbers in the Ofcom drama range `+447700900000` to `+447700900999`. The phone number library calls them
possible but not valid, so the service allows that range explicitly. Codes appear at
`GET /v1/demo/inbox?verification_id=…` (scope `demo:inbox`).

The simulated operator answers the SIM swap question from the number:

| Number | Answer |
| --- | --- |
| `+4477009002xx` | swapped, one hour before the check |
| `+4477009003xx` | swapped, date unknown |
| `+4477009004xx` | no answer (timeout) |
| `+4477009005xx` | stale answer |
| `+4477009006xx` | not enough history |
| any other | not swapped |

A detected swap is remembered for that number and tenant ("Remembered SIM swap detection" in the contract), so
later verifications of the number are denied too. Use a fresh number, or a fresh database, to start over.

`demo_scenario` values that work:

| Value | Effect on that verification |
| --- | --- |
| `network_confirms`, `network_not_confirmed`, `network_unavailable`, `unsupported_connection` | network verification answer; needs the method `number_verification` |
| `sim_swap_detected`, `denied` | swap detected |
| `sim_swap_insufficient_history` | not enough history |
| `sim_swap_unavailable`, `manual_review` | no SIM swap answer, which leads to manual review |
| `review_missing_signals` | no network and no SIM swap answer |
| `review_expires_quickly` | manual review that expires after 20 s |
| `code_expires_quickly` | codes live 10 s |
| `verification_expires_quickly` | the verification lives 20 s |
| `sms_unavailable`, `voice_unavailable` | that channel definitely does not send (503) |
| `send_ambiguous` | the send outcome is unknown |

Only four cases per `initiator_ref` or `session_binding`, and ten per end-user address, may wait for review at
once. The next one ends `unavailable` with `review_queue_full`. Cases leave the queue when they expire, so vary
those values when you make many.

## Not in this build

These fail clearly and never look as if they worked.

| What | Answer | Phase |
| --- | --- | --- |
| Every `/v1/operator/...` route | 501 with problem code `service_unavailable`. **Temporary:** the contract has no 501; this goes away when the routes are built | 3 |
| `POST /v1/provider-callbacks/{adapter_id}`, every adapter | 404 | 4 |
| `demo_scenario` `rate_limited`, `code_cooldown` | 400 naming the phase | 2 |
| `demo_scenario` `review_queue_full` | 400 naming the phase | 3 |
| `demo_scenario` `check_outcome_unknown` | 400 naming the phase | later (provider-checked codes) |

Also not built: source and address rate limits, the per-number limit on `/v1/sim-swap/check`, cooldown and spend
cap administration, review alarms, and outbox delivery (review events are written and not consumed).

Known gaps, planned for phase 2:

- The 60 s wait between codes counts per verification, not per phone number as the contract says. Two verifications
  of the same number can each send a code at once. Builds listen on loopback only until this and the other limits
  are done.
- If the service stops between finishing a request and saving its answer, that idempotency key stays in progress:
  a retry with it answers 409 for up to 24 hours. Use a new key.
- A third send of a code to one number within an hour from one session is accepted; the contract's share for a
  session is two. The screen test `a third send within the hour from one session is refused` in
  `web/tests/real/screens.spec.ts` therefore fails, in `en` and in `zh-Hant-TW`.
- An 11th start within 10 minutes from one end-user address is accepted; the contract allows ten. The screen test
  `too many starts from one address` in the same file therefore fails, in `en` and in `zh-Hant-TW`.

Already active although planned later: idempotency keys, the 60 s wait and the two-send limit, the number's
cooldown after wrong codes, and the review queue cap and shares.

## Dependencies

| Module | Licence | Why |
| --- | --- | --- |
| `github.com/jackc/pgx/v5` (with `pgpassfile`, `pgservicefile`, `puddle/v2`) | MIT | PostgreSQL driver and pool |
| `github.com/nyaruka/phonenumbers` | MIT | E.164 normalisation |
| `google.golang.org/protobuf` | BSD-3-Clause | needed by `phonenumbers` |
| `go.yaml.in/yaml/v3` | MIT and Apache-2.0 | deployment file; reading the contract in tests |
| `github.com/santhosh-tekuri/jsonschema/v6` | Apache-2.0 | tests only: responses against `openapi.yaml` |
| `golang.org/x/text`, `golang.org/x/sync` | BSD-3-Clause | indirect |

Signatures use the standard library (`crypto/ecdsa`, `crypto/mldsa`).

## Layout

`cmd/telcoguard` the command; `internal/core` flows; `internal/policy` the decision table; `internal/evidence`
token format; `internal/keys` local keys; `internal/provider` the provider interfaces and `mock/` the simulated
providers; `internal/api` HTTP; `internal/db` schema and roles; `internal/seed` demo data; `internal/testenv` test
support.
