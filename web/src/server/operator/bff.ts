/**
 * The dashboard's server side. The operator's session token lives only in an HTTP-only cookie: page script
 * gets the CSRF token and what it may show, never the token. Nothing here holds or sends a tenant API key,
 * and the operator is whoever the token says: no request field names one.
 */
import 'server-only'
import { createHash } from 'node:crypto'
import { NextResponse, type NextRequest } from 'next/server'
import type { OperatorProblem, OperatorReply } from '../../shared/operator'
import { STATUSES } from '../../shared/types'
import { loadConfig, type Config } from '../config'
import { describeFailure } from '../failure'
import { peerAddress } from '../peer'
import type { UpstreamRequest, UpstreamResponse } from '../upstream'
import {
  sanitiseBlock, sanitiseCase, sanitiseOperatorProblem, sanitisePage, sanitiseSession,
} from './sanitise'

const RETURN_PATH = /^\/(en|zh-Hant-TW)\/dashboard(\/vrf_[0-9a-f]{32})?(\?view=waiting)?$/
const STATE_SECONDS = 10 * 60
const SESSION_SECONDS = 8 * 60 * 60

/** `__Host-` needs `Secure`, which can be switched off only for plain HTTP on a developer's machine. */
export const cookieName = (config: Config, name: 'operator' | 'oidc') =>
  `${config.secureCookies ? '__Host-' : ''}tg_${name}`

const cookieOptions = (config: Config, sameSite: 'strict' | 'lax', maxAge: number) =>
  ({ httpOnly: true, secure: config.secureCookies, sameSite, path: '/', maxAge }) as const

const STATUS: Record<string, number> = {
  invalid_request: 400, unauthorized: 401, reauth_required: 401, forbidden: 403, csrf_failed: 403,
  self_review_forbidden: 403, not_found: 404, reason_required: 422, reason_invalid: 422,
  acknowledgement_required: 422, idempotency_mismatch: 422, rate_limited: 429, internal_error: 500,
  not_implemented: 501, service_unavailable: 503,
}

const fail = (problem: OperatorProblem): OperatorReply<never> => ({ ok: false, problem })

function reply(body: OperatorReply<unknown>): NextResponse {
  const response = NextResponse.json(body, { status: body.ok ? 200 : (STATUS[body.problem.code] ?? 409) })
  if (!body.ok && body.problem.retry_after_seconds) {
    response.headers.set('Retry-After', String(body.problem.retry_after_seconds))
  }
  return response
}

export function sameOrigin(request: NextRequest): boolean {
  const origin = request.headers.get('origin')
  return !!origin && URL.canParse(origin) && new URL(origin).host === request.headers.get('host')
}

const publicOrigin = (config: Config, request: NextRequest) =>
  config.publicOrigin ?? `${request.nextUrl.protocol}//${request.headers.get('host')}`

/**
 * The only way an operator request leaves for the service. It adds the address of the browser that made
 * `request`, and nothing the browser said about itself; with no address seen, no header.
 */
function toService(config: Config, request: NextRequest, upstream: UpstreamRequest): Promise<UpstreamResponse> {
  const address = peerAddress(request)
  return config.operator(address ? { ...upstream, headers: { ...upstream.headers, 'X-Forwarded-For': address } } : upstream)
}

const logFailure = (error: unknown) => console.error(`operator route failed: ${describeFailure(error)}`)

interface Context {
  config: Config
  request: NextRequest
  token: string
  /** Sends a request with the operator's session token and nothing else of ours. */
  call: (request: UpstreamRequest) => Promise<UpstreamResponse>
}

/**
 * Runs a route that needs a signed-in operator. `write` routes must come from our own pages and carry the
 * CSRF token the page script holds; it is passed on as it came, never filled in from here.
 */
async function signedIn<T>(
  request: NextRequest,
  write: boolean,
  run: (context: Context) => Promise<OperatorReply<T>>,
): Promise<NextResponse> {
  try {
    if (write && !sameOrigin(request)) return reply(fail({ code: 'csrf_failed' }))
    const config = loadConfig()
    const token = request.cookies.get(cookieName(config, 'operator'))?.value
    if (!token || !/^[\x21-\x7e]{16,1024}$/.test(token)) return reply(fail({ code: 'unauthorized' }))
    const csrf = request.headers.get('tg-csrf-token')
    if (write && !(csrf && /^[\x21-\x7e]{1,128}$/.test(csrf))) return reply(fail({ code: 'csrf_failed' }))
    const background = request.headers.get('tg-background-refresh') === 'true'
    const result = await run({
      config,
      request,
      token,
      call: (upstream) =>
        toService(config, request, {
          ...upstream,
          headers: {
            ...upstream.headers,
            Authorization: `Bearer ${token}`,
            ...(write ? { 'TG-CSRF-Token': csrf! } : {}),
            ...(background ? { 'TG-Background-Refresh': 'true' } : {}),
          },
        }),
    })
    const response = reply(result)
    if (!result.ok && result.problem.code === 'unauthorized') {
      response.cookies.set(cookieName(config, 'operator'), '', cookieOptions(config, 'strict', 0))
    }
    return response
  } catch (error) {
    logFailure(error)
    // For a write, the service may or may not have done it: the page reads the case again.
    return reply(fail({ code: write ? 'internal_error' : 'service_unavailable' }))
  }
}

function answer<T>(response: UpstreamResponse, rebuild: (body: unknown) => T): OperatorReply<T> {
  if (response.status >= 200 && response.status < 300) return { ok: true, data: rebuild(response.body) }
  return fail(sanitiseOperatorProblem(response.status, response.body, response.headers?.['retry-after']))
}

const json = async (request: NextRequest): Promise<Record<string, unknown>> => {
  const body: unknown = await request.json().catch(() => null)
  return typeof body === 'object' && body !== null && !Array.isArray(body) ? (body as Record<string, unknown>) : {}
}

export async function beginSignIn(request: NextRequest): Promise<NextResponse> {
  try {
    if (!sameOrigin(request)) return reply(fail({ code: 'csrf_failed' }))
    const config = loadConfig()
    const input = await json(request)
    const returnTo = input['return_to']
    if (typeof returnTo !== 'string' || !RETURN_PATH.test(returnTo)) return reply(fail({ code: 'invalid_request' }))
    const response = await toService(config, request, {
      method: 'POST',
      path: '/v1/operator/sessions/authorize',
      body: {
        redirect_uri: `${publicOrigin(config, request)}/api/operator/callback`,
        fresh_login: input['fresh'] === true,
      },
    })
    if (response.status !== 200) {
      return reply(fail(sanitiseOperatorProblem(response.status, response.body, response.headers?.['retry-after'])))
    }
    const body = response.body as { authorization_url?: unknown; state?: unknown } | null
    const { authorization_url: target, state } = body ?? {}
    if (typeof target !== 'string' || typeof state !== 'string' || !URL.canParse(target) || !/^https?:/.test(target)) {
      return reply(fail({ code: 'service_unavailable' }))
    }
    const authorization = new URL(target)
    // A standard OpenID Connect hint, so the sign-in page can speak the operator's language.
    authorization.searchParams.set('ui_locales', returnTo.split('/')[1]!)
    const result = reply({ ok: true, data: { authorization_url: authorization.href } })
    // `Lax`: a `Strict` cookie is not sent on the way back from the sign-in service.
    result.cookies.set(
      cookieName(config, 'oidc'),
      Buffer.from(JSON.stringify({ state, returnTo })).toString('base64url'),
      cookieOptions(config, 'lax', STATE_SECONDS),
    )
    return result
  } catch (error) {
    logFailure(error)
    return reply(fail({ code: 'service_unavailable' }))
  }
}

/** Where the sign-in service sends the browser back to. Always ends in a redirect to a dashboard page. */
export async function completeSignIn(request: NextRequest): Promise<NextResponse> {
  // With nothing to return to (a used or expired sign-in), the last chosen or the browser's language.
  const language = request.cookies.get('NEXT_LOCALE')?.value ?? request.headers.get('accept-language') ?? ''
  let back = `/${language.startsWith('zh') ? 'zh-Hant-TW' : 'en'}/dashboard`
  let config: Config | undefined
  let outcome: string | undefined
  let retry: number | undefined
  let token: string | undefined
  try {
    config = loadConfig()
    const stored = request.cookies.get(cookieName(config, 'oidc'))?.value
    let pending: { state?: unknown; returnTo?: unknown } = {}
    try {
      pending = JSON.parse(Buffer.from(stored ?? '', 'base64url').toString()) as typeof pending
    } catch {}
    if (typeof pending.returnTo === 'string' && RETURN_PATH.test(pending.returnTo)) back = pending.returnTo
    const state = request.nextUrl.searchParams.get('state')
    const code = request.nextUrl.searchParams.get('code')
    // The state must be the one this browser started with. A used, expired or unknown one reads exactly like
    // a failed check (contract, "createOperatorSession"): the answer does not say which it was.
    if (!state || state !== pending.state || !code || code.length > 2048) outcome = 'failed'
    else {
      const response = await toService(config, request, { method: 'POST', path: '/v1/operator/sessions', body: { state, code } })
      const body = response.body as { session_token?: unknown } | null
      if (response.status === 201 && typeof body?.session_token === 'string') {
        sanitiseSession(response.body)
        token = body.session_token
      } else {
        const problem = sanitiseOperatorProblem(response.status, response.body, response.headers?.['retry-after'])
        retry = problem.retry_after_seconds
        outcome =
          ({ unauthorized: 'failed', reauth_required: 'old', forbidden: 'no_access', rate_limited: 'too_many' } as
            Record<string, string>)[problem.code] ?? 'unavailable'
      }
    }
  } catch (error) {
    logFailure(error)
    outcome = 'unavailable'
  }
  const target = new URL(back, 'http://dashboard.invalid')
  if (outcome) target.searchParams.set('signin', outcome)
  if (retry) target.searchParams.set('retry', String(retry))
  // A relative address: the browser stays on the origin it came back to.
  const response = new NextResponse(null, { status: 303, headers: { Location: target.pathname + target.search } })
  if (config) {
    response.cookies.set(cookieName(config, 'oidc'), '', cookieOptions(config, 'lax', 0))
    if (token) {
      response.cookies.set(cookieName(config, 'operator'), token, cookieOptions(config, 'strict', SESSION_SECONDS))
    }
  }
  return response
}

export const readSession = (request: NextRequest) =>
  signedIn(request, false, async ({ call }) =>
    answer(await call({ method: 'GET', path: '/v1/operator/sessions/current' }), sanitiseSession))

/** The cookie is dropped even when the service cannot be told: this browser is then signed out either way. */
export async function signOut(request: NextRequest): Promise<NextResponse> {
  const response = await signedIn(request, true, async ({ call }) =>
    answer(await call({ method: 'DELETE', path: '/v1/operator/sessions/current' }), () => null))
  if (response.status !== 403) {
    const config = loadConfig()
    response.cookies.set(cookieName(config, 'operator'), '', cookieOptions(config, 'strict', 0))
  }
  return response
}

export const listCases = (request: NextRequest) =>
  signedIn(request, false, async ({ call }) => {
    const input = request.nextUrl.searchParams
    const query: Record<string, string> = {}
    const status = STATUSES.find((s) => s === input.get('status'))
    if (status) query['status'] = status
    if (input.get('review_state') === 'pending') query['review_state'] = 'pending'
    query['sort'] = input.get('sort') === 'longest_waiting' ? 'longest_waiting' : 'newest'
    const cursor = input.get('cursor')
    if (cursor && cursor.length <= 256) query['cursor'] = cursor
    return answer(await call({ method: 'GET', path: '/v1/operator/verifications', query }), sanitisePage)
  })

const caseId = (id: string) => /^vrf_[0-9a-f]{32}$/.test(id)

export const readCase = (request: NextRequest, id: string) =>
  signedIn(request, false, async ({ call }) => {
    if (!caseId(id)) return fail({ code: 'not_found' })
    const result = answer(await call({ method: 'GET', path: `/v1/operator/verifications/${id}` }), sanitiseCase)
    return result.ok && result.data.verification_id !== id ? fail({ code: 'service_unavailable' }) : result
  })

/** No reason may hold a NUL character (contract, `ReviewReason`), so it is not passed on. */
const hasNul = (reason: unknown) => typeof reason === 'string' && reason.includes('\0')

/** One key per press of a button, tied to this session, so a repeat of the same press is answered alike. */
const idempotencyKey = (context: Context, action: string, press: unknown): string | null =>
  typeof press === 'string' && /^[A-Za-z0-9-]{16,64}$/.test(press)
    ? createHash('sha256').update(`${context.token}\n${action}\n${press}`).digest('base64url')
    : null

export const decide = (request: NextRequest, id: string) =>
  signedIn(request, true, async (context) => {
    if (!caseId(id)) return fail({ code: 'not_found' })
    const input = await json(request)
    const key = idempotencyKey(context, `decision ${id}`, input['press_id'])
    if (!key) return fail({ code: 'invalid_request' })
    if (hasNul(input['reason'])) return fail({ code: 'reason_invalid' })
    // Only the contract's fields are passed on. The service validates them; who decides comes from the token.
    const { decision, reason, review_version, acknowledged_gaps } = input
    return answer(
      await context.call({
        method: 'POST',
        path: `/v1/operator/verifications/${id}/decision`,
        headers: { 'Idempotency-Key': key },
        body: { decision, reason, review_version, ...(acknowledged_gaps === undefined ? {} : { acknowledged_gaps }) },
      }),
      sanitiseCase,
    )
  })

export const blockEvidence = (request: NextRequest, id: string) =>
  signedIn(request, true, async (context) => {
    if (!caseId(id)) return fail({ code: 'not_found' })
    const input = await json(request)
    const key = idempotencyKey(context, `block ${id}`, input['press_id'])
    if (!key) return fail({ code: 'invalid_request' })
    if (hasNul(input['reason'])) return fail({ code: 'reason_invalid' })
    return answer(
      await context.call({
        method: 'POST',
        path: `/v1/operator/verifications/${id}/block-evidence`,
        headers: { 'Idempotency-Key': key },
        body: { reason: input['reason'] },
      }),
      sanitiseBlock,
    )
  })
