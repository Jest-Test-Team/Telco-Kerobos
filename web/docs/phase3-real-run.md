# Phase 3 dashboard against the real operator service

## Run on the joined branch (2026-12-28)

This section is newer than the rest of the report, which is left as it was.

Commit `4b6f2334668bbfbb912f46bcb1c7afed678ebbbf532031bf8790a6a46f09937b` on `killinger-dev/telcoguard-phase3`:
service, screens and these tests together, with a new database. Loopback ports: Postgres 56435, service 18080,
test sign-in provider 18081, web app 18300, checking pass-through 18302. As before, `velocity_rise_floor` and
`velocity_min_sends` were raised in the throwaway database so that the run does not block itself.

| Run | Passed | Failed | Skipped |
| --- | --- | --- | --- |
| Direct calls, `tests/real/operator.test.ts` | 52 | 0 | 0 |
| `tests/real/contract.test.ts` | 20 | 0 | 0 |
| Browser, `dashboard.spec.ts` and `screens.spec.ts` (`pnpm test:real`) | 143 | 0 | 0 |
| Unit tests (no service) | 159 | 0 | 0 |
| Browser with the fake service (`pnpm test`), repeated whole | 471 | 0 | 0 |

The first `pnpm test` had 470 passed and 1 failed: `results.spec.ts:231` (`en`, "verification timed out") did not
show the heading within 5 seconds. It passed alone in both languages and in the repeated whole run.

`telcoguard audit-verify` agreed afterwards. The service logged one error: the `503` of the decision request that
the "lost answer" test aborts on purpose.

Of the differences listed below:

1. Fixed: a case that needed no review no longer reports a history error.
2. Fixed: such a decision now answers `409`, and the contract says so.
3. Unchanged in the screens. The contract now says that a repeat passes the same checks as a first request.
4. Fixed.

Of the notes on `services/README.md`, 1 to 3 are now covered there, and so is the shared request rate.

## The first run

Run on 2026-12-27. Test task: no screen was changed.

| | |
| --- | --- |
| Service | `d5aeeabc3396e8d08a81857382ed3cbd4777c55373cc439cc6325f02e6a358ad` (not reviewed), a `git archive` copy outside every repository |
| Web (screens) | `669ed40bb40d0a68f8ba594ad71d2f454df326c3d968eacc60e8dca1dbf9bd13` |
| Test code | `6058a348bfd9ac11698c760bbe5064c2cb9a17a4a326104df28463f4ff87ad32` on `killinger-dev/telcoguard-phase3-web-real` (this report is the commit after it) |
| Ports, loopback only | Postgres 56517, service 8517, test sign-in provider 8518, web app 3721, checking pass-through 3723 |
| Contract | `docs/api/openapi.yaml` of the service commit |

## Result

- **One fault, in our screen:** a case that needed no review says its history could not be loaded (difference 1). It has
  a failing test in both languages.
- **No full number, wrong approval or access across tenants was seen.**
- Every answer received from the service matched the contract's schemas, with no undeclared field.

## Counts

| Run | Passed | Failed | Skipped |
| --- | --- | --- | --- |
| Direct calls, `tests/real/operator.test.ts` (no language) | 52 | 0 | 0 |
| `tests/real/contract.test.ts` | 20 | 0 | 0 |
| Browser, `tests/real/dashboard.spec.ts` | 90 | 2 | 0 |
| Browser, `tests/real/screens.spec.ts` | 51 | 0 | 0 |
| Unit tests of the branch (no service) | 144 | 0 | 0 |

The direct calls validated 855 answers. `contract.test.ts` checks against this branch's older copy of the contract.

Per area. A direct test is not per language.

| Area | Direct passed | en passed / failed | zh-Hant-TW passed / failed |
| --- | --- | --- | --- |
| 1 Sign-in | 9 | 15 / 0 | 15 / 0 |
| 2 Queue and list | 3 | 3 / 0 | 3 / 0 |
| 3 Case | 11 | 4 / 1 | 4 / 1 |
| 4 Decisions | 9 | 8 / 0 | 8 / 0 |
| 5 Block evidence | 4 | 4 / 0 | 4 / 0 |
| 6 Idempotency | 7 | 5 / 0 | 5 / 0 |
| 7 Access | 4 | 4 / 0 | 4 / 0 |
| 8 Queue full (`review_queue_full`) | 2 | 1 / 0 | 1 / 0 |
| 9 Contract, 10 privacy | 3 | 1 + 1 / 0 (both languages together) | |
| `screens.spec.ts` | | 25 / 0 | 25 / 0 |

`screens.spec.ts` has one more test without a language (nothing secret reaches the browser), which passed.

## Differences, most severe first

None of these approves anything, shows a full number or crosses tenants.

### 1. A case that needed no review says its history could not be loaded. Our screen is wrong

- **Request:** `GET /v1/operator/verifications/{id}` for a case with `review.state: not_required`.
- **Answer:** `200`; `review` is `{"state":"not_required","allowed_actions":[],"unavailable_reason":…}` with no
  `history`.
- **Contract:** `OperatorVerification.review.history`: "In the single view for every state except `not_required`";
  `OperatorVerificationDetail` requires it only for the other states. The service is right.
- **Our code:** `web/src/components/dashboard/History.tsx` treats a missing list as a failed read, whatever the state.
  The stand-in sends `history: []` for these cases (`src/server/standin/operator.ts`), so the earlier tests passed.
- **The operator sees:** "Decision history ⚠ Couldn't load the decision history, Try again" (`審核紀錄 ⚠ 無法載入審核紀錄
  重試`). Trying again shows the same. The rest of the case is right.
- **Which cases:** every one that never entered review: verified, denied (SIM swap or policy), not queued because
  the queue was full, in progress, expired before review, failed.
- **Failing test:** `dashboard.spec.ts`, "a case that needed no review says so, not that its history could not be
  loaded".

### 2. A decision on a verification that has no review case answers 404. The contract should say what is right

- **Request:** `POST /v1/operator/verifications/{id}/decision`
  `{"decision":"approve","reason":"Customer confirmed by the support desk","review_version":1}`, for a verification
  whose number is not proven (`code_available`, `code_sent`), or one not queued because the queue was full. The same
  for `reject`.
- **Answer:** `404 not_found`, although `GET` of the same id by the same operator is `200`. Nothing changes.
- **Contract:** the decision route's `404` is `not_found`, "including another tenant's identifiers". Its `409` lists
  `review_not_pending` and `possession_not_proven`, and "Manual review" calls the latter "the server's last guard". It
  does not say which answers an id with no case. `409` would fit better; we could not reach
  `possession_not_proven` at all.
- **The operator sees:** nothing. These cases offer no button. Were it to happen, our screen has no message for a
  `404` on a decision and would say "Your decision was not saved. Try again".

### 3. After the 5 minutes, our screen cannot replay an earlier decision. By design, noted

- **Seen by direct calls:** a repeat with the same key after the sign-in is 5 minutes old is `401 reauth_required`
  (the role and the age of the sign-in are checked before the key). After a fresh sign-in the same key replays: the
  service ties a key to the operator, not to the session.
- **Contract:** `decideReview`: "After an unknown outcome, repeat with the same key to get the original answer." It
  does not say the repeat needs a fresh sign-in.
- **Our code (read, not run through the screen):** `bff.ts` derives the key from the session token, so after signing
  in again the same press sends another key.
- **The operator sees:** no wrong result. A saved decision shows on the case when it is read again, and there is then
  no button to press. An unsaved one is sent afresh.

### 4. The contract's own status line is out of date. The contract is wrong

`info.description` still says the operator endpoints are not built. Nothing on screen.

## What the screens showed, state by state

| State | Status line | Decision panel | Evidence |
| --- | --- | --- | --- |
| Approved | Approved by review | Approved by Test Reviewer A at … | Not requested yet. The service can ask until … |
| Rejected | Rejected by review | Rejected by Test Reviewer A at … | Not issued: rejected by review |
| Closed by SIM swap | Closed: recent SIM swap found | Closed automatically at …: a recent SIM swap was found | Not issued: the verification was not allowed |
| Not decided in time | Not reviewed in time | This case closed at … because no one decided in time. The person can start again | Not issued: the verification was not allowed |
| Verified | Verified | No review was needed | Not requested yet. The service can ask until … |
| SIM swap / denied | Denied | Denied automatically: recent SIM swap. This case can't be approved: the number isn't proven | Not issued: the verification was not allowed |
| Queue full | Not reviewed: queue full | Not reviewed: the queue was full. The person can start again | Not issued: the verification was not allowed |
| In progress | In progress | This case can't be approved: the number isn't proven | Not issued: verification still in progress |
| Expired / failed | Expired / Failed | This case can't be approved: the number isn't proven | Not issued: the verification was not allowed |

The `denied` scenario is a SIM swap detection, so it reads the same as one. zh-Hant-TW showed the matching texts.

## How things were tested

- **Time was not waited for.** A session's `last_seen_at` (15 minutes), `auth_time` (5 minutes) or `ends_at`
  (8 hours) was moved back by SQL in the throwaway database. An expired `state` and an old authentication at the
  provider were made by moving times in `tg.oidc_states`. Case expiry (20 s scenario), verification expiry and
  evidence expiry (120 s) were waited for.
- **Role lowered and account disabled** were set by SQL; no API does it.
- **Cancel at the provider:** the test provider has no cancel button. The test opened the callback with
  `error=access_denied` and the real `state`, as a provider would.
- **Lost request or answer:** a loopback pass-through between the web app and the service (`tests/real/proxy.ts`)
  dropped it. It also validated every answer the screens received. A lost request was then retried with the same
  `Idempotency-Key` and saved once; a lost answer led to the case being read again.
- **Reason rules:** all 41 cases of `docs/examples/review-reasons.json` answered as the file says, on decision and on
  block, and the trimmed text was kept.
- **Two at once:** 8 direct rounds and one screen test per language; always one winner, and the other got
  `review_already_decided` naming them.
- **Privacy:** every test in `dashboard.spec.ts` checked addresses, answers, page text, storage and script-readable cookies for full
  numbers and the session token. The web server, service and provider logs held no number, key or token. The only
  number-shaped text a browser received was the public form's example `07700 900123` inside the built scripts.

## Not run, or the service has no way to produce it

- A gap `no_risk_checks`, or `sim_swap: not_checked`: no scenario makes such a case.
- `409 possession_not_proven`: see difference 2.
- An approval refused for a remembered swap on a still-waiting case: a later detection closes the case first.
- An old `review_version` on a waiting case through the screens: the version changes only when the case leaves the
  queue. Direct call only.
- A history reason withheld or redacted: nothing produces one.
- `409 idempotency_in_progress`, the 24 h life of a key, and that a `5xx` or `429` is not stored: not run.
- A `429` or `503` on an operator route shown on screen (sign-in included): not run against the real service.

## The service's README (`services/README.md`): missing or easy to get wrong

1. **A test run blocks itself.** More than 100 sends in 10 minutes to numbers that differ only in the last four digits
   opens a `destination_velocity` cooldown of an hour, and the whole fictional range is one such group. Sends then
   answer `429`. The README mentions the columns of `tg.tenants`, not that a test run reaches them. This run raised
   `velocity_rise_floor` and `velocity_min_sends` in its throwaway database.
2. **Own ports need a copy of the configuration.** `listen`, `operator_sign_in.issuer` and `redirect_uris` must all
   change, and every command, `migrate` included, must get `--config`. The command block gives it only to `test-idp`
   and `serve`.
3. `redirect_uris` allow only port 3000, and the README does not say how to point the web app at the service
   (`TELCOGUARD_BACKEND=api`, `TELCOGUARD_API_URL`, the `web` key) or that its address must be listed there.
4. `PGPORT` and `TG_PGDATA` are described only in the scripts, and must be the same for start and stop.
5. `.local/` (keys and `demo-keys.json`) is relative to the current directory, not to the configuration file.

For a deployment, not only the README: the service counts callers by TCP peer, so every operator behind the web app
shares one address's request rate.

## Running these tests again

With the service and provider running, a fresh database, and `pnpm build` done:

```sh
export TG_REAL_URL=http://127.0.0.1:<service> TG_REAL_KEYS=<services>/.local/demo-keys.json
export TG_REAL_CONTRACT=<service commit>/docs/api/openapi.yaml
export TG_REAL_DB='postgres://postgres@127.0.0.1:<pg>/telcoguard?sslmode=disable' TG_REAL_PSQL=<psql>
export TG_REAL_REDIRECT=http://127.0.0.1:<web>/api/operator/callback   # listed in the service's configuration
export TG_REAL_WEB_LOG=<a file> TG_TEST_PORTS=<web minus 4>
pnpm exec vitest run -c tests/real/vitest.operator.config.ts
pnpm exec playwright test -c playwright.real.config.ts
```

`examples/review-reasons.json` is read from beside the contract's folder. Without `TG_REAL_CONTRACT`, the Playwright
run holds only the verification screens, as before. The tests change the database: use a throwaway one.
