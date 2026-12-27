import 'server-only'
import { createHash, randomBytes } from 'node:crypto'
import { isIP } from 'node:net'
import { NextResponse, type NextRequest } from 'next/server'
import { COUNTRIES, DEMO_SCENARIOS, type ApiReply, type Problem } from '../shared/types'
import { ConfigError, loadConfig, type Config } from './config'
import { ContractError, sanitiseMessages, sanitiseProblem, sanitiseView } from './sanitise'
import { UpstreamError, type UpstreamRequest, type UpstreamResponse } from './upstream'

const SESSION = 'tg_session'
const VERIFICATION = 'tg_vrf'
/** Sliding. Longer than the 20 minutes a review can take. */
const SESSION_SECONDS = 60 * 60
const VERIFICATION_COOKIE_SECONDS = 24 * 60 * 60
const START_MEMORY_MS = 15 * 60_000

/**
 * A start that the browser may not have heard the answer to, kept so it can be repeated with the same
 * idempotency key after a reload. Held in this process only; `body` (with the number) is dropped as
 * soon as the service answers.
 */
interface PendingStart {
  key: string
  body?: Record<string, unknown>
  verificationId?: string
  until: number
}
const shared = globalThis as unknown as { telcoguardStarts?: Map<string, PendingStart> }
const starts = (shared.telcoguardStarts ??= new Map())

const digest = (value: string) => createHash('sha256').update(value).digest('base64url')

interface Context {
  config: Config
  request: NextRequest
  secret: string
  binding: string
  /** `undefined` when the browser holds no verification. */
  verificationId: string | undefined
  cookies: { verification?: string | null }
}

const problemReply = (problem: Problem, during?: 'start'): ApiReply => ({
  state: 'problem',
  problem,
  ...(during ? { during } : {}),
})

const statusFor = (reply: ApiReply) => {
  if (reply.state !== 'problem') return 200
  const code = reply.problem.code
  if (code === 'rate_limited') return 429
  if (code === 'service_unavailable' || code === 'provider_unavailable') return 503
  if (code === 'not_found') return 404
  if (code === 'bad_request') return 400
  return 409
}

/**
 * All that is logged about a failure. Only these words of our own: the text of an error can quote an
 * answer or a request, and those can hold a number or a code.
 */
const describe = (error: unknown) =>
  error instanceof UpstreamError ? error.failure
    : error instanceof ContractError ? 'wrong shape'
      : error instanceof ConfigError ? 'bad configuration'
        : 'unexpected error'

/** Runs a route with the browser's session, and turns every unexpected failure into a neutral error. */
export async function handle(request: NextRequest, run: (context: Context) => Promise<ApiReply>): Promise<NextResponse> {
  let reply: ApiReply
  let context: Context | undefined
  try {
    if (request.method !== 'GET') {
      const origin = request.headers.get('origin')
      if (!origin || new URL(origin).host !== request.headers.get('host')) {
        return NextResponse.json(problemReply({ code: 'bad_request' }), { status: 403 })
      }
    }
    const config = loadConfig()
    const presented = request.cookies.get(SESSION)?.value
    const stored = request.cookies.get(VERIFICATION)?.value
    const verificationId = stored && /^vrf_[0-9a-f]{32}$/.test(stored) ? stored : undefined
    const valid = presented && /^[A-Za-z0-9_-]{43}$/.test(presented) ? presented : undefined
    const secret = valid ?? randomBytes(32).toString('base64url')
    context = { config, request, secret, binding: digest(secret), verificationId, cookies: {} }
    if (verificationId && !valid) {
      context.cookies.verification = null
      reply = { state: 'session_ended' }
    } else {
      reply = await run(context)
    }
  } catch (error) {
    console.error(`verification route failed: ${describe(error)}`)
    reply = problemReply({ code: 'service_unavailable' })
  }

  const response = NextResponse.json(reply, { status: statusFor(reply) })
  if (reply.state === 'problem' && reply.problem.retry_after_seconds) {
    response.headers.set('Retry-After', String(reply.problem.retry_after_seconds))
  }
  if (context) {
    const options = { httpOnly: true, sameSite: 'strict', secure: context.config.secureCookies, path: '/' } as const
    response.cookies.set(SESSION, context.secret, { ...options, maxAge: SESSION_SECONDS })
    const verification = context.cookies.verification
    if (verification === null) response.cookies.set(VERIFICATION, '', { ...options, maxAge: 0 })
    else if (verification) {
      response.cookies.set(VERIFICATION, verification, { ...options, maxAge: VERIFICATION_COOKIE_SECONDS })
    }
  }
  return response
}

async function call(context: Context, request: UpstreamRequest): Promise<UpstreamResponse> {
  return context.config.upstream(request)
}

function viewReply(response: UpstreamResponse, during?: 'start'): ApiReply {
  if (response.status === 200 || response.status === 201) return { state: 'view', view: sanitiseView(response.body) }
  return problemReply(sanitiseProblem(response.status, response.body, response.headers?.['retry-after']), during)
}

const readView = (context: Context, id: string) =>
  call(context, { method: 'GET', path: `/v1/verifications/${id}`, headers: { 'TG-Session-Binding': context.binding } })

function clientIp(context: Context): string {
  const name = context.config.clientIpHeader
  // The proxy appends, so only the last entry is its own.
  const value = name ? context.request.headers.get(name)?.split(',').at(-1)?.trim() : undefined
  return value && isIP(value) ? value : '127.0.0.1'
}

async function jsonBody(context: Context): Promise<Record<string, unknown>> {
  const body: unknown = await context.request.json().catch(() => null)
  return typeof body === 'object' && body !== null ? (body as Record<string, unknown>) : {}
}

const attemptId = (value: unknown): value is string => typeof value === 'string' && /^[A-Za-z0-9-]{16,64}$/.test(value)
const locale = (value: unknown) => (value === 'zh-Hant-TW' ? 'zh-Hant-TW' : 'en')

async function runStart(context: Context, pending: PendingStart): Promise<ApiReply> {
  if (pending.verificationId) {
    context.cookies.verification = pending.verificationId
    return viewReply(await readView(context, pending.verificationId))
  }
  let reply: ApiReply
  let response: UpstreamResponse
  try {
    response = await call(context, {
      method: 'POST',
      path: '/v1/verifications',
      headers: { 'Idempotency-Key': pending.key },
      body: pending.body,
    })
    reply = viewReply(response, 'start')
  } catch (error) {
    starts.delete(context.binding)
    throw error
  }
  // "Use a different number" may have dropped this start while it ran.
  if (starts.get(context.binding) !== pending) return { state: 'none' }
  if (reply.state === 'view') {
    const id = (response.body as { verification_id?: unknown }).verification_id
    if (typeof id !== 'string' || !/^vrf_[0-9a-f]{32}$/.test(id)) {
      starts.delete(context.binding)
      return problemReply({ code: 'service_unavailable' }, 'start')
    }
    pending.verificationId = id
    delete pending.body
    context.cookies.verification = id
  } else if (reply.state === 'problem' && reply.problem.code !== 'idempotency_in_progress') {
    starts.delete(context.binding)
  }
  return reply
}

export async function current(context: Context): Promise<ApiReply> {
  if (context.verificationId) {
    starts.delete(context.binding)
    const response = await readView(context, context.verificationId)
    if (response.status === 404) {
      context.cookies.verification = null
      return { state: 'not_found' }
    }
    return viewReply(response)
  }
  const pending = starts.get(context.binding)
  if (!pending || pending.until <= Date.now()) return { state: 'none' }
  // Say a start is under way first, so the page can show the checking screen while it is repeated.
  const resume = context.request.nextUrl.searchParams.has('resume')
  return pending.body && !resume ? { state: 'starting' } : runStart(context, pending)
}

export async function start(context: Context): Promise<ApiReply> {
  const input = await jsonBody(context)
  const { attempt_id: attempt, phone_number: phone, country, demo_scenario: scenario } = input
  if (!attemptId(attempt)) return problemReply({ code: 'bad_request' }, 'start')
  if (typeof phone !== 'string' || !/^\+?[\d\s().-]{4,31}$/.test(phone.trim())) {
    return problemReply({ code: 'invalid_number' }, 'start')
  }
  if (!COUNTRIES.some((c) => c === country)) return problemReply({ code: 'unsupported_number' }, 'start')
  if (!DEMO_SCENARIOS.some((s) => s === scenario)) return problemReply({ code: 'bad_request' }, 'start')

  const key = digest(`${context.secret}\nstart\n${attempt}`)
  const now = Date.now()
  for (const [binding, entry] of starts) if (entry.until <= now) starts.delete(binding)
  let pending = starts.get(context.binding)
  if (!pending || pending.key !== key) {
    const reference = digest(`${context.secret}\nperson`).slice(0, 32)
    const transaction = `txn_${randomBytes(12).toString('hex')}`
    pending = {
      key,
      until: now + START_MEMORY_MS,
      body: {
        phone_number: phone.trim(),
        country,
        methods: ['number_verification', 'sms_otp', 'voice_otp'],
        purpose: 'transaction',
        audience: context.config.audience,
        // There is no pretend payment yet (phase 1R), so this is a placeholder transaction.
        transaction: { id: transaction, digest: digest(`tg-txn-v1\n${transaction}\ntransaction\n`) },
        initiator_ref: `demo_${reference}`,
        end_user_ref: `demo_${reference}`,
        session_binding: context.binding,
        end_user_ip: clientIp(context),
        locale: locale(input['locale']),
        demo_scenario: scenario,
      },
    }
    starts.set(context.binding, pending)
  }
  return runStart(context, pending)
}

async function action(context: Context, path: 'code' | 'otp', press: unknown, body: unknown): Promise<ApiReply> {
  const id = context.verificationId
  if (!id) return { state: 'not_found' }
  if (!attemptId(press)) return problemReply({ code: 'bad_request' })
  const response = await call(context, {
    method: 'POST',
    path: `/v1/verifications/${id}/${path}`,
    headers: { 'TG-Session-Binding': context.binding, 'Idempotency-Key': digest(`${context.secret}\n${path}\n${press}`) },
    body,
  })
  if (response.status === 404) {
    context.cookies.verification = null
    return { state: 'not_found' }
  }
  return viewReply(response)
}

export async function sendCode(context: Context): Promise<ApiReply> {
  const input = await jsonBody(context)
  const channel = input['channel']
  if (channel !== 'sms' && channel !== 'voice') return problemReply({ code: 'bad_request' })
  return action(context, 'code', input['press_id'], { channel, locale: locale(input['locale']) })
}

export async function submitCode(context: Context): Promise<ApiReply> {
  const input = await jsonBody(context)
  const code = input['code']
  if (typeof code !== 'string' || !/^\d{6}$/.test(code)) return problemReply({ code: 'bad_request' })
  return action(context, 'otp', input['press_id'], { code, end_user_ip: clientIp(context) })
}

export async function forget(context: Context): Promise<ApiReply> {
  starts.delete(context.binding)
  context.cookies.verification = null
  return { state: 'none' }
}

/** The inbox does not check who is asking, so this server does, before it asks. */
export async function inbox(context: Context): Promise<ApiReply> {
  const id = context.verificationId
  if (!id) return { state: 'not_found' }
  const owned = await readView(context, id)
  if (owned.status !== 200) {
    return owned.status === 404 ? { state: 'not_found' } : viewReply(owned)
  }
  const view = sanitiseView(owned.body) // also refuses anything but a mock deployment
  const response = await call(context, { method: 'GET', path: '/v1/demo/inbox', query: { verification_id: id } })
  if (response.status !== 200) {
    return problemReply(sanitiseProblem(response.status, response.body, response.headers?.['retry-after']))
  }
  return { state: 'messages', messages: sanitiseMessages(response.body), server_time: view.server_time }
}
