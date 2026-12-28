# TelcoGuard v1 architecture

Status: design draft. Phase 1 (the core on simulated providers) is built in `services/`. Contract: `docs/api/openapi.yaml`. Token: `docs/evidence-token.md`.
Data: `docs/postgres.md`.

## 1. Scope

**In (owner-confirmed):** a verification API; many provider adapters behind one interface (SMS, voice, network
verification, SIM swap, number lookup), all simulated; rule-based policy; signed evidence; operator review with
approve and reject; Postgres. No real message is sent and nothing is paid for. v1 is a demonstration and claims
no NIST assurance level (see the contract's departures from SP 800-63B-4).

**Out, and how the design leaves room:**

| Deferred | Room left |
|---|---|
| MCP server | It would be one more client of the public API with its own scoped key; no internal access. |
| ESP32 PQC | Evidence verification needs only published keys and a profile; a device verifier is a second implementation that must pass the vectors. |
| Real telecom APIs | Adapters are separate processes with declared capabilities; live mode needs a new, explicit build and configuration (section 8). |
| Extra SDKs | The OpenAPI file and test vectors are the source for generated clients. |
| SLH-DSA | A new `crypto_profile` name; existing verifiers keep rejecting it until configured. |
| Passkeys / `step_up` | `step_up` is reserved in the `decision` enum and never returned. |
| Voice and dashboard | No longer deferred: voice is a capability, and operator endpoints exist for the dashboard. |

## 2. Components and deployables

```mermaid
flowchart LR
  subgraph untrusted
    P[Person's browser]
    O[Operator's browser]
    Ext[Provider or its stub]
  end
  subgraph tenant["Tenant (authenticated, not trusted with other tenants)"]
    TA[Tenant application / relying service]
    D[Dashboard server]
  end
  subgraph core["telcoguard core process"]
    GW[Public API: auth, limits, idempotency]
    V[Verification + policy]
    R[Review]
    E[Evidence signer]
    RT[Provider router + dispatcher]
  end
  DB[(Postgres)]
  AR[(Audit archive, separate admin)]
  IdP[OpenID provider]
  subgraph adapters["one process per adapter"]
    A1[adapter A]
    A2[adapter B]
  end
  P --> TA
  O --> D
  TA -->|TLS, API key| GW
  D -->|TLS, operator session| GW
  Ext -->|delivery callbacks| GW
  D -.sign-in redirect.- IdP
  GW --> V & R & E
  V --> RT
  V & R & E --> DB
  R --> AR
  GW --> IdP
  RT -->|mutual TLS| A1 & A2
  A1 --> Ext
  A2 --> Ext
```

| Deployable | Why it is separate |
|---|---|
| `telcoguard` core (2 or more replicas) | The only public service. Gateway, verification, policy, review, evidence, router, dispatcher and sweeper are **packages in one process**: they share one database transaction and one trust level, so a network boundary would add failure modes and protect nothing. |
| `telcoguard adapter --id=X`, one per enabled adapter | Credential isolation (R19). Same binary and image, different identity, secret mount and egress rule. |
| Postgres | State. |
| Audit archive | R16 needs a copy the service and operator roles cannot change. A bucket with object lock or a second database under another administrator; not a service we write. |
| Dashboard server | Owned by the UI design; a client of the API. |
| Demo relying service (section 4.4) | Plays the tenant's side of evidence. Separate so that it can only do what a real tenant can. Non-production only. |
| Test OpenID provider and provider stubs | Non-production only. |

Rate limiting, queueing and locks use Postgres. No Redis or message broker in v1.

### 2.1 Language

| Component | Language | Why |
|---|---|---|
| Core, adapters, CLI, stubs | Go | One toolchain; standard library has `crypto/mldsa` (1.27) and hybrid TLS (1.24). |
| Dashboard | TypeScript (UI design) | Browser code. |
| Rust | **none in v1** | No component gains enough: signing is in Go's standard library, and Rust would add a second signing path or a foreign-function or network boundary. |

The owner allows Rust where needed. It would be justified by a concrete gap, for example a provider shipping only
a Rust SDK (that adapter only, over the same adapter protocol) or a measured hot spot. A second verifier in any
language must pass the shared vectors.

## 3. Trust boundaries

| Boundary | Rule |
|---|---|
| Person → tenant application | TelcoGuard never faces the browser. `session_binding` ties later calls to one browser session. |
| Tenant → core | TLS, API key. Tenant comes only from the credential. `end_user_ip`, `initiator_ref` and `end_user_ref` are **claims by the tenant**, used for limits and self-review checks and never treated as proof. |
| Operator → core | Separate credential type, OpenID Connect, fresh authentication for decisions, CSRF token, tenant and role read from the database on every request. Disabling an operator ends all their sessions at once; lowering a role keeps the session with the new rights. |
| Core → adapter | Mutual TLS with per-workload certificates. An adapter accepts only the core; every call carries tenant, operation id and action. Identity headers from outside are stripped at ingress. |
| Adapter → provider | Egress limited to that provider's destination (in v1, its local stub). Replies are untrusted input. |
| Provider → core (callbacks) | Untrusted bytes, forwarded unparsed to the owning adapter, which authenticates them. |
| Core → relying service | Signed evidence; the relying service holds its own nonce. |
| Administrator → system | CLI for tenants, keys, policy, operators and budgets, on its own database role; the application cannot change budgets or kill switches (`docs/postgres.md` §3.1). Every change audited. |

**Numbers.** Normalised to E.164 on arrival (Go port of libphonenumber, for example
`github.com/nyaruka/phonenumbers`; provisional and not audited). After that the number exists only in memory, in
one encrypted column until the flow ends, and in calls to adapters. Relying services, tokens, logs, traces,
audit rows and counters never receive it. Logs are structured with an allow-list of fields, and request bodies and
callback query strings are never logged.

## 4. Main flows

### 4.1 Network verification, then evidence

The SIM swap check is made at start for every method when no final answer comes earlier; a detected or remembered
swap denies there. The diagrams show the further checks.

```mermaid
sequenceDiagram
  participant T as Tenant / relying service
  participant C as Core
  participant N as Network adapter
  participant S as SIM swap adapter
  T->>C: start (number, transaction, session_binding)
  C->>C: normalise, limits, create verification
  C->>N: verify number (3 s)
  alt confirmed
    C->>S: SIM swap (2 s)
    alt not_detected
      C-->>T: verified
      T->>C: issue evidence (nonce, transaction)
      C-->>T: signed evidence
      T->>T: verify, consume nonce with the action
    else detected
      C-->>T: denied
    else unavailable
      C-->>T: manual_review (possession proven)
    end
  else mismatch or unavailable or not possible
    C-->>T: code_available (or denied / unavailable by policy)
  end
```

### 4.2 Code by SMS or voice

```mermaid
sequenceDiagram
  participant T as Tenant
  participant C as Core
  participant S as SIM swap adapter
  participant M as Message adapter
  T->>C: send code (channel)
  C->>S: SIM swap (re-check if older than 60 s)
  alt detected
    C-->>T: denied, nothing sent
  else
    C->>C: one transaction: limits, spend reservation, code hash, dispatch row
    C->>M: send (operation id)
    alt accepted
      C-->>T: code_sent, delivery accepted
    else definitely not sent
      C->>C: try next eligible provider, same operation
    else ambiguous
      C-->>T: code_sent, delivery unknown (no retry, reservation held)
    end
  end
  T->>C: submit code
  C->>C: atomic attempt count, compare
  C-->>T: verified / manual_review / code_incorrect
```

### 4.3 Review

```mermaid
sequenceDiagram
  participant T as Relying service
  participant C as Core
  participant O as Operator (via dashboard)
  C->>C: possession proven, signal unresolved: create case (constraint-checked)
  O->>C: list, open, decide (version, reason, gaps)
  C->>C: one transaction: conditional update, audit, outbox, idempotency
  C-->>O: approved, or 409 already decided
  T->>C: get result (poll)
  T->>C: issue evidence (fresh nonce)
  C-->>T: evidence with decision_source manual_review
```

### 4.4 Demo relying service

Without a relying service no evidence is ever asked for. It is a small Go service of its own, not part of the
Next.js server, with its own module outside TelcoGuard's import path and its own database. It uses only the
public API and the published keys: no TelcoGuard package and no access to TelcoGuard's database. CI checks its
dependency list and runs it against the shared vectors in `docs/examples/`.

It holds a tenant key with `results:read`, `evidence:issue` and `evidence:verify`, bound to its audience; the
web app holds a separate key for the verification calls. Its data is two tables: pending actions (`txn_id`,
digest, purpose, `verification_id`, nonce, `nonce_used_at`, `done_at`) and used `jti` values.

```mermaid
sequenceDiagram
  participant W as Web app
  participant R as Relying service
  participant C as Core
  W->>R: begin pretend payment
  R->>R: create pending action and txn digest
  R-->>W: transaction
  W->>C: start the verification with that transaction
  W->>R: verification_id
  R->>R: store it with the pending action
  W->>C: complete the verification
  W->>R: finish (verification_id)
  R->>C: get result
  R->>R: store a fresh nonce on the action
  R->>C: issue evidence (nonce, transaction)
  R->>R: offline check with published keys (both signatures)
  alt offline check passed
    R->>R: begin transaction, lock the pending action
    R->>C: online verify (accepted_environments: mock)
    alt online verify passed
      R->>R: use nonce once, record jti, do the pretend action, commit
    else refused or no answer
      R->>R: roll back, do nothing
    end
  else refused, or the check could not be completed
    Note over R,C: online verify is not called
  end
  R-->>W: offline result, online result or "not asked", action done or not
```

The relying service stores the `verification_id` with its own pending action when the verification is created,
and accepts no other for that action: a result does not say which transaction it belongs to, and no field is
added for that. Issue also refuses a wrong transaction with `422 transaction_mismatch`.

The offline check comes first, and online verify is called only after it has passed (evidence spec §4.3). When the
offline check refuses the evidence or cannot be completed, the online result is shown as "not asked". A relying
service that by choice uses only online verify makes no offline check.

It shows both results side by side. The offline check proves what was signed and for which action; only the
online check sees `superseded` and `evidence_blocked`; only the local transaction makes the action happen once
(evidence spec §4.2 lists each guarantee and what offline-only loses). The online call has a 2 s timeout and no
answer means no action; the evidence may have been consumed, so the service asks for new evidence (and if it was
consumed, that request answers `409 evidence_not_available`, see the table). Accepting `mock` is explicit configuration; a production verifier would reject this
evidence. If the local commit fails after the online check consumed the token, the person verifies again.

| Outcome | What the service does |
|---|---|
| `manual_review` | waits and polls the result; issues nothing |
| `denied`, `failed`, `expired`, `unavailable` | drops the pending action |
| offline check refuses: malformed, unknown profile, wrong signature set, unknown (after a fresh fetch) or revoked key, wrong signature, any binding or environment mismatch, issued in the future, expired | stops: does not call online verify, does nothing with the evidence |
| offline check cannot be completed: key document unreachable, or key status older than 60 s and not refreshable | no answer, neither pass nor refusal: does not call online verify and does not act; retries the key fetch a few times while the evidence is valid, then keeps the action pending and asks for new evidence later, within the 3 issues and `collect_by` |
| offline passed, online verify gives no answer | does not act; asks for new evidence, since this one may have been consumed |
| issue answers `503` | a few quick tries, then keeps the action pending and lets the caller come back until `collect_by` |
| `evidence_blocked`, `observations_stale`, `transaction_expired` | drops the action and asks the person to start again |
| issue answers `409 evidence_not_available`: a fourth issue for the verification, or one after its evidence was consumed | drops the action and asks the person to start again |

## 5. Policy

Rules are evaluated after each observation; the strictest outcome wins. Per tenant and purpose, a versioned row
holds: required signals (default `sim_swap`), allowed methods, unknown-signal outcome (`manual_review` default or
`deny`), mismatch handling (`review` default or `deny`), allowed destinations and caps.

| Observation | Possession proven | Possession not yet proven |
|---|---|---|
| `sim_swap: detected` | `deny` | `deny`, nothing sent |
| required signal `unavailable` or `not_checked` | `manual_review` or `deny` | continue to prove possession (unless tenant says `deny`) |
| own SIM swap check gave no answer, and a remembered detection is in force | `deny` | `deny`, nothing sent |
| `network_number_mismatch: detected` | `manual_review` or `deny` | code may be sent, or `deny` |
| non-required signal `unavailable` or `not_checked` | recorded, no effect | same |
| all required signals `not_detected` | `allow` | continue |

Fixed, not configurable: no automatic `allow` on `detected` or on an unresolved required signal; `sim_swap:
detected` denies; review only with proven possession.

**Remembered detection** (contract, *Remembered SIM swap detection*). Any detection is stored against the
subscriber as times only. It is consulted only when the verification's own check gave no answer, including when
`sim_swap` is not required. A clean answer counts as the verification's own only if it is fresh, covers the
tenant's full window and was observed after the detection; a narrower one counts as no answer. The window runs
from the newest known swap date, else from the first detection; an undated repeat does not extend it. Results
are ordered by observation time, not arrival, and a detection wins a tie. A later covering clean result clears
the memory. `SimSwapChecker` therefore returns both the observation time and any swap date in its
`Observation`. A second, undated swap inside the window does not extend it.

### 5.1 Review queue flooding

`sim_swap` is required by default, so if its provider is down, everyone who proves a number would need a person.
Reviewers cannot clear that within 20 minutes, and a tired reviewer approves too easily. Rules:

- Each tenant has a cap on waiting cases, starting at 20 (size it at about 10 per reviewer on duty). Shares stop
  one source filling it: 4 per `initiator_ref` (not applied to `svc:`), 4 per `session_binding`, 10 per
  `end_user_ip`, which mobile users share. All values are **untested**. Cap, shares and insert are checked under
  one per-tenant lock.
- A case holds its place until it is decided, closed or reaches `review.expires_at`, even before the sweeper
  marks it.
- At any of these limits a new case is not queued: `unavailable`, `next_actions: [restart]`, reason
  `review_queue_full`, the same whichever limit applied. It is never approved and not recorded as a refusal of
  the person, who may start again at once, subject to the ordinary limits.
- One alarm per tenant opens at the first such refusal and clears when fewer than half the cap are waiting and
  nothing has been refused for 5 minutes. Separate warnings: half the cap waiting, and one reviewer approving
  more than 20 cases in an hour (untested). Every approval still needs the gaps acknowledged and a reason.
- Many sources together can still fill the queue, and many IPv6 /64 prefixes pass the address share.
- While the SIM swap circuit is open, checks answer `unavailable` / `circuit_open` at once; a probe goes out
  every 30 s. Possession can still be proven, cases queue up to the cap, and the rest end `unavailable`.
  Remembered detections still deny. A tenant that prefers no queue sets the unknown outcome to `deny`.
- Cost of this: a person can receive a code, enter it correctly and still get `unavailable`. Refusing before the
  send would save that message but is not in the contract; spend caps bound the waste.

There is no `velocity_anomaly` signal: abnormal volume is handled by limits and elevated mode.

## 6. Provider interface

Each adapter declares a descriptor; the router only calls declared capabilities.

```go
type Capability string // code_delivery:sms, code_delivery:voice, provider_checked_code:sms,
                       // provider_checked_code:voice, network_verification, sim_swap,
                       // number_lookup, delivery_report, delivery_query

type Descriptor struct {
    ID           string
    Capabilities []Capability
    Environment  string   // "mock" or "production"
    Countries    []string
    MaxDeadline  time.Duration
    Idempotency  bool     // provider honours our operation id
}

type CodeSender interface {
    Send(ctx context.Context, op SendOp) SendOutcome // accepted | rejected | not_sent | ambiguous
}
type CodeChecker interface {
    Check(ctx context.Context, op CheckOp) CheckOutcome // approved | wrong | gone | not_checked | unknown
}
type NetworkVerifier interface{ VerifyNumber(context.Context, VerifyOp) Observation }
type SimSwapChecker interface{ CheckSimSwap(context.Context, SimSwapOp) Observation }
type NumberLookup   interface{ Lookup(context.Context, LookupOp) LookupResult }
type ReportParser   interface{ Parse(http.Header, []byte) ([]DeliveryReport, error) }
```

- Calling an undeclared capability returns `unsupported` with zero dispatch.
- Observations carry source, environment, time, window and a reason code. Only an explicit fresh negative becomes
  `not_detected`.
- The CAMARA SIM Swap adapter calls `check` **and** `retrieve-date`: `check` returns only `swapped`, so short
  history is visible only through `monitoredPeriod`. Short history is `unavailable` / `insufficient_history`.
- The mock implements CAMARA [Number Verification 2.1.1](https://github.com/camaraproject/NumberVerification/releases/tag/r4.2)
  and [SIM Swap 2.2.0](https://github.com/camaraproject/SimSwap/releases/tag/r4.3). Always send `phoneNumber`,
  never CAMARA's `hashedPhoneNumber`, which is an unkeyed SHA-256.
- **Number lookup** is used only before a send, to reject numbers that are invalid or of a disallowed line type
  and to feed destination pricing. It is not a signal, is not in evidence and proves nothing about possession. If
  unavailable, fall back to local numbering metadata.

### 6.1 Selection

Filter by capability, tenant allow-list, destination country, environment, known price and closed circuit; order by
tenant preference, then price, then recent success rate. A destination with no eligible, priced provider is
rejected. Adding a provider changes configuration and adds an adapter, never the API or the evidence.

### 6.2 Sends: failover and ambiguity

A send has one `operation_id` and one reservation.

| Outcome | Meaning | Examples | Failover |
|---|---|---|---|
| `not_sent` | Provider certainly did not accept it | DNS failure, connection refused, TLS handshake failed, request bytes never written; a documented pre-processing refusal such as throttling or bad credentials | yes, next eligible **equivalent** provider |
| `rejected` | Provider refused this number or message | invalid or blocked number | no; answered like a normal send |
| `accepted` | Provider accepted | success response | no |
| `ambiguous` | Anything else | timeout or reset after the request was written, unreadable reply, undocumented 5xx | **never** |

The default is `ambiguous`; an adapter must justify each `not_sent` rule from provider documentation. The dispatch
row moves to `sending` before the call; a crash leaves it `sending`, and recovery marks it `ambiguous`, so sends
are at most once. An ambiguous operation keeps its reservation and is resolved only by an authenticated delivery
report or a status query. Unresolved after 24 h it is booked as spent and flagged. A person's resend is a new
operation with a new code and reservation, chosen by normal selection. Equivalent means the same channel and code
model: never fall from a code to a weaker proof.

### 6.3 Fit of the first-wave providers

"Not found" means the pages read for this design did not say; it needs confirmation before the adapter is written.

| Provider | Capabilities | Code model | Idempotency | Definitely-not-sent errors | Delivery status and callbacks |
|---|---|---|---|---|---|
| CAMARA fixtures | `network_verification`, `sim_swap` | none | no key; `x-correlator` only | not applicable (queries) | none used |
| [Twilio Verify](https://www.twilio.com/docs/verify/api/verification) | `code_delivery` sms, voice; `provider_checked_code` | ours via `CustomCode` (4–10 characters; [must be enabled on the service](https://www.twilio.com/docs/verify/api/customization-options)), or theirs | not found | none declared until its error list is reviewed | events and webhooks exist; format and signing not reviewed. A check on an expired, approved or exhausted verification returns [404](https://www.twilio.com/docs/verify/api/verification-check) |
| [EVERY8D](https://www.teamplus.tech/product/every8d-download/) API 2.1 v2.2 | `code_delivery` sms, `delivery_report`, `delivery_query` | ours | no key; a separate endpoint suppresses identical content to a number for 24 h, not to be relied on | a `Result: false` reply; whether any such reply can follow a charge is not stated | reports are an HTTP **GET** to our URL with the number (`RM`) in the query and no signature described |
| [Twilio Lookup v2](https://www.twilio.com/docs/lookup/v2-api) | `number_lookup` | none | safe to repeat (read) | not applicable | none |

**EVERY8D consequence:** do not register its report URL. It could not be authenticated (R20), it would put a
number in access logs, and the public callback operation accepts only `POST`. Use its status query. If callbacks
are ever required, that is a contract change.

**Later providers (account conditions):** Vonage Verify v2 accepts our code [only on the Verify Conversion pricing
model](https://developer.vonage.com/en/api/verify.v2) and then expects its own check call. Twilio custom codes
need the service setting above.

## 7. Failure behaviour

**Bounded work and isolation.** Deadlines: network 3 s, SIM swap 2 s, send 5 s, lookup 2 s, start request 8 s. Each adapter has a concurrency cap
(proposed 20) with **no queue** beyond it, and a circuit that opens after 5 consecutive failures and probes after
30 s, so recovery is within 60 s. Outbox work is bounded per tenant (proposed 100 undispatched sends) and
drops expired items. Circuits and concurrency counts are per replica and in memory; durable work is in the
outbox with leases (`docs/postgres.md` §6). One provider's slowness uses only its own slots and process.

| Failure | Behaviour |
|---|---|
| Postgres unavailable | All writes `503`; nothing is sent, verified or signed. |
| Limit counters unavailable | `503`. Limits never fail open. |
| Network adapter or provider | `network_check: unavailable`; code fallback if allowed, else `unavailable`. |
| SIM swap adapter or provider | `unavailable` signal; never `allow` while required. |
| One message provider, definitely not sent | Fail over once per eligible provider. |
| All message providers | `503 provider_unavailable`; earlier code stays usable. |
| Ambiguous send | `delivery: unknown`; no retry. |
| Provider-checked check unavailable or ambiguous | As in the contract's table. |
| Adapter process crash | Its capability is unavailable; others unaffected. |
| Signer or keys unavailable | Verification completes; evidence requests `503` until `collect_by`. |
| Key document endpoint unreachable | **Every offline evidence check depends on it:** key status older than 60 s is rejected (evidence spec §6). Serve it as static, cacheable content from at least two instances apart from the core, under the issuer's address, written by the rotation and revocation job, with no cache allowed beyond 60 s. It then survives a core or database outage. Monitor it from outside and include it in the revocation drill. |
| SIM swap circuit open with a full review queue | New cases end `unavailable`, alarm (§5.1). |
| OpenID provider down | No new operator sign-ins; existing sessions work, but decisions needing fresh authentication fail. |
| Audit archive down | Decisions continue: the audit row is written in the decision's transaction and shipped later; alarm on lag. |
| Audit table write fails | The decision rolls back. |
| Core crash mid-request | Idempotency record plus dispatch states make a retry safe. |
| Forged, stale or duplicate callback | Rejected or ignored; no transition. |

## 8. Keeping v1 simulation-only (R22)

- The v1 build registers only simulated adapters. Base URLs must be loopback or the stub network; the process
  refuses to start otherwise, or with any `production` flag.
- Network policy denies external egress for every workload.
- The demo inbox and the test OpenID provider are behind a non-production build tag, absent from production
  binaries, and startup also refuses the combination.
- Demo message text lives in its own table with a 10-minute life (`docs/postgres.md`).
- Mock deployments use their own issuer and keys; their evidence says `env: mock`.
- A production migration creates no `mock` schema. CI runs a configuration matrix (production mode or any live
  adapter, with inbox or test provider enabled) and requires startup to fail, plus a check that no connection
  leaves the stub network.

### Anti-enumeration and retention duties

- Number lookup is by keyed HMAC; unknown and known numbers take the same code path and the same response shape.
  Send answers do not wait for a number-specific provider result beyond the normal deadline. Comparing the
  timing of the two is a release test that has not been run.
- Logs, traces, metrics and audit export carry an allow-list of fields: no number, masked number, code, token,
  `network_authorization` or callback query.
- Purge jobs and periods are in `docs/postgres.md` §9. Every authenticated response is `no-store`.

Enabling live sending later needs a new decision, adapter registration, credentials, egress rules and a price
table. It is not a flag flip.

### Adapter isolation (R19)

| Option | Protects | Does not protect |
|---|---|---|
| In-process packages | Nothing: any adapter code or dependency can read every credential, the database password and signing keys. | Fails T19. |
| One shared adapter process | Core secrets (database, signing and HMAC keys) from adapter code. | Adapters from each other: one reads all provider credentials. Fails T19. |
| **One process per enabled adapter** (chosen) | Also each adapter's credential, memory and egress from its siblings. | A compromised core can still ask any adapter to act; a compromised host or orchestrator reads all; a malicious adapter can lie about results for its own provider. |
| Sandboxed plugins (for example WebAssembly) | Similar to separate processes in theory. | Adds a runtime and an ABI to secure; no need yet. |

Requirements per adapter process: its own unprivileged user or container, only its own secret mounted, its own
certificate, egress only to its provider. The cost is one more small process per provider; memory use was not
measured.

## 9. Secrets and keys

| Key | Use | Rotation |
|---|---|---|
| Number lookup HMAC, per tenant: `HKDF(master_v, "lookup", tenant)` | Find a subscriber without storing the number | Versioned. New writes use the newest; lookup tries all live versions; a hit under an old version is re-keyed. A version is removed after the longest subscriber retention, when unseen rows have expired. |
| Phone encryption (AES-256-GCM, random nonce) | Number held until the flow ends | New version monthly; old kept one day. |
| Code HMAC | Store codes; input binds tenant, verification, subscriber, transaction digest and code | Versioned; old kept 15 minutes. |
| Limit-key HMAC | Source and IP counters | Rotate at most daily with both read for 24 h. Number counters key on the subscriber id, so rotation does not reset them. |
| Evidence ES256 and ML-DSA-65 | Sign evidence | `docs/evidence-token.md` section 6. |
| API keys, operator session tokens | Authentication | Stored as HMAC; two API keys may be live. |

A plain hash of a phone number is never stored: the number space is small enough to enumerate. Signing sits
behind a `Signer` interface in the core; production requires non-exportable keys in a key service or HSM, whose
ML-DSA support is unverified. A separate signer process was rejected for v1 because a compromised core could
still ask it to sign anything.

## 10. Deployment shape

Mock: one compose file with core (2 replicas behind a TLS proxy that must support `X25519MLKEM768`, or with TLS
ending in Go), one container per adapter, stubs, test OpenID provider, Postgres, a local archive. Separate
networks for public, internal, database and adapter egress. Migrations run as their own job with their own
database role. Production hosting is not chosen.

## 11. Decision records

| # | Decision | Rejected, and why |
|---|---|---|
| 1 | Go only | Go/Rust split from the plan: a second language boundary with no gain. |
| 2 | One core process with internal packages | Separate gateway, policy, review and evidence services: more deployables, distributed transactions. |
| 3 | One process per adapter | In-process and shared adapter process: fail R19. |
| 4 | TelcoGuard generates and checks codes where the provider allows | Provider-checked as default: outage blocks checking, two sets of limits, no failover. Kept as a capability. |
| 5 | Postgres for state, limits and outbox | Redis and a broker: more to run, and counters outside the transaction. |
| 6 | Two-signature JWS | Composite draft, nested, custom (evidence spec 2.3). |
| 7 | Evidence is requested with a fresh nonce | Token returned with the result: expires while waiting, stored bearer token, visible to result readers. |
| 8 | OpenID Connect for operators | Our own passwords: more to get wrong. |
| 9 | No automatic retry or failover after an ambiguous send | Retrying can send and bill twice. |
| 10 | Server-to-server API only | Browser calls with public tokens: a much larger abuse surface. |
| 11 | Demo relying service is separate and uses both checks | Inside the web app: would blur what a tenant must do. Offline only: cannot see blocking. |

## 12. Build phases

Every phase ends safe to push: simulation-only guards arrive in P1. **P1 has no abuse limits, so a P1 build
listens on loopback only and refuses any other address; it must not be reachable from outside a developer
machine until P2 is done.** "Done" means the listed tests pass in CI;
test ids are from the threat model (T) and the endpoint plan.

| Phase | Contents | Done when | Closes | Needs |
|---|---|---|---|---|
| P0 Design | These documents, contract, test vector | Reviewed; OpenAPI validates | — | — |
| P1 Core on the mock | Start, send, submit, result, evidence issue and verify, keys; mock CAMARA and one SMS stub as in-process test doubles; policy table; simulation guard; demo inbox | Success, failure and provider-unavailable tests for every flow; all four signal states reach evidence or a non-allow; dual-signature negative vectors rejected; startup refuses live settings and a non-loopback address | R02, R03, R09, R22 | P0 |
| P1R Demo relying service | Section 4.4 | A pretend payment happens exactly once with valid evidence; wrong transaction, reused nonce, blocked or superseded token and unreachable verify each do nothing; both results shown; dependency check finds no TelcoGuard package | R02 (relying side) | P1 |
| P2 Abuse and tenancy | All limits, cooldowns, elevated mode, spend reservation, idempotency, anti-enumeration, tenant isolation, retention jobs | T04–T08 pass with 2 replicas and concurrent load; counter loss gives zero sends; only now may it listen beyond loopback | R04–R08 | P1 |
| P3 Operator review | OpenID sign-in with test provider, queue with its cap and shares, decisions, block-evidence, audit and archive, operator dashboard | T11–T17 pass; one winner under concurrency; cap and shares hold under load; altered archive raises an alarm | R11–R13, R15–R17, R14 (single reviewer part) | P1, P2 |
| P4 Adapter runtime | Adapter processes, mutual TLS, router, dispatcher recovery, callbacks, circuits, signing key rotation and revocation drill | T01, T10, T18–T21 pass with two stubs; an ambiguous send never produces a second send | R01 (mock keys), R10, R18–R21 | P2 |
| A1 First adapters | EVERY8D (plain SMS), Twilio Verify (SMS and voice, custom code **and** provider-checked against its stub), Twilio Lookup, on local stubs | One conformance suite passes for every registry entry, with zero external traffic | — (re-runs R18–R20) | P4 |
| A2 | Vonage Verify, AWS End User Messaging, Chunghwa | Same suite; public spec pinned | — | A1 |
| A3 | Mitake, Vonage Network Registry | Same suite | — | Current manual or account from the owner |
| A4 | Twilio network signals, TWCA MID Plus | Same suite plus live acceptance per country and carrier | — | Provider access, and an owner decision to go live |

**P3 and P4 both need only P2** (P3 also needs P1, which P2 includes), so they can be built side by side.

**Where the screens join.** The verification screens are built against the contract and join at the end of P1,
which is the **first point at which the owner sees something end to end**: enter a number, read the code from
the demo inbox, and get a verified result, on one developer machine. With P1R, straight after P1, the same run
ends in a pretend payment authorised by evidence. A demo anyone else can reach needs P2. The
operator dashboard joins in P3.

Entry criteria for any adapter wave: a pinned public specification, a local stub with success, rejection,
ambiguous and throttled cases, a declared capability set, `not_sent` rules with sources, and no credential needed
to run the tests. Provider names are provisional.

Both a plain SMS provider and a managed one are in A1 because together they exercise both code models. A provider
used only with our custom code would not exercise provider-checked codes, so its stub must cover both.

Release gates for P1 onward follow the threat model: load baseline 50 verification operations/s for 15 minutes and
100/s for 60 s with p95 at most 500 ms against healthy stubs. These targets are proposed and unmeasured.

## 13. Traceability

### Threat model requirements

| Req | Where | Exception |
|---|---|---|
| R01 signing keys | §9; evidence §6; P4 | Mock uses file keys. Non-exportable production keys depend on unverified ML-DSA key-service support. |
| R02 binding | evidence §3, §4; contract `EvidenceClaims` | — |
| R03 pinned profile | evidence §4, §5 | The JWS envelope code is ours, not a maintained library. |
| R04 codes | contract *Wrong codes*; postgres | Departs from NIST's 100-failure disable, by decision. |
| R05 spend | §6.2; contract *Spend caps*; postgres | — |
| R06 quotas | contract *Rate limits*; postgres | `end_user_ip` is only as good as the tenant's ingress. |
| R07 enumeration | §3; contract *Anti-enumeration* | Timing gate is a test to run, not yet shown. |
| R08 isolation | §3; postgres row-level security | — |
| R09 four states | §5, §6; evidence §3 | — |
| R10 bounded adapters | §7 | — |
| R11 operator MFA | contract *Operator sign-in* | Phishing resistance depends on the real identity provider; the test provider only simulates it. |
| R12 CSRF | contract; dashboard duty | — |
| R13 authorisation | §3; postgres | — |
| R14 separation | contract *Who may decide*; queue cap §5.1 | **Partial:** one reviewer; no sensitive class needing two. Self-approval check rests on tenant-supplied references. |
| R15 one winner | postgres review transaction | — |
| R16 audit | postgres audit, §2 archive | Archive product not chosen. |
| R17 no masking | contract; evidence §3 | Queue holds only proven possession, so the unproven cross-cases are refusal tests. |
| R18 failover | §6.2 | — |
| R19 isolation | §8 | — |
| R20 callbacks | §3, §6.3; contract callbacks | Provider report URLs without authentication are not registered. |
| R21 gateway only | §2, §3 | — |
| R22 simulation | §8 | — |

### UX checklist

Checked against the contract at commit `f91b3ab`. Items 1–11 and gaps G1–G10 are contract matters; "contract" means `docs/api/openapi.yaml`.

| Item | Covered by |
|---|---|
| 1 masked number | `PhoneMasked` |
| 2 status, next actions, times | `VerificationView` |
| 3 four states | `Signal`; named `unavailable` |
| 4 stable error codes | `Problem.code`; `unsupported_number`, `invalid_number` |
| 5 retry time | `Problem` requires it for `rate_limited` |
| 6 three expiry cases | `code_incorrect`, `code_expired`, `verification_expired` |
| 7 no risk in public view | view/result split |
| 8 expiry vs signature | `expiry_status`, `signature_status` |
| 9 idempotency | header on create, send and resend |
| 10 same-session proof | `TG-Session-Binding` |
| 11 mock scenarios | `demo_scenario` |
| 12 operator permissions | operator endpoints; `decision_auth_expires_at`, `fresh_login` |
| 13 `approved` distinct | `Status` includes `approved`; `system_decision` unchanged |
| 14 queue, sort, count | list operation |
| 15 reason, version, gaps | decision operation |
| 16 one decision wins | `review_already_decided`, `review_version_conflict` |
| 17 same key, same result | idempotency stored with the decision |
| 18 append-only history | `review.history`, postgres audit |
| 19 public view | `approved` added; no reason, operator or history. `possession` omitted at the UI design's request |
| 20 evidence after approval | `decision_source`; possession always `verified` |
| 21 waiting does not use the normal timer | `review.expires_at`, at most 20 minutes; `expired_reason` |
| 22 mock review cases and operators | `manual_review`, `review_missing_signals`, `review_expires_quickly`, `review_queue_full`; test operators. **No unproven-possession case**: forbidden by the owner |
| G1–G5, G7–G10 | Closed in the contract |
| G6 | Closed: timed cooldowns |
| Recheck F1–F3 | Closed: `Status`, `fresh_login`, `attempts_remaining` with `code_checks` |
| Recheck UX W1–W10, QA M1–M7 and W1–W8 | Closed in the contract |

Not provided to the dashboard: `session_expires_at` (its own session) and an `invalid_signature` evidence state (the
issuer does not re-verify its own tokens).
