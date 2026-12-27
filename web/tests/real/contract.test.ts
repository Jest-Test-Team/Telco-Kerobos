/** The real service's answers, checked against the contract. Direct API calls, no browser. */
import { randomBytes, randomInt } from 'node:crypto'
import { describe, expect, test } from 'vitest'
import { DEMO_SCENARIOS } from '../../src/shared/types'
import { errorsFor, responseSchema } from '../unit/schema'
import { closeWaitingCases, freshNumber, realService, relyingKey } from './settings'

const { url, key } = realService()
const later = ['check_outcome_unknown']

async function call(route: string, method: 'GET' | 'POST', path: string, binding: string, body?: unknown, as: string = key) {
  const response = await fetch(url + path, {
    method,
    headers: {
      Authorization: `Bearer ${as}`, 'TG-Session-Binding': binding,
      ...(body ? { 'Content-Type': 'application/json', 'Idempotency-Key': randomBytes(16).toString('hex') } : {}),
    },
    body: body ? JSON.stringify(body) : undefined,
  })
  const answer = (await response.json()) as any
  expect(errorsFor(responseSchema(route, method.toLowerCase(), response.status), answer), `${method} ${route} ${response.status} ${JSON.stringify(answer)}`).toBeNull()
  return { status: response.status, body: answer, retryAfter: response.headers.get('retry-after') }
}

/** A refusal by a limit: `429 rate_limited` with its scope and the same wait in the header and the body. */
function expectLimited(answer: Awaited<ReturnType<typeof call>>, scope: string) {
  expect(answer.status).toBe(429)
  expect(answer.body).toMatchObject({ code: 'rate_limited', limit_scope: scope })
  expect(answer.body.retry_after_seconds).toBeGreaterThan(0)
  expect(answer.retryAfter).toBe(String(answer.body.retry_after_seconds))
}

/**
 * The contract's one outcome for a full queue (openapi.yaml, "Queue cap and shares"): `unavailable`, restart
 * allowed, no decision, reason `review_queue_full`. Only a proven case is ever queued, so it shows after the code.
 * The scenario fills nothing: the case takes no place.
 */
test('review_queue_full: a proven number is neither approved nor queued', async () => {
  const binding = randomBytes(32).toString('base64url')
  const ip = `10.${randomInt(256)}.${randomInt(256)}.${randomInt(1, 255)}`
  const started = await call('/v1/verifications', 'POST', '/v1/verifications', binding, {
    phone_number: freshNumber(),
    country: 'GB', methods: ['sms_otp'], purpose: 'transaction', audience: 'routekit',
    transaction: { id: `txn_${randomBytes(8).toString('hex')}`, digest: randomBytes(32).toString('base64url') },
    session_binding: binding, initiator_ref: `demo_${randomBytes(8).toString('hex')}`, end_user_ip: ip, locale: 'en',
    demo_scenario: 'review_queue_full',
  })
  expect(started.status).toBe(201)
  expect(started.body.status).toBe('code_available')
  const id = started.body.verification_id
  const path = `/v1/verifications/${id}`
  expect((await call('/v1/verifications/{verification_id}/code', 'POST', `${path}/code`, binding, { channel: 'sms' })).status).toBe(200)
  const inbox = await call('/v1/demo/inbox', 'GET', `/v1/demo/inbox?verification_id=${id}`, binding)
  const code: string = inbox.body.messages[0].code
  const checked = await call('/v1/verifications/{verification_id}/otp', 'POST', `${path}/otp`, binding, { code, end_user_ip: ip })
  const view = await call('/v1/verifications/{verification_id}', 'GET', path, binding)
  for (const answer of [checked, view]) {
    expect(answer.status).toBe(200)
    expect(answer.body).toMatchObject({ status: 'unavailable', next_actions: ['restart'] })
    // The person is told neither the queue nor anything about risk.
    expect(JSON.stringify(answer.body)).not.toMatch(/queue|decision|signals/)
  }
  const result = await call('/v1/verifications/{verification_id}/result', 'GET', `${path}/result`, binding, undefined, relyingKey())
  expect(result.status).toBe(200)
  expect(result.body).toMatchObject({ status: 'unavailable', possession: 'verified', system_decision: null, decision: null, decision_source: null })
  expect(result.body.decision_reasons).toContain('review_queue_full')
})

describe.each(DEMO_SCENARIOS.filter((s) => !later.includes(s) && s !== 'review_queue_full'))('%s', (scenario) => {
  test('every answer matches the contract', async () => {
    const binding = randomBytes(32).toString('base64url')
    const ip = `192.0.2.${1 + Math.floor(Math.random() * 250)}`
    const number = freshNumber()
    const started = await call('/v1/verifications', 'POST', '/v1/verifications', binding, {
      phone_number: number,
      country: 'GB', methods: ['number_verification', 'sms_otp', 'voice_otp'], purpose: 'transaction', audience: 'routekit',
      transaction: { id: `txn_${randomBytes(8).toString('hex')}`, digest: randomBytes(32).toString('base64url') },
      session_binding: binding, initiator_ref: `demo_${randomBytes(8).toString('hex')}`, end_user_ip: ip, locale: 'en', demo_scenario: scenario,
    })
    if (scenario === 'rate_limited') return expectLimited(started, 'ip')
    expect(started.status).toBe(201)
    const id = started.body.verification_id
    const path = `/v1/verifications/${id}`
    await call('/v1/verifications/{verification_id}', 'GET', path, binding)
    if (started.body.status !== 'code_available') return
    const code = '/v1/verifications/{verification_id}/code'
    let sent = await call(code, 'POST', `${path}/code`, binding, { channel: 'sms' })
    if (scenario === 'code_cooldown') {
      // The first code goes out; the cooldown then refuses the next request.
      expect(sent.status).toBe(200)
      return expectLimited(await call(code, 'POST', `${path}/code`, binding, { channel: 'sms' }), 'code_checks')
    }
    if (sent.status === 503) sent = await call(code, 'POST', `${path}/code`, binding, { channel: 'voice' })
    const inbox = await call('/v1/demo/inbox', 'GET', `/v1/demo/inbox?verification_id=${id}`, binding)
    const value: string | undefined = inbox.body.messages[0]?.code
    if (!value) return
    const otp = '/v1/verifications/{verification_id}/otp'
    await call(otp, 'POST', `${path}/otp`, binding, { code: value === '000000' ? '111111' : '000000', end_user_ip: ip })
    await call(otp, 'POST', `${path}/otp`, binding, { code: value, end_user_ip: ip })
    const last = await call('/v1/verifications/{verification_id}', 'GET', path, binding)
    if (last.body.status === 'manual_review') await closeWaitingCases(number)
  })
})

test.each(later)('%s is refused until a later phase', async (scenario) => {
  const binding = randomBytes(32).toString('base64url')
  const answer = await call('/v1/verifications', 'POST', '/v1/verifications', binding, {
    phone_number: '+447700900999', methods: ['sms_otp'], purpose: 'transaction', audience: 'routekit',
    transaction: { id: 'txn_later', digest: randomBytes(32).toString('base64url') },
    session_binding: binding, initiator_ref: 'demo_later', end_user_ip: '192.0.2.251', demo_scenario: scenario,
  })
  expect(answer.status).toBe(400)
})
