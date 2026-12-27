/**
 * Stand-in for the verification API, used until the real service runs. It follows
 * docs/api/openapi.yaml; tests/unit/contract.test.ts checks every answer against it.
 * Nothing is sent and nothing is stored outside this process.
 */
import { createHash, randomBytes, randomInt } from 'node:crypto'
import type { Gap, HistoryEntry, Signal, SignalName } from '../../shared/operator.ts'
import type { Upstream, UpstreamRequest, UpstreamResponse } from '../upstream.ts'
import { OperatorStandIn } from './operator.ts'
import { supportReference } from './reference.ts'

type Channel = 'sms' | 'voice'
type Dict = Record<string, unknown>

export interface ReviewRecord {
  state: 'not_required' | 'pending' | 'approved' | 'rejected' | 'expired' | 'closed'
  version: number
  requestedAt?: number
  expiresAt?: number
  /** Newest first; only ever added to. */
  history: (Omit<HistoryEntry, 'reason'> & { id: string; reason?: string })[]
}

export interface Record_ {
  id: string
  /** What only the operator routes show. */
  tenant: string
  createdAt: number
  initiatorRef: string
  endUserRef?: string
  ip: string
  proven: boolean
  signals?: Record<SignalName, Signal>
  systemDecision: 'allow' | 'manual_review' | 'deny' | null
  decision: 'allow' | 'manual_review' | 'deny' | null
  reasons: string[]
  review: ReviewRecord
  evidence: { collectBy?: number; issuedAt?: number; expiresAt?: number; consumedAt?: number; blockedAt?: number }
  binding: string
  scenario: string
  masked: string
  /** A hash of the number, only to find waiting cases when a later check reports a SIM swap. */
  numberHash?: string
  reference: string
  status: string
  nextActions: string[]
  method: string | null
  networkCheck: { result: string; reason?: string }
  expiresAt: number
  completedAt?: number
  restartAvailableAt?: number
  expiredReason?: string
  code?: {
    channel: Channel
    value: string
    delivery: 'accepted' | 'unknown'
    expiresAt: number
    resendAt: number
    attempts: number
  }
  sends: number
  checkedUnknown: boolean
  messages: { channel: Channel; code: string; sentAt: number; superseded: boolean }[]
}

/** Sends per verification, text and call together (contract, "Rate limits"). */
const MAX_SENDS = 2
const FINAL = new Set(['verified', 'approved', 'denied', 'failed', 'expired', 'unavailable'])
// `network_not_confirmed` reports another number, and after that a right code leads at best to review.
const REVIEW_SCENARIOS = new Set([
  'network_not_confirmed', 'manual_review', 'review_missing_signals', 'sim_swap_unavailable',
  'sim_swap_insufficient_history', 'review_expires_quickly',
])
export const iso = (ms: number) => new Date(ms).toISOString().replace(/\.\d{3}Z$/, 'Z')

export const TENANT = 'demo-a'
/** The contract's starting limits on waiting cases. */
const QUEUE = { tenant: 20, initiator: 4, session: 4, ip: 10 }

/** The signals each demo scenario observes. */
export function signalsFor(scenario: string, at: number): Record<SignalName, Signal> {
  const seen = { source: 'mock-camara', environment: 'mock' as const, observed_at: iso(at) }
  let sim: Signal = { state: 'not_detected', window_hours: 240, ...seen }
  let other: Signal = { state: 'not_detected', ...seen }
  const noAnswer: Signal = { state: 'unavailable', reason: 'timeout', window_hours: 240, ...seen }
  const skipped: Signal = { state: 'not_checked', reason: 'not_requested' }
  if (['manual_review', 'review_expires_quickly', 'sim_swap_unavailable'].includes(scenario)) sim = noAnswer
  if (scenario === 'sim_swap_insufficient_history') sim = { ...noAnswer, reason: 'insufficient_history' }
  if (scenario === 'review_missing_signals') [sim, other] = [noAnswer, skipped]
  if (scenario === 'network_not_confirmed') other = { state: 'detected', ...seen }
  if (scenario === 'network_unavailable') other = { state: 'unavailable', reason: 'timeout', ...seen }
  if (scenario === 'unsupported_connection') other = { state: 'not_checked', reason: 'unsupported_connection' }
  if (scenario === 'sim_swap_detected') [sim, other] = [{ state: 'detected', window_hours: 240, ...seen }, skipped]
  if (scenario === 'denied') [sim, other] = [skipped, skipped]
  return { sim_swap: sim, network_number_mismatch: other }
}

export const reasonsFor = (signals: Record<SignalName, Signal> | undefined): string[] =>
  Object.entries(signals ?? {}).filter(([, s]) => s.state !== 'not_detected').map(([name, s]) => `${name}_${s.state}`)

export const gapsFor = (record: Record_): Gap[] =>
  record.signals
    ? (Object.entries(record.signals) as [SignalName, Signal][])
        .filter(([, s]) => s.state === 'not_checked' || s.state === 'unavailable')
        .map(([name]) => name)
    : ['no_risk_checks']

export function problem(status: number, code: string, extra: Dict = {}): UpstreamResponse {
  const retry = extra['retry_after_seconds']
  return {
    status,
    headers: typeof retry === 'number' ? { 'retry-after': String(retry) } : {},
    body: {
      type: `https://telcoguard.example/problems/${code}`,
      title: code.replaceAll('_', ' '),
      status,
      code,
      request_id: `req_${randomBytes(4).toString('hex')}`,
      ...extra,
    },
  }
}

export function normalise(input: string, country: string | undefined): { e164: string } | { error: string } {
  const compact = input.replace(/[\s().-]/g, '')
  if (!/^\+?\d+$/.test(compact)) return { error: 'invalid_number' }
  const prefixes: Record<string, string> = { GB: '44', TW: '886', US: '1' }
  let e164 = compact
  if (!compact.startsWith('+')) {
    const prefix = country ? prefixes[country] : undefined
    if (!prefix) return { error: 'invalid_number' }
    e164 = `+${prefix}${compact.replace(/^0/, '')}`
  }
  if (e164.length < 11 || e164.length > 16) return { error: 'invalid_number' }
  const mobile = [/^\+447\d{9}$/, /^\+8869\d{8}$/, /^\+1\d{10}$/]
  return mobile.some((pattern) => pattern.test(e164)) ? { e164 } : { error: 'unsupported_number' }
}

const mask = (e164: string) => {
  const prefix = e164.startsWith('+886') ? '+886' : e164.startsWith('+44') ? '+44' : '+1'
  return `${prefix} ••••••• ${e164.slice(-3)}`
}

export class StandIn {
  readonly records = new Map<string, Record_>()
  readonly replies = new Map<string, { hash: string; reply: UpstreamResponse }>()
  readonly operators: OperatorStandIn
  private offsetMs = 0

  /** `idpUrl`: where the simulated sign-in service is, given the dashboard's return address. */
  constructor(options: { idpUrl?: (redirectUri: string) => string } = {}) {
    this.operators = new OperatorStandIn(this, options.idpUrl)
  }

  now(): number {
    return Date.now() + this.offsetMs
  }

  /** Test control: move the stand-in's clock forward. */
  advance(seconds: number): void {
    this.offsetMs += seconds * 1000
  }

  /** Test control: what an operator or a later check does to a waiting case. */
  decide(id: string, decision: 'approve' | 'reject' | 'sim_swap'): void {
    const record = this.records.get(id)
    if (!record) return
    this.expire(record)
    if (record.status !== 'manual_review') return
    if (decision === 'sim_swap') this.closeForSimSwap(record)
    else this.operators.decideAs('reviewer_b', record, decision, 'Decided by a test control')
  }

  /** A later check found a recent SIM swap: the waiting case ends and nothing issued still counts. */
  closeForSimSwap(record: Record_): void {
    record.review.state = 'closed'
    record.review.version += 1
    record.decision = 'deny'
    record.reasons.push('sim_swap_detected')
    this.finish(record, 'denied', ['restart'])
    this.log(record, { actor: { type: 'system' }, decision: 'closed_sim_swap' })
  }

  log(record: Record_, entry: Omit<ReviewRecord['history'][number], 'id' | 'decided_at'>, at = this.now()): void {
    record.review.history.unshift({ id: `h${record.review.history.length + 1}`, decided_at: iso(at), ...entry })
  }

  readonly upstream: Upstream = async (request) => this.handle(request)

  handle(request: UpstreamRequest): UpstreamResponse {
    const reply = this.route(request)
    // The contract: no answer is to be cached.
    return { ...reply, headers: { 'cache-control': 'no-store', ...reply.headers } }
  }

  private route(request: UpstreamRequest): UpstreamResponse {
    if (request.path.startsWith('/v1/operator/')) return this.operators.handle(request)
    if (request.method === 'GET' && request.path === '/v1/demo/inbox') return this.inbox(request.query?.['verification_id'] ?? '')
    const match = /^\/v1\/verifications(?:\/(vrf_[0-9a-f]{32}))?(?:\/(code|otp))?$/.exec(request.path)
    if (!match) return problem(404, 'not_found')
    const [, id, action] = match

    if (request.method === 'GET') {
      const record = id ? this.owned(id, request) : undefined
      return record ? { status: 200, body: this.view(record) } : problem(404, 'not_found')
    }

    const key = request.headers?.['Idempotency-Key']
    if (!key || !/^[A-Za-z0-9_-]{16,128}$/.test(key)) return problem(400, 'invalid_request')
    const scope = `${request.path}\n${key}`
    const hash = createHash('sha256').update(JSON.stringify(request.body)).digest('hex')
    const stored = this.replies.get(scope)
    if (stored) return stored.hash === hash ? structuredClone(stored.reply) : problem(422, 'idempotency_mismatch')

    const body = (request.body ?? {}) as Dict
    let reply: UpstreamResponse
    if (!id) reply = this.start(body)
    else {
      const record = this.owned(id, request)
      if (!record) reply = problem(404, 'not_found')
      else if (action === 'code') reply = this.send(record, body)
      else reply = this.check(record, body)
    }
    if (reply.status < 500 && reply.status !== 429) this.replies.set(scope, { hash, reply: structuredClone(reply) })
    return reply
  }

  private owned(id: string, request: UpstreamRequest): Record_ | undefined {
    const record = this.records.get(id)
    if (!record || record.binding !== request.headers?.['TG-Session-Binding']) return undefined
    this.expire(record)
    return record
  }

  expire(record: Record_): void {
    if (FINAL.has(record.status) || this.now() < record.expiresAt) return
    record.expiredReason = record.status === 'manual_review' ? 'review_timeout' : 'verification_timeout'
    const at = record.expiresAt
    const waiting = record.status === 'manual_review'
    this.finish(record, 'expired', ['restart'])
    record.completedAt = at
    if (!waiting) return
    record.review.state = 'expired'
    record.review.version += 1
    record.decision = 'deny'
    record.reasons.push('review_expired')
    this.log(record, { actor: { type: 'system' }, decision: 'expired' }, at)
  }

  /** Cases waiting now, after closing any whose time has passed. */
  waiting(tenant = TENANT): Record_[] {
    return [...this.records.values()].filter((r) => {
      this.expire(r)
      return r.tenant === tenant && r.status === 'manual_review'
    })
  }

  private allow(record: Record_): void {
    record.systemDecision = 'allow'
    record.decision = 'allow'
    record.evidence.collectBy = this.now() + 5 * 60_000
    this.finish(record, 'verified', [])
  }

  private queue(record: Record_): void {
    const waiting = this.waiting(record.tenant)
    const full =
      record.scenario === 'review_queue_full' ||
      waiting.length >= QUEUE.tenant ||
      waiting.filter((r) => r.initiatorRef === record.initiatorRef).length >= QUEUE.initiator ||
      waiting.filter((r) => r.binding === record.binding).length >= QUEUE.session ||
      waiting.filter((r) => r.ip === record.ip).length >= QUEUE.ip
    if (full) {
      record.reasons.push('review_queue_full')
      this.finish(record, 'unavailable', ['restart'])
      return
    }
    record.status = 'manual_review'
    record.nextActions = []
    record.systemDecision = 'manual_review'
    record.decision = 'manual_review'
    record.expiresAt = this.now() + (record.scenario === 'review_expires_quickly' ? 15_000 : 20 * 60_000)
    record.review = { state: 'pending', version: 1, requestedAt: this.now(), expiresAt: record.expiresAt, history: [] }
    this.log(record, { actor: { type: 'system' }, decision: 'sent_to_review', reason_codes: [...record.reasons] as never })
    delete record.code
  }

  finish(record: Record_, status: string, nextActions: string[]): void {
    record.status = status
    record.nextActions = nextActions
    record.completedAt = this.now()
    delete record.code
  }

  private start(body: Dict): UpstreamResponse {
    const required = ['phone_number', 'methods', 'purpose', 'audience', 'transaction', 'session_binding', 'initiator_ref', 'end_user_ip']
    if (required.some((name) => body[name] === undefined)) return problem(400, 'invalid_request')
    const parsed = normalise(String(body['phone_number']), body['country'] as string | undefined)
    if ('error' in parsed) return problem(422, parsed.error)
    const scenario = String(body['demo_scenario'] ?? 'network_confirms')
    if (scenario === 'rate_limited') {
      return problem(429, 'rate_limited', { limit_scope: 'ip', retry_after_seconds: 299 })
    }
    const now = this.now()
    const record: Record_ = {
      id: `vrf_${randomBytes(16).toString('hex')}`,
      binding: String(body['session_binding']),
      scenario,
      masked: mask(parsed.e164),
      numberHash: createHash('sha256').update(parsed.e164).digest('base64url'),
      reference: supportReference(),
      tenant: TENANT,
      createdAt: now,
      initiatorRef: String(body['initiator_ref']),
      ...(typeof body['end_user_ref'] === 'string' ? { endUserRef: body['end_user_ref'] } : {}),
      ip: String(body['end_user_ip']),
      proven: false,
      signals: signalsFor(scenario, now),
      systemDecision: null,
      decision: null,
      reasons: reasonsFor(signalsFor(scenario, now)),
      review: { state: 'not_required', version: 1, history: [] },
      evidence: {},
      status: 'code_available',
      nextActions: ['send_sms', 'send_voice', 'restart'],
      method: null,
      networkCheck: { result: 'unavailable', reason: 'timeout' },
      expiresAt: now + (scenario === 'verification_expires_quickly' ? 15_000 : 15 * 60_000),
      sends: 0,
      checkedUnknown: false,
      messages: [],
    }
    if (scenario === 'network_confirms') {
      record.networkCheck = { result: 'confirmed' }
      record.method = 'number_verification'
      record.proven = true
      this.allow(record)
    } else if (scenario === 'network_not_confirmed') {
      record.networkCheck = { result: 'not_confirmed' }
    } else if (scenario === 'unsupported_connection') {
      record.networkCheck = { result: 'not_checked', reason: 'unsupported_connection' }
    } else if (scenario === 'sim_swap_detected' || scenario === 'denied') {
      record.networkCheck = { result: 'not_checked', reason: 'not_requested' }
      record.systemDecision = 'deny'
      record.decision = 'deny'
      if (scenario === 'denied') record.reasons.push('tenant_policy')
      this.finish(record, 'denied', ['restart'])
    }
    // A detection by any later check closes every case still waiting for that number.
    if (scenario === 'sim_swap_detected') {
      for (const other of this.waiting(record.tenant)) if (other.numberHash === record.numberHash) this.closeForSimSwap(other)
    }
    this.records.set(record.id, record)
    return { status: 201, body: this.view(record) }
  }

  private send(record: Record_, body: Dict): UpstreamResponse {
    const channel = body['channel']
    if (channel !== 'sms' && channel !== 'voice') return problem(400, 'invalid_request')
    if (record.status === 'expired') return problem(410, 'verification_expired')
    if (record.status !== 'code_available' && record.status !== 'code_sent') return problem(409, 'invalid_state')
    if (record.sends >= MAX_SENDS) return problem(409, 'send_limit_reached')
    const now = this.now()
    if (record.code && now < record.code.resendAt) {
      return problem(429, 'rate_limited', {
        limit_scope: 'number',
        retry_after_seconds: Math.ceil((record.code.resendAt - now) / 1000),
      })
    }
    if (record.scenario === `${channel}_unavailable`) return problem(503, 'provider_unavailable')

    const value = String(randomInt(0, 1_000_000)).padStart(6, '0')
    const delivery = record.scenario === 'send_ambiguous' ? 'unknown' : 'accepted'
    for (const message of record.messages) message.superseded = true
    if (delivery === 'accepted') record.messages.unshift({ channel, code: value, sentAt: now, superseded: false })
    record.sends += 1
    record.status = 'code_sent'
    record.method = channel === 'sms' ? 'sms_otp' : 'voice_otp'
    record.code = {
      channel,
      value,
      delivery,
      expiresAt: now + (record.scenario === 'code_expires_quickly' ? 8_000 : 5 * 60_000),
      resendAt: now + 60_000,
      attempts: 5,
    }
    const other = channel === 'sms' ? 'send_voice' : 'send_sms'
    record.nextActions = record.sends >= MAX_SENDS ? ['submit_code', 'restart'] : ['submit_code', 'resend_code', other, 'restart']
    return { status: 200, body: this.view(record) }
  }

  private check(record: Record_, body: Dict): UpstreamResponse {
    const submitted = body['code']
    if (typeof submitted !== 'string' || !/^\d{6}$/.test(submitted) || typeof body['end_user_ip'] !== 'string') {
      return problem(400, 'invalid_request')
    }
    if (record.status === 'expired') return problem(410, 'verification_expired')
    const code = record.code
    if (record.status !== 'code_sent' || !code) return problem(409, 'invalid_state')
    if (record.scenario === 'code_cooldown') {
      return problem(429, 'rate_limited', { limit_scope: 'code_checks', retry_after_seconds: 840 })
    }
    if (this.now() >= code.expiresAt) return problem(409, 'code_expired')
    if (record.scenario === 'check_outcome_unknown' && !record.checkedUnknown) {
      record.checkedUnknown = true
      code.attempts -= 1
      return problem(409, 'check_outcome_unknown')
    }
    if (submitted !== code.value) {
      code.attempts -= 1
      if (code.attempts > 0) return problem(422, 'code_incorrect', { attempts_remaining: code.attempts })
      record.restartAvailableAt = this.now() + 15 * 60_000
      this.finish(record, 'failed', ['restart'])
      return problem(409, 'attempts_exhausted')
    }
    record.proven = true
    if (record.scenario === 'review_queue_full' || REVIEW_SCENARIOS.has(record.scenario)) this.queue(record)
    else this.allow(record)
    return { status: 200, body: this.view(record) }
  }

  private inbox(id: string): UpstreamResponse {
    const record = this.records.get(id)
    if (!record) return problem(404, 'not_found')
    const cutoff = this.now() - 10 * 60_000
    return {
      status: 200,
      body: {
        messages: record.messages
          .filter((m) => m.sentAt > cutoff)
          .map((m) => ({ channel: m.channel, code: m.code, sent_at: iso(m.sentAt), superseded: m.superseded })),
      },
    }
  }

  view(record: Record_): Dict {
    const code = record.code
    return {
      verification_id: record.id,
      status: record.status,
      next_actions: record.nextActions,
      phone_masked: record.masked,
      method: record.method,
      network_check: record.networkCheck,
      expires_at: iso(record.expiresAt),
      server_time: iso(this.now()),
      support_reference: record.reference,
      provider_mode: 'mock',
      ...(record.status === 'code_sent' && code
        ? {
            code: {
              channel: code.channel,
              delivery: code.delivery,
              length: 6,
              expires_at: iso(code.expiresAt),
              resend_available_at: iso(code.resendAt),
              attempts_remaining: code.attempts,
            },
          }
        : {}),
      ...(record.completedAt ? { completed_at: iso(record.completedAt) } : {}),
      ...(record.restartAvailableAt ? { restart_available_at: iso(record.restartAvailableAt) } : {}),
      ...(record.expiredReason ? { expired_reason: record.expiredReason } : {}),
    }
  }
}
