# TelcoGuard phase 3 operator dashboard: report (2026-12-27)

Branch `killinger-dev/telcoguard-phase3-web`, starting from `e75b86c`. No file outside `web/` changed.

Everything below ran against the stand-in and its simulated sign-in service: when this was written the operator
endpoints were not built and answered `501`. The phase 3 service answers them now, and the screens have since been
run against it; that run's tests and report are on `killinger-dev/telcoguard-phase3-web-real`. All providers are
simulated.

## Commits

| Commit | Message | By |
|---|---|---|
| `847c5e4` | web: operator server routes, stand-in operator API and simulated sign-in | me |
| `5e8bd32` | update | **not my commit** |
| `7148713` | web: space the back link and use full-width colons in Traditional Chinese | me |
| `d90453d` | web: test a list refused on its first load | me |
| after it | this report only | me |

**`5e8bd32` was made by someone else** while my files were uncommitted. I ran no commit, push or merge command
for it. It holds my screens, browser tests, README section and two server fixes, nothing else. The coordinator
reports that it was pushed and merged into main by pull request 3; it is on `origin/main`. I have not amended,
rebased or reverted it, and I have pushed nothing. Because it happened mid-work, main holds the dashboard
without `7148713` and the commits after it.

## Test runs

Node 24.12.0, pnpm 11.29.1. Full run on `d90453da7d97f6423617dee6230a4f78757d0f02`, the last commit that changes code
or tests, with `TG_WORKERS=2 pnpm test`:

| Step | Result |
|---|---|
| `pnpm typecheck` | clean |
| `pnpm test:unit` | 101 passed (4 files), phase 1's among them |
| `pnpm build` | succeeded |
| `pnpm test:e2e` | 405 passed, 0 failed, 3.6 min: 171 phase 1 (`verify` project), 234 dashboard |

`pnpm test:real` (phase 1 against a running service) was **not run**.

Earlier runs that failed, and why:

| Run | Result | Cause |
|---|---|---|
| Phase 1 baseline, before any change | 170 passed, 1 failed; the same test then failed in both languages when rerun alone at load 79 | `results.spec.ts:95`, see *Phase 1 screens*. It passed in the full run above |
| First dashboard sign-in run | 30 passed, 6 failed | Test mistakes; one app fault (a used sign-in came back in English), fixed |
| First full dashboard run | 213 passed, 5 failed | Test mistakes; one app fault (the simulated sign-in answered `500`, not `404`, to an empty post with a real service configured), fixed |

## States and their tests

Files are in `tests/e2e`. Every test named here runs in English and in Traditional Chinese, and checks the
screen with axe (WCAG 2.2 AA) and for the simulated-providers notice unless it only asserts behaviour.
`signin`, `list`, `case`, `decision`, `safety` stand for `dashboard-<name>.spec.ts`.

### D0. Sign-in

| State | Test (file: name) | en | zh-Hant-TW |
|---|---|---|---|
| Signed out | signin: signed out | pass | pass |
| Signing in | signin: signing in | pass | pass |
| Sign-in failed | signin: sign-in failed | pass | pass |
| Too many attempts | signin: too many attempts | pass | pass |
| Sign-in unavailable (503 and 501) | signin: sign-in unavailable | pass | pass |
| No dashboard access, another account | signin: signed in without dashboard access | pass | pass |
| View only | signin: view only | pass | pass |
| Can review | signin: can review | pass | pass |
| Fresh sign-in needed | signin: a fresh sign-in is needed | pass | pass |
| Old sign-in reused | signin: the provider reused an old sign-in | pass | pass |
| Sign-in too slow or already used | signin: a sign-in that was already used; the sign-in that expired | pass | pass |
| Session ending soon | signin: session ending soon; at the 8-hour limit | pass | pass |
| Session ended while viewing | signin: session ended while viewing | pass | pass |
| Session ended while deciding | signin: session ended while deciding | pass | pass |
| Signed out by choice, Back button | signin: signed out by choice | pass | pass |

### D1. List

| State | Test | en | zh-Hant-TW |
|---|---|---|---|
| Loading; loaded, all | list: loading, then all cases newest first | pass | pass |
| Waiting for review, longest first | list: waiting for review | pass | pass |
| Nothing waiting | list: nothing waiting | pass | pass |
| Queue full | list: queue full | pass | pass |
| Closed by time since loading | list: a case that closed since loading | pass | pass |
| Decided since loading | list: a case decided since loading | pass | pass |
| Empty; filter has no matches | list: empty, then a filter | pass | pass |
| Load failed | list: load failed | pass | pass |
| Refresh failed | list: refresh failed | pass | pass |
| Signed out / not allowed | list: a signed-out or refused read; refused on first load | pass | pass |
| Paging | list: pages forwards and back | pass | pass |
| 30 s refresh, background header, title count, idle sign-out | list: the queue refreshes itself | pass | pass |

### D2. Case, signals, evidence, history

| State | Test | en | zh-Hant-TW |
|---|---|---|---|
| Loading, load failed | case: loading, then a failed load | pass | pass |
| Not found; not allowed; no such page | case: not found; not allowed; an address that is no page | pass | pass |
| Still in progress | case: still in progress | pass | pass |
| Signals: all four states | case: `<state>` and `<state>` (four tests) | pass | pass |
| Earlier SIM swap, own check unanswered | case: an earlier detection denied it | pass | pass |
| No signals returned | case: no signals returned | pass | pass |
| Evidence: the ten rows of the draft | case: evidence: `<kind>` (ten tests) | pass | pass |
| History: undecided; decided | case: waiting; decided: newest first | pass | pass |
| History: rejected, ran out, closed by SIM swap, blocked, reason gone, former operator | case: history: `<kind>` | pass | pass |
| History: never reviewed | case: never needed review | pass | pass |
| History failed to load | case: history failed to load | pass | pass |

### D2. Decision panel

All in `decision`, except where named.

| State | Test | en | zh-Hant-TW |
|---|---|---|---|
| Ready | ready: empty reason | pass | pass |
| Different number listed first | a different reported number | pass | pass |
| Sign-in too old | signin: a fresh sign-in is needed | pass | pass |
| About to be too old; too old while typing | sign-in about to become too old | pass | pass |
| Your own case | your own case | pass | pass |
| Closing soon | closing soon | pass | pass |
| Ran out while open | time runs out | pass | pass |
| Closed by a later SIM swap | closed by a SIM swap found later | pass | pass |
| Reason missing, short, long, personal | a reason that is missing | pass | pass |
| Number not proven (last guard) | number not proven (the server's last guard) | pass | pass |
| Page security check failed | page security check failed | pass | pass |
| Confirming, tick missing, Escape | the confirmation; no signals at all | pass | pass |
| Saving; approved | saving, then approved | pass | pass |
| Rejected | rejected | pass | pass |
| Failed, not saved | failed, not saved | pass | pass |
| Connection lost, outcome unknown | connection lost; outcome unknown (two tests) | pass | pass |
| Queue was full; denied automatically | not in review: (three tests) | pass | pass |
| No permission; removed meanwhile | signin: view only; permission removed meanwhile | pass | pass |
| Already decided by someone else | two people decide at once; approve against reject; reject against approve | pass | pass |
| Results changed; no longer reviewable | results changed; no longer reviewable | pass | pass |
| Service refuses reason or acknowledgement, own case, rate limit, fresh sign-in | the service … (six tests) | pass | pass |

### D2. Block evidence

| State | Test (`decision`) | en | zh-Hant-TW |
|---|---|---|---|
| Available, bad reason, saving, blocked and not used | available, a bad reason | pass | pass |
| Blocked, already used | blocked, but already used | pass | pass |
| Already blocked | already blocked | pass | pass |
| Never approved | never approved | pass | pass |
| Failed; outcome unknown | failed; outcome unknown | pass | pass |
| Fresh sign-in needed | a fresh sign-in is needed to block | pass | pass |
| View only | a view-only operator has no button | pass | pass |

### "Must hold"

| Point | Test (`safety`) |
|---|---|
| No full number on screen, page data, URLs, console or storage, with numbers planted in answers | a full number planted; a full number in place of …; `tests/unit/operator-sanitise.test.ts` |
| Reasons are plain text | reasons are plain text |
| Token server-side; key and session never cross; CSRF and idempotency key sent | the token stays on the server |
| View-only, missing or wrong CSRF, other origin, unproven number, another tenant, named operator | direct requests that skip the screens |
| Unproven has no approve action even if the answer lists one | a waiting case the service never proved |
| `501` from a configured service is an error, with no stand-in | a configured service that answers 501 |
| Simulated sign-in is `404` with a real service | the simulated sign-in does not exist |
| Person waits, operator approves, person sees it (built-in stand-in) | the built-in stand-in |
| Keyboard only; 320 px; language switch; return addresses | keyboard only; fits a 320px screen; switching language; returning addresses |

## Draft against contract

| Draft | Contract | What I built |
|---|---|---|
| D1: count of waiting cases | Also returns `pending_review_limit` | "2 of 20 places in use", and a warning when full |
| "Audit view" (manager) | No audit route | The decision history on each case; no route invented |
| History can fail to load on its own | History is inside the case answer, and left out only when no review was required | If it is missing anywhere else: "Couldn't load the decision history", and no decision or block until it loads |
| "Sign-in took too long or was already used" is separate from "failed" | Both are `401 unauthorized` | "Expired" only when our own `state` cookie does not match; otherwise "failed" |
| Signal: state, time, source | Also `reason`, `window_hours`; `audience`, `method`, `support_reference` on the case | Shown. `policy_version` and `required_approvals` are not |
| Decision panel titled "Your decision" | | "Decision" where there is nothing to decide |

Choices neither document makes:

- Typed text (reasons) holding 6 or more digits or an `@` is withheld in history, even if the service sends it.
- A service answer with a value outside the contract, or a number where none belongs, is refused whole.
- An open case is not polled. A change made elsewhere shows on saving, on reload or at the closing time.
- A `403` on the list or a case is shown in place, not as the D0 "no access" screen.
- Sign-out drops the cookie even if the service cannot be told; that session then lapses after 15 idle minutes.
- A fresh sign-in does not revoke the earlier session; it lapses the same way.

## Contract problems (`docs/api/openapi.yaml`)

| Where | Problem |
|---|---|
| `blockEvidence`, `401` (line 1186) | Description says only `unauthorized`; its example is `reauth_required` |
| `createOperatorSession`, `401` (line 932) | Same mismatch |
| Sign-in outcome table (line 230) | A used or expired `state` cannot be told from a failed check, though the screens word them differently |
| `ReviewReason` (line 1585) | "6 or more digits (ignoring spaces and punctuation)" does not say whether they must be consecutive. I read it as consecutive |
| `OperatorVerification.support_reference` (line 1671) | No pattern or length. I accept at most 40 letters, digits and hyphens, without 7 digits in a row |
| `OperatorVerification.review` (line 1676) | Only `state` is required, so a detail answer may lack `history`, `version` or `expires_at` |
| `getOperatorSession` (line 953) | No `403`, so the answer for an operator disabled mid-session is not stated |
| `decideReview` (lines 1076 and 1133) | A missing reason fits both `400 invalid_request` (schema) and `422 reason_required` |

The code-send limit is untouched, as instructed.

## Phase 1 screens

Not fixed here:

- `src/server/bff.ts`, the `catch` in `handle`, logs `error.message`. For an answer that is not JSON, that message
  quotes part of the body, so a faulty service could put text, including a number, in the server log.
- `tests/e2e/results.spec.ts:95` ("announces five minutes left once") failed in both languages while the machine
  was heavily loaded: its last click can race the page's own refresh.

Changed because the dashboard needs it: `LocaleShell` (wider dashboard pages, their own titles, the language
switch keeps the query); the stand-in (operator data, queue limits of 20 per tenant, 4 per initiator and
session, 10 per address); test port settings and `playwright.config.ts`.

## Not tested

- Phase 1 against the real service (`pnpm test:real`) on this branch.
- In this report's run: the dashboard against the real service. Also not tested: a real OpenID Connect provider, HTTPS, a reverse proxy,
  `TELCOGUARD_PUBLIC_ORIGIN`, and the dashboard with `TELCOGUARD_SECURE_COOKIES=false`.
- True concurrency: the stand-in handles one request at a time, so the two-operator tests show what the screens
  do with one winner, not that a database allows only one.
- Safari, Firefox, real phones, a manual screen reader pass, browser zoom, forced colours.
- A restart or a second copy of the web app: the stand-in's cases and sessions live in one process.
- Sign-out while the service is failing; "Stay signed in" failing; a `429` on reads; a rate limit at the sign-in
  return.
- Wording added beyond the draft, and all Traditional Chinese, needs a native reader.

## Notes for later (2026-12-28)

- The verification screens (`VerifyFlow`, `EnterCode`, `ResultScreen`) still add a stored offset to the device's
  clock, so a clock set back can show a wrong remaining time there.
- After a new sign-in, an earlier saved answer is not replayed, because the idempotency key depends on the session.
