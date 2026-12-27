/**
 * The stand-in served over HTTP, so tests drive the app's real client path to a "real" service:
 * bearer key, headers, status codes, failures. `/__test/*` are controls that only exist here.
 */
import { createServer } from 'node:http'
import { StandIn, problem } from '../../src/server/standin/core.ts'
import type { UpstreamRequest, UpstreamResponse } from '../../src/server/upstream.ts'
import { FAKE_KEY, FAKE_PORT } from './settings.ts'

type Operation = 'start' | 'view' | 'code' | 'otp' | 'inbox'
interface Fault {
  operation: Operation
  times: number
  delayMs?: number
  /** Answer with this instead of running the stand-in. */
  reply?: UpstreamResponse
  /** Run the stand-in, then merge these fields into its answer. */
  merge?: Record<string, unknown>
}

let standIn = new StandIn()
let faults: Fault[] = []
let log: (UpstreamRequest & { operation: Operation })[] = []
let lastId: string | undefined

const operationOf = (method: string, path: string): Operation => {
  if (path === '/v1/demo/inbox') return 'inbox'
  if (path.endsWith('/code')) return 'code'
  if (path.endsWith('/otp')) return 'otp'
  return method === 'POST' ? 'start' : 'view'
}

createServer(async (request, response) => {
  const url = new URL(request.url ?? '/', 'http://fake')
  const chunks: Buffer[] = []
  for await (const chunk of request) chunks.push(chunk as Buffer)
  const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString()) : undefined
  const send = (status: number, payload: unknown, headers: Record<string, string> = {}) => {
    response.writeHead(status, { 'Content-Type': 'application/json', ...headers })
    response.end(JSON.stringify(payload))
  }

  if (url.pathname.startsWith('/__test/')) {
    const control = url.pathname.slice('/__test/'.length)
    if (control === 'reset') {
      standIn = new StandIn()
      faults = []
      log = []
      lastId = undefined
    } else if (control === 'advance') standIn.advance(body.seconds)
    else if (control === 'decide') standIn.decide(lastId!, body.decision)
    else if (control === 'patch') Object.assign(standIn.records.get(lastId!)!, body)
    else if (control === 'fault') faults.push({ times: 1, ...body })
    else if (control === 'clear-messages') standIn.records.get(lastId!)!.messages = []
    else if (control === 'log') return send(200, log)
    return send(200, { ok: true })
  }

  if (request.headers.authorization !== `Bearer ${FAKE_KEY}`) return send(401, problem(401, 'unauthorized').body)
  const method = request.method as 'GET' | 'POST'
  const operation = operationOf(method, url.pathname)
  const headers: Record<string, string> = {}
  if (request.headers['tg-session-binding']) headers['TG-Session-Binding'] = String(request.headers['tg-session-binding'])
  if (request.headers['idempotency-key']) headers['Idempotency-Key'] = String(request.headers['idempotency-key'])
  const upstreamRequest: UpstreamRequest = {
    method, path: url.pathname, query: Object.fromEntries(url.searchParams), headers, body,
  }
  log.push({ ...upstreamRequest, operation })

  const fault = faults.find((f) => f.operation === operation && f.times > 0)
  if (fault) fault.times -= 1
  if (fault?.delayMs) await new Promise((resolve) => setTimeout(resolve, fault.delayMs))
  if (fault?.reply) return send(fault.reply.status, fault.reply.body, fault.reply.headers)

  const reply = standIn.handle(upstreamRequest)
  if (operation === 'start' && reply.status === 201) lastId = (reply.body as { verification_id: string }).verification_id
  send(reply.status, fault?.merge ? { ...(reply.body as object), ...fault.merge } : reply.body, reply.headers)
}).listen(FAKE_PORT, '127.0.0.1')
