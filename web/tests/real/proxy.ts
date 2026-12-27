/**
 * A loopback pass-through between the web app and the real service, for tests only. It checks every answer
 * against the contract, notes which operator calls were made, and can lose one request or one answer.
 * Run as `node tests/real/proxy.ts <port>`. It keeps no header or body: only method, path, status, the
 * idempotency key and whether the answer was a replay.
 */
import { createServer } from 'node:http'
import { readFileSync } from 'node:fs'
import { parse } from 'yaml'
import { contractFaults } from './operator.ts'
import { realService } from './settings.ts'

const { url } = realService()
if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(url)) throw new Error('TG_REAL_URL must be a loopback address')

const paths = Object.keys(parse(readFileSync(process.env['TG_REAL_CONTRACT']!, 'utf8')).paths)
const template = (path: string) =>
  paths.find((p) => new RegExp(`^${p.replaceAll('.', '\\.').replace(/\{[^}]+\}/g, '[^/]+')}$`).test(path))

export interface Entry { method: string; path: string; status: number; key?: string; replayed: boolean; lost?: 'request' | 'answer' }
let log: Entry[] = []
let faults: string[] = []
let lose: { what: 'request' | 'answer'; match: string } | undefined

createServer(async (request, response) => {
  const chunks: Buffer[] = []
  for await (const chunk of request) chunks.push(chunk as Buffer)
  const body = Buffer.concat(chunks)
  const path = request.url!
  if (path.startsWith('/__proxy/')) {
    if (path === '/__proxy/lose') lose = JSON.parse(body.toString())
    if (path === '/__proxy/reset') { log = []; lose = undefined }
    response.setHeader('Content-Type', 'application/json')
    return response.end(JSON.stringify({ log, faults }))
  }
  const method = request.method!
  const drop = lose && path.endsWith(lose.match) && method === 'POST' ? lose.what : undefined
  if (drop) lose = undefined
  const entry: Entry = { method, path: path.split('?')[0]!, status: 0, key: request.headers['idempotency-key'] as string | undefined, replayed: false, lost: drop }
  log.push(entry)
  if (drop === 'request') return void request.socket.destroy()
  const headers = Object.fromEntries(Object.entries(request.headers).filter(([k]) => !['host', 'connection', 'content-length'].includes(k))) as Record<string, string>
  const answer = await fetch(url + path, { method, headers, body: body.length ? body : undefined })
  const text = await answer.text()
  entry.status = answer.status
  entry.replayed = answer.headers.get('idempotent-replayed') === 'true'
  const route = template(entry.path)
  if (route) {
    const found = contractFaults(route, method, answer.status, answer.headers.get('content-type'), text ? JSON.parse(text) : undefined)
    faults.push(...found)
    for (const fault of found) console.error(`contract fault: ${fault}`)
  }
  if (drop === 'answer') return void request.socket.destroy()
  for (const [k, v] of answer.headers) if (!['content-length', 'connection', 'transfer-encoding', 'keep-alive'].includes(k)) response.setHeader(k, v)
  response.statusCode = answer.status
  response.end(text)
}).listen(Number(process.argv[2]), '127.0.0.1')
