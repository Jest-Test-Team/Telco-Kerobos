/**
 * Everything the browser receives is rebuilt here field by field, so a service that answers with more
 * than the contract allows (a risk signal, a number) cannot pass it on.
 */
import {
  LIMIT_SCOPES, STATUSES,
  type InboxMessage, type LimitScope, type NextAction, type Problem, type VerificationView,
} from '../shared/types.ts'

type Dict = Record<string, unknown>

const ACTIONS: readonly string[] = ['send_sms', 'send_voice', 'submit_code', 'resend_code', 'restart']
const METHODS: readonly string[] = ['number_verification', 'sms_otp', 'voice_otp']
const RESULTS: readonly string[] = ['confirmed', 'not_confirmed', 'not_checked', 'unavailable']
const REASONS: readonly string[] = [
  'not_requested', 'no_network_authorization', 'unsupported_connection', 'timeout', 'provider_error',
  'circuit_open', 'mismatched_response',
]
/** Codes the screens have wording for. Anything else is reported as `service_unavailable`. */
const PASSED_CODES: readonly string[] = [
  'invalid_number', 'unsupported_number', 'code_incorrect', 'code_expired', 'attempts_exhausted',
  'verification_expired', 'invalid_state', 'not_found', 'send_limit_reached', 'check_outcome_unknown',
  'idempotency_in_progress', 'rate_limited', 'provider_unavailable', 'service_unavailable',
]

export class ContractError extends Error {}

function need(condition: unknown, what: string): asserts condition {
  if (!condition) throw new ContractError(`unexpected ${what} from the verification service`)
}

const isDict = (value: unknown): value is Dict => typeof value === 'object' && value !== null && !Array.isArray(value)
const text = (value: unknown, what: string): string => {
  need(typeof value === 'string' && value.length > 0 && value.length <= 200, what)
  return value
}
const time = (value: unknown, what: string): string => {
  need(typeof value === 'string' && /^\d{4}-\d\d-\d\dT[\d:.]+(Z|[+-]\d\d:\d\d)$/.test(value), what)
  return value
}

export function sanitiseView(body: unknown): VerificationView {
  need(isDict(body), 'body')
  const status = STATUSES.find((s) => s === body['status'])
  need(status, 'status')
  const actions = body['next_actions']
  need(Array.isArray(actions), 'next_actions')
  const masked = text(body['phone_masked'], 'phone_masked')
  need(/^\+\d{1,3} [•*]+ ?\d{3}$/.test(masked), 'phone_masked')
  const method = body['method']
  need(method === null || (typeof method === 'string' && METHODS.includes(method)), 'method')
  const check = body['network_check']
  need(isDict(check) && typeof check['result'] === 'string' && RESULTS.includes(check['result']), 'network_check')
  // This demo tells people every provider is simulated, so it must not front anything else.
  need(body['provider_mode'] === 'mock', 'provider_mode')

  const view: VerificationView = {
    status,
    next_actions: actions.filter((a): a is NextAction => typeof a === 'string' && ACTIONS.includes(a)),
    phone_masked: masked,
    method: method as VerificationView['method'],
    network_check: {
      result: check['result'] as VerificationView['network_check']['result'],
      ...(typeof check['reason'] === 'string' && REASONS.includes(check['reason']) ? { reason: check['reason'] } : {}),
    },
    expires_at: time(body['expires_at'], 'expires_at'),
    server_time: time(body['server_time'], 'server_time'),
    support_reference: text(body['support_reference'], 'support_reference'),
    provider_mode: 'mock',
  }
  const code = body['code']
  if (status === 'code_sent') {
    need(isDict(code), 'code')
    need(code['channel'] === 'sms' || code['channel'] === 'voice', 'code.channel')
    need(code['delivery'] === 'accepted' || code['delivery'] === 'unknown', 'code.delivery')
    need(typeof code['attempts_remaining'] === 'number', 'code.attempts_remaining')
    view.code = {
      channel: code['channel'],
      delivery: code['delivery'],
      length: 6,
      expires_at: time(code['expires_at'], 'code.expires_at'),
      resend_available_at: time(code['resend_available_at'], 'code.resend_available_at'),
      attempts_remaining: code['attempts_remaining'],
    }
  }
  if (body['completed_at'] !== undefined) view.completed_at = time(body['completed_at'], 'completed_at')
  if (body['restart_available_at'] !== undefined) {
    view.restart_available_at = time(body['restart_available_at'], 'restart_available_at')
  }
  const reason = body['expired_reason']
  if (reason === 'verification_timeout' || reason === 'review_timeout') view.expired_reason = reason
  return view
}

export function sanitiseProblem(status: number, body: unknown, retryAfterHeader?: string): Problem {
  const source = isDict(body) ? body : {}
  const code = typeof source['code'] === 'string' && PASSED_CODES.includes(source['code']) ? source['code'] : 'service_unavailable'
  const result: Problem = { code }
  if (code === 'rate_limited') {
    result.limit_scope = LIMIT_SCOPES.find((s): s is LimitScope => s === source['limit_scope']) ?? 'ip'
  }
  const retry = Number(source['retry_after_seconds'] ?? retryAfterHeader)
  if (status !== 401 && Number.isInteger(retry) && retry > 0) result.retry_after_seconds = retry
  if (code === 'code_incorrect' && Number.isInteger(source['attempts_remaining'])) {
    result.attempts_remaining = source['attempts_remaining'] as number
  }
  return result
}

export function sanitiseMessages(body: unknown): InboxMessage[] {
  need(isDict(body) && Array.isArray(body['messages']), 'messages')
  return body['messages'].map((message): InboxMessage => {
    need(isDict(message), 'message')
    need(message['channel'] === 'sms' || message['channel'] === 'voice', 'message.channel')
    need(typeof message['code'] === 'string' && /^\d{6}$/.test(message['code']), 'message.code')
    need(typeof message['superseded'] === 'boolean', 'message.superseded')
    return {
      channel: message['channel'],
      code: message['code'],
      sent_at: time(message['sent_at'], 'message.sent_at'),
      superseded: message['superseded'],
    }
  })
}
