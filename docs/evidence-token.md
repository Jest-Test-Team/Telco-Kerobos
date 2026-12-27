# TelcoGuard evidence token, profile `tg-hybrid-1`

Status: design draft. `services/` implements it for the phase 1 demonstration. The API is `docs/api/openapi.yaml`; claim and enum names here
match its `EvidenceClaims` schema.

## 1. What evidence means, and what it does not

Evidence says: at these times, these sources reported these results, for this tenant, relying service and
transaction, and TelcoGuard's policy (or an operator) allowed it.

An operator approval does not change what was observed. Such a token carries `decision_source: manual_review`,
and a signal may still read `unavailable` or `not_checked`, with `review_approved` among the reasons.

It does **not** prove a legal identity, that the number has never been taken over, or that a provider told the
truth. Signatures protect what was recorded, including a mistake.

Post-quantum signatures and key exchange protect **evidence and TelcoGuard's own transport only**. They do
nothing against SIM swap, SMS interception or social engineering, and they do not make any telecom operator's or
provider's link quantum-safe. Do not label a verification "quantum-safe".

## 2. Format

A JWS in General JSON Serialization ([RFC 7515 §7.2.1](https://www.rfc-editor.org/rfc/rfc7515#section-7.2.1)):

```json
{ "payload": "<b64url claims>",
  "signatures": [ { "protected": "<b64url header>", "signature": "<b64url ES256>" },
                  { "protected": "<b64url header>", "signature": "<b64url ML-DSA-65>" } ] }
```

- Exactly two signatures: one `ES256`, one `ML-DSA-65`. Order does not matter.
- No unprotected `header` members. No other top-level members.
- Base64url without padding ([RFC 7515 §2](https://www.rfc-editor.org/rfc/rfc7515#section-2)). JSON is UTF-8
  with no duplicate member names; a verifier rejects duplicates.

### 2.1 Protected header

| Member | Value |
|---|---|
| `alg` | `ES256` or `ML-DSA-65` |
| `kid` | Key id in the published set |
| `typ` | `tg-evidence+jws` |
| `tg_profile` | `tg-hybrid-1` |
| `tg_ks` | Key-set id naming the signing pair |
| `crit` | `["tg_profile","tg_ks"]` |

`crit` matters ([RFC 7515 §4.1.11](https://www.rfc-editor.org/rfc/rfc7515#section-4.1.11)). One signature of a
General JSON object can be cut out and re-presented as an ordinary compact JWS. A generic library that does not
understand `tg_profile` must then reject it instead of accepting an ES256-only token. `jwk`, `jku`, `x5u`,
`x5c` and any other header are rejected.

### 2.2 Exact signed bytes

For each signature `i`:

```
signing_input_i = ASCII( protected_i || "." || payload )
```

where `protected_i` and `payload` are the base64url strings **as transmitted**. A verifier never re-serialises
JSON to check a signature, so no canonical JSON is needed. Each signature covers its own header and the same
payload.

| Algorithm | Computation | Signature bytes |
|---|---|---|
| `ES256` | ECDSA P-256 over SHA-256 of the input ([RFC 7518 §3.4](https://www.rfc-editor.org/rfc/rfc7518#section-3.4)) | 64, `R‖S`, not DER |
| `ML-DSA-65` | Pure ML-DSA ([FIPS 204](https://doi.org/10.6028/NIST.FIPS.204)), **empty context**, not HashML-DSA ([RFC 9964](https://www.rfc-editor.org/rfc/rfc9964)) | 3 309 |

### 2.3 Why two signatures in one JWS

| Option | Verdict |
|---|---|
| **General JSON with two signatures** (chosen) | Published standards only (RFC 7515, RFC 9964). "Both must verify" is our verifier rule; RFC 7515 leaves that choice to the application. |
| A single composite algorithm | Cleaner, but [draft-ietf-jose-pq-composite-sigs](https://datatracker.ietf.org/doc/draft-ietf-jose-pq-composite-sigs/) (rev. 07) is not an RFC. Move to it in a new profile if it is published. |
| Nested JWS (sign the signed token) | Doubles encoding of a large signature. |
| Our own compact format | No reason to invent one. |
| ML-DSA only | Drops the mature algorithm while ML-DSA implementations are young. |

`ES256` rather than `Ed25519` ([RFC 9864](https://www.rfc-editor.org/rfc/rfc9864)) for wider library and
key-service support. That support comparison is a judgement, not a measured survey.

## 3. Claims

| Claim | Meaning |
|---|---|
| `iss` | TelcoGuard deployment URL. Mock and production use different issuers **and** keys. |
| `aud` | One registered relying service. A string, never an array. |
| `tid` | Tenant. |
| `sub` | `psub_` + 128 random bits, stored per (tenant, number, audience). Not derived from the number. It means "same number as before", **not** the same person: numbers are reassigned. |
| `jti` | 128 random bits made by TelcoGuard. |
| `nonce` | Fresh value from the relying service, given when it asks for evidence. |
| `iat`, `exp` | Seconds since the epoch. `iat` is the moment of signing. `exp - iat <= 120`. |
| `env` | `production` only if every check came from a production source; otherwise `mock`. |
| `purpose` | `signup`, `login`, `transaction`, `account_recovery`, `number_change` |
| `verification_id`, `txn_id`, `txn_digest` | The one verification and the one pending action. |
| `method` | `number_verification`, `sms_otp`, `voice_otp` |
| `possession` | Always `verified`. |
| `possession_check` | `source`, `environment`, `observed_at`, and for codes `code_checked_by` (`telcoguard` or `provider`). |
| `signals` | `sim_swap` and `network_number_mismatch`, each with `state` and, as the API schema requires, `reason`, `source`, `environment`, `observed_at`, `window_hours`. |
| `decision` | Always `allow`. |
| `decision_source` | `policy` or `manual_review`. The operator is never named. |
| `decision_reasons` | Why, including signals that were unavailable or not checked but not required. |
| `policy_version` | Tenant policy used. |
| `crypto_profile` | `tg-hybrid-1` |

No phone number, masked number, IP address, operator or reason text is ever a claim.

A SIM-swap `not_detected` means only: this source reported no swap within `window_hours` before `observed_at`.
`unavailable` with `insufficient_history` means the source held less history than asked.

### 3.1 Transaction binding

`txn_digest = BASE64URL(SHA-256(canonical_bytes))`. TelcoGuard treats it as opaque; the initiating and relying
services must build the same bytes. Canonical form, UTF-8, every line ending in `\n`, no line containing `\n`
or `\r`:

```
tg-txn-v1
<txn_id>
<purpose>
<further lines defined by the application, fixed order per purpose>
```

For a payment the further lines are amount in minor units (decimal, no sign or leading zeros), ISO 4217
currency, payee reference. The example file `docs/examples/evidence-example-transaction.txt` gives
`8PSUMdbQeCkW8sN99blio83e6b4H0yAP_PqD7QFP9b8`. Put everything whose change should void the approval into the
digest, and keep low-entropy personal data out of it: anyone holding the token can test guesses against it.

## 4. Verification steps

A relying service verifies offline with published keys, or calls `POST /v1/evidence/verify`. Either way, in this
order, stopping at the first failure in steps 1 to 6:

1. **Size and form.** At most 16 KiB; the payload at most 4096 characters, a header 512, a signature 4412; exactly the members in section 2, none repeated; two signatures; and each of
   the five values (the payload, both headers, both signatures) is non-empty base64url without padding: no
   character outside `A-Z a-z 0-9 - _` (line breaks and spaces included), and the unused bits of the last
   character zero. Else `malformed`. All of this comes before any signature work. Online verify answers a fault
   inside a JSON object given as `evidence` with `200` and `reasons: [malformed]`; a fault in the request around
   it (a bad or repeated member of the request, `evidence` missing or not an object) is `400 invalid_request`, as
   is a request body over 64 KiB.
2. **Headers.** Decode both. Only the members in 2.1, with exactly those values. `tg_profile` is in the
   verifier's own allow-list, else `unknown_crypto_profile`. Both carry the same `tg_ks`. The two `alg` values
   are `{ES256, ML-DSA-65}`, else `signature_set_invalid`.
   The faults of this step and step 2, and their reasons:

   | Fault | Reason |
   |---|---|
   | A signature removed or added; a value empty or not base64url as above | `malformed` (step 1) |
   | A header that is not a JSON object, or repeats a member | `malformed` |
   | `tg_profile` a string other than `tg-hybrid-1` (looked at before the other members) | `unknown_crypto_profile` |
   | `tg_profile` missing or not a string; an unknown member; a member of the wrong type; `typ` other than `tg-evidence+jws`; `tg_ks` missing or empty; `crit` other than `["tg_profile","tg_ks"]` | `malformed` |
   | The headers name different `tg_ks`; the `alg` values are not one `ES256` and one `ML-DSA-65` (a repeated signature, a changed or missing `alg`) | `signature_set_invalid` |
   | `kid` missing or not the one the key set names (step 3) | `unknown_key` |

   The first header is examined completely before the second.

3. **Keys.** Look up `tg_ks` in the cached set from the **configured** issuer. Its `es256_kid` and
   `mldsa65_kid` must equal the two headers' `kid`s. The algorithm comes from the key, and must equal `alg`.
   Else `unknown_key`.
4. **Key status.** `active` or `retired`, not `revoked` or `next`. Else `key_revoked` or `unknown_key`. The
   status information is at most 60 s old; if it is older and cannot be refreshed, the check is not completed,
   which is neither a pass nor a refusal (§4.3). The key set's `not_before`..`not_after` window needs `iat`, so it is
   checked after step 6, once the payload is decoded; outside it: `unknown_key`.
5. **Both signatures** over their exact signing inputs. Else `signature_invalid`.
6. **Decode the payload** and check it against the `EvidenceClaims` schema, rejecting unknown claims. Else
   `malformed` (with `signature_status: valid`): not a JSON object, a repeated or unknown member at any depth, a
   member of the wrong type, a required claim missing, `possession`, `decision`, `decision_source` or
   value outside a pattern, enum or bound of the schema, or `exp - iat` over 120 or not positive. TelcoGuard also
   requires `txn_id` and `txn_digest` to be non-empty and `txn_digest` to be base64url.
7. **Context**, each compared with the verifier's own trusted state, never with values read from the token:
   `iss`, `tid`, `aud`, `purpose`, `txn_id` and `txn_digest` (recomputed from the pending action), `nonce`.
   A relying service gets its issuer and tenant id out of band when it is onboarded, and never takes them from a
   token or from the key document. It should also compare `verification_id` with the one stored with its pending
   action: a recommended extra check of its own, since online verify takes no such input.
8. **Environment.** The verifier has a configured list of accepted environments, the same list it sends to
   online verify as `accepted_environments`. The top-level `env`, `possession_check.environment` and the
   `environment` of each signal that has one must all be in it, else `environment_not_accepted`. A production
   verifier's list is only `production`, so mock evidence is rejected. A mock-mode verifier's list is only
   `mock`, so production evidence, and mixed evidence with a nested `production` value, is rejected.
9. **Time.** `exp - iat <= 120`; `iat <= now + 10 s`; `now < exp + 10 s`.
10. **Policy.** `possession == verified` and `decision == allow`; apply any stricter local rule, for example
    refusing `decision_source: manual_review` or requiring a signal to be `not_detected`. A valid signature is
    not an approval.
11. **Consume.** In **one database transaction with the business action**, mark the pending `nonce` used
    (`UPDATE ... WHERE nonce = $1 AND used_at IS NULL`, exactly one row) and record `jti`. If zero rows, do
    nothing.

### 4.1 Clock skew

Verifiers synchronise with NTP and allow 10 s in each direction, so a token can be accepted up to 130 s after
signing. TelcoGuard's online endpoint uses its own clock and allows none. A verifier never starts a new timer
when it receives a token.

### 4.2 Single use and replay

| Layer | Rule |
|---|---|
| Relying service (required) | Issues the nonce, stores it against one pending action, consumes it atomically with that action. A new evidence request gets a new nonce and the old one is discarded. |
| TelcoGuard online verify (backstop) | Records `jti` on first success; later calls answer `replayed`. A newer issue makes older tokens `superseded`; `block-evidence` or a later SIM swap detection makes them `evidence_blocked`. |
| Lifetime | At most 120 s. |

Offline verifiers cannot see consumption, supersession or blocking by TelcoGuard. Their protection is the nonce
and the short life. A service that must honour blocking uses the online endpoint.

| Guarantee | Offline check | Online verify |
|---|---|---|
| Both signatures, profile, issuer, tenant, audience, purpose, transaction, nonce, environment, expiry | yes | yes |
| Token not replaced by a newer one (`superseded`) | **no** | yes |
| Not blocked by an operator or a later SIM swap detection (`evidence_blocked`) | **no** | yes |
| `jti` used once across all of a relying service's systems | only its own records | yes |
| Works while TelcoGuard's API or database is down | yes, while key status is under 60 s old | no: do not act |

A service that checks offline only can act on a blocked or superseded token for up to 130 s. Online
consumption and the business action are not one transaction: if the action fails after a successful online
verify, that token is spent and no further evidence is issued for the verification, so the person verifies
again. Blocking and consumption are ordered: whichever commits first wins, and a block after consumption
reports `already_consumed: true`.

### 4.3 When a relying service uses both checks

1. The offline check comes first. Online verify is called only after it has passed.
2. **A definite refusal offline** (malformed, unknown profile, wrong signature set, unknown or revoked key after a
   fresh fetch (§6), wrong signature, any binding or environment mismatch, issued in the future, expired): stop,
   do not call online verify, do nothing with the evidence. The online call can use up evidence that will never
   be acted on, and its answer could not change the outcome.
3. **An offline check that could not be completed** (key document unreachable, or key status older than 60 s and
   not refreshable): this is no answer, neither pass nor refusal. Do not call online verify and do not act. Retry
   the key fetch a few times while the evidence is still valid. After that, keep the action pending and ask for
   new evidence later, within the limit of issues and `collect_by`. Verify consumes the evidence, and if the keys
   stay away the action could still not go ahead.
4. **Offline passed, online gives no answer:** do not act. The evidence may have been consumed, so request new
   evidence; if it was consumed, that request answers `409 evidence_not_available` and the person verifies again.
5. A service that by choice uses only online verify makes no offline check, and rules 1 to 3 do not apply to it.

## 5. Downgrade prevention

- The verifier's allow-list of profiles is local configuration. A token cannot choose what is acceptable.
- A profile fixes both algorithms. There is no negotiation and no "either signature" mode.
- Removing a signature or adding one fails in step 1 (`malformed`). Repeating one in place of the other, or
  changing an `alg`, fails in step 2 (`signature_set_invalid`).
- A new algorithm pair is a new profile name. Verifiers add it, issuers switch, then verifiers remove the old one.
- Keys are bound to one algorithm, one profile, one environment and this one function.

## 6. Keys: publication, rotation, revocation

Published at `/.well-known/telcoguard/jwks.json`: a JWK Set (RFC 7517), ML-DSA keys as `kty: AKP` (RFC 9964),
plus `tg_key_sets`.

| State | Meaning |
|---|---|
| `next` | Published at least 24 h before first use, so caches and pinned configurations can learn it. |
| `active` | Signs. One active set per environment. |
| `retired` | No longer signs; stays published at least 30 days. |
| `revoked` | Verifiers reject everything signed by it. Stays listed. |

- Rotate both keys of a set together, every 90 days (proposed), and immediately on suspicion.
- Verifiers cache at most 60 s. If status is older than that and cannot be refreshed, do not act (§4.3). So revocation
  reaches every verifier within 60 s, including during an outage of the key endpoint; the price is that the key
  endpoint's availability limits verification. It should therefore be served as static content apart from the
  API (architecture §7), never cached anywhere for more than 60 s.
- On an unknown `tg_ks` or `kid`, fetch the document once more before calling it `unknown_key`; make at most one
  such fetch per 10 s, and a document fetched within those 10 s counts as that fetch.
- The signer is the only workload that can use the private keys. Production keys must be non-exportable. Whether
  an available key service or HSM can hold ML-DSA-65 keys this way was **not verified**; until one is chosen,
  production signing is blocked. Mock deployments use file keys.
- The key document is authenticated only by the TLS certificate of the issuer. A verifier that needs more pins
  the key-set fingerprints it receives out of band.

## 7. Size

Measured on the example, compact JSON:

| Part | Bytes |
|---|---|
| Claims JSON | 961 |
| `payload` (base64url) | 1 282 |
| Protected headers | 195 + 200 |
| `ES256` signature | 86 |
| `ML-DSA-65` signature | 4 412 |
| **Whole token** | **6 268** |
| Published key set (one pair) | 3 069 |

The token is too big for a cookie and close to common header limits. Carry it only in request and response
bodies; never in URLs, headers, cookies or logs. An ES256-only token would be about 1.6 kB.

## 8. Example

A test vector, **mock environment, not for any production trust**:

- `docs/examples/evidence-example.json` (token)
- `docs/examples/evidence-example-jwks.json` (public keys; the private keys were discarded)
- `docs/examples/evidence-example-claims.json` (decoded payload, formatted)
- `docs/examples/evidence-example-transaction.txt` (bytes behind `txn_digest`)

Its `iat` is 1798365660 (2026-12-27T10:01:00Z), so it has long expired: use a fixed clock in tests.

How it was checked, on 2026-12-27, outside this repository: both signatures were made with OpenSSL 4.0.3 and
verified with Go 1.27.5 standard library (`crypto/ecdsa`, `crypto/mldsa` with nil options); changing one byte of
the payload made both fail. The three JSON files validate against the schemas in the OpenAPI file. This shows
that two independent implementations agree on the signed bytes. It is **not** a test of a TelcoGuard verifier,
which does not exist.

Any second implementation (for example in Rust or TypeScript) must pass a shared, versioned set of such vectors
with expected accept or reject results: altered payload, missing signature, wrong audience or transaction,
unknown or revoked key, expired, unknown profile, mock under production.

## 9. Transport

TLS 1.3 with the hybrid group `X25519MLKEM768` ([RFC 10024](https://www.rfc-editor.org/rfc/rfc10024)) wherever
both ends support it. Go's `crypto/tls` enables it by default since 1.24 when `CurvePreferences` is unset
([Go 1.24 notes](https://go.dev/doc/go1.24)). It applies to one connection at a time: if a load balancer or proxy
ends TLS, the protection is whatever that component negotiates, and provider links are whatever the provider
offers. Log the negotiated group and test it at the real termination point. Certificates remain classical.

## 10. Library choice (provisional)

Another investigation owns this choice; treat it as provisional.

| Item | Current assumption | Status |
|---|---|---|
| Signing and verification | Go standard library, toolchain 1.27.5 or a later patch: [`crypto/mldsa`](https://pkg.go.dev/crypto/mldsa) (added in [1.27](https://go.dev/doc/go1.27)), `crypto/ecdsa` | API and interoperability checked as in section 8 |
| JWS envelope | Small TelcoGuard code over the standard library; no third-party JOSE library was found or checked for RFC 9964 | Exception to "use a maintained library" for the envelope only; covered by the vectors |
| Rust | Not used for signing or verification, so there is one implementation | |
| FIPS | TelcoGuard claims **no** FIPS validation or certification. The investigation reports a CMVP certificate for a Go cryptographic module; it was not checked here and would not certify TelcoGuard. | Unverified |
