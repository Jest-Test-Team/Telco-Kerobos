/** What may reach an operator's page, and which service is asked. */
import { describe, expect, test } from 'vitest'
import { loadConfig } from '../../src/server/config'
import { sanitiseCase, sanitiseOperatorProblem } from '../../src/server/operator/sanitise'
import { ContractError } from '../../src/server/sanitise'
import { StandIn } from '../../src/server/standin/core'
import { seed } from '../../src/server/standin/seed'
import { hasLongNumber, reasonProblem } from '../../src/shared/operator'

const standIn = new StandIn()
const record = seed(standIn, 'approved', '123', 2)
const good = standIn.operators.view(record, standIn.operators.accounts.reviewer_a, true)
const NUMBER = '+447700900123'

describe('what may reach an operator’s page', () => {
  test('only listed fields pass, and free text with a number is withheld', () => {
    const review = good['review'] as { history: Record<string, unknown>[] }
    const passed = sanitiseCase({
      ...good, phone_number: NUMBER, initiator_ref: NUMBER,
      signals: { ...(good['signals'] as object), extra: NUMBER },
      review: { ...review, note: NUMBER, history: [{ ...review.history[0], note: NUMBER, reason: 'Rang 07700 900 123', actor: { type: 'operator', display_name: NUMBER } }] },
    })
    expect(JSON.stringify(passed)).not.toMatch(/7700\s?900/)
    expect(passed.review.history![0]!.reason).toEqual({ withheld: true })
  })

  test.each([
    { phone_masked: NUMBER }, { support_reference: '447700900123' }, { audience: '447700900123' }, { status: NUMBER },
    { purpose: NUMBER }, { created_at: NUMBER }, { provider_mode: 'production' }, { verification_id: NUMBER },
    { signals: { sim_swap: { state: 'not_detected' } } }, { unresolved_signal_count: 447700900123 },
    { signals: { sim_swap: { state: 'clean' }, network_number_mismatch: { state: 'not_detected' } } },
  ])('refuses %o, without repeating the value', (change) => {
    let thrown: unknown
    try { sanitiseCase({ ...good, ...change }) } catch (error) { thrown = error }
    expect(thrown).toBeInstanceOf(ContractError)
    expect((thrown as Error).message).not.toContain('7700')
  })

  test('problems keep only the code, the wait and who won', () => {
    expect(sanitiseOperatorProblem(429, { code: 'rate_limited', retry_after_seconds: 447700900123 })).toEqual({ code: 'rate_limited' })
    expect(sanitiseOperatorProblem(501, null)).toEqual({ code: 'not_implemented' })
    expect(sanitiseOperatorProblem(500, null)).toEqual({ code: 'internal_error' })
    expect(sanitiseOperatorProblem(502, 'bad gateway')).toEqual({ code: 'internal_error' })
    expect(sanitiseOperatorProblem(503, null)).toEqual({ code: 'service_unavailable' })
    expect(sanitiseOperatorProblem(409, {
      code: 'review_already_decided', detail: NUMBER,
      winning_decision: { decision: 'reject', actor_display_name: NUMBER, decided_at: '2026-12-27T10:00:00Z' },
    })).toEqual({ code: 'review_already_decided', winning_decision: { decision: 'reject', actor_display_name: '—', decided_at: '2026-12-27T10:00:00Z' } })
  })

  test('a number is found however it is spaced or written', () => {
    for (const text of ['0770 090 0123', '07700-900-123', '+44 (7700) 900123', '０７７００９００１２３', '1.2.3.4.5.6']) expect(hasLongNumber(text), text).toBe(true)
    expect(reasonProblem('Ticket 12345, seen at counter 7')).toBe(null)
    expect(reasonProblem('客戶已由客服確認')).toBe(null)
    expect(reasonProblem('Checked\u0000 by desk')).toBe('reason_nul')
    // A full-width or small `@` is an `@` once the text is in form NFKC.
    for (const at of ['\uFF20', '\uFE6B']) expect(reasonProblem(`mail a${at}b.example`)).toBe('reason_personal')
  })
})

describe('which service answers the operator routes', () => {
  const env = (values: Record<string, string>) => values as unknown as NodeJS.ProcessEnv

  test('a configured real service gets no stand-in and no simulated sign-in', () => {
    const config = loadConfig(env({ TELCOGUARD_BACKEND: 'api', TELCOGUARD_API_KEY: 'k' }))
    expect(config.standIn).toBeUndefined()
    expect(config.operator).not.toBe(config.upstream)
  })

  test('the stand-in is used only when it alone is configured', () => {
    expect(loadConfig(env({ TELCOGUARD_BACKEND: 'standin' })).standIn).toBeDefined()
  })
})
