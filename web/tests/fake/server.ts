/**
 * The stand-in served over HTTP, so tests drive the app's real client path to a "real" service:
 * bearer key, headers, status codes, failures. `/__test/*` are controls that only exist here, and `/idp`
 * plays the organisation's sign-in page for the operator routes.
 */
import { createServer } from 'node:http'
import { StandIn, problem } from '../../src/server/standin/core.ts'
import { idpPage } from '../../src/server/standin/idp-page.ts'
import { seed, seedAll, type SeedKind } from '../../src/server/standin/seed.ts'
import type { UpstreamRequest, UpstreamResponse } from '../../src/server/upstream.ts'
import { FAKE_KEY, FAKE_PORT } from './settings.ts'

type Operation =
  | 'start' | 'view' | 'code' | 'otp' | 'inbox'
  | 'authorize' | 'signin' | 'session' | 'signout' | 'list' | 'case' | 'decision' | 'block'
interface Fault {
  operation: Operation
  times: number
  delayMs?: number
  /** Answer with this instead of running the stand-in. */
  reply?: UpstreamResponse
  /** Answer 200 with exactly this text, which need not be JSON. */
  raw?: string
  /** Run the stand-in, then merge these fields into its answer. */
  merge?: Record<string, unknown>
  /** Run the stand-in, then remove these fields (dotted paths) from its answer. */
  drop?: string[]
  /** Run the stand-in, then answer with `reply`: the change happens but its answer is lost. */
  after?: boolean
}

const port = Number(process.env['FAKE_PORT_OVERRIDE'] || FAKE_PORT)
const fresh = () => new StandIn({ idpUrl: () => `http://127.0.0.1:${port}/idp` })
let standIn = fresh()
let faults: Fault[] = []
/** `forwarded` is every X-Forwarded-For line that arrived, and `raw` every header line, as they arrived. */
let log: (UpstreamRequest & { operation: Operation; forwarded: string[]; raw: string[] })[] = []
let lastId: string | undefined

const operationOf = (method: string, path: string): Operation => {
  if (path === '/v1/operator/sessions/authorize') return 'authorize'
  if (path === '/v1/operator/sessions') return 'signin'
  if (path === '/v1/operator/sessions/current') return method === 'GET' ? 'session' : 'signout'
  if (path === '/v1/operator/verifications') return 'list'
  if (path.endsWith('/decision')) return 'decision'
  if (path.endsWith('/block-evidence')) return 'block'
  if (path.startsWith('/v1/operator/')) return 'case'
  if (path === '/v1/demo/inbox') return 'inbox'
  if (path.endsWith('/code')) return 'code'
  if (path.endsWith('/otp')) return 'otp'
  return method === 'POST' ? 'start' : 'view'
}

createServer(async (request, response) => {
  const url = new URL(request.url ?? '/', 'http://fake')
  const chunks: Buffer[] = []
  for await (const chunk of request) chunks.push(chunk as Buffer)
  const raw = Buffer.concat(chunks).toString()
  if (url.pathname === '/idp') {
    const result = idpPage(standIn, request.method === 'POST' ? new URLSearchParams(raw) : url.searchParams)
    if ('redirect' in result) {
      response.writeHead(303, { Location: result.redirect })
      return response.end()
    }
    response.writeHead(result.status, { 'Content-Type': 'text/html; charset=utf-8' })
    return response.end(result.html)
  }
  // What is not JSON goes on as text, so that the stand-in refuses it (400) as the service does.
  let body: any
  try {
    body = raw ? JSON.parse(raw) : undefined
  } catch {
    body = raw
  }
  const send = (status: number, payload: unknown, headers: Record<string, string> = {}) => {
    const type = status < 400 ? 'application/json' : 'application/problem+json'
    response.writeHead(status, { 'Content-Type': type, ...headers })
    response.end(JSON.stringify(payload))
  }

  if (url.pathname.startsWith('/__test/')) {
    const control = url.pathname.slice('/__test/'.length)
    if (control === 'reset') {
      standIn = fresh()
      faults = []
      log = []
      lastId = undefined
    } else if (control === 'advance') standIn.advance(body.seconds)
    else if (control === 'decide') standIn.decide(lastId!, body.decision)
    else if (control === 'decide-case') standIn.decide(body.id, body.decision)
    else if (control === 'patch') Object.assign(standIn.records.get(lastId!)!, body)
    else if (control === 'fault') faults.push({ times: 1, ...body })
    else if (control === 'clear-messages') standIn.records.get(lastId!)!.messages = []
    else if (control === 'log') return send(200, log)
    else if (control === 'seed') return send(200, seedAll(standIn, body.kinds))
    else if (control === 'seed-one') return send(200, seed(standIn, body.kind as SeedKind, body.digits, body.minutes).id)
    else if (control === 'record') Object.assign(standIn.records.get(body.id)!, body.change)
    else if (control === 'history') Object.assign(standIn.records.get(body.id)!.review.history[body.index ?? 0]!, body.change)
    else if (control === 'disable') standIn.operators.disable(body.account)
    else if (control === 'permissions') standIn.operators.accounts[body.account as 'viewer'].permissions = body.permissions
    else if (control === 'records') {
      return send(200, [...standIn.records.values()].map((r) => ({
        id: r.id, status: r.status, proven: r.proven,
        history: r.review.history.map((h) => ({ decision: h.decision, by: h.actor.display_name, reason: h.reason })),
      })))
    }
    return send(200, { ok: true })
  }

  // Tenant routes take only the tenant key; operator routes take only an operator session, which the stand-in checks.
  const operatorRoute = url.pathname.startsWith('/v1/operator/')
  if (!operatorRoute && request.headers.authorization !== `Bearer ${FAKE_KEY}`) {
    return send(401, problem(401, 'unauthorized').body)
  }
  const method = request.method as 'GET' | 'POST' | 'DELETE'
  const operation = operationOf(method, url.pathname)
  const headers: Record<string, string> = {}
  if (request.headers['tg-session-binding']) headers['TG-Session-Binding'] = String(request.headers['tg-session-binding'])
  if (request.headers['idempotency-key']) headers['Idempotency-Key'] = String(request.headers['idempotency-key'])
  if (operatorRoute) {
    if (request.headers.authorization) headers['Authorization'] = request.headers.authorization
    if (request.headers['tg-csrf-token']) headers['TG-CSRF-Token'] = String(request.headers['tg-csrf-token'])
    if (request.headers['tg-background-refresh']) headers['TG-Background-Refresh'] = String(request.headers['tg-background-refresh'])
  }
  const upstreamRequest: UpstreamRequest = {
    method, path: url.pathname, query: Object.fromEntries(url.searchParams), headers, body,
  }
  log.push({ ...upstreamRequest, operation, forwarded: request.headersDistinct['x-forwarded-for'] ?? [], raw: request.rawHeaders })

  const fault = faults.find((f) => f.operation === operation && f.times > 0)
  if (fault) fault.times -= 1
  if (fault?.delayMs) await new Promise((resolve) => setTimeout(resolve, fault.delayMs))
  if (fault?.raw !== undefined) {
    response.writeHead(200, { 'Content-Type': 'application/json' })
    return void response.end(fault.raw)
  }
  if (fault?.reply) {
    if (fault.after) standIn.handle(upstreamRequest)
    return send(fault.reply.status, fault.reply.body, fault.reply.headers)
  }

  const reply = standIn.handle(upstreamRequest)
  if (operation === 'start' && reply.status === 201) lastId = (reply.body as { verification_id: string }).verification_id
  if (reply.status === 204) {
    response.writeHead(204)
    return response.end()
  }
  const answer = fault?.merge ? { ...(reply.body as object), ...fault.merge } : reply.body
  for (const path of fault?.drop ?? []) {
    const keys = path.split('.')
    const last = keys.pop()!
    const holder = keys.reduce((at: any, key) => at?.[key], answer)
    if (holder) delete holder[last]
  }
  send(reply.status, answer, reply.headers)
}).listen(port, '127.0.0.1')
