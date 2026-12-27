/**
 * The stand-in's operator routes (`/v1/operator/*`), following docs/api/openapi.yaml, and the accounts of its
 * simulated sign-in service. Everything here is made up and held in memory.
 */
import { createHash, randomBytes } from 'node:crypto'
import { reasonProblem, type Gap, type Permission } from '../../shared/operator.ts'
import type { UpstreamRequest, UpstreamResponse } from '../upstream.ts'
import { TENANT, gapsFor, iso, problem, type Record_, type StandIn } from './core.ts'

type Dict = Record<string, unknown>

export interface Operator {
  id: string
  name: string
  permissions: Permission[]
  /** The tenant's own id for this person: a case that names it is their own. */
  userRef: string
}

const account = (digit: string, name: string, userRef: string, review: boolean): Operator => ({
  id: `opr_${digit.repeat(32)}`,
  name,
  userRef,
  permissions: review ? ['view_verifications', 'review_verifications'] : ['view_verifications'],
})

/** The sign-in choices the simulated service offers. `stranger` has an account but no dashboard access. */
export const ACCOUNTS = ['reviewer_a', 'reviewer_b', 'viewer', 'stranger'] as const
export type AccountName = (typeof ACCOUNTS)[number]

const IDLE_MS = 15 * 60_000
const ABSOLUTE_MS = 8 * 60 * 60_000
const FRESH_MS = 5 * 60_000
const STATE_MS = 10 * 60_000

interface Session {
  operator: AccountName
  csrf: string
  createdAt: number
  usedAt: number
  authAt: number
}

/** The contract's answer for a reason as it was sent (`ReviewReason`), or null when it is accepted. */
function reasonAnswer(reason: unknown): UpstreamResponse | null {
  if (reason === undefined || reason === null) return problem(422, 'reason_required')
  if (typeof reason !== 'string') return problem(400, 'invalid_request')
  const wrong = reasonProblem(reason)
  return wrong ? problem(422, wrong === 'reason_required' ? 'reason_required' : 'reason_invalid') : null
}

const hash = (value: string) => createHash('sha256').update(value).digest('base64url')
const secret = () => randomBytes(32).toString('base64url')

export class OperatorStandIn {
  readonly accounts: Record<Exclude<AccountName, 'stranger'>, Operator> = {
    reviewer_a: account('a', 'Test Reviewer A', 'staff_reviewer_a', true),
    reviewer_b: account('b', 'Test Reviewer B', 'staff_reviewer_b', true),
    viewer: account('c', 'Test Viewer', 'staff_viewer', false),
  }
  readonly sessions = new Map<string, Session>()
  private readonly disabled = new Set<AccountName>()
  private states = new Map<string, { redirectUri: string; fresh: boolean; at: number }>()
  private codes = new Map<string, { state: string; operator: AccountName; authAt: number }>()
  private standIn: StandIn
  private idpUrl: (redirectUri: string) => string

  constructor(standIn: StandIn, idpUrl = (redirectUri: string) => new URL('/api/standin/idp', redirectUri).href) {
    this.standIn = standIn
    this.idpUrl = idpUrl
  }

  /** The simulated sign-in service: someone picked an account. Returns where to send the browser, or null. */
  signIn(state: string, operator: AccountName, outcome: 'ok' | 'old' | 'fail' = 'ok'): string | null {
    const started = this.states.get(state)
    if (!started) return null
    const url = new URL(started.redirectUri)
    url.searchParams.set('state', state)
    if (outcome === 'fail') url.searchParams.set('error', 'access_denied')
    else {
      const code = secret()
      // `old`: a provider that reuses an earlier sign-in instead of asking again.
      const authAt = this.standIn.now() - (outcome === 'old' ? 60 * 60_000 : 0)
      this.codes.set(code, { state, operator, authAt })
      url.searchParams.set('code', code)
    }
    return url.href
  }

  /** The administrator disables an account: all its sessions end at once, and it cannot sign in again. */
  disable(operator: keyof OperatorStandIn['accounts']): void {
    this.disabled.add(operator)
    for (const [key, session] of this.sessions) if (session.operator === operator) this.sessions.delete(key)
  }

  knows(state: string): boolean {
    return this.states.has(state)
  }

  handle(request: UpstreamRequest): UpstreamResponse {
    const { method, path } = request
    if (method === 'POST' && path === '/v1/operator/sessions/authorize') return this.authorize(request.body)
    if (method === 'POST' && path === '/v1/operator/sessions') return this.createSession(request.body)

    // Every other operator route needs an operator session; a tenant API key is not one.
    const token = /^Bearer (.+)$/.exec(request.headers?.['Authorization'] ?? '')?.[1] ?? ''
    const session = this.sessions.get(hash(token))
    const now = this.standIn.now()
    if (!session || now >= session.usedAt + IDLE_MS || now >= session.createdAt + ABSOLUTE_MS) {
      return problem(401, 'unauthorized')
    }
    if (method !== 'GET' && request.headers?.['TG-CSRF-Token'] !== session.csrf) return problem(403, 'csrf_failed')
    if (request.headers?.['TG-Background-Refresh'] !== 'true') session.usedAt = now
    const operator = session.operator === 'stranger' ? undefined : this.accounts[session.operator]
    if (!operator) return problem(403, 'forbidden')

    if (path === '/v1/operator/sessions/current') {
      if (method === 'GET') return { status: 200, body: this.sessionBody(session, operator) }
      this.sessions.delete(hash(token))
      return { status: 204, body: null }
    }
    if (!operator.permissions.includes('view_verifications')) return problem(403, 'forbidden')
    if (method === 'GET' && path === '/v1/operator/verifications') return this.list(operator, request.query ?? {})

    const match = /^\/v1\/operator\/verifications\/(vrf_[0-9a-f]{32})(?:\/(decision|block-evidence))?$/.exec(path)
    if (!match) return problem(404, 'not_found')
    const [, id, action] = match
    const record = this.standIn.records.get(id!)
    // Another tenant's case does not exist for this operator.
    if (record) this.standIn.expire(record)
    const own = record && record.tenant === TENANT ? record : undefined
    if (method === 'GET') {
      return !action && own ? { status: 200, body: this.view(own, operator, true) } : problem(404, 'not_found')
    }
    if (!action) return problem(404, 'not_found')
    if (!operator.permissions.includes('review_verifications')) return problem(403, 'forbidden')
    if (!own) return problem(404, 'not_found')
    if (now >= session.authAt + FRESH_MS) return problem(401, 'reauth_required')

    const key = request.headers?.['Idempotency-Key']
    if (!key || !/^[A-Za-z0-9_-]{16,128}$/.test(key)) return problem(400, 'invalid_request')
    const scope = `${TENANT}\n${path}\n${key}`
    const digest = hash(JSON.stringify(request.body))
    const stored = this.standIn.replies.get(scope)
    if (stored) return stored.hash === digest ? structuredClone(stored.reply) : problem(422, 'idempotency_mismatch')
    const body = (request.body ?? {}) as Dict
    const reply = action === 'decision' ? this.decide(own, operator, body) : this.block(own, operator, body)
    if (reply.status < 500 && reply.status !== 429) {
      this.standIn.replies.set(scope, { hash: digest, reply: structuredClone(reply) })
    }
    return reply
  }

  private authorize(input: unknown): UpstreamResponse {
    const body = (input ?? {}) as Dict
    const uri = body['redirect_uri']
    if (typeof uri !== 'string' || Object.keys(body).some((k) => k !== 'redirect_uri' && k !== 'fresh_login')) {
      return problem(400, 'invalid_request')
    }
    // "Registered exactly": the stand-in registers the dashboard's own return path, on any loopback port.
    const url = URL.canParse(uri) ? new URL(uri) : null
    if (!url || url.pathname !== '/api/operator/callback' || url.search) return problem(400, 'invalid_request')
    const state = secret()
    this.states.set(state, { redirectUri: uri, fresh: body['fresh_login'] === true, at: this.standIn.now() })
    const authorization = new URL(this.idpUrl(uri))
    authorization.searchParams.set('state', state)
    return { status: 200, body: { authorization_url: authorization.href, state } }
  }

  private createSession(input: unknown): UpstreamResponse {
    const body = (input ?? {}) as Dict
    const { state, code } = body
    if (typeof state !== 'string' || typeof code !== 'string') return problem(400, 'invalid_request')
    const started = this.states.get(state)
    const signedIn = this.codes.get(code)
    this.states.delete(state)
    this.codes.delete(code)
    const now = this.standIn.now()
    if (!started || !signedIn || signedIn.state !== state || now >= started.at + STATE_MS) {
      return problem(401, 'unauthorized')
    }
    if (started.fresh && signedIn.authAt < started.at - 60_000) return problem(401, 'reauth_required')
    if (signedIn.operator === 'stranger' || this.disabled.has(signedIn.operator)) return problem(403, 'forbidden')
    const token = secret()
    const session = { operator: signedIn.operator, csrf: secret(), createdAt: now, usedAt: now, authAt: signedIn.authAt }
    this.sessions.set(hash(token), session)
    return { status: 201, body: { session_token: token, ...this.sessionBody(session, this.accounts[signedIn.operator]) } }
  }

  private sessionBody(session: Session, operator: Operator): Dict {
    const idle = session.usedAt + IDLE_MS
    const absolute = session.createdAt + ABSOLUTE_MS
    return {
      csrf_token: session.csrf,
      expires_at: iso(Math.min(idle, absolute)),
      idle_expires_at: iso(idle),
      absolute_expires_at: iso(absolute),
      decision_auth_expires_at: iso(session.authAt + FRESH_MS),
      server_time: iso(this.standIn.now()),
      operator: {
        operator_id: operator.id,
        display_name: operator.name,
        tenant_id: TENANT,
        permissions: [...operator.permissions],
      },
    }
  }

  private list(operator: Operator, query: Record<string, string>): UpstreamResponse {
    const { status, review_state: reviewState, sort = 'newest', cursor } = query
    const limit = query['limit'] === undefined ? 25 : Number(query['limit'])
    const offset = cursor === undefined ? 0 : Number(Buffer.from(cursor, 'base64url').toString())
    if (
      !Number.isInteger(limit) || limit < 1 || limit > 100 || !Number.isInteger(offset) || offset < 0 ||
      !['newest', 'longest_waiting'].includes(sort) || (reviewState !== undefined && reviewState !== 'pending')
    ) {
      return problem(400, 'invalid_request')
    }
    const waiting = this.standIn.waiting().length // also closes what has run out
    const all = [...this.standIn.records.values()]
      .filter((r) => r.tenant === TENANT)
      .filter((r) => (status ? r.status === status : true))
      .filter((r) => (reviewState ? r.status === 'manual_review' : true))
      .sort((a, b) =>
        sort === 'newest' ? b.createdAt - a.createdAt : (a.review.requestedAt ?? Infinity) - (b.review.requestedAt ?? Infinity),
      )
    const at = (n: number) => Buffer.from(String(n)).toString('base64url')
    return {
      status: 200,
      body: {
        items: all.slice(offset, offset + limit).map((r) => this.view(r, operator, false)),
        next_cursor: offset + limit < all.length ? at(offset + limit) : null,
        previous_cursor: offset > 0 ? at(Math.max(0, offset - limit)) : null,
        pending_review_count: waiting,
        pending_review_limit: 20,
        server_time: iso(this.standIn.now()),
        provider_mode: 'mock',
      },
    }
  }

  private evidence(record: Record_): Dict {
    const e = record.evidence
    const issued = e.issuedAt
      ? {
          issued_at: iso(e.issuedAt),
          expires_at: iso(e.expiresAt!),
          audience: 'routekit',
          purpose: 'transaction',
          crypto_profile: 'tg-hybrid-1',
          possession: 'verified',
          decision_source: record.status === 'approved' ? 'manual_review' : 'policy',
        }
      : {}
    const consumed = e.consumedAt ? { consumed_at: iso(e.consumedAt) } : {}
    if (e.blockedAt) return { state: 'blocked', ...issued, ...consumed, blocked_at: iso(e.blockedAt) }
    if (e.issuedAt) return { state: this.standIn.now() < e.expiresAt! ? 'valid' : 'expired', ...issued, ...consumed }
    const reason = ['code_available', 'code_sent', 'checking_network'].includes(record.status)
      ? 'in_progress'
      : record.status === 'manual_review'
        ? 'awaiting_review'
        : record.review.state === 'rejected'
          ? 'rejected_by_review'
          : record.status === 'verified' || record.status === 'approved'
            ? 'not_requested'
            : 'decision_not_allow'
    const collect = reason === 'not_requested' && e.collectBy && this.standIn.now() < e.collectBy
    return { state: 'not_issued', not_issued_reason: reason, ...(collect ? { collect_by: iso(e.collectBy!) } : {}) }
  }

  view(record: Record_, operator: Operator, detail: boolean): Dict {
    const review = record.review
    const pending = record.status === 'manual_review'
    const reviewer = operator.permissions.includes('review_verifications')
    const ownCase = record.initiatorRef === operator.userRef || record.endUserRef === operator.userRef
    let allowed: string[] = []
    if (reviewer && pending && !ownCase) {
      allowed = record.proven && record.signals?.sim_swap.state !== 'detected' ? ['approve', 'reject'] : ['reject']
    } else if (reviewer && record.status === 'approved' && !record.evidence.blockedAt) allowed = ['block_evidence']
    const unavailable = !reviewer ? 'view_only' : !pending ? 'not_pending' : ownCase ? 'own_case' : undefined
    return {
      verification_id: record.id,
      status: record.status,
      purpose: 'transaction',
      audience: 'routekit',
      phone_masked: record.masked,
      method: record.method,
      possession: record.proven
        ? 'verified'
        : ['code_available', 'code_sent'].includes(record.status) ? 'pending' : 'not_verified',
      system_decision: record.systemDecision,
      decision: record.decision,
      decision_reasons: [...record.reasons],
      unresolved_signal_count: record.signals ? gapsFor(record).length : 0,
      policy_version: 1,
      created_at: iso(record.createdAt),
      ...(record.completedAt ? { completed_at: iso(record.completedAt) } : {}),
      support_reference: record.reference,
      provider_mode: 'mock',
      evidence: this.evidence(record),
      server_time: iso(this.standIn.now()),
      ...(detail
        ? { network_check: record.networkCheck, ...(record.signals ? { signals: record.signals } : {}) }
        : {}),
      review: {
        state: review.state,
        version: review.version,
        ...(review.requestedAt ? { requested_at: iso(review.requestedAt) } : {}),
        ...(review.expiresAt ? { expires_at: iso(review.expiresAt) } : {}),
        required_approvals: 1,
        allowed_actions: allowed,
        ...(unavailable && !allowed.length ? { unavailable_reason: unavailable } : {}),
        ...(pending ? { required_gaps: gapsFor(record) } : {}),
        ...(detail ? { history: structuredClone(review.history) } : {}),
      },
    }
  }

  /** Records a decision that has passed every check. */
  decideAs(by: 'reviewer_a' | 'reviewer_b', record: Record_, decision: 'approve' | 'reject', reason: string): void {
    const operator = this.accounts[by]
    const gaps = decision === 'approve' ? gapsFor(record) : []
    record.review.state = decision === 'approve' ? 'approved' : 'rejected'
    record.review.version += 1
    // Only the effective decision changes: the system decision, signals and possession stay as they were.
    record.decision = decision === 'approve' ? 'allow' : 'deny'
    record.reasons.push(decision === 'approve' ? 'review_approved' : 'review_rejected')
    if (decision === 'approve') record.evidence.collectBy = this.standIn.now() + 30 * 60_000
    this.standIn.finish(record, decision === 'approve' ? 'approved' : 'denied', decision === 'approve' ? [] : ['restart'])
    this.standIn.log(record, {
      actor: { type: 'operator', id: operator.id, display_name: operator.name },
      decision: decision === 'approve' ? 'approved' : 'rejected',
      reason,
      ...(gaps.length ? { acknowledged_gaps: gaps } : {}),
    })
  }

  private decide(record: Record_, operator: Operator, body: Dict): UpstreamResponse {
    const { decision, reason, review_version: version, acknowledged_gaps: gaps = [], ...rest } = body
    const wrongReason = reasonAnswer(reason)
    if (
      wrongReason?.status === 400 ||
      Object.keys(rest).length || (decision !== 'approve' && decision !== 'reject') ||
      !Number.isInteger(version) || !Array.isArray(gaps)
    ) {
      return problem(400, 'invalid_request')
    }
    if (record.initiatorRef === operator.userRef || record.endUserRef === operator.userRef) {
      return problem(403, 'self_review_forbidden')
    }
    const state = record.review.state
    if (state === 'approved' || state === 'rejected') {
      const winner = record.review.history.find((h) => h.decision === 'approved' || h.decision === 'rejected')!
      return problem(409, 'review_already_decided', {
        winning_decision: {
          decision: winner.decision === 'approved' ? 'approve' : 'reject',
          actor_display_name: winner.actor.display_name,
          decided_at: winner.decided_at,
        },
      })
    }
    if (state !== 'pending') return problem(409, record.proven ? 'review_not_pending' : 'possession_not_proven')
    if (version !== record.review.version) return problem(409, 'review_version_conflict')
    if (wrongReason) return wrongReason
    if (decision === 'approve') {
      if (!record.proven) return problem(409, 'possession_not_proven')
      if (record.signals?.sim_swap.state === 'detected') return problem(409, 'review_not_pending')
      const needed: Gap[] = gapsFor(record)
      if (gaps.length !== needed.length || needed.some((g) => !gaps.includes(g))) {
        return problem(422, 'acknowledgement_required')
      }
    }
    const by = operator === this.accounts.reviewer_a ? 'reviewer_a' : 'reviewer_b'
    this.decideAs(by, record, decision, (reason as string).trim())
    return { status: 200, body: this.view(record, operator, true) }
  }

  private block(record: Record_, operator: Operator, body: Dict): UpstreamResponse {
    const { reason, ...rest } = body
    const wrongReason = reasonAnswer(reason)
    if (Object.keys(rest).length || wrongReason?.status === 400) return problem(400, 'invalid_request')
    if (record.status !== 'approved') return problem(409, 'invalid_state')
    if (wrongReason) return wrongReason
    if (!record.evidence.blockedAt) {
      record.evidence.blockedAt = this.standIn.now()
      this.standIn.log(record, {
        actor: { type: 'operator', id: operator.id, display_name: operator.name },
        decision: 'evidence_blocked',
        reason: (reason as string).trim(),
      })
    }
    return {
      status: 200,
      body: { blocked_at: iso(record.evidence.blockedAt), already_consumed: record.evidence.consumedAt !== undefined },
    }
  }
}
