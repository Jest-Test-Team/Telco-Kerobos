# TelcoGuard phase 1 screens: report (2026-12-27)

Branch `killinger-dev/telcoguard-phase1-web`, starting from `cca6bae`. Nothing is pushed. No file outside `web/`
changed, and no history from `killinger-dev/telcoguard-v1-design`.

**The flow has run against the real phase 1 service (`9c0a558`) and against the stand-in.** Against the real
service 45 of 49 screen tests pass; the 4 failures are rate limits that the service says it has not built.

## Commits

`git log --oneline cca6bae..HEAD` lists them: app setup, server routes and stand-in, screens, contract and server
tests, Playwright tests, one stand-in fix, the real-service run and its isolation fix, README, two Next.js
settings, and this report.

## Test runs

| Command | Against | Result |
|---|---|---|
| `pnpm test` (typecheck, unit, build, Playwright) | stand-in | passed: typecheck clean, 68 unit and contract tests, 171 Playwright tests |
| `vitest run -c vitest.real.config.ts` | service `9c0a558` | 20 passed |
| `playwright test -c playwright.real.config.ts` | service `9c0a558` | **45 passed, 4 failed** |

`pnpm test:real` chains the last two; I ran them separately. The real run came before the last change to
`next.config.ts` (it only stops Next writing `AGENTS.md`); `pnpm test` ran after it.

Failures, kept as they are:

| Test (both languages) | What happened | Contract (`docs/api/openapi.yaml`, "Rate limits") |
|---|---|---|
| a third send within the hour from one session is refused | 3rd `POST /v1/verifications/{id}/code` `{"channel":"sms"}`, same `session_binding`: `200`, new code | `source` row: share of a number's sends per `session_binding`, 2 per hour, so `429 rate_limited` |
| too many starts from one address | 11th `POST /v1/verifications` with one `end_user_ip` inside 10 minutes: `201` | `ip` row: 10 starts per 10 minutes, so `429` |

`services/README.md` at `9c0a558`, "Not in this build", lists source and address rate limits as not built.

The service also returns every field the screens use (`code.*`, `completed_at`, `restart_available_at`,
`expired_reason`). Nothing a screen needs is missing. The 20 direct answers matched the contract's schemas.

## Draft states and their tests

`E` = `tests/e2e`, run in English and Traditional Chinese against the stand-in. `R` = run against the real
service, in both languages. Every listed screen state is checked with axe (WCAG 2.2 AA) and for the simulated
notice, except where only behaviour is asserted.

| State | E | R |
|---|---|---|
| S1 default form | pass | pass |
| S1 invalid number | pass | pass |
| S1 unsupported type | pass | not run (needs a number outside the allowed range) |
| S1 submitting | pass (S2 replaces the form; one submit only) | not run |
| S1 rate limited, every `limit_scope` wording, button returns | pass | **fail** (limit not built) |
| S1 service unavailable, internal error, offline, 10 s no answer | pass | not run |
| S2 checking, slow, different number, connection lost, reload, `idempotency_in_progress` | pass | not run |
| S2 `checking_network` (reserved) | pass | cannot occur |
| S2 to verified | pass | pass |
| S2 to S3: not confirmed, unavailable, unsupported connection | pass | pass |
| S2 to result with no code allowed | pass | pass for denied only |
| S3 ready, three reasons; only buttons in `next_actions` | pass | pass for the reasons |
| S3 sending | pass | not run |
| S3 codes paused | pass | pass (real cooldown after wrong codes) |
| S3 no provider for text / call | pass | pass |
| S3 service unavailable, lost connection, code no longer allowed | pass | not run |
| S4 text, call | pass | pass |
| S4 delivery unknown, nothing in inbox | pass | pass |
| S4 inbox message, replaced code | pass | pass |
| S4 inbox failed to load, older than 10 minutes | pass | not run |
| S4 incomplete code, submitting | pass | not run |
| S4 wrong code, attempts run out | pass | pass |
| S4 expired code, resent | pass | pass |
| S4 outcome unknown | pass | refused by the service (`400`) until later |
| S4 codes paused with attempts left | pass | not run (scenario refused with `400`) |
| S4 rate limited on resend or submit | pass | **fail** for the session's share of sends |
| S4 no resends left | pass | not asserted |
| S4 service unavailable on submit, provider unavailable on resend | pass | not run |
| S4 verification expired; reload keeps the step | pass | expiry pass |
| S5 verified | pass | pass |
| S5 waiting for review | pass | pass |
| S5 approved; rejected by an operator | pass | not run (operator routes answer `501`) |
| S5 closed by a later SIM swap | pass | pass |
| S5 waiting, cannot refresh; 30 s polling; hidden page; `Retry-After`; 5 minute notice | pass | not run |
| S5 denied by policy, SIM swap at start | pass | pass |
| S5 failed, with the pause time | pass | pass |
| S5 review ran out, verification timed out | pass | pass |
| S5 unavailable, review queue full | pass | pass (5th waiting case of one session) |
| S5 not found, session ended | pass | pass |

Also covered against the stand-in: keyboard only from number to result, focus on each new step, 320px width and
44px targets, reduced motion, language switch keeping the step, first visit following the browser language, the
API key, full number and risk signals never reaching the browser (with a service that sends extra fields), the
inbox refused to another session, other origins refused, a non-mock service refused, and a configured service
that is down showing the error. The real run repeats the key, number, signal and other-session checks.

## Draft against contract

The contract changes from `f91b3ab` to `8400b51` are mostly server rules and change no screen.

| Draft | Contract | What I built |
|---|---|---|
| Queue full at 20 waiting | Also 4 per initiator, 4 per session, 10 per address | Same neutral screen |
| Unavailable: "Try again later" | Queue full gives no retry time; the person may start again at once | Draft wording plus Start again |
| S4: the server adds `end_user_ip` to a resend | The send body allows only `channel` and `locale` | Contract |
| "Demo" banner when `provider_mode` is `mock` | `provider_mode` may be `production` | Banner always (task); any other mode is refused as an error |
| S4 "No resends left" after 3 sends | See the contract problem below | Follows `next_actions` |

**Contract problem to decide:** "Rate limits" gives one `session_binding` a share of 2 sends per hour for a
number, while `number` allows 3 per verification and `sendCode` says all send actions disappear after 3. Every
send of a verification comes from its one session, and it lives 15 minutes, so with default limits the third send
and `send_limit_reached` can never happen. I did not work around it. The stand-in does not model the share, and
the service does not enforce it yet.

## Where the screens differ from the draft

- The form gives way to S2 as soon as Continue is pressed, so there is no busy button on S1.
- Country defaults to the United Kingdom and the example number is `07700 900123`, a fictional number from the
  contract, not a Taiwan one.
- Rate limit wording follows the draft's waiting rule (clock time from 2 minutes up), not its "4:59" example.
- The banner also says all providers are simulated.
- "Use a different number" forgets the verification in this browser; the API has no cancel.
- Wording I added beyond the draft (load failures, "no more codes", scenario names and others) needs review, and
  all Traditional Chinese needs a native reader.

## Before this is used by anyone else

- Behind a reverse proxy set `TELCOGUARD_CLIENT_IP_HEADER`. Without it every person is `127.0.0.1` and will share
  the address limits once the service enforces them.
- Run one copy of the web app: unanswered starts are held in memory, with the number, for up to 15 minutes.
- The simulated operator picks the SIM swap answer from the last three digits (`200` to `699` are not clean), as
  `services/README.md` documents. A demo user who types such a number gets a review or a refusal.
- No evidence is requested after success: that needs the relying service (phase 1R).

## Not tested

Safari, Firefox and real phones; a manual screen reader pass; browser zoom (only the 320px width); a real
reverse proxy; a restart of the web server during a start; waits that run into the next day; reading the key from
`demo-keys.json` (it is passed as `TELCOGUARD_API_KEY`); the old `sms_otp`-only SIM swap fault, because the app
always offers all three methods.
