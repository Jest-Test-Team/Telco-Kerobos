# Specification findings from the demo relying service

Method: the service was first built from `docs/architecture.md` 4.4, `docs/evidence-token.md` and
`docs/api/openapi.yaml` at e75b86c, without reading `services/`, and committed (0726957). It was run against the
TelcoGuard of that commit on 2026-12-27, which gave the findings below. The phase 2 branch then answered them.
The service now follows those answers and was run again the same day against TelcoGuard at **ab96b91** (which
contains 4fa89a2 and f64200b) with simulated providers, on its own ports and database. Finding 14 came later; the
runs since then are against f08db71.

Document section numbers below are those of ab96b91 and f08db71.

## Differences between the service and the specification

**None observed at ab96b91.** The three found at e75b86c:

| # | What e75b86c did | At ab96b91 |
|---|---|---|
| 1 | Online verify answered `valid: true` and consumed a token with a line break inside a signature. | Fixed: `200 malformed`, and nothing is used up. |
| 2 | Padding and non-zero unused bits answered `signature_invalid`, not `malformed`. | Fixed: `200 malformed`. |
| 3 | A duplicate member inside the token answered `400 invalid_request`. | Fixed: `200 malformed`. `400` is kept for faults outside `evidence`, or `evidence` missing or not an object. |

## Unclear or incomplete points, and how they were settled

| # | Point found | Settled by | What this service does |
|---|---|---|---|
| 4 | Whether a removed signature fails in step 1 or 2. | evidence-token §5: step 1, `malformed`; a repeated one, step 2, `signature_set_invalid`. | The same. |
| 5 | No reason code for several header and payload faults. | evidence-token §4 (table and step 6). | The same. A missing `kid` is now `unknown_key`, a missing `alg` `signature_set_invalid`, and the profile is looked at first. |
| 6 | Step 4 needs `iat` before the payload is decoded. | evidence-token §4 step 4: the window is checked after step 6. | The same. Not testable against the service (needs its signing key). |
| 7 | `verification_id` is not compared. | evidence-token §4 step 7: a recommended check of the relying service's own. | Compared at step 10. |
| 8 | How a relying service learns its issuer and tenant id. | evidence-token §4 step 7: out of band at onboarding. | Settings. |
| 9 | A result does not say which transaction it belongs to. | architecture 4.4: the `verification_id` is stored with the pending action when the verification is created, and no other is accepted; no field is added. | `POST /payments/{txn_id}/verification`, stored once; `finish` accepts no other. Issue also answers `422 transaction_mismatch`. |
| 10 | No outcome given for a fourth issue, or one after consumption. | architecture 4.4 table: drop and start again. | On `409 evidence_not_available` the payment is dropped. |
| 11 | Whether online verify is called when the offline check has not passed. | evidence-token §4.3 and architecture 4.4: only after it has passed. | A refusal shows offline `refused` and online `not asked`; keys that cannot be obtained show `not completed` and `not asked`, after 3 tries 1 s apart while the evidence is valid; the payment stays pending. |
| 12 | "Retries until `collect_by`" is too long for one request. | architecture 4.4 table: a few quick tries, then the caller comes back. | Three tries 1 s apart. A `503` could not be caused in the real service, so this is tested only with the stand-in. |
| 13 | No key for just the relying service. | `demo-seed` (f64200b) makes `relying` and `web`. | The tests and walkthrough use them. |

| 14 | A mock-mode verifier's offline check: step 8 said only what a production verifier refuses, and this service accepted production and mixed evidence offline, leaving the refusal to online verify. | evidence-token §4 step 8 (f08db71): one list of accepted environments for both checks. | With the list `["mock"]`, any `production` value is refused offline with `environment_not_accepted` and online verify is not asked. |

## One choice the specification leaves open

evidence-token §6 asks for one more fetch of the keys before calling a `tg_ks` or `kid` unknown. A key set with
status `next`, or one whose validity window does not cover `iat`, is treated the same way here: the document is
fetched again (unless fetched within 10 s) before the evidence is refused. If that fetch fails, the check is not
completed.

## Matched the specification at ab96b91

A valid token accepted once, then `replayed`; `superseded` after a second issue; `evidence_blocked` after a later
SIM swap detection for the number (the result then shows `evidence.state: blocked` while `status` stays
`verified`); `409 evidence_not_available` on a fourth issue and after consumption; the same reason offline and
online for every altered header, shape, encoding, audience, purpose and environment case in
`TestRealDifferential`; `400` for faults in the request around the evidence; `403` for an audience the key is not
bound to; `exp - iat` = 120; online `expired` 2 s after `exp` while the offline check still accepts it within the
10 s skew, then refuses it 11 s after; the key document with `Cache-Control: public, max-age=60`; the `relying`
and `web` keys doing each service's part with no other scope.

## Not tried against the real service

Retired, `next` or really revoked key sets published by TelcoGuard (a revoked status and an outage of the key
document were imitated by the test proxy); payload schema failures, a wrong issuer or tenant inside a signed
token, and production or mixed-environment evidence (these need evidence signed with TelcoGuard's key, which these tests do not do, or
a production build); operator `block-evidence` (not built); issue answering `503`; `observations_stale` and
`transaction_expired`.
