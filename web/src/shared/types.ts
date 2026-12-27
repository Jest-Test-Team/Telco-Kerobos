/** Shapes shared by our server routes and the browser. Nothing here may carry a risk signal or a full number. */

export const STATUSES = [
  'checking_network', 'code_available', 'code_sent', 'verified', 'approved',
  'manual_review', 'denied', 'failed', 'expired', 'unavailable',
] as const
export type Status = (typeof STATUSES)[number]

export type NextAction = 'send_sms' | 'send_voice' | 'submit_code' | 'resend_code' | 'restart'
export type Method = 'number_verification' | 'sms_otp' | 'voice_otp'
export type Channel = 'sms' | 'voice'

export interface VerificationView {
  status: Status
  next_actions: NextAction[]
  phone_masked: string
  method: Method | null
  network_check: { result: 'confirmed' | 'not_confirmed' | 'not_checked' | 'unavailable'; reason?: string }
  code?: {
    channel: Channel
    delivery: 'accepted' | 'unknown'
    length: number
    expires_at: string
    resend_available_at: string
    attempts_remaining: number
  }
  expires_at: string
  server_time: string
  completed_at?: string
  restart_available_at?: string
  expired_reason?: 'verification_timeout' | 'review_timeout'
  support_reference: string
  provider_mode: 'mock'
}

export const LIMIT_SCOPES = ['tenant', 'global', 'number', 'source', 'ip', 'destination', 'code_checks'] as const
export type LimitScope = (typeof LIMIT_SCOPES)[number]

export interface Problem {
  code: string
  limit_scope?: LimitScope
  retry_after_seconds?: number
  attempts_remaining?: number
}

export interface InboxMessage {
  channel: Channel
  code: string
  sent_at: string
  superseded: boolean
}

export type ApiReply =
  | { state: 'view'; view: VerificationView }
  | { state: 'none' }
  | { state: 'starting' }
  | { state: 'session_ended' }
  | { state: 'not_found' }
  | { state: 'messages'; messages: InboxMessage[]; server_time?: string }
  | { state: 'problem'; problem: Problem; during?: 'start' }

export const DEMO_SCENARIOS = [
  'network_confirms', 'network_not_confirmed', 'network_unavailable', 'unsupported_connection',
  'code_expires_quickly', 'verification_expires_quickly', 'sms_unavailable', 'voice_unavailable',
  'send_ambiguous', 'sim_swap_detected', 'sim_swap_insufficient_history', 'sim_swap_unavailable',
  'manual_review', 'review_missing_signals', 'denied', 'rate_limited', 'review_expires_quickly',
  'code_cooldown', 'check_outcome_unknown', 'review_queue_full',
] as const
export type DemoScenario = (typeof DEMO_SCENARIOS)[number]

export const COUNTRIES = ['GB', 'TW', 'US'] as const
export type Country = (typeof COUNTRIES)[number]
