import { NextRequest } from 'next/server'
import { afterEach, describe, expect, test, vi } from 'vitest'
import { current, handle } from '../../src/server/bff'
import { loadConfig } from '../../src/server/config'
import { blockEvidence, readSession } from '../../src/server/operator/bff'
import { ContractError, sanitiseProblem, sanitiseView } from '../../src/server/sanitise'

const view = {
  verification_id: `vrf_${'0'.repeat(32)}`, status: 'code_available', next_actions: ['send_sms'], phone_masked: '+44 ••••••• 123',
  method: null, network_check: { result: 'unavailable', reason: 'timeout' }, expires_at: '2026-12-27T10:15:00Z',
  server_time: '2026-12-27T10:00:00Z', support_reference: 'TG-7F3K2Q', provider_mode: 'mock',
}

describe('which service answers is set by configuration only', () => {
  test.each([
    [{}],
    [{ TELCOGUARD_BACKEND: 'api' }],
    [{ TELCOGUARD_BACKEND: 'standin', TELCOGUARD_API_URL: 'http://127.0.0.1:8080' }],
    [{ TELCOGUARD_BACKEND: 'standin', TELCOGUARD_API_KEY: 'x' }],
    [{ TELCOGUARD_BACKEND: 'mock' }],
  ])('refuses %o', (env) => {
    expect(() => loadConfig(env as unknown as NodeJS.ProcessEnv)).toThrow()
  })
})

describe('what may reach the browser', () => {
  test('only the listed fields are passed on', () => {
    const passed = sanitiseView({
      ...view, signals: { sim_swap: { state: 'detected' } }, decision_reasons: ['sim_swap_detected'], review: { state: 'pending' },
      phone_number: '+447700900123', network_check: { result: 'unavailable', reason: 'sim_swap_detected' },
    })
    expect(JSON.stringify(passed)).not.toMatch(/sim_swap|signals|review|447700900123|verification_id/)
  })

  test.each([
    { phone_masked: '+447700900123' },
    { provider_mode: 'production' },
    { status: 'something_new' },
    { status: 'code_sent' },
  ])('refuses %o', (change) => {
    expect(() => sanitiseView({ ...view, ...change })).toThrow(ContractError)
  })

  test('problem details are reduced to the code and its numbers', () => {
    expect(sanitiseProblem(403, { code: 'forbidden', detail: '+447700900123' })).toEqual({ code: 'service_unavailable' })
    expect(sanitiseProblem(401, { code: 'unauthorized' }, '5')).toEqual({ code: 'service_unavailable' })
    expect(sanitiseProblem(429, { code: 'rate_limited', limit_scope: 'code_checks', retry_after_seconds: 840, title: 'x' }))
      .toEqual({ code: 'rate_limited', limit_scope: 'code_checks', retry_after_seconds: 840 })
  })
})

describe('what is logged when the service cannot be read', () => {
  afterEach(() => {
    vi.unstubAllEnvs()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  const SECRET = '+447700900456 314159' // a fictional number and code
  const thrown = (name: string) => () => Promise.reject(Object.assign(new Error(SECRET), { name }))

  test.each([
    ['not JSON', 'api', async () => new Response(SECRET)],
    ['wrong shape', 'api', async () => Response.json({ status: SECRET })],
    ['timed out', 'api', thrown('TimeoutError')],
    ['unreachable', 'api', thrown('TypeError')],
    ['bad configuration', SECRET, async () => new Response()],
  ])('%s: our own words only', async (words, backend, answer) => {
    vi.stubEnv('TELCOGUARD_BACKEND', backend)
    vi.stubEnv('TELCOGUARD_API_URL', 'http://127.0.0.1:9')
    vi.stubEnv('TELCOGUARD_API_KEY', 'test-key')
    vi.stubGlobal('fetch', answer)
    const logged = vi.spyOn(console, 'error').mockImplementation(() => {})
    const request = new NextRequest('http://127.0.0.1/api/verification', {
      headers: { cookie: `tg_session=${'A'.repeat(43)}; tg_vrf=vrf_${'0'.repeat(32)}` },
    })
    const response = await handle(request, current)
    expect(await response.json()).toEqual({ state: 'problem', problem: { code: 'service_unavailable' } })
    expect(logged.mock.calls).toEqual([[`verification route failed: ${words}`]])
  })

  test.each([
    ['wrong shape', 'api', async () => new Response(SECRET)],
    ['timed out', 'api', thrown('TimeoutError')],
    ['unreachable', 'api', thrown('TypeError')],
    ['unreachable', 'api', thrown(SECRET)],
    ['bad configuration', SECRET, async () => new Response()],
  ])('%s: our own words only, on the dashboard too', async (words, backend, answer) => {
    vi.stubEnv('TELCOGUARD_BACKEND', backend)
    vi.stubEnv('TELCOGUARD_API_URL', 'http://127.0.0.1:9')
    vi.stubEnv('TELCOGUARD_API_KEY', 'test-key')
    vi.stubGlobal('fetch', answer)
    const logged = vi.spyOn(console, 'error').mockImplementation(() => {})
    const request = new NextRequest('http://127.0.0.1/api/operator/session', {
      headers: { cookie: `__Host-tg_operator=${'A'.repeat(43)}` },
    })
    const response = await readSession(request)
    expect(await response.json()).toEqual({ ok: false, problem: { code: 'service_unavailable' } })
    expect(logged.mock.calls).toEqual([[`operator route failed: ${words}`]])
  })
})

test('a change our own server refuses is marked as never sent to the service', async () => {
  const request = new NextRequest('http://127.0.0.1/api/operator/verifications', { method: 'POST' })
  const response = await blockEvidence(request, `vrf_${'0'.repeat(32)}`)
  expect(await response.json()).toEqual({ ok: false, problem: { code: 'csrf_failed', unsent: true } })
})
