/** The stand-in's operator routes: every answer checked against the contract, and the rules behind them. */
import { randomBytes } from 'node:crypto'
import { describe, expect, test } from 'vitest'
import { StandIn } from '../../src/server/standin/core'
import { SEED_KINDS, seed, seedAll } from '../../src/server/standin/seed'
import type { AccountName } from '../../src/server/standin/operator'
import type { UpstreamRequest, UpstreamResponse } from '../../src/server/upstream'
import { errorsFor, responseSchema, spec } from './schema'

const REDIRECT = 'http://127.0.0.1:3000/api/operator/callback'
const schemas = spec.components.schemas
const REASON = 'Customer confirmed by the support desk'

/** No field the contract does not name, which its schemas alone would let through. */
function noExtras(value: Record<string, unknown>) {
  const known = Object.keys(schemas.OperatorVerification.properties)
  expect(Object.keys(value).filter((k) => !known.includes(k))).toEqual([])
  const review = value['review'] as { history?: Record<string, unknown>[] }
  const reviewKnown = Object.keys(schemas.OperatorVerification.properties.review.properties)
  expect(Object.keys(review).filter((k) => !reviewKnown.includes(k))).toEqual([])
  for (const entry of review.history ?? []) {
    expect(Object.keys(entry).filter((k) => !(k in schemas.HistoryEntry.properties))).toEqual([])
  }
}

function client(standIn = new StandIn()) {
  const call = (route: string, request: UpstreamRequest): UpstreamResponse => {
    const reply = standIn.handle(request)
    if (reply.status !== 204) {
      const schema = responseSchema(route, request.method.toLowerCase(), reply.status)
      expect(errorsFor(schema, reply.body), `${route} ${reply.status}`).toBeNull()
    }
    const body = reply.body as { items?: Record<string, unknown>[]; review?: unknown } | null
    if (reply.status === 200 && body?.items) body.items.forEach(noExtras)
    if (reply.status === 200 && body?.review) noExtras(body as Record<string, unknown>)
    return reply
  }

  function signIn(who: AccountName = 'reviewer_a', options: { fresh?: boolean; outcome?: 'ok' | 'old' | 'fail' } = {}) {
    const started = call('/v1/operator/sessions/authorize', {
      method: 'POST', path: '/v1/operator/sessions/authorize', body: { redirect_uri: REDIRECT, fresh_login: options.fresh ?? false },
    })
    const state = (started.body as { state: string }).state
    const back = new URL(standIn.operators.signIn(state, who, options.outcome)!)
    return call('/v1/operator/sessions', {
      method: 'POST', path: '/v1/operator/sessions', body: { state, code: back.searchParams.get('code') ?? 'none' },
    })
  }

  function as(who: AccountName = 'reviewer_a') {
    const session = signIn(who).body as { session_token: string; csrf_token: string }
    const auth = { Authorization: `Bearer ${session.session_token}` }
    const write = { ...auth, 'TG-CSRF-Token': session.csrf_token }
    const one = '/v1/operator/verifications/{verification_id}'
    return {
      session,
      current: (headers = {}) =>
        call('/v1/operator/sessions/current', { method: 'GET', path: '/v1/operator/sessions/current', headers: { ...auth, ...headers } }),
      signOut: () => call('/v1/operator/sessions/current', { method: 'DELETE', path: '/v1/operator/sessions/current', headers: write }),
      list: (query: Record<string, string> = {}) =>
        call('/v1/operator/verifications', { method: 'GET', path: '/v1/operator/verifications', query, headers: auth }),
      get: (id: string) => call(one, { method: 'GET', path: `/v1/operator/verifications/${id}`, headers: auth }),
      decide: (id: string, body: Record<string, unknown>, headers: Record<string, string> = {}) =>
        call(`${one}/decision`, {
          method: 'POST', path: `/v1/operator/verifications/${id}/decision`, body,
          headers: { ...write, 'Idempotency-Key': randomBytes(16).toString('hex'), ...headers },
        }),
      block: (id: string, body: Record<string, unknown> = { reason: REASON }) =>
        call(`${one}/block-evidence`, {
          method: 'POST', path: `/v1/operator/verifications/${id}/block-evidence`, body,
          headers: { ...write, 'Idempotency-Key': randomBytes(16).toString('hex') },
        }),
    }
  }
  return { standIn, call, signIn, as }
}

const code = (reply: UpstreamResponse) => (reply.body as { code?: string } | null)?.code
const approve = (gaps: string[] = ['sim_swap'], version = 1) => ({ decision: 'approve', reason: REASON, review_version: version, acknowledged_gaps: gaps })
const reject = { decision: 'reject', reason: REASON, review_version: 1 }

describe('operator stand-in', () => {
  test('every seeded kind of case matches the contract, in the list and alone', () => {
    const { standIn, as } = client()
    const ids = seedAll(standIn, [...SEED_KINDS])
    const reviewer = as()
    for (const [i, id] of ids.entries()) {
      expect(reviewer.get(id).status, SEED_KINDS[i]).toBe(SEED_KINDS[i] === 'other_tenant' ? 404 : 200)
    }
    const page = reviewer.list({ limit: '100' }).body as { items: unknown[] }
    expect(page.items).toHaveLength(SEED_KINDS.length - 1)
    as('viewer').list({ review_state: 'pending', sort: 'longest_waiting' })
  })

  test('sign-in outcomes follow the contract', () => {
    const { signIn } = client()
    expect(signIn('reviewer_a').status).toBe(201)
    expect(code(signIn('stranger'))).toBe('forbidden')
    expect(code(signIn('reviewer_a', { outcome: 'fail' }))).toBe('unauthorized')
    expect(code(signIn('reviewer_a', { fresh: true, outcome: 'old' }))).toBe('reauth_required')
    expect(signIn('reviewer_a', { outcome: 'old' }).status).toBe(201)
  })

  test('a state works once, and for ten minutes', () => {
    const { standIn, call } = client()
    const begin = () => (call('/v1/operator/sessions/authorize', { method: 'POST', path: '/v1/operator/sessions/authorize', body: { redirect_uri: REDIRECT } }).body as { state: string }).state
    const finish = (state: string, url: string) =>
      call('/v1/operator/sessions', { method: 'POST', path: '/v1/operator/sessions', body: { state, code: new URL(url).searchParams.get('code') } })
    const once = begin()
    const url = standIn.operators.signIn(once, 'viewer')!
    expect(finish(once, url).status).toBe(201)
    expect(finish(once, url).status).toBe(401)
    const late = begin()
    const lateUrl = standIn.operators.signIn(late, 'viewer')!
    standIn.advance(601)
    expect(finish(late, lateUrl).status).toBe(401)
  })

  test('a tenant API key is not an operator session, and a session is not a tenant key', () => {
    const { standIn, as } = client()
    const [id] = seedAll(standIn, ['waiting'])
    const asKey = standIn.handle({ method: 'GET', path: '/v1/operator/verifications', headers: { Authorization: 'Bearer fake-service-key-for-tests-only' } })
    expect(asKey.status).toBe(401)
    // The verification routes ask for the person's session binding, which an operator does not have.
    const { session } = as()
    expect(standIn.handle({ method: 'GET', path: `/v1/verifications/${id}`, headers: { Authorization: `Bearer ${session.session_token}` } }).status).toBe(404)
  })

  test('sessions end after 15 idle minutes or 8 hours; background reads are not activity', () => {
    const { standIn, as } = client()
    const reviewer = as()
    standIn.advance(14 * 60)
    expect(reviewer.current({ 'TG-Background-Refresh': 'true' }).status).toBe(200)
    standIn.advance(61)
    expect(reviewer.current().status).toBe(401)
    const busy = as()
    for (let i = 0; i < 8 * 6 - 1; i++) {
      standIn.advance(10 * 60)
      expect(busy.current().status).toBe(200)
    }
    standIn.advance(10 * 60)
    expect(busy.current().status).toBe(401)
    const gone = as()
    expect(gone.signOut().status).toBe(204)
    expect(gone.current().status).toBe(401)
  })

  test('permissions, CSRF, tenant and fresh sign-in are checked for direct requests', () => {
    const { standIn, as } = client()
    const [id, other] = seedAll(standIn, ['waiting', 'other_tenant'])
    const viewer = as('viewer')
    expect(code(viewer.decide(id!, approve()))).toBe('forbidden')
    expect(code(viewer.block(id!))).toBe('forbidden')
    const reviewer = as()
    expect(code(reviewer.decide(id!, approve(), { 'TG-CSRF-Token': 'wrong' }))).toBe('csrf_failed')
    expect(code(reviewer.get(other!))).toBe('not_found')
    expect(code(reviewer.decide(other!, approve()))).toBe('not_found')
    expect(code(reviewer.block(other!))).toBe('not_found')
    standIn.advance(5 * 60)
    expect(code(reviewer.decide(id!, approve()))).toBe('reauth_required')
    expect((as().get(id!).body as { status: string }).status).toBe('manual_review')
  })

  test('permission removed while signed in is refused', () => {
    const { standIn, as } = client()
    const [id] = seedAll(standIn, ['waiting'])
    const reviewer = as()
    standIn.operators.accounts.reviewer_a.permissions = ['view_verifications']
    expect(code(reviewer.decide(id!, approve()))).toBe('forbidden')
  })

  test('the answer for each kind of bad reason, the same on decision and block', () => {
    const { standIn, as } = client()
    const [waiting, approved] = seedAll(standIn, ['waiting', 'approved'])
    const reviewer = as()
    const cases: [unknown, string][] = [
      [undefined, 'reason_required'], [null, 'reason_required'], ['', 'reason_required'], [' \u3000\t\n ', 'reason_required'],
      [12345, 'invalid_request'], [true, 'invalid_request'], [['Customer confirmed'], 'invalid_request'], [{}, 'invalid_request'],
      ['  four  ', 'reason_invalid'], ['x'.repeat(201), 'reason_invalid'], ['Call 12-34-56 back', 'reason_invalid'],
      ['mail a\uFE6Bb.example', 'reason_invalid'], ['Checked\u0000 by desk', 'reason_invalid'],
    ]
    for (const [reason, expected] of cases) {
      expect(code(reviewer.decide(waiting!, { ...approve(), reason })), `decision ${JSON.stringify(reason)}`).toBe(expected)
      expect(code(reviewer.block(approved!, { reason })), `block ${JSON.stringify(reason)}`).toBe(expected)
    }
  })

  test('a disabled operator is refused on every call and cannot sign in again', () => {
    const { standIn, signIn, as } = client()
    const [waiting, approved] = seedAll(standIn, ['waiting', 'approved'])
    const reviewer = as()
    standIn.operators.disable('reviewer_a')
    for (const reply of [
      reviewer.current(), reviewer.list(), reviewer.get(waiting!), reviewer.decide(waiting!, approve()),
      reviewer.block(approved!), reviewer.signOut(),
    ]) expect(reply.status).toBe(401)
    expect(signIn('reviewer_a').status).toBe(403)
  })

  test('a lowered role keeps the session, shows the new permissions, and cannot decide or block', () => {
    const { standIn, as } = client()
    const [waiting, approved] = seedAll(standIn, ['waiting', 'approved'])
    const reviewer = as()
    standIn.operators.accounts.reviewer_a.permissions = ['view_verifications']
    const session = reviewer.current()
    expect(session.status).toBe(200)
    expect((session.body as { operator: { permissions: string[] } }).operator.permissions).toEqual(['view_verifications'])
    expect(code(reviewer.decide(waiting!, approve()))).toBe('forbidden')
    expect(code(reviewer.block(approved!))).toBe('forbidden')
  })

  test('a pending review is complete in the list and the single view; history unless no review was required', () => {
    const { standIn, as } = client()
    seedAll(standIn, [...SEED_KINDS])
    const reviewer = as()
    const fields = ['version', 'requested_at', 'expires_at', 'required_approvals', 'allowed_actions']
    type Item = { verification_id: string; review: Record<string, unknown> & { state: string } }
    for (const item of (reviewer.list().body as { items: Item[] }).items) {
      const single = (reviewer.get(item.verification_id).body as Item).review
      if (single.state === 'pending') {
        for (const review of [item.review, single]) for (const field of fields) expect(review, field).toHaveProperty(field)
      }
      if (single.state !== 'not_required') expect(single.history).toBeInstanceOf(Array)
    }
  })

  test.each(['unproven', 'denied_sim_swap', 'in_progress', 'queue_full'] as const)('%s can never be approved', (kind) => {
    const { standIn, as } = client()
    const record = seed(standIn, kind, '123', 2)
    const reply = as().decide(record.id, approve([]))
    expect(reply.status).toBe(409)
    expect(record.status).not.toBe('approved')
  })

  test('a waiting case that was somehow never proven is still refused by the last guard', () => {
    const { standIn, as } = client()
    const record = seed(standIn, 'waiting', '123', 2)
    record.proven = false
    const reviewer = as()
    expect((reviewer.get(record.id).body as { review: { allowed_actions: string[] } }).review.allowed_actions).toEqual(['reject'])
    expect(code(reviewer.decide(record.id, approve()))).toBe('possession_not_proven')
  })

  test('the request cannot name the operator, and approval must list exactly the gaps', () => {
    const { standIn, as } = client()
    const [id] = seedAll(standIn, ['waiting_gaps'])
    const reviewer = as()
    expect(code(reviewer.decide(id!, { ...approve(), operator_id: 'opr_x' }))).toBe('invalid_request')
    expect(code(reviewer.decide(id!, approve(['sim_swap'])))).toBe('acknowledgement_required')
    expect(code(reviewer.decide(id!, { ...approve(), reason: '' }))).toBe('reason_required')
    for (const reason of ['abc', 'call 07700 900123 back', 'mail a@b.example', 'x'.repeat(201)]) {
      expect(code(reviewer.decide(id!, { ...approve(), reason })), reason).toBe('reason_invalid')
    }
    expect(code(reviewer.decide(id!, approve(['sim_swap', 'network_number_mismatch'], 2)))).toBe('review_version_conflict')
  })

  test('an approval leaves signals, possession and the system decision as they were', () => {
    const { standIn, as } = client()
    const [id] = seedAll(standIn, ['waiting_gaps'])
    const reviewer = as()
    const before = reviewer.get(id!).body as Record<string, unknown>
    const after = reviewer.decide(id!, approve(['sim_swap', 'network_number_mismatch'])).body as Record<string, unknown>
    for (const field of ['signals', 'possession', 'system_decision', 'network_check']) expect(after[field]).toEqual(before[field])
    expect(after).toMatchObject({ status: 'approved', decision: 'allow' })
  })

  test('one decision wins; the same key replays it; another key learns who won', () => {
    const { standIn, as } = client()
    const [id] = seedAll(standIn, ['waiting'])
    const [a, b] = [as('reviewer_a'), as('reviewer_b')]
    const key = { 'Idempotency-Key': 'k'.repeat(32) }
    expect(a.decide(id!, approve(), key).status).toBe(200)
    expect(a.decide(id!, approve(), key).status).toBe(200)
    expect(code(a.decide(id!, reject, key))).toBe('idempotency_mismatch')
    const late = b.decide(id!, reject)
    expect(late.body).toMatchObject({ code: 'review_already_decided', winning_decision: { decision: 'approve', actor_display_name: 'Test Reviewer A' } })
    expect(standIn.records.get(id!)!.review.history.filter((h) => h.actor.type === 'operator')).toHaveLength(1)
  })

  test('own case, expired case and block evidence', () => {
    const { standIn, as } = client()
    const [own, soon, issued, used, waiting] = seedAll(standIn, ['waiting_own', 'waiting_closing', 'approved_issued', 'approved_consumed', 'waiting'])
    const b = as('reviewer_b')
    expect(code(b.decide(own!, approve()))).toBe('self_review_forbidden')
    expect(b.block(issued!).body).toMatchObject({ already_consumed: false })
    expect(b.block(issued!).body).toMatchObject({ already_consumed: false })
    expect(standIn.records.get(issued!)!.review.history.filter((h) => h.decision === 'evidence_blocked')).toHaveLength(1)
    expect(b.block(used!).body).toMatchObject({ already_consumed: true })
    expect(code(b.block(waiting!))).toBe('invalid_state')
    expect(code(b.block(used!, { reason: 'no' }))).toBe('reason_invalid')
    standIn.advance(4 * 60)
    expect(code(as().decide(soon!, approve()))).toBe('review_not_pending')
  })

  test('the queue holds 20 cases; the list pages and counts them', () => {
    const { standIn, as } = client()
    seedAll(standIn, Array(20).fill('waiting'))
    const start = standIn.handle({
      method: 'POST', path: '/v1/verifications', headers: { 'Idempotency-Key': 'q'.repeat(32) },
      body: { phone_number: '+447700900123', methods: ['sms_otp'], purpose: 'transaction', audience: 'routekit', transaction: { id: 't', digest: 'B'.repeat(43) }, session_binding: 'A'.repeat(43), initiator_ref: 'demo_1', end_user_ip: '127.0.0.1', demo_scenario: 'manual_review' },
    }).body as { verification_id: string }
    const headers = { 'Idempotency-Key': 'r'.repeat(32), 'TG-Session-Binding': 'A'.repeat(43) }
    standIn.handle({ method: 'POST', path: `/v1/verifications/${start.verification_id}/code`, headers, body: { channel: 'sms' } })
    const value = standIn.records.get(start.verification_id)!.code!.value
    const done = standIn.handle({ method: 'POST', path: `/v1/verifications/${start.verification_id}/otp`, headers: { ...headers, 'Idempotency-Key': 's'.repeat(32) }, body: { code: value, end_user_ip: '127.0.0.1' } })
    expect(done.body).toMatchObject({ status: 'unavailable' })
    const reviewer = as()
    const first = reviewer.list({ limit: '8' }).body as { next_cursor: string; previous_cursor: null; pending_review_count: number }
    expect(first).toMatchObject({ previous_cursor: null, pending_review_count: 20, pending_review_limit: 20 })
    const second = reviewer.list({ limit: '8', cursor: first.next_cursor }).body as { previous_cursor: string }
    expect(second.previous_cursor).not.toBeNull()
  })
})

/** Where the stand-in once answered differently from the real service, which follows the contract. */
describe('the stand-in answers as the service does', () => {
  type Review = Record<string, unknown> & { state: string; history?: unknown }
  const review = (reply: UpstreamResponse) => (reply.body as { review: Review }).review
  const key = () => ({ 'Idempotency-Key': randomBytes(16).toString('hex') })
  const start = (standIn: StandIn, scenario: string, number = '+447700900123') =>
    standIn.handle({
      method: 'POST', path: '/v1/verifications', headers: key(),
      body: { phone_number: number, methods: ['sms_otp'], purpose: 'transaction', audience: 'routekit', transaction: { id: 't', digest: 'B'.repeat(43) }, session_binding: 'A'.repeat(43), initiator_ref: 'demo_1', end_user_ip: '127.0.0.1', demo_scenario: scenario },
    })

  test.each(['verified_valid', 'queue_full', 'denied_sim_swap', 'unproven', 'in_progress'] as const)(
    '%s needed no review: no history, version, times or approval count',
    (kind) => {
      const { standIn, as } = client()
      const record = seed(standIn, kind, '123', 2)
      const found = review(as().get(record.id))
      expect(found.state).toBe('not_required')
      for (const field of ['history', 'version', 'requested_at', 'expires_at', 'required_approvals', 'required_gaps']) {
        expect(found, field).not.toHaveProperty(field)
      }
      expect(found['allowed_actions']).toEqual([])
      expect(found['unavailable_reason']).toBe('not_pending')
    },
  )

  test('a decision where there is no review case is 409, and 404 only where there is no such case', () => {
    const { standIn, as } = client()
    const reviewer = as()
    const unproven = seed(standIn, 'unproven', '123', 2)
    const verified = seed(standIn, 'verified_valid', '124', 2)
    const theirs = seed(standIn, 'other_tenant', '125', 2)
    const rejecting = { decision: 'reject', reason: REASON, review_version: 1 }
    expect(unproven.proven).toBe(false)
    expect(reviewer.decide(unproven.id, approve([])).body).toMatchObject({ status: 409, code: 'possession_not_proven' })
    expect(reviewer.decide(unproven.id, rejecting).body).toMatchObject({ status: 409, code: 'review_not_pending' })
    expect(reviewer.decide(verified.id, approve([])).body).toMatchObject({ status: 409, code: 'review_not_pending' })
    expect(reviewer.decide(verified.id, rejecting).body).toMatchObject({ status: 409, code: 'review_not_pending' })
    // The operator's own verification is refused first, queued or not.
    verified.initiatorRef = 'staff_reviewer_a'
    expect(reviewer.decide(verified.id, rejecting).body).toMatchObject({ status: 403, code: 'self_review_forbidden' })
    for (const id of [theirs.id, `vrf_${'0'.repeat(32)}`]) {
      expect(reviewer.decide(id, approve([])).body).toMatchObject({ status: 404, code: 'not_found' })
      expect(reviewer.decide(id, rejecting).body).toMatchObject({ status: 404, code: 'not_found' })
    }
  })

  test.each(['expired_review', 'closed_sim_swap'] as const)('a decision on a case that is %s is review_not_pending', (kind) => {
    const { standIn, as } = client()
    const record = seed(standIn, kind, '123', 30)
    record.proven = false
    expect(code(as().decide(record.id, approve([], 2)))).toBe('review_not_pending')
  })

  test('the order of refusals: role, sign-in age, key, then the case; the request before its state', () => {
    const { standIn, as } = client()
    const [approved, waiting] = seedAll(standIn, ['approved', 'waiting'])
    const reviewer = as()
    const missing = `vrf_${'0'.repeat(32)}`
    const bad = { 'Idempotency-Key': 'short' }
    expect(code(as('viewer').decide(missing, approve(), bad))).toBe('forbidden')
    expect(code(reviewer.decide(missing, approve(), bad))).toBe('invalid_request')
    for (const wrong of [{ review_version: 0 }, { acknowledged_gaps: ['other'] }, { acknowledged_gaps: ['sim_swap', 'sim_swap'] }]) {
      expect(code(reviewer.decide(waiting!, { ...approve(), ...wrong })), JSON.stringify(wrong)).toBe('invalid_request')
    }
    expect(code(reviewer.decide(approved!, { ...approve(), reason: 'no' }))).toBe('reason_invalid')
    expect(code(reviewer.block(waiting!, { reason: 'no' }))).toBe('reason_invalid')
    standIn.advance(6 * 60)
    expect(code(reviewer.decide(missing, approve(), bad))).toBe('reauth_required')
  })

  test('a key belongs to the tenant and the operation; a replay says so; a refusal of 403 or 404 is not kept', () => {
    const { standIn, as } = client()
    const [first, second, own] = seedAll(standIn, ['waiting', 'waiting', 'waiting_own'])
    const [a, b] = [as('reviewer_a'), as('reviewer_b')]
    const used = key()
    expect(code(a.decide(`vrf_${'0'.repeat(32)}`, approve(), used))).toBe('not_found')
    expect(code(b.decide(own!, approve(), used))).toBe('self_review_forbidden')
    const done = a.decide(first!, approve(), used)
    expect([done.status, done.headers?.['idempotent-replayed']]).toEqual([200, undefined])
    const again = a.decide(first!, approve(), used)
    expect([again.status, again.headers?.['idempotent-replayed']]).toEqual([200, 'true'])
    expect(code(b.decide(first!, approve(), used))).toBe('idempotency_mismatch')
    expect(code(a.decide(second!, approve(), used))).toBe('idempotency_mismatch')
  })

  test('no answer is to be cached', () => {
    const { standIn, as } = client()
    const [id] = seedAll(standIn, ['waiting'])
    const reviewer = as()
    for (const reply of [reviewer.get(id!), reviewer.list(), reviewer.get(`vrf_${'0'.repeat(32)}`), start(standIn, 'network_confirms')]) {
      expect(reply.headers?.['cache-control']).toBe('no-store')
    }
  })

  test('longest waiting puts the waiting cases first, oldest on top, then the rest newest first', () => {
    const { standIn, as } = client()
    const old = seed(standIn, 'rejected', '121', 40).id
    const newer = seed(standIn, 'verified_valid', '122', 3).id
    const short = seed(standIn, 'waiting', '123', 5).id
    const long = seed(standIn, 'waiting', '124', 9).id
    const items = (as().list({ sort: 'longest_waiting' }).body as { items: { verification_id: string }[] }).items
    expect(items.map((i) => i.verification_id)).toEqual([long, short, newer, old])
    expect(code(as().list({ status: 'x' }))).toBe('invalid_request')
  })

  test('possession is not_verified only after the code attempts are used up', () => {
    const { standIn, as } = client()
    const reviewer = as()
    for (const kind of ['unproven', 'denied_sim_swap', 'in_progress'] as const) {
      expect((reviewer.get(seed(standIn, kind, '123', 2).id).body as { possession: string }).possession, kind).toBe('pending')
    }
  })

  test('collect_by runs from the oldest observation and stays while evidence may still be asked for', () => {
    const { standIn, as } = client()
    const record = seed(standIn, 'waiting', '123', 10)
    const reviewer = as()
    type Evidence = { evidence: { collect_by?: string } }
    const seen = Date.parse(record.signals!.sim_swap.observed_at!)
    const approved = (reviewer.decide(record.id, approve()).body as Evidence).evidence
    expect(Date.parse(approved.collect_by!)).toBe(seen + 30 * 60_000)
    record.evidence.issuedAt = standIn.now()
    record.evidence.expiresAt = standIn.now() + 120_000
    expect((reviewer.get(record.id).body as Evidence).evidence).toMatchObject({ state: 'valid', collect_by: approved.collect_by })
  })

  test('a later check that finds a SIM swap closes the case waiting for that number, and no other', () => {
    const { standIn } = client()
    const waiting = (number: string) => {
      const record = standIn.records.get((start(standIn, 'manual_review', number).body as { verification_id: string }).verification_id)!
      const headers = () => ({ ...key(), 'TG-Session-Binding': 'A'.repeat(43) })
      const path = `/v1/verifications/${record.id}`
      standIn.handle({ method: 'POST', path: `${path}/code`, headers: headers(), body: { channel: 'sms' } })
      standIn.handle({ method: 'POST', path: `${path}/otp`, headers: headers(), body: { code: record.messages[0]!.code, end_user_ip: '127.0.0.1' } })
      expect(record.status).toBe('manual_review')
      return record
    }
    const [hit, other] = [waiting('+447700900123'), waiting('+447700900124')]
    start(standIn, 'sim_swap_detected', '+447700900123')
    expect([hit.status, hit.review.state]).toEqual(['denied', 'closed'])
    expect([other.status, other.review.state]).toEqual(['manual_review', 'pending'])
  })
})
