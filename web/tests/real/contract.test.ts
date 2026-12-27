/** The real service's answers, checked against the contract. Direct API calls, no browser. */
import { randomBytes } from 'node:crypto'
import { describe, expect, test } from 'vitest'
import { DEMO_SCENARIOS } from '../../src/shared/types'
import { errorsFor, responseSchema } from '../unit/schema'
import { closeWaitingCases, freshNumber, realService } from './settings'

const { url, key } = realService()
const later = ['review_queue_full', 'check_outcome_unknown']

async function call(route: string, method: 'GET' | 'POST', path: string, binding: string, body?: unknown) {
  const response = await fetch(url + path, {
    method,
    headers: {
      Authorization: `Bearer ${key}`, 'TG-Session-Binding': binding,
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

describe.each(DEMO_SCENARIOS.filter((s) => !later.includes(s)))('%s', (scenario) => {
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
