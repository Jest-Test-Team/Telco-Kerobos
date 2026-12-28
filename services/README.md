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
go run -tags demo ./cmd/telcoguard test-idp --config config/demo.yaml &   # test sign-in on 127.0.0.1:8081
go run -tags demo ./cmd/telcoguard serve --config config/demo.yaml
scripts/pg-stop.sh                       # when done; deletes the data (--keep keeps it)
```

- The API listens on `127.0.0.1:8080`.
- `demo-seed` writes `.local/demo-keys.json` (mode 0600, ignored by git): tenants `demo-a` and `demo-b`, each with a
  four keys for the audiences `routekit` and `demo-shop`: `web` for the web app (`verifications:write`,
  `verifications:read`, `demo:inbox`), `relying` for the demo relying service (`results:read`, `evidence:issue`,
  `evidence:verify`), and for the tests `full` (every tenant scope) and `no-results` (all but `results:read`). Running it again replaces the keys and the file. It takes `--config` too, and
  `base_url` follows `listen` there.
- Support references have had a new form since phase 3 (never more than five digits in a row, contract
  `SupportReference`). There is no migration: **recreate an older demo database** (`scripts/pg-stop.sh`, delete
  `.local/`, start again).
- `.local/keys/` holds the generated master and signing keys, and `counter-mark`. Delete `.local/` only together
  with the database. **Recreating only the demo database keeps the old mark and holds sending for 24 h**, as after a
  restore (below). The log line `sending is held` and `counters status` say why and name the command that ends it:
  `go run ./cmd/telcoguard counters resume --config config/demo.yaml --reason "recreated the demo database"`.
- `TELCOGUARD_DATABASE_URL` is the administrator URL, used by `migrate` and `demo-seed`. `serve` derives three
  restricted logins from it (`telcoguard_app`, under row-level security, `telcoguard_worker`, and
  `telcoguard_archiver`, which only reads the audit trail) and refuses to run as anything more powerful. The scripts use `trust` authentication, on loopback only.
- A build without `-tags demo` has no demo inbox (404), no `demo-seed` and no `test-idp`, and refuses to start with
  a configuration that names the test provider.

The process refuses to start with `production: true`, `TELCOGUARD_PRODUCTION` or a non-mock `TELCOGUARD_ENV`, an
environment or provider mode other than `mock`, a provider address other than `inproc`, or a listen or database
address that is not loopback, or when the global spend cap is lower than the tenants' caps together.

## Adapters as processes of their own

`config/demo.yaml` keeps the simulated providers inside the service (`inproc`, demo builds only).
`config/demo-adapters.yaml` runs each as a process of its own, reached with mutual TLS on loopback:

```sh
go run -tags demo ./cmd/telcoguard certs --config config/demo-adapters.yaml        # once a year; demo-seed does it if there are none
go run -tags demo ./cmd/telcoguard adapters --config config/demo-adapters.yaml &   # restarts an adapter that exits
go run -tags demo ./cmd/telcoguard serve --config config/demo-adapters.yaml
```

Run `migrate` first: the message adapters log in with a role that can only add to the mock inbox. `adapters`
derives that login from `TELCOGUARD_DATABASE_URL`; an adapter started by hand takes `TELCOGUARD_DELIVERY_URL`, and
without it discards messages. The certificates are in `.local/certs`, one directory each, mode 0600; the CA key is
not kept. **On one developer machine one user can read all of them:** keeping adapters apart needs separate users
or containers, which this repository does not provide.

`providers.sms` and `providers.voice` take one provider or a list in order of preference. A copy of the service makes
at most 20 calls at once to an adapter for one capability, one tenant at most half of them
(`providers.tenant_share_percent`), and after 5 failures in a row stops calling it for 30 s. `tg.tenants.send_adapters`
limits who may carry a tenant's codes; empty allows all.

In demo builds `adapter --control=127.0.0.1:<port>` lets a test say how the next message calls go:
`POST /faults` with `{"next":["not_sent"]}` (`accepted`, `rejected`, `not_sent`, `ambiguous`, `slow`, `crash_before`,
`crash_after`) and `GET /requests` for what it received (operation, attempt and time only). Anybody on the machine
can use that port; other builds refuse the flag.

### Delivery reports

A simulated message adapter accepts `POST /v1/provider-callbacks/<adapter_id>` signed with the secret that `certs`
wrote into its directory (`callback.key`): header `TG-Mock-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256 of
"<t>.<body>">`, at most 5 minutes old, body
`{"events":[{"event_id":"…","tenant":"…","operation_id":"…","status":"delivered"}]}` (or `rejected`). A report can
finish a send whose result is unknown; it never causes a call. **The alarm `delivered_after_not_sent`** means a
message was delivered that was recorded as not sent: it may have been sent twice. A provider `inproc` takes none.
Certificates made before this have no `callback.key`: make them again.

## Signing keys

```sh
go run -tags demo ./cmd/telcoguard keys list
go run -tags demo ./cmd/telcoguard keys new                 # publishes a "next" set
go run -tags demo ./cmd/telcoguard keys activate <tg_ks>    # 24 h later; retires the old set
go run -tags demo ./cmd/telcoguard keys revoke <tg_ks>      # at once, in every running copy
go run -tags demo ./cmd/telcoguard keys record              # after exit 3: records what the database missed
```

Running copies read `keys.json` at every use, so no restart is needed. **Revoking the active set leaves nothing that
signs**: run `keys new` and `keys activate --emergency <tg_ks>`. `activate` and `revoke` delete the old private keys.
Exit codes: 0 done, 1 refused, 2 usage, 3 changed in the file, but not recorded in the database (run it again) or an old private
file could not be deleted (delete the named path by hand).
`list` and `activate` also ask the database for revocations, and say so when they could not.
Offline verifiers learn of a revocation within 60 s. The first changing command moves the private keys out of
`keys.json`, after which an older build cannot start from that directory, and an older build that is still running
does not see the change: upgrade every copy first.

## Restoring the database

A restored database has forgotten what was sent, so its limits and spend caps would allow it again, and an old
idempotency table would let a repeated request send again. Every copy therefore raises a number in the database each
second and keeps the newest in `counter-mark` beside the keys, outside the database. When the database is behind the
mark, or a counter table was emptied, **sending is held for 24 h** (503 `service_unavailable`), operators are signed
out, unfinished verifications and review cases are closed, and evidence is blocked: no new evidence for a
verification that had ended well before, and evidence already out fails the online check (offline it lasts at most its
120 s). The same is true for a copy that is still running.

1. Stop every copy of the service.
2. Restore the database. Do not restore or delete `counter-mark`.
3. Start the service. It logs `sending is held` with the cause and the command.
4. `telcoguard counters status --config <file>` shows the same.
5. Check what an old backup brings back: disabled operators, revoked API keys, and revoked key sets (revoke again).
6. Wait 24 h, or end the hold: `telcoguard counters resume --config <file> --reason "<why>"` (audited).

A copy also refuses to start, and a running one stops sending, when `counter-mark` cannot be read, is gone although
the database has counted before, or the database has no `counter_state` row. The same `counters resume` repairs each;
as nobody then knows how new the database is, the repair signs operators out and closes what is unfinished, as a
detection does. A copy that could not raise the number for 10 s stops sending until it can.

**Not detected:** single rows deleted by hand while the table's marker row stays, `rate_buckets` emptied (it allows
one burst), and database and mark restored together. A restore under a running service is seen at the next second;
until then a copy sends on the old counters. **One machine is assumed:** several hosts need a place for the mark that
all of them share and can only raise.

## Operator review

Operators sign in with the OpenID code flow (state, nonce, PKCE, exact redirect address) and get a session: only a
keyed hash of its token is stored, it ends after 15 minutes without activity or at its absolute end, and a decision
needs a sign-in no older than 5 minutes. Tenant, role and whether the account is active are read on every request,
so disabling an operator signs them out everywhere at once. Every change needs the session's CSRF token.

The only provider is the **test provider** (`telcoguard test-idp`, demo builds): you click a name, there is no
password. Its "multi-factor" sign-in is a claim in the token; **real multi-factor sign-in is not proven here.**

`demo-seed` makes simulated operators and a few waiting cases:

| Tenant | Accounts |
| --- | --- |
| `demo-a` | Test Reviewer A, Test Reviewer B, Test Viewer, Test Disabled Reviewer (disabled) |
| `demo-b` | Test Reviewer (tenant B), Test Viewer (tenant B) |

One `demo-a` case names Test Reviewer A as its initiator, so they cannot decide it. A case waits at most 20 minutes;
run `demo-seed` again (it also replaces the tenant keys) or queue more with `demo_scenario: manual_review`.

The contract's `GET` routes change nothing, so reading a case or a list writes no audit event.

### What the architecture tests T11 to T17 check

Each test has the number in its name (`internal/api/operator_test.go`, `internal/processes/operator_test.go`).

| Test | What it checks |
| --- | --- |
| T11 | A decision needs a live multi-factor session signed in within 5 minutes. A password-only sign-in, an old sign-in, a signed-out session and a disabled account each decide nothing. |
| T12 | A change without the session's own CSRF token is refused (missing, another session's, altered), also from a foreign origin, and the service grants no cross-origin request. The valid request commits once. The dashboard's cookie and origin checks are tested with the dashboard. |
| T13 | An operator sees and decides only their own tenant's cases; a foreign case answers like an absent one. A viewer, or a reviewer just lowered to viewer, decides nothing. |
| T14 | Nobody decides a case they started, also after a role change, and both decisions need a reason. **v1 has one reviewer per case:** a second reviewer is not built. |
| T15 | Of many simultaneous decisions on two service processes exactly one wins, with one audit event and one outbox entry; the others are told who won. A retry after a restart is a replay. |
| T16 | A decision whose audit event cannot be written does not happen. The archive login and the service's database roles cannot change what is written; after an archive outage each event is archived once; altered, removed and slipped-in rows raise an alarm (`internal/api/audit_test.go`, with the limits below as a test too). |
| T17 | A number never proven has no case and cannot be approved; a case that expired, changed or had a SIM swap detected since cannot either. An unknown signal stays unknown after approval or rejection. |

### Other ports, and the web app

To use other ports, copy `config/demo.yaml`, change the copy, and pass `--config <copy>` to **every** command,
`migrate` included.

For the dashboard and the verification screens (`../web/README.md`), start the web app with
`TELCOGUARD_BACKEND=api`, `TELCOGUARD_API_URL=http://127.0.0.1:8080` and `TELCOGUARD_API_KEY` set to the key `web`
of tenant `demo-a` in `.local/demo-keys.json`. Its address, followed by `/api/operator/callback`, must be one of
`operator_sign_in.redirect_uris` (port 3000 is listed).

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
| `rate_limited` | the start itself answers 429, `limit_scope: ip`, retry in 300 s |
| `code_cooldown` | a code is sent; for 15 minutes from then, submitting or resending on this verification answers 429 `code_checks` |
| `send_ambiguous` | the send outcome is unknown |
| `review_queue_full` | no SIM swap answer, and the review queue is full: `unavailable` |

**A test run can block itself.** All the fictional numbers are one destination range, and more than 100 sends to it
in 10 minutes (or 50 codes of which fewer than 1 in 10 were used) start a one-hour cooldown for that destination. To
start over, recreate the database, or as its administrator delete the `destination` rows of `tg.cooldowns` and the
`dest_send` rows of `tg.limit_events`.

Only four cases per `initiator_ref` or `session_binding`, and ten per end-user address, may wait for review at
once. The next one ends `unavailable` with `review_queue_full`. Cases leave the queue when they expire, so vary
those values when you make many.

## Audit archive

Audit rows are written in the transaction of what they record. The sweeper copies them every 10 seconds to a second
database (`<database>_audit`, or `TELCOGUARD_ARCHIVE_DATABASE_URL`), which `migrate` creates; the service logs in
there as `telcoguard_archive`, which may only add and read. Each tenant's entries form a chain: each carries its
place and a MAC over itself and the entry before, with a key from `.local/keys/`, in neither database. A day after
the previous check (the first one a minute after start), and on `telcoguard audit-verify`, the whole trail is
compared with the archive and every review case with its event. A disagreement is an alarm `audit_…` that stays
open until a person closes it; 5 minutes without a successful export is `audit_lag`. Decisions do not wait for the
archive.

The export also keeps each tenant's newest place and MAC in the service's database (`tg.audit_marks`, which the
roles that serve requests and sweep cannot write), and each daily check writes them to the log, a third copy. An
archive that no longer holds the recorded entry is an alarm `audit_truncated`, and nothing is appended for that
tenant: the exporter never signs again what was cut off. **To clear it:** find out what happened (compare the
archive with `audit mark` log lines and backups), then as `tg_admin` delete that tenant's row in `tg.audit_marks`
and set `cleared_at` on the alarm. The export then continues from what the archive still holds, so rows that were
cut and are still in the database are archived as they are now; entries gone from both stay gone.

One export has a 30 s limit per batch of 5,000 rows and runs beside the sweeper, so a silent archive holds up
neither expiry nor alarms. It does not export with a login that can change the archive.

**Not detected:** a change made before a row was first exported (up to about 10 seconds, longer while the archive
is away); entries removed from both sides by someone who also deletes the tenant's row in `tg.audit_marks` or puts back an
older one (only the `audit mark` lines in the log show that); a row
the service or a database administrator adds in the ordinary way, where it contradicts no review case; anything by
someone who holds the MAC key and can write the archive and the record. In this demonstration one PostgreSQL superuser owns both databases: **separate administration of the
archive is a matter of deployment and is not shown here.**

## Limits and tenants

Every limit of the contract's "Rate limits", "Wrong codes" and "Spend caps" sections is counted in Postgres, so any
number of service processes on one database share it. Without the database, or if a counter cannot be read or
written, the answer is 503 and nothing is sent. An IPv4 address counts by itself and an IPv6 address by its /64,
for the caller and for `end_user_ip`.

- The caller address is the TCP peer. With `trusted_proxies` (loopback CIDRs, empty by default) a listed peer's
  `X-Forwarded-For` names the caller: the first address from the right that is not itself listed. No other header is
  read. Everything a listed peer sends also counts against 500 requests per second of its own, because the address
  it names may be made up; on one machine every local process is that same peer. The web server must send the
  browser's real peer address and must not pass on an `X-Forwarded-For` the browser sent. Without this setting,
  every operator behind one web server shares that address's 100 requests per second.
- Caps, prices and the kill switch are rows in `tg.budgets` and `tg.prices`; `demo-seed` sets them. The kill switch
  is `UPDATE tg.budgets SET kill_switch = true WHERE budget_id = '*'` (or a tenant id); it answers 503.
- Values the contract leaves open, chosen here: each country may use 50% of a tenant's 24 h cap (over it: 429,
  `limit_scope: destination`); a number range is the number without its last four digits, and its velocity
  thresholds are columns of `tg.tenants`; a destination without a price answers 422 `unsupported_number`.
- Alarms (elevated mode, spend at 50% and 80%, velocity, a late audit partition) are rows in `tg.alarms` and one
  log line each. Nothing sends them anywhere.

## Retrying after a crash

An idempotency key is held by one attempt under a 30 s lease. After the lease, a retry takes the key over and runs
the operation again; what must not happen twice (a verification, a send, an accepted code, evidence, a count) is
found and not repeated. A send that may have reached the provider is never sent again and answers
`delivery: unknown`. The rule and why it is safe: `../docs/postgres.md` section 5.6.

## Load test

```sh
scripts/load.sh            # 60 s at 100 verification operations per second
scripts/load.sh 15m 50     # 15 minutes at 50 per second
TG_LOAD_FAULTY=1 scripts/load.sh 60s 100   # adapter processes, a slow and a crashing one beside the measured traffic
scripts/load.sh timing     # known against unknown numbers, 1,000 samples each
```

It starts its own PostgreSQL (port 55434, or `TG_LOAD_PGPORT`) and two service processes on it, and removes them.

## Not in this build

These fail clearly and never look as if they worked.

| What | Answer | Phase |
| --- | --- | --- |
| `POST /v1/provider-callbacks/{adapter_id}`, every adapter | 404 | 4 |
| `demo_scenario` `check_outcome_unknown` | 400 naming the phase | later (provider-checked codes) |

Also not built or not covered:

- Administration of cooldowns, caps, prices and operators other than by SQL; delivery of review events (written,
  not consumed).
- Real identity providers and real multi-factor sign-in; a second reviewer for one case.
- The daily check holds one tenant's whole trail in memory: 200,000 events took 1.5 s and about 180 MB more heap
  here. It is not paged.
- A list filtered by a rare status reads the whole tenant: with 200,000 verifications, `failed` or `unavailable`
  took 150 to 200 ms at p95 here (the default page 28 ms). An index on `(tenant_id, status, created_at DESC,
  verification_id)` would take about 25 MB per 200,000 rows, one more write on every insert, and status updates
  could no longer be heap-only; add it when operators use such a filter often, or a tenant grows well past this.
- Dropping old audit partitions (they are only created ahead), object lock on the archive.
- `resend_available_at` reflects this verification's sends only; another verification of the same number can make
  the send answer 429 with a later time.
- A counter table that was emptied, not lost, cannot be told from a quiet day.
- Money reserved for a send whose outcome stays unknown is booked as spent after 24 hours (alarm
  `unreconciled_spend`); no provider is asked about it.
- Builds listen on loopback only. A proxy on the same machine ends outside TLS.

## Dependencies

| Module | Licence | Why |
| --- | --- | --- |
| `github.com/jackc/pgx/v5` (with `pgpassfile`, `pgservicefile`, `puddle/v2`) | MIT | PostgreSQL driver and pool |
| `github.com/nyaruka/phonenumbers` | MIT | E.164 normalisation |
| `google.golang.org/protobuf` | BSD-3-Clause | needed by `phonenumbers` |
| `go.yaml.in/yaml/v3` | MIT and Apache-2.0 | deployment file; reading the contract in tests |
| `github.com/santhosh-tekuri/jsonschema/v6` | Apache-2.0 | tests only: responses against `openapi.yaml` |
| `golang.org/x/text` | BSD-3-Clause | Unicode form NFKC for operator reasons |
| `golang.org/x/sync` | BSD-3-Clause | indirect |

Signatures use the standard library (`crypto/ecdsa`, `crypto/mldsa`).

## Layout

`cmd/telcoguard` the command; `internal/core` flows; `internal/policy` the decision table; `internal/audit` the archive; `internal/evidence`
token format; `internal/keys` local keys; `internal/provider` the provider interfaces and `mock/` the simulated
providers; `internal/oidc` the OpenID client; `internal/testidp` the test
provider; `internal/api` HTTP; `internal/db` schema and roles; `internal/seed` demo data; `internal/testenv` test
support.
