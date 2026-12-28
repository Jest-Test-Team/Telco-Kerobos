# Demo relying service

A small relying service for TelcoGuard evidence (`docs/architecture.md` 4.4). **The payment is pretend: no money
moves.** It is its own Go module, imports no TelcoGuard package, and listens on loopback only. It has no login of
its own, so it is for one developer machine.

Before the pretend payment it checks the evidence twice, in this order, and shows both results
(`docs/evidence-token.md` 4.3, on the phase 2 branch):

1. **Offline**, with the published keys: both signatures (ES256 and ML-DSA-65), profile, keys, issuer, tenant,
   audience, purpose, transaction, nonce, environment, expiry and verification.
2. **Online**, with `POST /v1/evidence/verify`, which alone sees replaced and blocked evidence. It is called only
   after the offline check has passed, because it uses the evidence up and cannot turn a refusal into a payment.

| What happens | Offline result | Online result | Payment |
|---|---|---|---|
| Offline check refuses the evidence | `refused`, with the step and reason | `not asked` | none; stays pending, `finish` again for new evidence |
| Keys cannot be fetched, or are over 60 s old and cannot be refreshed | `not completed` | `not asked` | none; the keys are tried 3 times, 1 s apart, while the evidence is valid, then as above |
| Offline passes, online gives no answer | `passed` | `no answer` | none; `finish` again for new evidence |
| Offline passes, online refuses | `passed` | `refused` | none; dropped if the evidence is blocked |
| Both pass | `passed` | `passed` | made once |

Every `finish` uses a new nonce and new evidence. TelcoGuard issues at most 3 per verification; after that the
payment is dropped.

Needs Go 1.27.5 (the `go` command fetches it) and a PostgreSQL server.

## Test

```sh
cd demo-relying
go test -race -count=1 ./...
```

The tests start a private PostgreSQL on a Unix socket in `/tmp` and remove it afterwards, using `initdb` and
`pg_ctl` from beside the `postgres` found on `PATH` (override with `PG_BIN`, or give an empty database in
`RELYING_TEST_DATABASE_URL`; the tests empty its tables). They use a stand-in TelcoGuard
(`internal/fakeguard`), written from the specification, and the vector in `docs/examples/`. `TestDependencies`
is the check that no TelcoGuard package is used: every dependency must be on its list.

### Against a real mock TelcoGuard

These are skipped unless the two variables are set. Start TelcoGuard with a database and port of your own
(`services/README.md`), then:

```sh
TELCOGUARD_REAL_URL=http://127.0.0.1:8080 \
TELCOGUARD_REAL_KEYS=/path/to/that/services/.local/demo-keys.json \
go test -race -count=1 -run '^TestReal' -v ./internal/relying/
```

The service must be the phase 2 one (4fa89a2 or later); f08db71 is what these were last run against.
`TELCOGUARD_REAL_SLOW=1` adds the expiry test, which waits about 135 s. The tests use the `relying` and `web` keys
of tenant `demo-a` (made by `demo-seed` since f64200b; otherwise `full`), the issuer of `config/demo.yaml`, and a
proxy of their own to alter, drop and count traffic. The log shows what TelcoGuard answered in each case.

## Run

It needs its own database (it creates two tables) and a running mock TelcoGuard with a tenant key that has
`results:read`, `evidence:issue` and `evidence:verify` for its audience: the `relying` key of `demo-seed`.

```sh
createdb relying_demo
RELYING_LISTEN=127.0.0.1:8090 \
RELYING_DATABASE_URL='postgres://localhost/relying_demo' \
RELYING_ACCEPT_MOCK=true \
TELCOGUARD_URL=http://127.0.0.1:8080 \
TELCOGUARD_API_KEY=tg_... \
TELCOGUARD_ISSUER=... TELCOGUARD_TENANT_ID=ten_... TELCOGUARD_AUDIENCE=routekit \
go run .
```

The issuer and tenant id are what evidence must say; get them from whoever runs TelcoGuard, never from a token.
The accepted environments are one list, checked offline (the top-level `env`, `possession_check` and every signal
that names one) and sent to online verify as `accepted_environments`. `RELYING_ACCEPT_MOCK=true` makes it
`mock` only, so production and mixed evidence are refused; without it the list is `production` only, so mock
evidence is refused. `TELCOGUARD_JWKS_URL` overrides the key address.

A whole run, playing the web app with its own key (`web`: verifications and `demo:inbox`) and a fictional number:

```sh
TELCOGUARD_URL=http://127.0.0.1:8080 TELCOGUARD_WEB_API_KEY=tg_... go run ./cmd/walkthrough
```

## Endpoints

| Request | Body | Answer |
|---|---|---|
| `POST /payments` | `{"amount_minor":12500,"currency":"GBP","payee":"merchant_ref_42"}` | the `transaction`, `purpose` and `audience` to start the verification with |
| `POST /payments/{txn_id}/verification` | `{"verification_id":"vrf_..."}` | stored once, when the verification is created; another one gets `409` |
| `POST /payments/{txn_id}/finish` | `{"verification_id":"vrf_..."}` | `state` (`paid`, `already_paid`, `waiting`, `not_paid`, `dropped`, `unknown`), `offline_check`, `online_verify`, each with a `status`; only the stored verification is accepted |
| `GET /payments/{txn_id}` | | a page with both results |

## Limits

- One payment is made at most once, however many copies run: the database decides.
- One `finish` at a time works on a payment, across all copies on one database, so they do not replace each
  other's evidence. Another `finish` waits up to 30 s, then reads the payment before it answers. If the payment
  is already paid, the answer is `already_paid`. If it is dropped, the answer is `dropped`. If it is still
  pending, the answer is `not_paid` and says that this request did not pay ("another attempt is still
  running"); call it again. The re-read has its own limit of about 5 s and does not follow the caller's
  cancellation. If the payment cannot be read, or that read runs out, the answer is `unknown`, without
  `pretend_payment_done`.
- Every database call that `finish` makes has its own time limit of about 5 s: the lock rollback, the payment
  read after the lock, the outcome record, the drop, the nonce update, and the calls inside settle, including
  commit. `finish` as a whole is limited to about 45 s, below the 60 s HTTP write timeout. A silent database
  connection that does not close cannot hold the answer past those limits.
- The lock try queries use the 30 s lock wait, not the 5 s database-call limit; `finish` as a whole is still
  limited to about 45 s, nothing is paid during that wait, and the answer is the busy or stored-state answer.
- The lock is freed when the attempt ends or its copy exits. A copy that hangs, or is cut off from the database
  without the connection closing, keeps it until PostgreSQL ends the idle session after 90 s.
- Waiting does not save evidence: if an attempt ends without paying, each `finish` that runs after it asks for
  new evidence, and after 3 the payment is dropped.
- If the commit fails after online verify accepted the token, the person verifies again. If a write or the
  commit runs out of time, or the commit succeeded but its answer was lost, the result is not known: the answer
  is `unknown`, without `pretend_payment_done`, and it does not say that the payment was made or that nothing
  was paid. Read the payment again before starting another. A later `finish` still pays at most once.
- An attempt that lost its lock, and a `finish` that waited out the lock, both read the payment again before
  they answer, so they report a payment made by another attempt as `already_paid`. If the payment cannot be
  read, or that re-read runs out, the answer is `unknown`, without `pretend_payment_done`: read the payment
  again before starting a new one. Never treat a busy or unknown answer as proof that nothing was paid.
- `manual_review` is not polled by the service: call `finish` again later.
- Specification points found while building this are in `SPEC-FINDINGS.md`.
