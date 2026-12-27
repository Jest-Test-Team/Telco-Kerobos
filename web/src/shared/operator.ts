/**
 * Shapes shared by the dashboard's server routes and its pages. Names follow docs/api/openapi.yaml
 * (`OperatorSession`, `OperatorVerification`). Nothing here carries a full number or a token.
 */
import type { Status } from './types.ts'

export const PERMISSIONS = ['view_verifications', 'review_verifications'] as const
export type Permission = (typeof PERMISSIONS)[number]

export interface SessionView {
  operator: { operator_id: string; display_name: string; permissions: Permission[] }
  csrf_token: string
  idle_expires_at: string
  absolute_expires_at: string
  decision_auth_expires_at: string
  server_time: string
}

export const POSSESSIONS = ['pending', 'verified', 'not_verified'] as const
export const PURPOSES = ['signup', 'login', 'transaction', 'account_recovery', 'number_change'] as const
export const DECISIONS = ['allow', 'step_up', 'manual_review', 'deny'] as const
export const DECISION_REASONS = [
  'sim_swap_detected', 'sim_swap_unavailable', 'sim_swap_not_checked', 'network_number_mismatch_detected',
  'network_number_mismatch_unavailable', 'network_number_mismatch_not_checked', 'tenant_policy',
  'review_approved', 'review_rejected', 'review_expired', 'review_queue_full',
] as const
export const SIGNAL_NAMES = ['sim_swap', 'network_number_mismatch'] as const
export type SignalName = (typeof SIGNAL_NAMES)[number]
export const SIGNAL_STATES = ['detected', 'not_detected', 'not_checked', 'unavailable'] as const
export type SignalState = (typeof SIGNAL_STATES)[number]
export const SIGNAL_REASONS = [
  'not_requested', 'no_network_authorization', 'unsupported_connection', 'not_applicable', 'timeout',
  'provider_error', 'circuit_open', 'insufficient_history', 'window_not_supported', 'stale_response',
  'mismatched_response',
] as const
export const NETWORK_RESULTS = ['confirmed', 'not_confirmed', 'not_checked', 'unavailable'] as const
export const METHODS = ['number_verification', 'sms_otp', 'voice_otp'] as const
export const EVIDENCE_STATES = ['not_issued', 'valid', 'expired', 'blocked'] as const
export const NOT_ISSUED_REASONS = [
  'in_progress', 'awaiting_review', 'rejected_by_review', 'decision_not_allow', 'not_requested',
] as const
export const REVIEW_STATES = ['not_required', 'pending', 'approved', 'rejected', 'expired', 'closed'] as const
export const ACTIONS = ['approve', 'reject', 'block_evidence'] as const
export const UNAVAILABLE_REASONS = ['view_only', 'own_case', 'not_pending'] as const
export const GAPS = ['sim_swap', 'network_number_mismatch', 'no_risk_checks'] as const
export type Gap = (typeof GAPS)[number]
export const HISTORY_DECISIONS = [
  'sent_to_review', 'approved', 'rejected', 'expired', 'closed_sim_swap', 'evidence_blocked',
] as const

export interface Signal {
  state: SignalState
  reason?: (typeof SIGNAL_REASONS)[number]
  source?: string
  environment?: 'mock'
  observed_at?: string
  window_hours?: number
}

export interface Evidence {
  state: (typeof EVIDENCE_STATES)[number]
  not_issued_reason?: (typeof NOT_ISSUED_REASONS)[number]
  collect_by?: string
  issued_at?: string
  expires_at?: string
  audience?: string
  purpose?: (typeof PURPOSES)[number]
  crypto_profile?: 'tg-hybrid-1'
  decision_source?: 'policy' | 'manual_review'
  consumed_at?: string
  blocked_at?: string
}

/** Text a person typed. `withheld`: it looked like it held personal data, so it is not shown. */
export type FreeText = { text: string } | { withheld: true }

export interface HistoryEntry {
  actor: { type: 'system' | 'operator'; id?: string; display_name?: string }
  decision: (typeof HISTORY_DECISIONS)[number]
  reason?: FreeText
  reason_codes?: (typeof DECISION_REASONS)[number][]
  acknowledged_gaps?: Gap[]
  decided_at: string
}

export interface Review {
  state: (typeof REVIEW_STATES)[number]
  version?: number
  requested_at?: string
  expires_at?: string
  allowed_actions: (typeof ACTIONS)[number][]
  unavailable_reason?: (typeof UNAVAILABLE_REASONS)[number]
  required_gaps?: Gap[]
  /** Absent when the service did not send it: the page must not treat that as "no history". */
  history?: HistoryEntry[]
}

export interface Case {
  verification_id: string
  status: Status
  purpose: (typeof PURPOSES)[number]
  audience?: string
  phone_masked: string
  method?: (typeof METHODS)[number]
  possession: (typeof POSSESSIONS)[number]
  network_check?: { result: (typeof NETWORK_RESULTS)[number]; reason?: (typeof SIGNAL_REASONS)[number] }
  system_decision: (typeof DECISIONS)[number] | null
  decision: (typeof DECISIONS)[number] | null
  decision_reasons: (typeof DECISION_REASONS)[number][]
  signals?: Record<SignalName, Signal>
  unresolved_signal_count?: number
  created_at: string
  completed_at?: string
  support_reference: string
  evidence: Evidence
  review: Review
  server_time: string
}

export interface CasePage {
  items: Case[]
  next_cursor: string | null
  previous_cursor: string | null
  pending_review_count: number
  pending_review_limit: number
  server_time: string
}

export interface Winner {
  decision: 'approve' | 'reject'
  actor_display_name: string
  decided_at: string
}

export interface OperatorProblem {
  code: string
  retry_after_seconds?: number
  winning_decision?: Winner
}

export type OperatorReply<T> = { ok: true; data: T } | { ok: false; problem: OperatorProblem }

/** The refusals the service stores under a press's key (400, 409 and 422). */
const SETTLING = [
  'invalid_request', 'review_already_decided', 'review_version_conflict', 'review_not_pending',
  'possession_not_proven', 'invalid_state', 'reason_required', 'reason_invalid', 'acknowledgement_required',
  'idempotency_mismatch',
]

/**
 * Whether an answer to a decision or a block settles that press, so its idempotency key is done with. A 401,
 * 403 or 404 does not: the service checks the session, role and case before it looks at the key, and never
 * stores or replays these, while an earlier try of the same press may have been saved, which only the same
 * key returns. Nor does a 5xx or 429 (not stored), `idempotency_in_progress`, or no answer. A code not
 * listed here keeps the key.
 */
export const settlesPress = (reply: OperatorReply<unknown>) => reply.ok || SETTLING.includes(reply.problem.code)

export type ReasonProblem = 'reason_required' | 'reason_nul' | 'reason_short' | 'reason_long' | 'reason_personal'

/** Spaces, punctuation and symbols do not hide a number: they are removed before digits are counted. */
export const hasLongNumber = (text: string, digits = 6) =>
  new RegExp(`\\p{Nd}{${digits},}`, 'u').test(text.normalize('NFKC').replace(/[\p{Z}\p{P}\p{S}\p{C}]/gu, ''))

/** The contract's `ReviewReason` rules, so a mistake is named beside the field before anything is sent. */
export function reasonProblem(value: string): ReasonProblem | null {
  const reason = value.trim()
  const length = [...reason].length
  if (length === 0) return 'reason_required'
  if (reason.includes('\0')) return 'reason_nul'
  if (length < 5) return 'reason_short'
  if (length > 200) return 'reason_long'
  // NFKC first: a full-width or small `@` counts too.
  if (reason.normalize('NFKC').includes('@') || hasLongNumber(reason)) return 'reason_personal'
  return null
}
