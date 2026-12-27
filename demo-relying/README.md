# Demo relying service

A small relying service for TelcoGuard evidence (`docs/architecture.md` 4.4). **The payment is pretend: no money
moves.** It is its own Go module, imports no TelcoGuard package, and listens on loopback only. It has no login of
its own, so it is for one developer machine.

Before the pretend payment it checks the evidence twice, and shows both results:

- **Offline**, with the published keys: both signatures (ES256 and ML-DSA-65), profile, keys, issuer, tenant,
  audience, purpose, transaction, nonce, environment, expiry and verification.
- **Online**, with `POST /v1/evidence/verify`, which alone sees replaced and blocked evidence.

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
TELCOGUARD_REAL_KEYS="$PWD/../services/.local/demo-keys.json" \
go test -race -count=1 -run '^TestReal' -v ./internal/relying/
```

`TELCOGUARD_REAL_SLOW=1` adds the expiry test, which waits about 135 s. The tests use the `full` key of tenant
`demo-a`, the issuer of `config/demo.yaml`, and a proxy of their own to alter and drop traffic. The log shows
what TelcoGuard answered in each case.

## Run

It needs its own database (it creates two tables) and a running mock TelcoGuard with a tenant key that has
`results:read`, `evidence:issue` and `evidence:verify` for its audience.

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
`RELYING_ACCEPT_MOCK=true` is needed for mock evidence. `TELCOGUARD_JWKS_URL` overrides the key address.

A whole run, playing the web app with a second key (`verifications:write`, `demo:inbox`) and a fictional number:

```sh
TELCOGUARD_URL=http://127.0.0.1:8080 TELCOGUARD_WEB_API_KEY=tg_... go run ./cmd/walkthrough
```

## Endpoints

| Request | Body | Answer |
|---|---|---|
| `POST /payments` | `{"amount_minor":12500,"currency":"GBP","payee":"merchant_ref_42"}` | the `transaction`, `purpose` and `audience` to start the verification with |
| `POST /payments/{txn_id}/finish` | `{"verification_id":"vrf_..."}` | `state` (`paid`, `already_paid`, `waiting`, `not_paid`, `dropped`), `offline_check`, `online_verify` |
| `GET /payments/{txn_id}` | | a page with both results |

## Limits

- One payment is made at most once, however many instances run: the database decides. Within one instance
  concurrent `finish` calls wait for each other; two instances could replace each other's evidence, and then
  nobody is paid and `finish` must be called again.
- If the commit fails after online verify accepted the token, the person verifies again.
- `manual_review` is not polled by the service: call `finish` again later.
- Specification points found while building this are in `SPEC-FINDINGS.md`.
