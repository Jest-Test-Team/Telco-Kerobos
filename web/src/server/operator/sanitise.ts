/**
 * What the dashboard's pages receive is rebuilt here field by field from the service's answer: only listed
 * fields and listed values pass, and text that could hold a phone number is refused or withheld. So a service
 * that answers with more than the contract allows cannot put a number on an operator's screen.
 */
import {
  ACTIONS, DECISIONS, DECISION_REASONS, EVIDENCE_STATES, GAPS, HISTORY_DECISIONS, METHODS, NETWORK_RESULTS,
  NOT_ISSUED_REASONS, PERMISSIONS, POSSESSIONS, PURPOSES, REVIEW_STATES, SIGNAL_NAMES, SIGNAL_REASONS,
  SIGNAL_STATES, UNAVAILABLE_REASONS, hasLongNumber,
  type Case, type CasePage, type Evidence, type FreeText, type HistoryEntry, type OperatorProblem, type Review,
  type SessionView, type Signal,
} from '../../shared/operator.ts'
import { STATUSES } from '../../shared/types.ts'
import { ContractError } from '../sanitise.ts'

type Dict = Record<string, unknown>

/** Never put the value in the message: it is logged. */
function need(condition: unknown, what: string): asserts condition {
  if (!condition) throw new ContractError(`unexpected ${what} from the operator service`)
}
const isDict = (value: unknown): value is Dict => typeof value === 'object' && value !== null && !Array.isArray(value)
const dict = (value: unknown, what: string): Dict => {
  need(isDict(value), what)
  return value
}
function one<const T extends readonly string[]>(list: T, value: unknown, what: string): T[number] {
  need(typeof value === 'string' && list.includes(value), what)
  return value
}
function many<const T extends readonly string[]>(list: T, value: unknown, what: string): T[number][] {
  need(Array.isArray(value), what)
  return value.map((item) => one(list, item, what))
}
const time = (value: unknown, what: string): string => {
  need(typeof value === 'string' && /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{1,9})?(Z|[+-]\d\d:\d\d)$/.test(value), what)
  return value
}
/** Bounded, so that a number field cannot carry a phone number onto the screen either. */
const count = (value: unknown, what: string, max = 100_000): number => {
  need(Number.isInteger(value) && (value as number) >= 0 && (value as number) <= max, what)
  return value as number
}
/** A short label. Refused if it could carry a number or an address. */
const label = (value: unknown, pattern: RegExp, what: string): string => {
  need(typeof value === 'string' && pattern.test(value) && !hasLongNumber(value, 7) && !value.includes('@'), what)
  return value
}
const maskedNumber = (value: unknown): string => {
  need(typeof value === 'string' && /^\+\d{1,3} [•*]+ ?\d{3}$/.test(value), 'phone_masked')
  return value
}
const freeText = (value: unknown): FreeText => {
  need(typeof value === 'string', 'reason')
  return value.length > 500 || hasLongNumber(value) || /[@＠]/.test(value) ? { withheld: true } : { text: value }
}
const name = (value: unknown): string =>
  typeof value === 'string' && value.length <= 80 && !hasLongNumber(value) && !value.includes('@') ? value : '—'
const operatorId = (value: unknown): string => {
  need(typeof value === 'string' && /^opr_[0-9a-f]{32}$/.test(value), 'operator id')
  return value
}
const mock = (value: unknown) => need(value === 'mock', 'provider_mode')

/** Only the fields that are present, each through its own check. */
function optional<T extends object>(source: Dict, checks: { [K in keyof T]?: (value: unknown) => T[K] }): Partial<T> {
  const result: Dict = {}
  for (const [key, check] of Object.entries(checks) as [string, (value: unknown) => unknown][]) {
    if (source[key] !== undefined && source[key] !== null) result[key] = check(source[key])
  }
  return result as Partial<T>
}

export function sanitiseSession(body: unknown): SessionView {
  const session = dict(body, 'session')
  const operator = dict(session['operator'], 'operator')
  const csrf = session['csrf_token']
  need(typeof csrf === 'string' && /^[\x21-\x7e]{1,128}$/.test(csrf), 'csrf_token')
  return {
    operator: {
      operator_id: operatorId(operator['operator_id']),
      display_name: name(operator['display_name']),
      permissions: many(PERMISSIONS, operator['permissions'], 'permissions'),
    },
    csrf_token: csrf,
    idle_expires_at: time(session['idle_expires_at'], 'idle_expires_at'),
    absolute_expires_at: time(session['absolute_expires_at'], 'absolute_expires_at'),
    decision_auth_expires_at: time(session['decision_auth_expires_at'], 'decision_auth_expires_at'),
    server_time: time(session['server_time'], 'server_time'),
  }
}

function sanitiseSignal(body: unknown): Signal {
  const s = dict(body, 'signal')
  return {
    state: one(SIGNAL_STATES, s['state'], 'signal.state'),
    ...optional<Signal>(s, {
      reason: (v) => one(SIGNAL_REASONS, v, 'signal.reason'),
      source: (v) => label(v, /^[A-Za-z0-9._-]{1,64}$/, 'signal.source'),
      environment: (v) => (mock(v), 'mock'),
      observed_at: (v) => time(v, 'observed_at'),
      window_hours: (v) => count(v, 'window_hours', 2400),
    }),
  }
}

function sanitiseEvidence(body: unknown): Evidence {
  const e = dict(body, 'evidence')
  const state = one(EVIDENCE_STATES, e['state'], 'evidence.state')
  need(state !== 'blocked' || e['blocked_at'], 'evidence.blocked_at')
  return {
    state,
    ...optional<Evidence>(e, {
      not_issued_reason: (v) => one(NOT_ISSUED_REASONS, v, 'not_issued_reason'),
      collect_by: (v) => time(v, 'collect_by'),
      issued_at: (v) => time(v, 'issued_at'),
      expires_at: (v) => time(v, 'evidence.expires_at'),
      audience: (v) => label(v, /^[a-z0-9][a-z0-9._-]{1,63}$/, 'audience'),
      purpose: (v) => one(PURPOSES, v, 'purpose'),
      crypto_profile: (v) => one(['tg-hybrid-1'], v, 'crypto_profile'),
      decision_source: (v) => one(['policy', 'manual_review'], v, 'decision_source'),
      consumed_at: (v) => time(v, 'consumed_at'),
      blocked_at: (v) => time(v, 'blocked_at'),
    }),
  }
}

function sanitiseEntry(body: unknown): HistoryEntry {
  const h = dict(body, 'history entry')
  const actor = dict(h['actor'], 'actor')
  return {
    actor: {
      type: one(['system', 'operator'], actor['type'], 'actor.type'),
      ...optional<HistoryEntry['actor']>(actor, { id: operatorId, display_name: name }),
    },
    decision: one(HISTORY_DECISIONS, h['decision'], 'history.decision'),
    decided_at: time(h['decided_at'], 'decided_at'),
    ...optional<{ reason: FreeText }>(h, { reason: freeText }),
    ...optional<HistoryEntry>(h, {
      reason_codes: (v) => many(DECISION_REASONS, v, 'reason_codes'),
      acknowledged_gaps: (v) => many(GAPS, v, 'acknowledged_gaps'),
    }),
  }
}

function sanitiseReview(body: unknown): Review {
  const r = dict(body, 'review')
  return {
    state: one(REVIEW_STATES, r['state'], 'review.state'),
    allowed_actions: r['allowed_actions'] === undefined ? [] : many(ACTIONS, r['allowed_actions'], 'allowed_actions'),
    ...optional<Review>(r, {
      version: (v) => count(v, 'review.version'),
      requested_at: (v) => time(v, 'requested_at'),
      expires_at: (v) => time(v, 'review.expires_at'),
      unavailable_reason: (v) => one(UNAVAILABLE_REASONS, v, 'unavailable_reason'),
      required_gaps: (v) => many(GAPS, v, 'required_gaps'),
      history: (v) => {
        need(Array.isArray(v), 'history')
        return v.map(sanitiseEntry)
      },
    }),
  }
}

export function sanitiseCase(body: unknown): Case {
  const c = dict(body, 'verification')
  mock(c['provider_mode'])
  const id = c['verification_id']
  need(typeof id === 'string' && /^vrf_[0-9a-f]{32}$/.test(id), 'verification_id')
  const signals = c['signals'] === undefined ? undefined : dict(c['signals'], 'signals')
  return {
    verification_id: id,
    status: one(STATUSES, c['status'], 'status'),
    purpose: one(PURPOSES, c['purpose'], 'purpose'),
    phone_masked: maskedNumber(c['phone_masked']),
    possession: one(POSSESSIONS, c['possession'], 'possession'),
    system_decision: c['system_decision'] === null ? null : one(DECISIONS, c['system_decision'], 'system_decision'),
    decision: c['decision'] === null ? null : one(DECISIONS, c['decision'], 'decision'),
    decision_reasons:
      c['decision_reasons'] === undefined ? [] : many(DECISION_REASONS, c['decision_reasons'], 'decision_reasons'),
    created_at: time(c['created_at'], 'created_at'),
    // Looser than the contract's pattern, so that an older service's references still show. It cannot hold a
    // whole phone number.
    support_reference: label(c['support_reference'], /^[A-Za-z0-9-]{1,40}$/, 'support_reference'),
    evidence: sanitiseEvidence(c['evidence']),
    review: sanitiseReview(c['review']),
    server_time: time(c['server_time'], 'server_time'),
    ...(signals
      ? {
          // Both must be there: a missing signal is never read as "not detected".
          signals: {
            [SIGNAL_NAMES[0]]: sanitiseSignal(signals[SIGNAL_NAMES[0]]),
            [SIGNAL_NAMES[1]]: sanitiseSignal(signals[SIGNAL_NAMES[1]]),
          } as NonNullable<Case['signals']>,
        }
      : {}),
    ...optional<Case>(c, {
      audience: (v) => label(v, /^[a-z0-9][a-z0-9._-]{1,63}$/, 'audience'),
      method: (v) => one(METHODS, v, 'method'),
      network_check: (v) => {
        const n = dict(v, 'network_check')
        return {
          result: one(NETWORK_RESULTS, n['result'], 'network_check.result'),
          ...(n['reason'] === undefined ? {} : { reason: one(SIGNAL_REASONS, n['reason'], 'network_check.reason') }),
        }
      },
      unresolved_signal_count: (v) => count(v, 'unresolved_signal_count'),
      completed_at: (v) => time(v, 'completed_at'),
    }),
  }
}

export function sanitisePage(body: unknown): CasePage {
  const page = dict(body, 'list')
  mock(page['provider_mode'])
  need(Array.isArray(page['items']), 'items')
  const cursor = (value: unknown): string | null => {
    if (value === null) return null
    need(typeof value === 'string' && /^[A-Za-z0-9_=-]{1,256}$/.test(value), 'cursor')
    return value
  }
  return {
    items: page['items'].map(sanitiseCase),
    next_cursor: cursor(page['next_cursor']),
    previous_cursor: cursor(page['previous_cursor']),
    pending_review_count: count(page['pending_review_count'], 'pending_review_count'),
    pending_review_limit: count(page['pending_review_limit'], 'pending_review_limit'),
    server_time: time(page['server_time'], 'server_time'),
  }
}

export function sanitiseBlock(body: unknown): { blocked_at: string; already_consumed: boolean } {
  const b = dict(body, 'block result')
  need(typeof b['already_consumed'] === 'boolean', 'already_consumed')
  return { blocked_at: time(b['blocked_at'], 'blocked_at'), already_consumed: b['already_consumed'] }
}

const PASSED = [
  'invalid_request', 'unauthorized', 'forbidden', 'not_found', 'csrf_failed', 'reauth_required',
  'self_review_forbidden', 'review_already_decided', 'review_version_conflict', 'review_not_pending',
  'possession_not_proven', 'reason_required', 'reason_invalid', 'acknowledgement_required', 'invalid_state',
  'idempotency_in_progress', 'idempotency_mismatch', 'rate_limited', 'service_unavailable', 'internal_error',
]

/** A 501 is kept apart, so the screen can say the service has no dashboard yet. Nothing falls back to the stand-in. */
export function sanitiseOperatorProblem(status: number, body: unknown, retryAfterHeader?: string): OperatorProblem {
  if (status === 501) return { code: 'not_implemented' }
  const source = isDict(body) ? body : {}
  const listed = typeof source['code'] === 'string' && PASSED.includes(source['code']) ? source['code'] : undefined
  // A 500, or a gateway's answer, does not say whether a change was made: only a 503 says it was not.
  const code = listed ?? (status >= 500 && status !== 503 ? 'internal_error' : 'service_unavailable')
  const result: OperatorProblem = { code }
  const retry = Number(source['retry_after_seconds'] ?? retryAfterHeader)
  if (status !== 401 && Number.isInteger(retry) && retry > 0 && retry <= 86_400) result.retry_after_seconds = retry
  const winner = source['winning_decision']
  if (code === 'review_already_decided' && isDict(winner)) {
    const at = winner['decided_at']
    if ((winner['decision'] === 'approve' || winner['decision'] === 'reject') && typeof at === 'string') {
      result.winning_decision = {
        decision: winner['decision'],
        actor_display_name: name(winner['actor_display_name']),
        decided_at: time(at, 'decided_at'),
      }
    }
  }
  return result
}
