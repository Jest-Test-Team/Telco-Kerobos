import { randomBytes } from 'node:crypto'
import { describe, expect, test } from 'vitest'
import { StandIn } from '../../src/server/standin/core'
import type { UpstreamRequest } from '../../src/server/upstream'
import { DEMO_SCENARIOS } from '../../src/shared/types'
import { errorsFor, responseSchema, spec } from './schema'

const binding = 'A'.repeat(43)
const key = () => randomBytes(16).toString('hex')
const startBody = (scenario: string) => ({
  phone_number: '+447700900123', methods: ['number_verification', 'sms_otp', 'voice_otp'], purpose: 'transaction',
  audience: 'routekit', transaction: { id: 'txn_1', digest: 'B'.repeat(43) }, session_binding: binding,
  initiator_ref: 'demo_1', end_user_ip: '127.0.0.1', locale: 'en', demo_scenario: scenario,
})

function client() {
  const standIn = new StandIn()
  const seen = new Set<string>()
  /** Sends a request and checks the answer against the contract. */
  const call = (route: string, request: UpstreamRequest) => {
    const reply = standIn.handle(request)
    const method = request.method.toLowerCase()
    expect(errorsFor(responseSchema(route, method, reply.status), reply.body), `${route} ${reply.status}`).toBeNull()
    seen.add(`${reply.status} ${(reply.body as { code?: string }).code ?? (reply.body as { status?: string }).status}`)
    return reply
  }
  const post = (route: string, path: string, body: unknown, idempotency = key()) =>
    call(route, { method: 'POST', path, body, headers: { 'Idempotency-Key': idempotency, 'TG-Session-Binding': binding } })
  return {
    standIn,
    seen,
    call,
    start: (scenario: string, idempotency?: string) => post('/v1/verifications', '/v1/verifications', startBody(scenario), idempotency),
    send: (id: string, channel = 'sms') =>
      post('/v1/verifications/{verification_id}/code', `/v1/verifications/${id}/code`, { channel, locale: 'en' }),
    otp: (id: string, code: string) =>
      post('/v1/verifications/{verification_id}/otp', `/v1/verifications/${id}/otp`, { code, end_user_ip: '127.0.0.1' }),
    view: (id: string, as = binding) =>
      call('/v1/verifications/{verification_id}', { method: 'GET', path: `/v1/verifications/${id}`, headers: { 'TG-Session-Binding': as } }),
    inbox: (id: string) => call('/v1/demo/inbox', { method: 'GET', path: '/v1/demo/inbox', query: { verification_id: id } }),
  }
}
const id = (reply: { body: unknown }) => (reply.body as { verification_id: string }).verification_id
const codeOf = (standIn: StandIn, verification: string) => standIn.records.get(verification)!.code!.value
const wrong = (code: string) => (code === '000000' ? '111111' : '000000')

describe('the stand-in answers as the contract says', () => {
  test('the demo scenarios it offers are exactly the contract’s', () => {
    expect([...DEMO_SCENARIOS].sort()).toEqual([...spec.components.schemas.StartVerificationRequest.properties.demo_scenario.enum].sort())
  })

  test.each(DEMO_SCENARIOS)('every step of %s', (scenario) => {
    const { standIn, start, send, otp, view, inbox } = client()
    const started = start(scenario)
    if (started.status !== 201) return expect(scenario).toBe('rate_limited')
    const verification = id(started)
    view(verification)
    if ((started.body as { status: string }).status !== 'code_available') return
    let sent = send(verification)
    if (sent.status === 503) sent = send(verification, 'voice')
    inbox(verification)
    view(verification)
    if (sent.status !== 200 || (sent.body as { status: string }).status !== 'code_sent') return
    let checked = otp(verification, codeOf(standIn, verification))
    if (checked.status === 409) checked = otp(verification, codeOf(standIn, verification))
    view(verification)
    standIn.decide(verification, 'approve')
    view(verification)
  })

  test('failures, pauses, limits and expiry', () => {
    const c = client()
    const first = id(c.start('network_unavailable'))
    c.view(first, 'C'.repeat(43))
    c.otp(first, '123456') // no code yet
    c.send(first)
    c.send(first) // too soon
    c.otp(first, wrong(codeOf(c.standIn, first)))
    c.standIn.advance(61)
    c.send(first, 'voice')
    c.standIn.advance(61)
    c.send(first) // no sends left
    c.standIn.advance(5 * 60)
    c.otp(first, codeOf(c.standIn, first)) // code expired
    c.standIn.advance(15 * 60)
    c.otp(first, '123456') // verification expired
    c.send(first)
    c.view(first)

    const second = id(c.start('network_not_confirmed'))
    c.send(second)
    for (let n = 0; n < 5; n++) c.otp(second, wrong(c.standIn.records.get(second)!.code?.value ?? ''))
    c.view(second)

    const third = id(c.start('manual_review'))
    c.send(third)
    c.otp(third, codeOf(c.standIn, third))
    c.standIn.advance(20 * 60)
    c.view(third)

    for (const decision of ['reject', 'sim_swap'] as const) {
      const next = id(c.start('manual_review'))
      c.send(next)
      c.otp(next, codeOf(c.standIn, next))
      c.standIn.decide(next, decision)
      c.view(next)
    }
    expect([...c.seen]).toEqual(expect.arrayContaining([
      '404 not_found', '409 invalid_state', '429 rate_limited', '422 code_incorrect', '409 send_limit_reached',
      '409 code_expired', '410 verification_expired', '409 attempts_exhausted', '200 failed', '200 expired', '200 denied',
    ]))
  })

  test.each(['sms', 'voice'])('after a text and then a %s, no send is offered and a late one is refused', (second) => {
    const c = client()
    const v = id(c.start('network_unavailable'))
    expect((c.send(v).body as { next_actions: string[] }).next_actions).toEqual(['submit_code', 'resend_code', 'send_voice', 'restart'])
    c.standIn.advance(61)
    expect((c.send(v, second).body as { next_actions: string[] }).next_actions).toEqual(['submit_code', 'restart'])
    for (const channel of ['sms', 'voice']) {
      // At once and after the 60 s wait alike: waiting does not help, so no retry time.
      for (const wait of [0, 61]) {
        c.standIn.advance(wait)
        const late = c.send(v, channel)
        expect(late.status).toBe(409)
        expect(late.body).toMatchObject({ code: 'send_limit_reached' })
        expect(late.body).not.toHaveProperty('retry_after_seconds')
      }
    }
    expect((c.otp(v, codeOf(c.standIn, v)).body as { status: string }).status).toBe('verified')
  })

  test('number errors and idempotency', () => {
    const c = client()
    const replay = 'R'.repeat(32)
    const a = c.start('network_confirms', replay)
    expect(c.start('network_confirms', replay).body).toEqual(a.body)
    expect(c.start('denied', replay).status).toBe(422)
    for (const [phone, code] of [['+44123', 'invalid_number'], ['+442079460000', 'unsupported_number']]) {
      const reply = c.standIn.handle({
        method: 'POST', path: '/v1/verifications', headers: { 'Idempotency-Key': key() },
        body: { ...startBody('network_confirms'), phone_number: phone },
      })
      expect(errorsFor(responseSchema('/v1/verifications', 'post', reply.status), reply.body)).toBeNull()
      expect(reply.body).toMatchObject({ code })
    }
  })

  test('messages older than ten minutes are gone', () => {
    const c = client()
    const v = id(c.start('network_unavailable'))
    c.send(v)
    c.standIn.advance(601)
    expect(c.inbox(v).body).toEqual({ messages: [] })
  })
})

describe('the contract’s own examples', () => {
  const examples: [string, string[], unknown][] = []
  for (const [route, methods] of Object.entries<any>(spec.paths)) {
    if (!/^\/v1\/(verifications(\/\{verification_id\}(\/(code|otp))?)?|demo\/inbox)$/.test(route)) continue
    for (const [method, operation] of Object.entries<any>(methods)) {
      for (const status of Object.keys(operation.responses)) {
        const content = operation.responses[status].content
        const media = content && (Object.values(content)[0] as any)
        for (const [name, example] of Object.entries<any>(media?.examples ?? {})) {
          examples.push([`${method} ${route} ${status} ${name}`, responseSchema(route, method, Number(status)), example.value])
        }
      }
    }
  }
  test.each(examples)('%s matches its schema', (_name, schema, value) => {
    expect(errorsFor(schema, value)).toBeNull()
  })
})

test('the schema check rejects answers the contract does not allow', () => {
  const schema = responseSchema('/v1/verifications/{verification_id}', 'get', 200)
  const good = spec.paths['/v1/verifications/{verification_id}'].get.responses['200'].content['application/json'].examples.approved.value
  expect(errorsFor(schema, good)).toBeNull()
  expect(errorsFor(schema, { ...good, signals: {} })).toContain('additional properties')
  expect(errorsFor(schema, { ...good, status: 'ok' })).not.toBeNull()
})
