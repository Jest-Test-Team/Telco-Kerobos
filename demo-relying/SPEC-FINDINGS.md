# Specification findings from the demo relying service

Method: the service was built from `docs/architecture.md` 4.4, `docs/evidence-token.md` and
`docs/api/openapi.yaml` at e75b86c, without reading `services/`, and committed (0726957). It was then run against
the TelcoGuard of the same commit with simulated providers, on its own ports and database, on 2026-12-27. After
a difference was observed, one search of `services/internal/evidence` was made to find its cause (finding 1).

## Where the service differs from the specification

| # | Document | What was done | What was observed |
|---|---|---|---|
| 1 | evidence-token §2 and §4 step 1; openapi `Evidence.signatures[].signature` pattern | A line break was put inside the ES256 signature of a genuine token and sent to online verify. | **Online verify answered `valid: true` and consumed the token.** The offline check answered `malformed`, so nothing was paid. Cause: `services/internal/evidence/evidence.go:253` decodes with Go's `RawURLEncoding.Strict()`, which still skips CR and LF. The signed bytes are unchanged and `jti` is still single-use, so no way to pay twice or alter claims was found; the form check the contract states is not made. |
| 2 | evidence-token §2 ("without padding"), §4 step 1 | A signature was padded with `==`; separately, its unused trailing bits were set. | Online: `signature_invalid` for both. The steps give `malformed`. Refused either way. |
| 3 | evidence-token §2 (duplicates rejected), §4 step 1; openapi verify | The token had a duplicate `payload` member. | Online: HTTP `400 invalid_request`, not `200` with `reasons: [malformed]`. The relying service takes this as no answer and does not act. |

## Where the specification is unclear or incomplete

| # | Document | Point | What was done | What was observed |
|---|---|---|---|---|
| 4 | evidence-token §4 step 1 and §5 | §5 says removing or adding a signature fails in step 2; step 1 already requires two signatures (`malformed`). | Used `malformed` at step 1. | The service also answers `malformed`; a repeated signature gives `signature_set_invalid`. |
| 5 | evidence-token §4 steps 2 and 6 | No reason code is given for a wrong `typ` or `crit`, an extra header, headers naming different `tg_ks`, or a payload that fails the schema. | `signature_set_invalid` for differing `tg_ks` and a bad `alg`, otherwise `malformed`. | Online verify agreed on every header case tried. Payload schema failures were not tried online. |
| 6 | evidence-token §4 step 4 | It needs `iat`, but the payload is only decoded at step 6, after the signatures. | Checked key status at step 4 and the `not_before`..`not_after` window after step 6. | Not tried (needs evidence signed with TelcoGuard's key). |
| 7 | evidence-token §4 step 7 | `verification_id` is not among the values compared, and verify takes no such input. | Added it as this service's own stricter rule (step 10). | Online verify cannot check it. |
| 8 | evidence-token §4 step 7; architecture 4.4 | A verifier must compare `iss` and `tid` with its own state, but no document says how a relying service learns its tenant id or issuer. | Both are settings, given out of band. | The tenant id is in `demo-keys.json`; the issuer is in `services/config/demo.yaml`. |
| 9 | openapi `VerificationResult` | The result carries no transaction id or digest, so a relying service cannot tell that a verification belongs to its pending action before acting on the status (dropping it on `denied`). | Acts on the status after checking audience and purpose; relies on evidence issue and both checks before paying. | Issue for another payment's verification: `422 transaction_mismatch`. |
| 10 | openapi issue evidence; architecture 4.4 outcome table | "At most 3 per verification" names no error code, and neither does issue after consumption; the table covers neither. | Any other issue error: nothing paid, action left pending, so a new verification can be used for it. | Both answer `409 evidence_not_available`. |
| 11 | architecture 4.4 diagram | It does not say whether online verify is called when the offline check has already failed; the task asks for both results. | Always called while the payment is pending. | A token the offline check refuses can therefore be consumed online (finding 1). The person can get new evidence, up to the limit of 3. |
| 12 | architecture 4.4 outcome table | "Issue answers 503: retries the same request until `collect_by`" can be 30 minutes, too long for one request. | Three tries, one second apart, never past `collect_by`; `finish` can be called again (with a new nonce). | Tested only with the stand-in: a `503` could not be caused in the real service from outside. |
| 13 | architecture 4.4 (a key with `results:read`, `evidence:issue`, `evidence:verify`; the web app has a separate one) | `demo-seed` makes no such key, only `full` and `no-results`, and the root `README.md` gives `full` to the web app. | Used `full` for the tests and both roles of the walkthrough. | The separation of the two keys is not demonstrated. |

## Matched the specification

Observed on the real service: both signatures and the protected headers as described; a valid token accepted
once, then `replayed`; `superseded` after a second issue; `evidence_blocked` after a later SIM swap detection for
the number (the result then shows `evidence.state: blocked` while `status` stays `verified`);
`nonce_mismatch`, `transaction_mismatch`, `audience_mismatch`, `purpose_mismatch`, `environment_not_accepted`
(when `accepted_environments` is omitted), `unknown_crypto_profile`, `unknown_key`, `signature_invalid`;
`403` for an audience the key is not bound to; `exp - iat` = 120; online `expired` 2 s after `exp` while the
offline check still accepts it within the 10 s skew, then refuses it 11 s after; the key document with
`Cache-Control: public, max-age=60`.

## Not tried against the real service

Revoked, retired, next or unknown key sets published by TelcoGuard; key endpoint outage; claim schema
violations, a wrong issuer or tenant inside a signed token, and production evidence (these need evidence signed
with TelcoGuard's key, which these tests do not do, or a production build); operator `block-evidence` (not built); issue answering `503`;
`observations_stale` and `transaction_expired`.
