# What a real release needs

v1 is a demonstration: simulated providers, no real messages, nothing paid for. This is the checklist for going
further. It links to the design instead of repeating it. It gives no costs or dates. Legal points marked
**unverified** need a specialist. Decisions for the owner are in `docs/open-questions.md` (Q numbers).

## 1. Manual review in real use (Q1)

The 20-minute limit is decided **for the demo**. In v1 nobody is alerted, and TelcoGuard does not tell the person
the outcome. Three options:

| | (a) Staffed cover meeting 20 minutes | (b) Longer wait, then verify again | (c) No review for some purposes |
|---|---|---|---|
| What happens | As v1, with people on duty | An approval lets the person start again; signals are fresh | The unknown signal ends as `denied` |
| People | One seat around the clock is 168 hours a week, more than four full-time people before leave and sickness. A second seat (peaks, breaks, two-person rule) doubles it. Office-hours cover leaves other cases to expire | Office hours can be enough | None |
| Contract | None required | New review outcome that does not itself give `allow`; longer `review.expires_at`; a way to link the new verification to the approval; longer transaction lifetime | None: policy already has `unknown_outcome: deny` |
| Data | None | An approval grant per tenant, subscriber, purpose and audience, single use, with expiry; never overrides `detected`; longer retention of the case | None |
| Screens | Queue alerts and workload view | "We will tell you" and a way back | The neutral denied screen |
| Telling the person | Only if they keep the page open | **Needed, and v1 has no channel.** TelcoGuard does not keep the number. The tenant notifies its own user, told by polling or by a new signed webhook | Immediate |
| Main risk | Tired or rushed approvals; gaps at night | Stale or lost requests; an approval used by someone else if the link is weak | Genuine people refused while a provider is down |

**Recommendation:** (c) for `transaction`, `account_recovery` and `number_change`; (a) in stated office hours for
`signup` and `login`, if a pilot can name its reviewers. Build (b) only if pilot figures show too many genuine
people lost. Refusal under (c) needs another route for account recovery, which the tenant must provide. The
capacity figure behind the queue cap (about 10 cases per reviewer per 20 minutes) is an unmeasured assumption.

## 2. From demo to production

"Blocks" names the first gate (section 3) that cannot be entered without it: **pilot**, **limited** or
**general**. "Outside" means a party other than the owner and engineering.

| Area | v1 | A real release needs | Why | Blocks | Who |
|---|---|---|---|---|---|
| Provider access, contracts, cost | Stubs | Accounts, agreements, quotes, data-processing terms per provider and country. Taiwan carrier signals: eligibility and tariff for TWCA MID Plus are unknown ([launch notice](https://www.twca.com.tw/news_detail/2a5ffef8-26de-42ee-a16e-cd2172e06166)); Twilio's SIM swap coverage list did not include Taiwan in the investigation (not re-checked) | No real signal without them | pilot | owner, outside |
| Live sending | Impossible by construction | A separate build and configuration, egress rules, price table, spend caps, sender registration per country, kill-switch drill (architecture §8) | Money and abuse | pilot | owner, engineering |
| Network verification sign-in | Fixed mock value | The provider's OpenID Connect redirect or TS.43 token flow; `redirect_url` and `checking_network` are reserved; contract revision and new screens ([CAMARA](https://github.com/camaraproject/NumberVerification/releases/tag/r4.2)) | The real API does not take a number on trust | pilot, if network proof is used | engineering, outside |
| Alternative to SMS and voice; NIST departures | SMS and voice only; cooldowns replace the 100-failure disable | A non-restricted authenticator (for example passkeys), notice to users, a risk assessment and migration plan ([SP 800-63B-4 §3.1.3.3, §3.2.9](https://pages.nist.gov/800-63-4/sp800-63b.html)); decide the §3.2.2 departure | PSTN delivery is restricted. No assurance level can be claimed without this | limited (Q7, Q8) | owner, engineering |
| Signing keys | Files | Non-exportable keys in a managed service or HSM that supports ML-DSA-65 (**unverified** that one fits), rotation on a schedule, emergency revocation drill (evidence §6) | A stolen key forges evidence | limited | engineering, outside |
| Keys and restore mark on several hosts | One directory that every copy on one machine reads (`docs/phase4-design.md` d, f) | A key service or secret store all hosts read, with atomic updates, read-after-write consistency and a stated time for a revocation to reach every host; a restore mark outside the database that all hosts share and can only raise | A host with old files would sign or accept a revoked key, or miss a restore | limited, or earlier with a second host | engineering |
| Clocks across hosts | One machine, one clock | Synchronised clocks with a monitored bound: the send deadline is an absolute time that core and adapter both check (`docs/phase4-design.md` c) | A slow clock lets an adapter send late | limited, or earlier with a second host | engineering |
| Key document hosting | Served locally | Static hosting apart from the API, monitored (architecture §7) | Verification stops without it | limited | engineering |
| Operator sign-in | Test provider | A real OpenID provider with phishing-resistant sign-in and a required `acr`; joiner and leaver process | Operators can approve | pilot | owner, engineering |
| Two-person review | One reviewer | Second approver for sensitive classes, or no review for them (R14 partial) | Insider risk | limited | owner, engineering |
| Privacy and law: Taiwan | No real data | Specialist view on the [Personal Data Protection Act](https://law.moj.gov.tw/ENG/LawClass/LawAll.aspx?pcode=I0050021): notice, basis, retention, cross-border transfer to providers, breach duties, any sector rules. **Unverified, needs a specialist**; the link was not read for this document | Phone numbers and risk results are about people | pilot with real numbers | owner, outside |
| Privacy and law: UK | No real data | Specialist view on [UK GDPR](https://www.legislation.gov.uk/eur/2016/679) and the [Data Protection Act 2018](https://www.legislation.gov.uk/ukpga/2018/12): roles, lawful basis, impact assessment, automated decisions, transfers, and any telecom marketing or messaging rules. **Unverified, needs a specialist**; not read for this document | Automatic denial affects people | pilot with real numbers | owner, outside |
| Retention and rights | Proposed periods (`docs/postgres.md` §9) | Confirmed periods, deletion and access requests, backup expiry | Law and trust | pilot with real numbers | owner, engineering |
| Person's route to challenge | None | A support path for a denial or a wrong approval | Errors happen; there is no undo | limited | owner, engineering |
| Limits and thresholds | Untested values | Tuned from pilot data: cooldowns, elevated mode, queue cap and shares, spend caps; accept or reduce the guessing odds in the contract (Q9) | Lockout of genuine users or lucky guesses | limited | engineering, owner |
| Monitoring and on-call | A list (`docs/postgres.md` §11) | Alerts, runbooks, a named rota, incident and notification procedure | Outages and abuse | pilot | engineering, owner |
| Backup, restore, disaster recovery | Not designed | Point-in-time recovery, encrypted backups, tested restore, stated recovery targets. After a restore, consumed `jti`, cooldowns and spend may roll back: block issue for at least the token lifetime and reconcile spend | Replay and double spend after restore | limited | engineering |
| Load | Unmeasured targets (architecture §12) | Load and soak tests, including the spend lock and limit tables | Proposed design choices are unproven | limited | engineering |
| Remaining build | Gaps listed in `docs/postgres.md` §12 | Every "not run" item tested in CI | Untested paths | pilot | engineering |
| Security review | Design reviews only | Independent review and penetration test, findings closed; the JWS envelope code in scope | Our own envelope and concurrency code | limited | outside, owner |
| ML-DSA maturity | Go 1.27 standard library; one interop check | Patched toolchain policy, shared vectors in CI, a second verifier for partners, a plan if a flaw is found (new profile) | Young implementations; partners may lack support | limited | engineering |
| Audit archive | Product not chosen | A store under another administrator with object lock and reconciliation | Evidence of who decided | pilot | engineering, owner |
| Licence | None chosen | A licence, and a check of dependency and specification licences | Others cannot lawfully use it otherwise | general, or earlier if shared (Q4) | owner |
| Product integrations | Demo relying service | A product relying on evidence finishes its own integration work first | The integration is part of the release | limited | engineering |

## 3. Release gates, in order

A gate is entered only when every line is true and someone has recorded it.

| Gate | Entry criteria | Way back |
|---|---|---|
| **Demo** | P1-P3 tests pass (architecture §12); startup refuses live settings; if anyone else can reach it, P2 is done | Stop it; delete its database and mock keys |
| **Internal pilot, real providers** | P4 and the adapter's conformance suite pass; contracts signed; privacy view recorded for staff numbers; participants are named and have agreed; tenant and global caps set and the kill switch tried; a separate pilot issuer and keys; no relying action of real value | Kill switch; remove provider credentials and egress; revoke pilot keys; delete data on the stated schedule |
| **Limited release** | Every row marked pilot or limited is closed; penetration test findings at high severity closed; restore and key revocation drills done within the last 90 days; load test meets targets at twice expected peak; tenants listed, with caps; review model chosen and staffed | Disable tenants one by one; tenants fall back to their previous method, which they must keep; revoke keys if evidence is in doubt |
| **General release** | An agreed pilot period without unresolved security incidents; limits tuned from real data; alternative authenticator available; support and challenge path live; licence and terms published | Stop new tenants; return to limited release; same switches as above |

## 4. What must not be claimed until it is true

| Claim | True only when |
|---|---|
| Any NIST assurance level | The SP 800-63B-4 requirements for that level are met and assessed. A number check alone is one factor |
| FIPS validated or compliant | A validated module is used in its validated configuration and this has been assessed. A module certificate does not certify TelcoGuard |
| Quantum-safe telecom links | Never from this design: PQC here covers evidence and TelcoGuard's own connections only |
| Post-quantum transport | The hybrid group has been observed at the real TLS termination point |
| Real telecom verification, SIM swap protection | The check comes from a contracted operator source in that country; mock results say `env: mock` |
| Prevents fraud or SIM swap attacks | Measured evidence exists. It can report a recent swap; it cannot prevent one |
| Proves identity | Never: possession of a number is not identity |
| Compliant with Taiwan or UK law | A specialist has said so for the actual deployment |
