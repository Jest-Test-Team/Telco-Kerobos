# TelcoGuard phase 4: design note

Adapter runtime, safe failover, key rotation. The goal: **an uncertain send never causes a second send.**
`architecture.md` already decides one process per adapter, mutual TLS, declared capabilities, failover only after a
definite "not sent", bounded concurrency without a queue and circuits in memory per replica. This note does not reopen
them.

## Contract changes (agreed)

No path, field, error code or evidence format changes.

| Where | Before | After | Who must change |
|---|---|---|---|
| config `providers.*.address` | only `inproc` | `https://127.0.0.1:<port>`; `inproc` only in demo builds | whoever deploys |
| config `providers.sms`, `.voice` | one provider | one, or a list in order of preference (the old form still loads) | whoever deploys |
| config `adapter_tls_dir` | none | directory of the core's certificate and the CA certificate | whoever deploys |
| config `trusted_proxies` | none | list of loopback CIDRs, default empty | whoever deploys; `web/` (frontend) sends `X-Forwarded-For` |
| CLI | none | `adapter`, `adapters`, `certs`, `keys`, `counters` | operators; `tests/` (qaqc) start the adapters |
| `openapi.yaml`, text of `ServiceUnavailable` | database, limiter or signer down | also: sending held after counters were lost or restored (`service_unavailable`) | contract owner; `web/` shows it as any 503 |
| 503 of **tenant** routes, database down | no `Retry-After` in practice, though declared | `Retry-After` as on the operator routes | code only; listed because part 2 does the operator routes only |
| `keys.json` | status, validity and private keys per set | public keys and `published_at`, `retired_at`, `revoked_at`; private keys in files of their own | nobody, but see d for old copies |

## Where the code differs from the design today

- No `Descriptor`; providers are fixed, one sender per channel, no selection, circuit or concurrency cap.
- Sends run inside the request; the outbox is not used for them and `code_ciphertext` is never written.
  **Keep it so:** a second dispatcher that may call a provider is what could send twice.
- `adapter_id` names the first sender until settle. Keys are read once at start. Callbacks answer 404.

## a. Adapter runtime

**Processes.** `telcoguard adapter --id=X --listen=… --tls-dir=…` serves one adapter. The core never starts adapters; it connects to the
configured addresses. `telcoguard adapters --config f` is a launcher that starts one child per configured adapter,
each with only its own part of the configuration and an environment built from an
allow-list. **An adapter process never opens the core's configuration file or key directory**; a test starts one with
both unreadable.
Recommended over `serve` spawning them, because the core then never handles adapter secrets.

**Protocol.** HTTP/1.1 over TLS 1.3 on loopback, JSON, `protocol: 1` in every message.

| Call | Request | Reply |
|---|---|---|
| `GET /v1/descriptor` | - | id, environment, capabilities, countries, max deadline, idempotency |
| `POST /v1/send` | operation id, tenant, verification id, channel, number, code, locale, script, deadline | operation id, `accepted`/`rejected`/`not_sent`/`ambiguous`, provider reference |
| `POST /v1/sim-swap`, `/v1/number` | operation id, number, window or authorization, script, deadline | operation id and the observation |
| `POST /v1/callbacks` | raw headers and body | delivery reports, or refused |

**Where limits live.** In the core's router, per adapter and replica, in memory: time limit (network 3 s, SIM swap 2
s, send 5 s), 20 calls at once with no queue, a circuit that opens after 5 consecutive failures and lets one probe
through after 30 s. The adapter enforces its own deadline and cap as well. An open circuit or a full adapter is
skipped **before** anything is reserved; if none is left the answer is `503 provider_unavailable`. Failures are transport errors, timeouts, bad replies, `ambiguous` and provider `not_sent`. `rejected` never counts.
**One person cannot open a circuit for everybody:** within a run of failures, one that shares its verification or its
number (keyed hash) with an earlier one does not count, so five different numbers are needed. Someone using five
numbers can still do it, within the limits per source.

**Bad replies.** Replies are read to 64 KiB plus one byte, decoded strictly (no unknown or repeated members), and must
echo the operation id with a known value. The adapter's identity comes from the configuration and its certificate;
`source` and `environment` come from the descriptor, never from a reply; any environment but `mock` is refused. A
signal that fails these checks is `unavailable`. An adapter can still lie about its own results.

**`not_sent` for a send** only when (1) the core can show that no byte of the request left: the dial or TLS handshake
failed, or no connection was ever obtained; or (2) a well-formed reply says so. Everything else is `ambiguous`: slow,
crash, reset, 4xx or 5xx without a valid body, oversized, garbled. Each send uses a new connection, without redirects
or proxy, and nothing that lets Go's transport retry a POST. In TLS 1.3 a server's refusal of the client certificate
can arrive after the request was written: that stays `ambiguous`, and the descriptor call at start-up and on each
probe finds the fault first.

**Secrets and certificates.** `telcoguard certs` makes a CA, a core certificate (identity `tg-core`) and one per
adapter (`tg-adapter:<id>`), under `.local/`, mode 0600, never in the repository. The CA key is not stored; to renew,
make all again. Each side checks chain **and** identity. Each adapter gets only its own directory. On one developer
machine one user can read them all: separate users or containers are deployment and are not shown.

**Mock providers** move into the adapter process unchanged. The demo inbox needs a database write, so the message
adapter gets its own login that may only insert into `mock.demo_messages`, in demo builds only.

**Easy to start.** `demo-seed` makes certificates if there are none. `adapters` then `serve`. Unit and API tests run
the same adapter handlers on loopback TLS servers inside the test, with the test clock; the process tests start real
adapter processes. `inproc` stays for demo builds, so existing scripts keep working until `tests/` and `web/` move.

## b. Shared adapter test suite (`internal/adaptertest`)

Every registry entry runs it, and gives it a stub with success, rejection, ambiguous and throttled cases.

- Descriptor matches the configuration; an undeclared capability answers `unsupported` with no provider call.
- Every outcome and observation; `not_sent` rules listed with their source.
- Refused: no client certificate, another CA, right CA but not `tg-core`; wrong protocol; oversized request.
- Deadline honoured; calls beyond the cap refused at once; a killed adapter gives `ambiguous` or `unavailable`.
- Logs hold no number, code or authorization.

**No outside traffic:** the adapter gets its dialer from the suite, which fails the test on any address that is not
loopback, and the process refuses a provider URL that is not loopback. Code that dials by itself would pass that, so
CI also runs the compiled suite on Linux in a network namespace with only `lo` (`unshare -n`). That second proof
cannot run on macOS.

## c. Failover

One row per send (`code_sends`), one `operation_id`, one spend reservation. New column `attempt` (0 = none).

| Step | Written and committed | Then |
|---|---|---|
| reserve | row `pending`, reservation, limit events, idempotency `ref` | |
| claim k = 1 | `pending` → `sending`, `attempt=1`, `adapter_id=A`; needs no kill switch or hold | call A |
| claim k > 1 | `attempt k-1 → k`, `adapter_id=B`, only while `sending`, `attempt = k-1` and the row is under 20 s old | call B |
| settle | `sending` → `accepted`/`rejected`/`not_sent`/`ambiguous` | answer |

**Directly before the request is written** the core checks the attempt's own deadline again, on the monotonic and the
wall clock, so a process paused after its claim does not send late (a pause between that check and the write remains;
it is one send, recorded `ambiguous`). A test pauses after the claim, lets the sweeper settle, resumes, and no message
arrives at the stub.

The next claim happens only after a definite `not_sent` from the attempt before. No call is made without a claim that
changed exactly one row. Each adapter is tried once; the last `not_sent` settles as `not_sent`.

| Process dies | Row found | Settled as | Was anything sent? |
|---|---|---|---|
| before reserve | none | - | no |
| after reserve | `pending` | `not_sent`, money and counts returned | no |
| after a claim, before the call | `sending` | `ambiguous` | no (we pay for caution) |
| during the call | `sending` | `ambiguous` | unknown |
| after `not_sent`, before the next claim | `sending` | `ambiguous` | no (caution) |
| after the reply, before settle | `sending` | `ambiguous` | maybe |
| after settle | final | replayed | as recorded |

**Who may take over:** any copy, through the sweeper (rows older than 30 s) or a retry with the same key after its
lease. It may only **settle**. It never calls an adapter. So of two copies only the one that inserted the row ever
calls. If it was merely paused and the sweeper settled first, its next claim changes no row and it makes no call; if
it had already claimed, its one call may still happen, and the row already says `ambiguous`. Its late settle changes
nothing, and it answers from the row.

**Late reply** (after 5 s): dropped, the send stays `ambiguous`. An authenticated delivery report may later make
`ambiguous` into `accepted` or `rejected`, never `not_sent`, and never causes a call. Events are deduplicated in
`callback_events`. **Kill before the call** gives `pending` or `sending` as above, never a resend.

**Counting.** A verification's 2 sends: `accepted`, `rejected` and `ambiguous` count, `not_sent` does not. A send in
flight is covered by the 60 s limit per number, counted at reserve, longer than the 30 s after which the sweeper
settles. A failed-over send is one operation: one limit count, one reservation at the highest price of the eligible
providers, `spent` at that amount when any accepts, `released` when all say `not_sent`, held when `ambiguous` and
booked as spent after 24 h. A person's resend is a new operation, code and reservation.

## d. Key rotation

A key set is both keys (ES256 and ML-DSA-65); neither rotates alone.

States as in `evidence-token.md` section 6: `next` (published, does not sign), `active` (one, signs), `retired` (no
longer signs, still verifies, published at least 30 days), `revoked` (verifies nothing, listed for good).

Commands (`telcoguard keys`): `list`; `new` (publishes a `next` set); `activate <ks>` (refused until 24 h after
`published_at`; retires the old set in the same write); `retire <ks>`; `revoke <ks>`; `prune` (retired over 30 days).
`activate --emergency` skips the 24 h, for after a revocation: verifiers fetch again on an unknown set. Revoking the active set
leaves **nothing that signs** until `activate --emergency`, and the command says so. Each takes a
file lock, writes a new file and renames it, then records an audit event (tenant `*`). The file is written first, so a
revocation works with the database down; a failed audit write is reported loudly.

**Private keys.** `retire` and `revoke` delete the set's private key files after `keys.json` is written; only the public
keys stay. So each private key is a file of its own. A crash between the two leaves files that the next command
removes. The first `keys` command moves the private keys out of `keys.json`; an old binary cannot start from the new
file, which is one more reason to upgrade every copy first.

**Noticing without restart.** The ring reads `keys.json` at every sign, publish and online verify, and parses it again
when its bytes changed. No timer. A file that cannot be read or parsed stops signing, verification and publication
(503); the old contents are not trusted. Recommended over key state in the database, because copies must already share
this directory for the private keys, so there is one source of truth. **This assumes one machine.** Several hosts need a key
service or a secret store that all of them read, with atomic updates, read-after-write consistency and a stated time
within which a revocation reaches every host; and a place for `counter-mark` (f) outside the database that all share
and can only raise (`real-release.md`).

**"Refused at once".** Online check: the next request after the command answers `key_revoked`. Nothing signs with a
revoked set. Offline: the published document has `max-age=60` and verifiers may use status at most 60 s old, so
refused within 60 s. `demo-relying` already does this and calls online verify after its offline check, so it acts on
nothing from a revoked key even inside those 60 s; no change there. It ignores `Age`, so a shared HTTP cache in front
could stretch the minute: do not put one there. A stored idempotent reply of issue may still hand out an old token;
both checks refuse it.

**Old key's evidence.** After `activate`, tokens of the retired set verify until they expire (at most 120 s). After
`revoke`, all of them are refused, also honest ones; the person asks for new evidence (within the 3 issues).

## e. Trusted proxy address

`trusted_proxies`: CIDRs. Refused at start: anything that does not parse, or is not inside loopback (v1), which also
excludes `0.0.0.0/0`. Only `X-Forwarded-For` is read, and only when the TCP peer is trusted: join all header lines,
walk from the right past trusted addresses, take the first other one. `Forwarded` and `X-Real-IP` are not read. A
missing chain, or one with a bad entry at or before the answer (not a bare IP, a zone, over 32 entries), counts as the
proxy's own address. Recommended over a 400, because it never refuses an honest caller and the worst case is today's
shared limit. IPv6 counts by /64 as now.

**A forwarded address may be made up:** by the browser, if the web server passes on what it was sent, or by any local
process, because the whole loopback range can be trusted. So a trusted peer also has a **second, higher limit of its
own** (500 requests per second, burst 500) on everything it sends, whatever address it forwards. A test changes the
forwarded address on every request and is still stopped.

**For `ui` and `frontend`:** the web server must send the browser's real peer address and must **not** take over an
`X-Forwarded-For` the browser sent. Please check what Next.js does there; this note does not rely on it.

The service **stays on loopback** whatever this says: the listen address and the bound listener, the database, the
adapters and the sign-in provider are each checked. The proxy ends outside TLS on the same machine.

**Operators behind one web server** share that server's 100 requests per second today. With the server listed and
forwarding the browser's address on operator routes, each browser has its own. The web server should not forward on
tenant routes, where it is the caller.

## f. Restore

Counters are `limit_events`, `cooldowns`, `spend`, `code_stats`, `attack_modes`, `rate_buckets`. A restore also brings
back an older idempotency table, so a repeated request could send again: the hold below covers that too, as keys last
24 h.

- **Emptied:** `limit_events`, `spend` and `cooldowns` each hold one marker row dated `infinity`, which no purge
  or limit query touches. A missing marker means the table was emptied or replaced.
- **Restored:** the sweeper raises a number in `tg.counter_state` every second, and after the commit writes it to
  `counter-mark` beside the keys. A database number lower than the file's means an older database. Recommended
  over "heartbeat older than 5 minutes", which cannot tell a restore from a long shutdown.
- **When:** every copy checks markers and mark **before it opens its port**, then at every tick.
- **The mark never goes down.** It is (epoch, number), written under a file lock and only when higher, so two
  copies cannot lower it. A recorded detection raises the database's epoch above the mark's and writes the restored
  database's number with it, so the same restore does not start the hold again every second.
- **New installation:** `migrate` creating the schema writes markers and state, and no `counter-mark` exists. A
  fresh database beside an old mark is a restore, not a new installation. An upgrade trusts what is there.

On detection `counter_state.hold_until` = now + 24 h. `reserve_spend` then answers as for the kill switch, so sends
get `503 service_unavailable`, also from old copies, with `Retry-After` as for the kill switch: none. `telcoguard counters status` shows it; `counters resume --reason
"..."` ends it early, restores markers and writes an audit event, as does detection. **Not detected:** some rows
deleted by hand with the marker kept; database and mark restored together. Deleting the mark file disables restore
detection until the next tick.

**Saying why.** The log line at detection and `counters status` name the cause (which marker is missing, or the two
numbers) and the exact command that ends the hold:
`telcoguard counters resume --config <file> --reason "<why>"`. A developer who recreates only the demo database and
keeps the old `counter-mark` is held for 24 h, so `services/README.md` says this next to the steps for recreating a
demo database. A test reads the cause and the command from that output and runs the command.

**Restoring** (step by step in `services/README.md`): stop every copy, restore, start, `counters status`, then wait or
`counters resume`. If somebody restores under a running service, a copy can send on the old counters until its next
tick, up to 1 s (longer if the sweeper is stuck), and requests already past their reservation still go out.

## g. Migrations and upgrade

Numbered files, applied once each under the existing advisory lock; `serve` of a new build refuses an older schema.

1. (part 2) `operator_session` touches the session only if nobody holds it.
2. `code_sends.attempt smallint NOT NULL DEFAULT 0`; the mock inbox role.
3. `counter_state`, marker rows, `reserve_spend` reads the hold.

All are additive and keep signatures, so old and new copies run side by side: an old copy sends in-process as before,
either sweeper settles either's rows, markers survive old purges, and the hold binds old copies. Limits of that
window: an old copy has no circuit and records no attempt; it detects no restore; and it **does not reload keys**. So
upgrade every copy before the first rotation or revocation.

## h. Commits, in order

| # | Commit | Tests | 
|---|---|---|
| 1 | part 2: in-progress answer, `Retry-After`, lint | two copies; database cut off, operator and tenant routes; CI lint |
| 2 | keys reload, states, commands, audit | state table; private files gone; revoke under two running processes; damaged file; old-key evidence; demo-relying within 60 s |
| 3 | trusted proxy | header table (spoofed, long, malformed, IPv6); rate shared or separate; changing address stopped by the peer limit |
| 4 | protocol, certificates, adapter suite, mocks behind it | the suite; bad-reply table; `unshare` in CI |
| 5 | adapter processes, launcher, config | wrong identity; adapter killed; core config and keys unreadable; `inproc` still works |
| 6 | router: concurrency, circuit, selection | cap, open and probe, with a test clock (T10, T21); one number cannot open it |
| 7 | attempts and failover | kill at every step with two copies and two stubs; late reply; pause after claim; stub counts at most one accepted message (T18) |
| 8 | callbacks | forged, stale, duplicate, mismatched (T20) |
| 9 | restore hold and command | truncate each table; restore a dump; new install; old mark beside a new database: cause and command named and working; resume audited |

**Stays untested:** separate users, containers and egress rules; a real provider's `not_sent` rules; a key service or
HSM; static key publication apart from the core; clocks that differ between hosts; a restore by real backup tooling
(tests use `pg_dump`); the namespace proof on macOS.
