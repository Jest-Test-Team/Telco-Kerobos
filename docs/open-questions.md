# Open questions for the owner

Only decisions that the owner has to make. None blocks building the demo (P1-P3). Context is in
`docs/real-release.md`.

| # | Question | Recommendation | Needed by |
|---|---|---|---|
| Q1 | In real use, how are manual reviews handled: staffed cover meeting 20 minutes, a longer wait with a second verification, or no review for some purposes? | No review for `transaction`, `account_recovery` and `number_change`; office-hours review for `signup` and `login` with named reviewers. Build the longer wait only if a pilot shows the need | internal pilot |
| Q2 | Is a real release intended, and for which first market and relying product? | Decide one market and one product before any provider work, so legal and provider effort is not spread across two countries | internal pilot |
| Q3 | Which providers to open accounts with, and what may be spent? | One message provider for the chosen market first, with a written quote; no spend or sign-up without your approval. Set the first daily cap at about twice the expected pilot volume | internal pilot |
| Q4 | Which licence? | Decide before anyone outside sees the code. Apache-2.0 if it should be open source (it includes a patent grant); otherwise keep all rights | before sharing |
| Q5 | Are the retention periods in `docs/postgres.md` §9 acceptable? | Accept them as demo values; have a privacy specialist confirm before any real number is stored | internal pilot |
| Q6 | Who operates it: who reviews, who is on call, who can use the kill switch? | Name at least two people for each before a pilot, and use your existing sign-in provider with phishing-resistant sign-in | internal pilot |
| Q7 | Will an alternative to SMS and voice be offered? | Yes, passkeys, before limited release. It needs a contract revision (`step_up` is reserved) | limited release |
| Q8 | Will any assurance level or compliance be claimed? | Claim none until assessed; keep the departures from SP 800-63B-4 stated | before any public material |
| Q9 | Is the remaining guessing and lockout risk acceptable (contract, *Wrong codes*: up to 4.7% a day of one success across 1 000 numbers in elevated mode, before spend caps)? | Accept for the demo. For real use require the network check for high-value purposes and size daily send caps to bound guesses | limited release |
| Q10 | May signing keys be held in software during a pilot? | Only under a separate pilot issuer that no relying party treats as production; managed or hardware keys before limited release | internal pilot |

## Decided (recorded here so they are not reopened)

| Decision | Note |
|---|---|
| v1 has a verification API, many adapters, signed evidence, operator review and Postgres | Rust allowed where needed; v1 uses Go only |
| Simulated providers only; no real messages | Live sending needs a new decision |
| Operators approve and reject reviews; one reviewer in v1 | |
| No approval without proven possession; a detected recent SIM swap is denied and never queued | |
| A review waits at most 20 minutes | Settled for the demo; real use is Q1 |
