/**
 * The real phase 3 operator routes, by direct calls. Settings: see operator.ts. The database is a throwaway
 * one made for this run; the tests empty its review queue as they go.
 */
import { readFileSync } from 'node:fs'
import { afterAll, beforeAll, describe, expect, test } from 'vitest'
import {
  REASON, SUBJECTS, age, approve, atProvider, authorize, bearer, block, complete, consume, contractFaults, decide,
  emptyQueue, faults, inbox, issue, list, make, me, newKey, operatorId, read, redirectUri, reject, request, setDisabled,
  setRole, signIn, sql, tenantKey, validated, type Made, type Session,
} from './operator.ts'
import { closeWaitingCases, freshNumber, realService } from './settings.ts'

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms))
const code = (a: { status: number; body: any }) => [a.status, a.body?.code]

let a: Session
let b: Session
beforeAll(async () => {
  a = await signIn(SUBJECTS.reviewerA)
  b = await signIn(SUBJECTS.reviewerB)
})
/** A case waits at most 20 minutes and a test may age a session, so each group starts with fresh ones. */
function freshOperators() {
  beforeAll(async () => {
    a = await signIn(SUBJECTS.reviewerA)
    b = await signIn(SUBJECTS.reviewerB)
    await emptyQueue(a, b)
  })
}

describe('1 sign-in', () => {
  test('normal sign-in; the session read never returns the token', async () => {
    const session = await signIn(SUBJECTS.reviewerA)
    expect(session.id).toBe(operatorId(SUBJECTS.reviewerA))
    expect(session.view.operator.permissions).toEqual(['view_verifications', 'review_verifications'])
    const again = await me(session)
    expect(again.status).toBe(200)
    expect(again.body.session_token).toBeUndefined()
    expect(again.body.csrf_token).toBe(session.csrf)
    expect(again.headers.get('cache-control')).toBe('no-store')
    const viewer = await signIn(SUBJECTS.viewer)
    expect(viewer.view.operator.permissions).toEqual(['view_verifications'])
  })

  test('an address that is not registered is refused', async () => {
    const answer = await request('/v1/operator/sessions/authorize', 'POST', '/v1/operator/sessions/authorize', {}, { redirect_uri: `${redirectUri()}x` })
    expect(code(answer)).toEqual([400, 'invalid_request'])
  })

  test('a used state, an altered state, an altered code and an expired state are 401 unauthorized', async () => {
    const begun = await authorize()
    const back = await atProvider(begun.body.authorization_url, SUBJECTS.reviewerA)
    expect((await complete(back.state, back.code)).status).toBe(201)
    expect(code(await complete(back.state, back.code))).toEqual([401, 'unauthorized'])

    const second = await atProvider((await authorize()).body.authorization_url, SUBJECTS.reviewerA)
    const altered = second.state.slice(0, -1) + (second.state.endsWith('A') ? 'B' : 'A')
    expect(code(await complete(altered, second.code))).toEqual([401, 'unauthorized'])
    expect(code(await complete(second.state, `${second.code}x`))).toEqual([401, 'unauthorized'])
    // The state was taken by the failed try.
    expect(code(await complete(second.state, second.code))).toEqual([401, 'unauthorized'])

    const third = await atProvider((await authorize()).body.authorization_url, SUBJECTS.reviewerA)
    sql("UPDATE tg.oidc_states SET expires_at = tg.clock() - interval '1 second'")
    expect(code(await complete(third.state, third.code))).toEqual([401, 'unauthorized'])
  })

  test('a stranger, a disabled account and a password-only sign-in are 403 forbidden with one body', async () => {
    const bodies = []
    for (const [subject, acr] of [[SUBJECTS.stranger, 'mfa'], [SUBJECTS.disabled, 'mfa'], [SUBJECTS.reviewerA, 'pwd']] as const) {
      const back = await atProvider((await authorize()).body.authorization_url, subject, acr)
      const answer = await complete(back.state, back.code)
      expect(code(answer), subject).toEqual([403, 'forbidden'])
      const { request_id, ...rest } = answer.body
      bodies.push(rest)
    }
    expect(bodies[1]).toEqual(bodies[0])
    expect(bodies[2]).toEqual(bodies[0])
  })

  test('a fresh sign-in asks for one, and an older authentication is 401 reauth_required', async () => {
    const begun = await authorize(true)
    const url = new URL(begun.body.authorization_url)
    expect([url.searchParams.get('prompt'), url.searchParams.get('max_age')]).toEqual(['login', '0'])
    const back = await atProvider(url.href, SUBJECTS.reviewerA)
    // As if the provider had answered with a sign-in from two minutes before the request.
    sql("UPDATE tg.oidc_states SET created_at = created_at + interval '2 minutes'")
    expect(code(await complete(back.state, back.code))).toEqual([401, 'reauth_required'])
  })

  test('sign out needs the CSRF token, ends the session, and answers 401 the second time', async () => {
    const session = await signIn(SUBJECTS.reviewerA)
    const out = (csrf?: string) => request('/v1/operator/sessions/current', 'DELETE', '/v1/operator/sessions/current',
      { ...bearer(session), ...(csrf ? { 'TG-CSRF-Token': csrf } : {}) })
    expect(code(await out())).toEqual([403, 'csrf_failed'])
    expect(code(await out(a.csrf))).toEqual([403, 'csrf_failed'])
    expect((await out(session.csrf)).status).toBe(204)
    expect(code(await me(session))).toEqual([401, 'unauthorized'])
    expect(code(await out(session.csrf))).toEqual([401, 'unauthorized'])
  })

  test('idle: 15 minutes ends the session; background refresh is not activity', async () => {
    const session = await signIn(SUBJECTS.viewer)
    age(SUBJECTS.viewer, 'last_seen_at', 10 * 60)
    const background = await me(session, true)
    const listed = await request('/v1/operator/verifications', 'GET', '/v1/operator/verifications', { ...bearer(session), 'TG-Background-Refresh': 'true' })
    expect([background.status, listed.status]).toEqual([200, 200])
    const idle = (view: any) => Date.parse(view.idle_expires_at) - Date.parse(view.server_time)
    expect(idle(background.body)).toBeLessThan(5 * 60_000 + 5_000)
    expect(idle((await me(session)).body)).toBeGreaterThan(15 * 60_000 - 5_000)
    age(SUBJECTS.viewer, 'last_seen_at', 15 * 60 - 20)
    expect((await me(session, true)).status).toBe(200)
    age(SUBJECTS.viewer, 'last_seen_at', 21)
    expect(code(await me(session, true))).toEqual([401, 'unauthorized'])
    expect(code(await list(session))).toEqual([401, 'unauthorized'])
  })

  test('absolute: 8 hours ends the session however active it is', async () => {
    const session = await signIn(SUBJECTS.viewer)
    expect(Date.parse(session.view.absolute_expires_at) - Date.parse(session.view.server_time)).toBeGreaterThan(8 * 3600_000 - 5_000)
    age(SUBJECTS.viewer, 'ends_at', 8 * 3600 - 60)
    const near = await me(session)
    expect(near.status).toBe(200)
    expect(near.body.expires_at).toBe(near.body.absolute_expires_at)
    age(SUBJECTS.viewer, 'ends_at', 61)
    expect(code(await me(session))).toEqual([401, 'unauthorized'])
  })

  test('a decision needs a sign-in at most 5 minutes old; reads do not', async () => {
    const made = await make()
    const session = await signIn(SUBJECTS.reviewerA)
    age(SUBJECTS.reviewerA, 'auth_time', 5 * 60 + 1)
    expect((await read(session, made.id)).status).toBe(200)
    expect(code(await reject(session, made.id))).toEqual([401, 'reauth_required'])
    expect((await read(session, made.id)).body.review.state).toBe('pending')
    age(SUBJECTS.reviewerA, 'auth_time', -10)
    expect((await reject(session, made.id)).status).toBe(200)
  })
})

describe('2 queue and list', () => {
  const made: Made[] = []
  beforeAll(async () => {
    a = await signIn(SUBJECTS.reviewerA)
    b = await signIn(SUBJECTS.reviewerB)
    await emptyQueue(a, b)
    for (let n = 0; n < 5; n++) made.push(await make())
  })

  test('waiting cases, masked number, support reference, counts and limit', async () => {
    const page = await list(a, { review_state: 'pending', sort: 'longest_waiting' })
    expect(page.body.items.map((c: any) => c.verification_id)).toEqual(made.map((m) => m.id))
    expect([page.body.pending_review_count, page.body.pending_review_limit]).toEqual([5, 20])
    for (const [i, item] of page.body.items.entries()) {
      expect(item.phone_masked).toBe(`+44 ••••••• ${made[i]!.digits.slice(-3)}`)
      expect(item.support_reference).toMatch(/^TG-[0-9A-Z]{6,12}$/)
      expect(item.support_reference).not.toMatch(/[0-9]{6}/)
      expect(item.signals).toBeUndefined()
      expect(item.review.history).toBeUndefined()
      expect(item.review).toMatchObject({ state: 'pending', version: 1, required_approvals: 1, allowed_actions: ['approve', 'reject'] })
    }
    for (const m of made) expect(page.text).not.toContain(m.digits.slice(-10))
  })

  test('paging forwards and back, newest first and longest waiting', async () => {
    for (const sort of ['newest', 'longest_waiting']) {
      const order = sort === 'newest' ? [...made].reverse() : made
      const ids = (page: any) => page.body.items.map((c: any) => c.verification_id)
      const one = await list(a, { review_state: 'pending', sort, limit: 2 })
      const two = await list(a, { review_state: 'pending', sort, limit: 2, cursor: one.body.next_cursor })
      const three = await list(a, { review_state: 'pending', sort, limit: 2, cursor: two.body.next_cursor })
      expect([...ids(one), ...ids(two), ...ids(three)]).toEqual(order.map((m) => m.id))
      expect([one.body.previous_cursor, three.body.next_cursor]).toEqual([null, null])
      const back = await list(a, { review_state: 'pending', sort, limit: 2, cursor: three.body.previous_cursor })
      expect(ids(back)).toEqual(ids(two))
      const first = await list(a, { review_state: 'pending', sort, limit: 2, cursor: back.body.previous_cursor })
      expect(ids(first)).toEqual(ids(one))
      expect(first.body.previous_cursor).toBeNull()
    }
  })

  test('status filter, empty list, and bad parameters', async () => {
    const waiting = await list(a, { status: 'manual_review' })
    expect(waiting.body.items.map((c: any) => c.status)).toEqual(waiting.body.items.map(() => 'manual_review'))
    const other = await signIn(SUBJECTS.otherReviewer)
    const none = await list(other, { status: 'checking_network' })
    expect([none.status, none.body.items, none.body.next_cursor, none.body.previous_cursor]).toEqual([200, [], null, null])
    const bad: Record<string, string | number>[] = [{ limit: 0 }, { limit: 101 }, { limit: 'x' }, { status: 'x' }, { sort: 'x' }, { cursor: 'x' }, { review_state: 'approved' }]
    for (const query of bad) {
      expect(code(await list(a, query)), JSON.stringify(query)).toEqual([400, 'invalid_request'])
    }
  })
})

describe('3 case', () => {
  freshOperators()

  const signalsOf = async (scenario: string) => {
    // Only a start that asks for a network check can have it go unanswered.
    const made = await make({ scenario, ...(scenario === 'review_missing_signals' ? { methods: ['number_verification', 'sms_otp'] } : {}) })
    expect(made.status).toBe('manual_review')
    const view = (await read(a, made.id)).body
    return { view, made }
  }

  for (const [scenario, simSwap, mismatch, gaps] of [
    ['manual_review', ['unavailable', 'timeout'], ['not_checked', 'not_requested'], ['sim_swap', 'network_number_mismatch']],
    ['sim_swap_unavailable', ['unavailable', 'timeout'], ['not_checked', 'not_requested'], ['sim_swap', 'network_number_mismatch']],
    ['sim_swap_insufficient_history', ['unavailable', 'insufficient_history'], ['not_checked', 'not_requested'], ['sim_swap', 'network_number_mismatch']],
    ['review_missing_signals', ['unavailable', 'timeout'], ['unavailable', 'timeout'], ['sim_swap', 'network_number_mismatch']],
  ] as const) {
    test(`pending from ${scenario}: signals, gaps and history`, async () => {
      const { view } = await signalsOf(scenario)
      const sim = view.signals.sim_swap
      const net = view.signals.network_number_mismatch
      expect([sim.state, net.state]).toEqual([simSwap[0], mismatch[0]])
      console.log(scenario, 'signal reasons', sim.reason, net.reason)
      expect(view.review.required_gaps).toEqual([...gaps])
      expect(view.unresolved_signal_count).toBe(2)
      expect(view.review.history.map((h: any) => [h.decision, h.actor.type])).toEqual([['sent_to_review', 'system']])
      expect(view.evidence).toEqual({ state: 'not_issued', not_issued_reason: 'awaiting_review' })
      expect([view.status, view.decision, view.system_decision, view.possession]).toEqual(['manual_review', 'manual_review', 'manual_review', 'verified'])
    })
  }

  test('pending after the network reported another number: a detected signal and only the gap that remains', async () => {
    const made = await make({ scenario: 'network_not_confirmed', methods: ['number_verification', 'sms_otp'] })
    expect(made.status).toBe('manual_review')
    const view = (await read(a, made.id)).body
    expect(view.signals.network_number_mismatch.state).toBe('detected')
    expect(view.signals.sim_swap.state).toBe('not_detected')
    expect(view.review.required_gaps ?? []).toEqual([])
    expect(view.network_check.result).toBe('not_confirmed')
    // With no gap there is nothing to acknowledge.
    const done = await decide(a, made.id, { decision: 'approve', reason: REASON, review_version: 1 })
    expect([done.status, done.body.status]).toEqual([200, 'approved'])
  })

  test('approved and rejected: history newest first, evidence state, risk left as it was', async () => {
    for (const what of ['approve', 'reject'] as const) {
      const made = await make()
      const before = (await read(a, made.id)).body
      const done = what === 'approve' ? await approve(a, made.id) : await reject(a, made.id)
      expect(done.status).toBe(200)
      const view = (await read(a, made.id)).body
      expect(view.review.history.map((h: any) => h.decision)).toEqual([what === 'approve' ? 'approved' : 'rejected', 'sent_to_review'])
      expect(view.review.history[0]).toMatchObject({ actor: { type: 'operator', id: a.id, display_name: 'Test Reviewer A' }, reason: REASON })
      expect(view.signals).toEqual(before.signals)
      expect([view.system_decision, view.possession]).toEqual([before.system_decision, before.possession])
      expect(view.review.version).toBe(2)
      if (what === 'approve') {
        expect([view.status, view.decision, view.review.allowed_actions]).toEqual(['approved', 'allow', ['block_evidence']])
        expect(view.evidence).toMatchObject({ state: 'not_issued', not_issued_reason: 'not_requested', collect_by: expect.any(String) })
        expect(view.review.history[0].acknowledged_gaps).toEqual(['sim_swap', 'network_number_mismatch'])
      } else {
        expect([view.status, view.decision, view.review.allowed_actions]).toEqual(['denied', 'deny', []])
        expect(view.evidence).toEqual({ state: 'not_issued', not_issued_reason: 'rejected_by_review' })
      }
    }
  })

  test('expired: not decided in time', async () => {
    const made = await make({ scenario: 'review_expires_quickly' })
    await sleep(22_000)
    const view = (await read(a, made.id)).body
    expect([view.status, view.decision, view.review.state]).toEqual(['expired', 'deny', 'expired'])
    expect(view.review.history.map((h: any) => h.decision)[0]).toBe('expired')
    expect(view.review.allowed_actions).toEqual([])
    expect(code(await reject(a, made.id))).toEqual([409, 'review_not_pending'])
  }, 60_000)

  test('closed by a later SIM swap detection', async () => {
    const made = await make()
    await closeWaitingCases(made.number)
    const view = (await read(a, made.id)).body
    expect([view.status, view.decision, view.review.state]).toEqual(['denied', 'deny', 'closed'])
    expect(view.review.history.map((h: any) => h.decision)).toEqual(['closed_sim_swap', 'sent_to_review'])
    expect(view.evidence.not_issued_reason).toBe('decision_not_allow')
  })

  test('states that never enter review', async () => {
    const cases: [string, Made, string, string][] = [
      ['verified by the network', await make({ scenario: 'network_confirms', methods: ['number_verification', 'sms_otp'] }), 'verified', 'verified'],
      ['SIM swap detected', await make({ scenario: 'sim_swap_detected' }), 'denied', 'denied'],
      ['denied', await make({ scenario: 'denied' }), 'denied', 'denied'],
      ['queue full', await make({ scenario: 'review_queue_full' }), 'unavailable', 'unavailable'],
      ['code sent', await make({ until: 'code' }), 'code_sent', 'code_sent'],
      ['not yet started', await make({ until: 'start' }), 'code_available', 'code_available'],
    ]
    for (const [label, made, , status] of cases) {
      const view = (await read(a, made.id)).body
      expect([view.status, view.review.state, view.review.allowed_actions], label).toEqual([status, 'not_required', []])
      expect(view.review.history, label).toBeUndefined()
      console.log(label, view.possession, view.system_decision, view.decision, view.evidence.state, view.evidence.not_issued_reason, (view.decision_reasons ?? []).join(' '))
    }
  })

  test('failed after five wrong codes, and a verification that ran out of time', async () => {
    const wrong = await make({ until: 'code' })
    const value = await inbox(wrong)
    for (let n = 0; n < 5; n++) {
      await request('/v1/verifications/{verification_id}/otp', 'POST', `/v1/verifications/${wrong.id}/otp`,
        { Authorization: `Bearer ${tenantKey('demo-a', 'web')}`, 'TG-Session-Binding': wrong.binding, 'Idempotency-Key': newKey() },
        { code: value === '000000' ? '111111' : '000000', end_user_ip: '10.1.2.3' })
    }
    expect((await read(a, wrong.id)).body).toMatchObject({ status: 'failed', review: { state: 'not_required' } })
    const short = await make({ scenario: 'verification_expires_quickly', until: 'code' })
    await sleep(22_000)
    expect((await read(a, short.id)).body).toMatchObject({ status: 'expired', review: { state: 'not_required' } })
  }, 60_000)

  test('evidence: valid, used, and expired', async () => {
    const made = await make()
    expect((await approve(a, made.id)).status).toBe(200)
    const issued = await issue(made)
    expect(issued.status).toBe(201)
    expect((await read(a, made.id)).body.evidence).toMatchObject({ state: 'valid', decision_source: 'manual_review', possession: 'verified' })
    expect((await consume(made, issued.body.evidence, issued.nonce)).body.valid).toBe(true)
    expect((await read(a, made.id)).body.evidence).toMatchObject({ state: 'valid', consumed_at: expect.any(String) })
    await sleep(Math.max(0, Date.parse(issued.body.expires_at) - Date.now()) + 1500)
    expect((await read(a, made.id)).body.evidence).toMatchObject({ state: 'expired' })
  }, 160_000)
})

describe('4 decisions', () => {
  freshOperators()

  test('an approval must acknowledge exactly the current gaps', async () => {
    const made = await make()
    for (const acknowledged_gaps of [undefined, [], ['sim_swap'], ['sim_swap', 'network_number_mismatch', 'no_risk_checks']]) {
      const answer = await decide(a, made.id, { decision: 'approve', reason: REASON, review_version: 1, acknowledged_gaps })
      expect(code(answer), JSON.stringify(acknowledged_gaps)).toEqual([422, 'acknowledgement_required'])
    }
    expect((await read(a, made.id)).body.review).toMatchObject({ state: 'pending', version: 1 })
    expect((await approve(a, made.id)).status).toBe(200)
  })

  test('a body the contract does not allow is 400 and decides nothing', async () => {
    const made = await make()
    const good = { decision: 'reject', reason: REASON, review_version: 1 }
    for (const body of [{ ...good, decision: 'maybe' }, { ...good, review_version: 0 }, { ...good, review_version: '1' }, { reason: REASON, decision: 'reject' },
      { ...good, extra: 1 }, { ...good, operator_id: b.id }, { ...good, acknowledged_gaps: ['other'] }, { ...good, acknowledged_gaps: ['sim_swap', 'sim_swap'] }, '{', '[]']) {
      expect(code(await decide(a, made.id, body)), JSON.stringify(body)).toEqual([400, 'invalid_request'])
    }
    expect((await read(a, made.id)).body.review.state).toBe('pending')
  })

  test('CSRF token missing or of another session; a tenant key; an operator token on a tenant route', async () => {
    const made = await make()
    const body = { decision: 'reject', reason: REASON, review_version: 1 }
    expect(code(await decide(a, made.id, body, newKey(), ''))).toEqual([403, 'csrf_failed'])
    expect(code(await decide(a, made.id, body, newKey(), b.csrf))).toEqual([403, 'csrf_failed'])
    const withKey = await list({ ...a, token: tenantKey('demo-a', 'web') })
    expect(withKey.status).toBe(401)
    const onTenant = await request('/v1/verifications/{verification_id}', 'GET', `/v1/verifications/${made.id}`,
      { ...bearer(a), 'TG-Session-Binding': made.binding })
    expect(onTenant.status).toBe(401)
    expect((await read(a, made.id)).body.review.state).toBe('pending')
  })

  test('a number that was never proven is not approved and has no case', async () => {
    for (const made of [await make({ until: 'start' }), await make({ until: 'code' })]) {
      for (const decision of ['approve', 'reject']) {
        const answer = await decide(a, made.id, { decision, reason: REASON, review_version: 1 })
        expect(code(answer), `${made.status} ${decision}`).toEqual([409, decision === 'approve' ? 'possession_not_proven' : 'review_not_pending'])
      }
      expect((await read(a, made.id)).body).toMatchObject({ possession: 'pending', review: { state: 'not_required' } })
    }
  })

  test('own case: by initiator_ref and by end_user_ref; another reviewer may', async () => {
    for (const make_ of [{ initiator: 'staff_reviewer_a' }, { endUser: 'staff_reviewer_a' }]) {
      const made = await make(make_)
      const view = (await read(a, made.id)).body
      expect([view.review.allowed_actions, view.review.unavailable_reason]).toEqual([[], 'own_case'])
      expect(code(await reject(a, made.id))).toEqual([403, 'self_review_forbidden'])
      expect(code(await approve(a, made.id))).toEqual([403, 'self_review_forbidden'])
      expect((await reject(b, made.id)).status).toBe(200)
    }
  })

  test('two operators at once: one winner, the other is told who', async () => {
    for (let round = 0; round < 8; round++) {
      const made = await make()
      const [one, two] = await Promise.all([approve(a, made.id), reject(b, made.id)])
      const [won, lost] = one.status === 200 ? [one, two] : [two, one]
      expect([won.status, lost.status, lost.body.code]).toEqual([200, 409, 'review_already_decided'])
      expect(lost.body.winning_decision).toEqual({
        decision: won === one ? 'approve' : 'reject', actor_display_name: won === one ? 'Test Reviewer A' : 'Test Reviewer B', decided_at: expect.any(String),
      })
      expect((await read(a, made.id)).body.review.history).toHaveLength(2)
    }
  })

  test('old version, a case closed meanwhile, and a case already decided', async () => {
    const made = await make()
    expect(code(await reject(a, made.id, 2))).toEqual([409, 'review_version_conflict'])
    await closeWaitingCases(made.number)
    expect(code(await reject(a, made.id))).toEqual([409, 'review_not_pending'])
    expect(code(await decide(a, made.id, { decision: 'approve', reason: REASON, review_version: 1, acknowledged_gaps: ['sim_swap', 'network_number_mismatch'] }))).toEqual([409, 'review_not_pending'])
    const other = await make()
    await reject(a, other.id)
    expect(code(await reject(a, other.id))).toEqual([409, 'review_already_decided'])
  })

  const examples: { name: string; reason?: unknown; result: string }[] =
    JSON.parse(readFileSync(new URL('examples/review-reasons.json', `file://${process.env['TG_REAL_CONTRACT']!.replace(/api\/openapi\.yaml$/, '')}`), 'utf8')).cases
  const statusOf: Record<string, number> = { reason_required: 422, reason_invalid: 422, invalid_request: 400 }

  test(`reason rules on a decision (${examples.length} examples)`, async () => {
    const kept = await make()
    const failures: string[] = []
    for (const example of examples) {
      const reason = 'reason' in example ? { reason: example.reason } : {}
      const made = example.result === 'accepted' ? await make() : kept
      const answer = await decide(a, made.id, { decision: 'reject', review_version: 1, ...reason })
      const got = answer.status === 200 ? 'accepted' : `${answer.status} ${answer.body.code}`
      const want = example.result === 'accepted' ? 'accepted' : `${statusOf[example.result]} ${example.result}`
      if (got !== want) failures.push(`${example.name}: ${got}, expected ${want}`)
      if (answer.status === 200 && answer.body.review.history[0].reason !== String(example.reason).trim()) failures.push(`${example.name}: kept text differs`)
    }
    expect(failures).toEqual([])
    expect((await read(a, kept.id)).body.review.state).toBe('pending')
  })

  test(`reason rules on a block (${examples.length} examples)`, async () => {
    const failures: string[] = []
    let first: string | undefined
    const made = await make()
    expect((await approve(a, made.id)).status).toBe(200)
    // Refusals first, so that they are seen to block nothing.
    for (const example of [...examples].sort((x, y) => Number(x.result === 'accepted') - Number(y.result === 'accepted'))) {
      if (example.result === 'accepted' && !first) expect((await read(a, made.id)).body.evidence.state).toBe('not_issued')
      const answer = await block(a, made.id, 'reason' in example ? { reason: example.reason } : {})
      const got = answer.status === 200 ? 'accepted' : `${answer.status} ${answer.body.code}`
      const want = example.result === 'accepted' ? 'accepted' : `${statusOf[example.result]} ${example.result}`
      if (got !== want) failures.push(`${example.name}: ${got}, expected ${want}`)
      if (answer.status === 200) first ??= answer.body.blocked_at
      if (answer.status === 200 && answer.body.blocked_at !== first) failures.push(`${example.name}: blocked_at moved`)
    }
    expect(failures).toEqual([])
    const history = (await read(a, made.id)).body.review.history
    expect(history.map((h: any) => h.decision)).toEqual(['evidence_blocked', 'approved', 'sent_to_review'])
  })
})

describe('5 block evidence', () => {
  freshOperators()

  test('an approved case is blocked once; a second block returns the first time and adds nothing', async () => {
    const made = await make()
    await approve(a, made.id)
    const issued = await issue(made)
    const first = await block(a, made.id, { reason: REASON })
    expect([first.status, first.body.already_consumed]).toEqual([200, false])
    const second = await block(b, made.id, { reason: 'A second look at the same case' })
    expect(second.body).toEqual(first.body)
    const view = (await read(a, made.id)).body
    expect(view).toMatchObject({ status: 'approved', decision: 'allow', evidence: { state: 'blocked', blocked_at: first.body.blocked_at } })
    expect(view.review.allowed_actions).toEqual([])
    console.log('unavailable_reason of a blocked case', view.review.unavailable_reason)
    expect(view.review.history.map((h: any) => h.decision)).toEqual(['evidence_blocked', 'approved', 'sent_to_review'])
    const used = await consume(made, issued.body.evidence, issued.nonce)
    expect(used.body).toMatchObject({ valid: false, reasons: ['evidence_blocked'] })
    const again = await issue(made)
    expect(code(again)).toEqual([409, 'evidence_blocked'])
  })

  test('evidence already used: already_consumed is true', async () => {
    const made = await make()
    await approve(a, made.id)
    const issued = await issue(made)
    expect((await consume(made, issued.body.evidence, issued.nonce)).body.valid).toBe(true)
    const answer = await block(a, made.id, { reason: REASON })
    expect([answer.status, answer.body.already_consumed]).toEqual([200, true])
  })

  test('never approved: 409 invalid_state', async () => {
    const pending = await make()
    const rejected = await make()
    await reject(a, rejected.id)
    const verified = await make({ scenario: 'network_confirms', methods: ['number_verification', 'sms_otp'] })
    for (const made of [pending, rejected, verified]) expect(code(await block(a, made.id, { reason: REASON }))).toEqual([409, 'invalid_state'])
  })

  test('a sign-in older than 5 minutes blocks nothing', async () => {
    const made = await make()
    await approve(a, made.id)
    const session = await signIn(SUBJECTS.reviewerB)
    age(SUBJECTS.reviewerB, 'auth_time', 301)
    expect(code(await block(session, made.id, { reason: REASON }))).toEqual([401, 'reauth_required'])
    expect((await read(a, made.id)).body.evidence.state).toBe('not_issued')
  })
})

describe('6 idempotency', () => {
  freshOperators()
  const body = { decision: 'reject', reason: REASON, review_version: 1 }
  const replayed = (x: { headers: Headers }) => x.headers.get('idempotent-replayed')

  test('the same key replays; with another body or another operator it is 422', async () => {
    const made = await make()
    const key = newKey()
    const first = await decide(a, made.id, body, key)
    const second = await decide(a, made.id, body, key)
    expect([first.status, replayed(first), second.status, replayed(second)]).toEqual([200, null, 200, 'true'])
    expect(second.text).toBe(first.text)
    expect(code(await decide(a, made.id, { ...body, reason: 'Another reason entirely' }, key))).toEqual([422, 'idempotency_mismatch'])
    expect(code(await decide(b, made.id, body, key))).toEqual([422, 'idempotency_mismatch'])
    // The key belongs to the operator, not to one session of theirs.
    const later = await decide(await signIn(SUBJECTS.reviewerA), made.id, body, key)
    expect([later.status, replayed(later)]).toEqual([200, 'true'])
  })

  test('a lost answer and the same press again: the original answer', async () => {
    const made = await make()
    const key = newKey()
    const lost = new AbortController()
    const sent = fetch(`${realService().url}/v1/operator/verifications/${made.id}/decision`, {
      method: 'POST', signal: lost.signal, body: JSON.stringify(body),
      headers: { ...bearer(a), 'TG-CSRF-Token': a.csrf, 'Idempotency-Key': key, 'Content-Type': 'application/json' },
    }).catch(() => undefined)
    await sleep(5)
    lost.abort()
    await sent
    await sleep(500)
    const again = await decide(a, made.id, body, key)
    expect(again.status).toBe(200)
    console.log('after an aborted request the same key was', replayed(again) ? 'replayed' : 'run for the first time')
    expect((await read(a, made.id)).body.review.history).toHaveLength(2)
  })

  test('a block replays under the same key', async () => {
    const made = await make()
    await approve(a, made.id)
    const key = newKey()
    const first = await block(a, made.id, { reason: REASON }, key)
    const second = await block(a, made.id, { reason: REASON }, key)
    expect([second.status, replayed(second), second.text]).toEqual([200, 'true', first.text])
    expect(code(await block(a, made.id, { reason: 'Some other reason' }, key))).toEqual([422, 'idempotency_mismatch'])
  })

  test('409 and 422 are stored', async () => {
    const made = await make()
    for (const bad of [{ ...body, review_version: 9 }, { ...body, reason: 'no' }]) {
      const key = newKey()
      const first = await decide(a, made.id, bad, key)
      const second = await decide(a, made.id, bad, key)
      console.log('stored refusal', first.status, first.body.code, 'replayed', replayed(second))
      expect(second.body.code).toBe(first.body.code)
      expect(replayed(second)).toBe('true')
    }
  })

  test('401, 403 and 404 are not stored: the same key works once the cause is gone', async () => {
    const made = await make()
    const key = newKey()
    const session = await signIn(SUBJECTS.reviewerB)
    age(SUBJECTS.reviewerB, 'auth_time', 301)
    expect(code(await decide(session, made.id, body, key))).toEqual([401, 'reauth_required'])
    age(SUBJECTS.reviewerB, 'auth_time', -301)
    setRole(SUBJECTS.reviewerB, 'viewer')
    try {
      expect(code(await decide(session, made.id, body, key))).toEqual([403, 'forbidden'])
    } finally {
      setRole(SUBJECTS.reviewerB, 'reviewer')
    }
    expect(code(await decide(session, `vrf_${'0'.repeat(32)}`, body, key))).toEqual([404, 'not_found'])
    expect(code(await decide(session, made.id, body, key, 'wrong'))).toEqual([403, 'csrf_failed'])
    const done = await decide(session, made.id, body, key)
    expect([done.status, replayed(done)]).toEqual([200, null])
  })

  test('a repeat after the 5 minutes have passed is refused before the key is looked at', async () => {
    const made = await make()
    const key = newKey()
    const session = await signIn(SUBJECTS.reviewerB)
    expect((await decide(session, made.id, body, key)).status).toBe(200)
    age(SUBJECTS.reviewerB, 'auth_time', 301)
    expect(code(await decide(session, made.id, body, key))).toEqual([401, 'reauth_required'])
    const after = await decide(await signIn(SUBJECTS.reviewerB, true), made.id, body, key)
    expect([after.status, replayed(after)]).toEqual([200, 'true'])
  })

  test('a missing or malformed key is 400', async () => {
    const made = await make()
    for (const key of ['', 'short', 'x'.repeat(129), 'has spaces in the key!']) {
      expect(code(await decide(a, made.id, body, key)), key).toEqual([400, 'invalid_request'])
    }
  })
})

describe('7 access', () => {
  freshOperators()
  const body = { decision: 'reject', reason: REASON, review_version: 1 }

  test('a viewer reads and can change nothing', async () => {
    const made = await make()
    const viewer = await signIn(SUBJECTS.viewer)
    const view = (await read(viewer, made.id)).body
    expect([view.review.allowed_actions, view.review.unavailable_reason]).toEqual([[], 'view_only'])
    expect((await list(viewer)).status).toBe(200)
    expect(code(await decide(viewer, made.id, body))).toEqual([403, 'forbidden'])
    expect(code(await block(viewer, made.id, { reason: REASON }))).toEqual([403, 'forbidden'])
  })

  test('an operator disabled during a session: every call is 401', async () => {
    const made = await make()
    const session = await signIn(SUBJECTS.reviewerB)
    setDisabled(SUBJECTS.reviewerB, true)
    try {
      for (const answer of [await me(session), await list(session), await read(session, made.id), await decide(session, made.id, body), await block(session, made.id, { reason: REASON })]) {
        expect(code(answer)).toEqual([401, 'unauthorized'])
      }
    } finally {
      setDisabled(SUBJECTS.reviewerB, false)
    }
    expect(code(await me(session))).toEqual([401, 'unauthorized'])
  })

  test('a role lowered during a session: the session stays, decisions are 403', async () => {
    const made = await make()
    const session = await signIn(SUBJECTS.reviewerB)
    setRole(SUBJECTS.reviewerB, 'viewer')
    try {
      expect((await me(session)).body.operator.permissions).toEqual(['view_verifications'])
      expect(code(await decide(session, made.id, body))).toEqual([403, 'forbidden'])
      expect((await read(session, made.id)).body.review.unavailable_reason).toBe('view_only')
    } finally {
      setRole(SUBJECTS.reviewerB, 'reviewer')
    }
    expect((await read(a, made.id)).body.review.state).toBe('pending')
  })

  test('another tenant sees and changes nothing', async () => {
    const made = await make()
    const approved = await make()
    await approve(a, approved.id)
    const other = await signIn(SUBJECTS.otherReviewer)
    for (const id of [made.id, approved.id]) {
      expect(code(await read(other, id))).toEqual([404, 'not_found'])
      expect(code(await decide(other, id, body))).toEqual([404, 'not_found'])
      expect(code(await block(other, id, { reason: REASON }))).toEqual([404, 'not_found'])
    }
    const listed = await list(other, { limit: 100 })
    for (const m of [made, approved]) expect(listed.text).not.toContain(m.id)
    // A key another tenant used is no answer to this one.
    const key = newKey()
    const theirs = await make({ tenant: 'demo-b' })
    expect((await decide(other, theirs.id, body, key)).status).toBe(200)
    const mine = await decide(a, made.id, body, key)
    expect([mine.status, mine.headers.get('idempotent-replayed')]).toEqual([200, null])
    expect(code(await read(a, theirs.id))).toEqual([404, 'not_found'])
  })
})

describe('8 queue full', () => {
  freshOperators()

  test('the 21st waiting case of a tenant is not queued and cannot be decided', async () => {
    for (let n = 0; n < 20; n++) expect((await make()).status).toBe('manual_review')
    const page = await list(a, { review_state: 'pending', limit: 100 })
    expect([page.body.items.length, page.body.pending_review_count, page.body.pending_review_limit]).toEqual([20, 20, 20])
    const extra = await make()
    expect(extra.status).toBe('unavailable')
    const view = (await read(a, extra.id)).body
    expect(view).toMatchObject({ status: 'unavailable', decision: null, system_decision: null, review: { state: 'not_required', allowed_actions: [] } })
    expect(view.decision_reasons).toContain('review_queue_full')
    for (const decision of ['approve', 'reject']) {
      const answer = await decide(a, extra.id, { decision, reason: REASON, review_version: 1 })
      expect(code(answer), decision).toEqual([409, 'review_not_pending'])
    }
    await emptyQueue(a, b)
  })

  test('the fifth waiting case of one initiator is not queued', async () => {
    const initiator = `demo_share_${newKey().slice(0, 8)}`
    for (let n = 0; n < 4; n++) expect((await make({ initiator })).status).toBe('manual_review')
    expect((await make({ initiator })).status).toBe('unavailable')
    await emptyQueue(a, b)
  })
})

describe('9 and 10 the answers themselves', () => {
  test('the checker sees an unknown field, a wrong type and an unlisted status', async () => {
    const good = (await me(await signIn(SUBJECTS.viewer))).body
    const route = '/v1/operator/sessions/current'
    expect(contractFaults(route, 'GET', 200, 'application/json', good)).toEqual([])
    expect(contractFaults(route, 'GET', 200, 'application/json', { ...good, operator: { ...good.operator, email: 'x' } }))
      .toEqual(['unknown field GET /v1/operator/sessions/current 200.operator.email'])
    expect(contractFaults(route, 'GET', 200, 'application/json', { ...good, csrf_token: 1 })).toHaveLength(1)
    expect(contractFaults(route, 'GET', 418, 'application/json', good)).toHaveLength(1)
  })

  test('no operator answer holds a full number, an address or a session token', async () => {
    a = await signIn(SUBJECTS.reviewerA)
    const numbers = [freshNumber()]
    const made = await make({ number: numbers[0]! })
    const texts = [(await me(a)).text, (await list(a, { limit: 100 })).text, (await read(a, made.id)).text, (await approve(a, made.id)).text,
      (await block(a, made.id, { reason: REASON })).text, (await read(a, made.id)).text]
    for (const text of texts) {
      expect(text).not.toMatch(/(\+?44[\s-]?|0)7700[\s-]?900[\s-]?\d{3}/)
      expect(text).not.toContain('@')
      expect(text).not.toContain(a.token)
    }
  })

  afterAll(() => {
    console.log(`validated ${validated} answers against the contract`)
  })

  test('every answer of this run matched the contract', () => {
    expect([...new Set(faults)]).toEqual([])
  })
})
