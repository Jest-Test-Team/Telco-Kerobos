import { describe, expect, test } from 'vitest'
import { settlesPress } from '../../src/shared/operator'

const refused = (code: string) => ({ ok: false as const, problem: { code } })

describe('which answers settle a press, so its idempotency key is forgotten', () => {
  test('success', () => expect(settlesPress({ ok: true, data: null })).toBe(true))

  test.each([
    'invalid_request', 'review_already_decided', 'review_version_conflict', 'review_not_pending',
    'possession_not_proven', 'invalid_state', 'reason_required', 'reason_invalid', 'acknowledgement_required',
    'idempotency_mismatch',
  ])('%s: a definite answer', (code) => expect(settlesPress(refused(code))).toBe(true))

  test.each([
    // 401, 403 and 404: the service refuses before it looks at the key, and an earlier try may be saved under it.
    'unauthorized', 'reauth_required', 'forbidden', 'csrf_failed', 'self_review_forbidden', 'not_found',
    // No answer, or none that is stored.
    'network', 'internal_error', 'service_unavailable', 'not_implemented', 'rate_limited', 'idempotency_in_progress',
    'something_new',
  ])('%s: the key is kept', (code) => expect(settlesPress(refused(code))).toBe(false))
})
