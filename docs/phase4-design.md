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
| config `adapter_tls_dir` | none | the directory `telcoguard certs` writes; the core reads only its `core/` part | whoever deploys |
| config `trusted_proxies` | none | list of loopback CIDRs, default empty | whoever deploys; `web/` (frontend) sends `X-Forwarded-For` |
| config `providers.tenant_share_percent` | none | the most of an adapter's slots one tenant holds, default 50 | whoever deploys |
| adapter control (demo and test builds) | none | `adapter --control=127.0.0.1:<port>`: next faults and the list of requests received | `tests/` (qaqc) |
| `Retry-After` on 503 | none sent | the table in section i | `web/` may use it |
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
| `POST /v1/send` | operation id, attempt number, tenant, verification id, channel, number, code, locale, script, deadline | operation id, `accepted`/`rejected`/`not_sent`/`ambiguous`, provider reference |
| `POST /v1/sim-swap`, `/v1/number` | operation id, number, window or authorization, script, deadline | operation id and the observation |
| `POST /v1/callbacks` | raw headers and body | delivery reports, or refused |

**Where limits live.** In the core's router, per replica, in memory, and **per adapter and capability**: time limit
(network 3 s, SIM swap 2 s, send 5 s), 20 calls at once with no queue, of which **one tenant holds at most half**
(configurable), and a circuit that opens after 5 consecutive failures. The adapter enforces its own deadline and cap
as well. An open circuit or a full adapter is skipped **before** anything is reserved; if none is left the answer is
`503 provider_unavailable`.

**What counts as a failure:** transport errors, time running out, bad replies, `ambiguous` and a provider's
`not_sent`. **Never:** `rejected`; a refusal for load by either cap (the adapter answers `not_sent` with reason
`busy`); a call the caller cancelled. A success ends the run. **One person cannot open a circuit for everybody:**
within a run, a failure that shares its verification or its number (keyed hash) with an earlier one does not count.
`/v1/sim-swap/check` also counts at most one failure per tenant in a run, so one tenant with five numbers cannot
open it. What remains: with fewer than five tenants, that route alone never opens the circuit (each call is still
bounded by 2 s and the cap), and someone with five numbers can still open one through verifications, within the
limits per source.

A failure that a `demo_scenario` asked for does not count either: five simulated review cases would otherwise
close SIM swap for every tenant.

**Probe.** 30 s after opening, the descriptor call is made; only if it passes is **one real call** let through. If
that call fails, whatever its number, the circuit opens again. One caller probes at a time
and the others take the circuit as open without waiting; a probe's answer counts only for the opening it asked about.
A send probes its adapters in order as far as the first whose circuit is not open.

**Start-up and crashes.** `serve` starts when an adapter is down; that capability is unavailable. The launcher
restarts a child that exits, with a pause that doubles up to 30 s, and never stops the others. **Callbacks** have a
cap of their own and never touch a circuit; `callback_events` are purged after 30 days.

**Certificates expired:** the start stops with a log line that says so; while running, calls give `not_sent` or
`unavailable`.

**T19 and T21 in this phase.** Shown: each side accepts only the other's identity; an adapter is handed only its own
part and opens neither the core's configuration nor its keys; a slow or dead adapter does not affect the others.
**Needs separate users or containers, not shown:** that an adapter cannot read another's files or the core's, and
cannot reach any destination but its provider's.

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

An adapter the launcher started ends when the launcher does, also when that one is killed outright: it reads a pipe
that only the launcher holds open.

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

One row per send (`code_sends`), one `operation_id`, one spend reservation. A new table **`code_attempts`** has one
row per call: operation, attempt number, adapter, claimed at, outcome, settled at, delivery report. The claim writes
it in the same transaction. A sweeper or retry that takes over **never changes which adapter is named**.

| Step | Written and committed | Then |
|---|---|---|
| reserve | row `pending`, reservation, limit events, idempotency `ref` | |
| claim k = 1 | `pending` → `sending`, attempt row 1 | call A |
| claim k > 1 | attempt row k-1 gets `not_sent`, row k is added; row still `sending` | call B |
| settle | `sending` → `accepted`/`rejected`/`not_sent`/`ambiguous`, last attempt row | answer |

**Every claim, the first or a later one,** requires in its own transaction: no kill switch, no restore hold, a
verification still live and not denied, a code not expired, and a row **younger than 10 s**. A refused claim settles
`not_sent`, returns money and counts, and calls nobody. A claim whose commit answer is lost makes no call. The next
claim happens only after a definite `not_sent`; no call without a claim that changed exactly one row; each adapter
once.

**Time.** One budget for the whole send, below the server's `WriteTimeout` of 20 s: claims only in the first 10 s,
each attempt at most 5 s and never past 15 s after the reservation. **An attempt has one absolute deadline, fixed
before its claim is sent to the database**; it goes unchanged into the call, the request's writing and `/v1/send`, and
is looked at again after the claim has committed. A process held up there makes no call. Shutdown waits longer than that budget; a
process killed anyway leaves a row that is settled like after any crash.

**The deadline in `/v1/send` is an absolute time.** The core checks it again directly before the request is written,
on the monotonic and the wall clock; the adapter checks it directly before its provider call and answers `not_sent`
if it has passed. What remains is a pause between the adapter's check and its write: one send, recorded `ambiguous`.
This needs equal clocks on several hosts.

**`not_sent` or `ambiguous` from the transport:** time running out, or a failure in dial or handshake, with no byte
of the request written, is `not_sent`. As soon as any byte may have been written, a partial write included, it is
`ambiguous`.

The core's own wait is coarser: when the attempt's time runs out while it is still dialling or in the handshake, it
records `ambiguous` where `not_sent` would be true, which errs on the safe side. A claim refused because somebody
else has settled the send is answered from the row, as a retry would be.

**Which adapter may be next:** the same channel and code model, on the tenant's allow list (`tenants.send_adapters`; empty means all, as today), priced and declared for the country, same environment. If the next is full or
its circuit is open, the one after it; if none is left, settle `not_sent` and answer `503 provider_unavailable`.

| Process dies or loses something | Row found | Settled as | Was anything sent? |
|---|---|---|---|
| before reserve | none | - | no |
| after reserve | `pending` | `not_sent`, money and counts returned | no |
| claim committed, its answer lost, or before the call | `sending` | `ambiguous` | no (we pay for caution) |
| during the call, or the adapter killed before or after its provider call | `sending` | `ambiguous` | unknown |
| after `not_sent`, before the next claim; all `not_sent`, before settle | `sending` | `ambiguous` | no (caution) |
| after the reply, before settle; database down at settle, process alive | `sending` | `ambiguous` | maybe |
| SIGTERM | finishes within the budget | as recorded | as recorded |
| after settle | final | the same key replays; after `not_sent` it makes a new send | `not_sent`: nothing was sent |

**Who may take over:** any copy, through the sweeper (rows older than 30 s) or a retry with the same key after its
lease. It may only **settle**, never call. So of two copies only the one that inserted the row ever calls. A **resend
that meets a row in flight older than 30 s** settles it first, in its own transaction (`sending` as `ambiguous`,
`pending` as `not_sent`), and goes on; a younger one gets the normal limit answer. Never a 500.

**Delivery reports** are authenticated, deduplicated in `callback_events` in the same transaction as their effect,
and never cause a call. One that arrives while the row is `sending` is kept on the attempt and applied by the settle.
`ambiguous` to `accepted` books the reserved amount as spent; `ambiguous` to `rejected` does what a direct
`rejected` does; after the 24 h booking only the status changes; never a second booking. A report "delivered" for an
attempt recorded `not_sent` is stored, raises an alarm and an audit event and changes no money: **it is the only sign
of a double send.** Where it
arrives while that send is still in flight, the send is not recorded as not sent: it is recorded as accepted, with
the same alarm, and no further provider is claimed.

**Counting.** A verification's 2 sends: `accepted`, `rejected` and `ambiguous` count, `not_sent` does not. A send in
flight is covered by the 60 s limit per number, counted at reserve. A failed-over send is one operation: one limit
count, one reservation at the highest price of the eligible providers, `spent` at that amount when any accepts,
`released` when all say `not_sent`, held when `ambiguous` and booked as spent after 24 h.

**Proof.** Each stub can be told its own next outcomes (`accepted`, `rejected`, `not_sent`, `ambiguous`, slow, crash
before or after its provider call) and lists every request it received (operation, attempt, time; no number, no
code), in demo and test builds only; a test shows that another build does not have it. Over all kill and pause
tests: after an ambiguous attempt the other adapter has received nothing, and no operation has more than one
accepted message.

## d. Key rotation

A key set is both keys (ES256 and ML-DSA-65); neither rotates alone.

States as in `evidence-token.md` section 6: `next` (published, does not sign), `active` (one, signs), `retired` (no
longer signs, still verifies, published at least 30 days), `revoked` (verifies nothing, listed for good).

| From \ command | `activate` | `activate --emergency` | `retire` | `revoke` | `prune` |
|---|---|---|---|---|---|
| `next` | after 24 h; else refused | yes | refused | yes | - |
| `active` | no change | no change | refused if nothing else would sign: use `activate` | yes, then nothing signs | - |
| `retired` | refused (no private key) | refused | no change | yes | removed after 30 days |
| `revoked` (final) | refused | refused | refused | no change, records again | never |

**Recording.** A command writes its change to `keys.json` together with an entry, with an id of its own, under
`unrecorded`, and takes the entry out once the database has the audit event (and the revocation). Every changing command
first records what is left; `keys record` does only that, and is what the exit 3 message names; `keys list` shows that
something is left. Recording one id twice gives one event. `retire` changes nothing in any state of the table, so it
never ends with exit 3 for a change of its own.

`new` publishes a `next` set; `activate` also retires the old `active` set in the same write; `list` reads only. Only
a command that changes something converts an old `keys.json`. Exit codes: 0 done; 1 refused or failed, nothing
changed; 2 wrong usage; 3 done in the file but not recorded in the database ("telcoguard keys record", see below). The 24 h and 30 day rules take a test clock in test builds only. Each change takes a file lock and
renames a new file into place.
Revoking the active set leaves nothing that signs, and the command's output says to run `activate --emergency`, which
skips the 24 h: verifiers fetch again on an unknown set.

**Private keys** are files of their own. `activate`, `retire` and `revoke` delete the old set's files after
`keys.json` is written; a crash between leaves files the next command removes. A signer whose file has just gone
reads `keys.json` once more. A signature already in progress may still leave after `revoke`; both checks refuse it.

**Revocations are also recorded in the database** (table `revoked_key_sets`, with the audit event). A set revoked in
either place is revoked. Restoring only one of the two keeps the revocation; restoring both loses it, so the restore
steps say to revoke again. Every
running copy keeps the revocations it has read and only adds to them, so a database that stops answering takes none
back. With the database down, the file and what the copy has read count; a copy cannot start while it is down,
because `serve` needs it. `keys list` and `keys activate` ask the database too, and say so when they could not. A
command that changes the file but cannot delete an old private file, or cannot record the change, exits 3.

**The master secret** stays in `keys.json`. If that file is missing or damaged while the database already knows this
installation, `serve` refuses to start and never makes a new one. While running with a damaged file, or one that names another secret, signing, publication and online
verify answer 503; keyed hashes and encryption keep the secret read at start.

**Noticing without restart.** The ring reads `keys.json` at every sign, publish and online verify, and parses it again
when its bytes changed. No timer. A file that cannot be read or parsed stops signing, verification and publication
(503); the old contents are not trusted. Recommended over key state in the database, because copies must already share
this directory for the private keys, so there is one source of truth for the states (the database only adds revocations). **This assumes one machine.** Several hosts need a key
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
missing chain, one trusted throughout, one with a bad entry at or before the answer (not a bare IP, a zone) or with
more than 32 entries in all counts as the peer. Recommended over a 400, because it never refuses an honest caller.
IPv6 counts by /64 as now.

**A forwarded address may be made up:** by the browser, if the web server passes on what it was sent, or by any local
process, because the whole loopback range can be trusted. So a trusted peer also has a **second limit of its own**
(500 requests per second, burst 500) on all it sends. A request that one bucket refuses takes nothing from the other.
**Limit of one machine:** every local process is the same peer, so one local flooder with made-up addresses can use
up those 500 for the web server and every local tenant. A rate bucket idle long enough to be full again says nothing,
so it is purged after 5 minutes instead of 25 hours, which also bounds what made-up addresses can store.

**For `ui` and `frontend`:** the web server must send the browser's real peer address and must **not** take over an
`X-Forwarded-For` the browser sent. Please check what Next.js does there; this note does not rely on it.

The service **stays on loopback** whatever this says: the listen address and the bound listener, the database, the
adapters and the sign-in provider are each checked. The proxy ends outside TLS on the same machine.

**Operators behind one web server** share that server's 100 requests per second today. With the server listed and
forwarding the browser's address on operator routes, each browser has its own. The web server should not forward on
tenant routes, where it is the caller.

## f. Restore

Counters are `limit_events`, `cooldowns`, `spend`, `code_stats`, `attack_modes`, `rate_buckets`. A restore also brings
back an older idempotency table, so a repeated request could send again: the hold covers that too, as keys last 24 h.

- **Emptied:** `limit_events`, `spend`, `cooldowns`, `idempotency`, `code_stats` and `attack_modes` each hold one
  marker row dated `infinity`, which no purge or limit query touches. A missing marker means emptied or replaced.
- **Restored:** every copy raises a number in `tg.counter_state` every second, in a loop of its own, and after the
  commit writes it to `counter-mark` beside the keys. A database behind the mark is an older database. A copy that
  could not raise it for 10 s stops sending until it can.
- **Comparing:** under the mark's file lock, the mark is read first and then the database. Every copy does so
  **before it opens its port**, then at every tick. The mark is (epoch, number), written by rename and only when
  higher, so it never goes down.
- **Fail closed:** a mark that cannot be read, or a missing `counter_state` row, stops the start and names the cause
  and the command.
- **New installation:** `migrate` creating the schema writes markers and state, and no mark exists. A fresh database
  beside an old mark is a restore. An upgrade trusts what is there.

**On detection,** once: markers are put back, the cause is stored, `hold_until` = now + 24 h, the database's epoch is
raised above the mark's and written to it with the restored number, **all operator sessions end and unfinished
verifications are closed**, and an audit event is written. `reserve_spend` answers as for the kill switch while the
hold runs, also to old copies: `503 service_unavailable` with no `Retry-After`. A verification that ended well before the
backup could give evidence again until `collect_by` (5 to 30 minutes), although it was blocked or its evidence used
after the backup. So the detection also sets `evidence_blocked_at` and clears `collect_by` wherever evidence could
still be asked for or is still valid, as a later SIM swap does: asking answers `evidence_blocked`, and so does the
online check of a token issued before the backup. Offline, such a token lasts at most its 120 s.

**As built.** Each tick is one call of `tg.counter_tick` with the mark read under the lock, so comparing, detecting
and raising are one transaction. Closing includes pending review cases, which expire as if their time had run out, so
that a case decided after the backup cannot be decided again. `resume` also repairs a mark that cannot be read or was
deleted, and a missing `counter_state` row; a repair counts as a detection (cause `unknown`). So that a missing file
means a lost one, a database that has never counted gets a `(0, 0)` mark written before its first tick. The reason is kept in `counter_state` for `counters status`; the audit event holds its
keyed hash only. A copy whose loop is stale answers `503` with `Retry-After: 5`.

**Saying why.** The log line and `counters status` name the cause and the exact command that ends the hold:
`telcoguard counters resume --config <file> --reason "<why>"`, which is audited. A developer who recreates only the
demo database and keeps the old `counter-mark` is held for 24 h, so `services/README.md` says this next to the steps
for recreating a demo database. A test reads cause and command from that output and runs the command. Tests use one
key directory per database.

**Restoring** (step by step in `services/README.md`): stop every copy, restore, start, `counters status`, then wait or
`counters resume`; check disabled operators, revoked API keys and revoked key sets, which an old backup brings back.
If somebody restores under a running service, a copy can send on the old counters until its next tick, up to 1 s,
and requests already past their reservation still go out.

**Not detected:** some rows deleted by hand with the marker kept; `rate_buckets` emptied (it allows one burst);
database and mark restored together.

## g. Migrations and upgrade

Numbered files, applied once each under the existing advisory lock; `serve` of a new build refuses an older schema.

1. (part 2, done) `operator_session` touches the session only if nobody holds it.
2. Keys: `revoked_key_sets`, the installation record.
3. Adapters and failover: `code_attempts`, the tenant's adapter list, the mock inbox role, shorter rate bucket purge.
4. Restore: `counter_state`, marker rows, `reserve_spend` reads the hold.

All are additive and keep signatures, so old and new copies run side by side: an old copy sends in-process as before,
either sweeper settles either's rows, markers survive old purges, and the hold binds old copies. Limits of that
window: an old copy has no circuit and records no attempt; it detects no restore; and it **does not reload keys** or
read revocations. So upgrade every copy before the first rotation or revocation. Tests upgrade a phase 3 database
that holds sends in every state, and run an old and a new copy side by side.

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

Kill and pause points, fault control, test clocks, configurable rate limits and one key directory per test database
come with the commit that first needs them. A commit that grows too large to read is split. At the end the load gate
of phase 2 (60 s at 100/s, 15 min at 50/s), once with one slow and one crashing adapter beside it: p95 for traffic
that does not use them stays at most 500 ms.

## i. `409` while running, and `Retry-After` on 503

A repeat with the same key while the first request is uncommitted answers `409 idempotency_in_progress` without
waiting; after the commit it replays with `Idempotent-Replayed: true`. A sign-out still waits for the decision or is
seen by it.

| 503 | `Retry-After` and `retry_after_seconds` (a member the `Problem` schema already has) |
|---|---|
| database, signer or key file down | 5 |
| circuit open | seconds left until the probe, 1 to 30 |
| `provider_unavailable` otherwise | 5 |
| kill switch, restore hold | none |

**Not shown:** in a demo database whose administrator has no password, the passwords of the restricted logins can
be worked out by anybody who knows how they are derived, so those roles keep programs apart there, not people.

**Stays untested:** separate users, containers and egress rules; a real provider's `not_sent` rules; a key service or
HSM; static key publication apart from the core; clocks that differ between hosts; a restore by real backup tooling
(tests use `pg_dump`); the namespace proof on macOS.
