/**
 * The real phase 3 operator service, for tests. Besides TG_REAL_URL and TG_REAL_KEYS (settings.ts):
 * TG_REAL_CONTRACT  the openapi.yaml of the commit the service was built from
 * TG_REAL_DB        administrator URL of the service's throwaway database, used only to age a session and to
 *                   change an operator's role or account, which no API does
 * TG_REAL_REDIRECT  the redirect address registered in the service's configuration
 * TG_REAL_PSQL      psql, when it is not on PATH
 *
 * Nothing here prints a token or a code.
 */
import { execFileSync } from 'node:child_process'
import { createHash, randomBytes, randomInt } from 'node:crypto'
import { readFileSync } from 'node:fs'
import Ajv2020 from 'ajv/dist/2020.js'
import addFormats from 'ajv-formats'
import { parse } from 'yaml'
import { freshNumber, realService } from './settings.ts'

function env(name: string): string {
  const value = process.env[name]
  if (!value) throw new Error(`set ${name}`)
  return value
}

/* The contract */

const spec = parse(readFileSync(env('TG_REAL_CONTRACT'), 'utf8'))
const ajv = new Ajv2020({ strict: false, allErrors: true })
addFormats(ajv)
ajv.addSchema(spec, 'real')

const at = (ref: string) => ref.slice(2).split('/').reduce((node: any, key) => node[key], spec)
const resolve = (schema: any): any => (schema?.$ref ? resolve(at(schema.$ref)) : schema)

/**
 * Members the contract does not declare. Its operator schemas mostly allow additional properties, so a
 * validator alone would pass a field nobody listed.
 */
function unknown(schemas: any[], value: unknown, where: string): string[] {
  const all: any[] = []
  const add = (schema: any) => {
    const s = resolve(schema)
    if (!s) return
    all.push(s)
    for (const branch of [...(s.allOf ?? []), ...(s.oneOf ?? []), ...(s.anyOf ?? [])]) add(branch)
  }
  schemas.forEach(add)
  if (Array.isArray(value)) {
    const items = all.filter((s) => s.items).map((s) => s.items)
    return value.flatMap((item, i) => unknown(items, item, `${where}[${i}]`))
  }
  if (typeof value !== 'object' || value === null) return []
  return Object.entries(value).flatMap(([key, child]) => {
    const declared = all.filter((s) => s.properties?.[key]).map((s) => s.properties[key])
    return declared.length ? unknown(declared, child, `${where}.${key}`) : [`unknown field ${where}.${key}`]
  })
}

/** What is wrong with one answer by the contract: a status it does not list, a schema error, an unknown field. */
export function contractFaults(route: string, method: string, status: number, type: string | null, body: unknown): string[] {
  const where = `${method} ${route} ${status}`
  let path = ['paths', route, method.toLowerCase(), 'responses', String(status)]
  let node = spec.paths[route]?.[method.toLowerCase()]?.responses?.[String(status)]
  if (!node) return [`${where}: the contract lists no such answer`]
  if (node.$ref) {
    path = node.$ref.slice(2).split('/')
    node = at(node.$ref)
  }
  if (!node.content) return body === undefined ? [] : [`${where}: a body where the contract has none`]
  const media = Object.keys(node.content)[0]!
  const faults: string[] = []
  if (!type?.startsWith(media)) faults.push(`${where}: content type ${type}, contract ${media}`)
  const pointer = [...path, 'content', media, 'schema'].map((p) => encodeURIComponent(p.replaceAll('~', '~0').replaceAll('/', '~1')))
  const validate = ajv.getSchema(`real#/${pointer.join('/')}`)!
  if (!validate(body)) faults.push(`${where}: ${ajv.errorsText(validate.errors)}`)
  return [...faults, ...unknown([node.content[media].schema], body, where)]
}

/** Every fault seen by any call of this process. The tests end by asserting it is empty. */
export const faults: string[] = []
export let validated = 0

/* Calls */

export interface Answer {
  status: number
  body: any
  text: string
  headers: Headers
}

/** The service allows 50 requests a second for a tenant (contract, "Rate limits"): stay under it. */
let next = 0
async function paced() {
  const now = Date.now()
  const at = Math.max(now, next)
  next = at + 30
  if (at > now) await new Promise((resolve) => setTimeout(resolve, at - now))
}

export async function request(route: string, method: 'GET' | 'POST' | 'DELETE', path: string, headers: Record<string, string> = {}, body?: unknown): Promise<Answer> {
  const raw = body === undefined ? undefined : typeof body === 'string' ? body : JSON.stringify(body)
  await paced()
  const response = await fetch(realService().url + path, {
    method,
    headers: { ...(raw === undefined ? {} : { 'Content-Type': 'application/json' }), ...headers },
    body: raw,
  })
  const text = await response.text()
  const parsed = text ? JSON.parse(text) : undefined
  faults.push(...contractFaults(route, method, response.status, response.headers.get('content-type'), parsed))
  validated++
  return { status: response.status, body: parsed, text, headers: response.headers }
}

/* Operators */

export const SUBJECTS = {
  reviewerA: 'a-reviewer-1', reviewerB: 'a-reviewer-2', viewer: 'a-viewer', disabled: 'a-disabled',
  otherReviewer: 'b-reviewer-1', otherViewer: 'b-viewer', stranger: 'stranger',
} as const
export const operatorId = (subject: string) =>
  `opr_${createHash('sha256').update(`telcoguard-demo-operator:${subject}`).digest('hex').slice(0, 32)}`

export const redirectUri = () => env('TG_REAL_REDIRECT')

export const authorize = (fresh = false) =>
  request('/v1/operator/sessions/authorize', 'POST', '/v1/operator/sessions/authorize', {}, { redirect_uri: redirectUri(), fresh_login: fresh })

/** The click on the test provider's page. Returns the state and code it sends the browser back with. */
export async function atProvider(authorizationUrl: string, subject: string, acr: 'mfa' | 'pwd' = 'mfa') {
  const response = await fetch(authorizationUrl, { method: 'POST', redirect: 'manual', body: new URLSearchParams({ subject, acr }) })
  if (response.status !== 303) throw new Error(`the test provider answered ${response.status}`)
  const back = new URL(response.headers.get('location')!)
  return { state: back.searchParams.get('state')!, code: back.searchParams.get('code')! }
}

export const complete = (state: string, code: string) =>
  request('/v1/operator/sessions', 'POST', '/v1/operator/sessions', {}, { state, code })

export interface Session {
  token: string
  csrf: string
  id: string
  view: any
}

export async function signIn(subject: string, fresh = false): Promise<Session> {
  const begun = await authorize(fresh)
  const { state, code } = await atProvider(begun.body.authorization_url, subject)
  const done = await complete(state, code)
  if (done.status !== 201) throw new Error(`sign-in of ${subject}: ${done.status} ${done.body?.code}`)
  return { token: done.body.session_token, csrf: done.body.csrf_token, id: done.body.operator.operator_id, view: done.body }
}

export const bearer = (s: Session) => ({ Authorization: `Bearer ${s.token}` })
export const newKey = () => randomBytes(16).toString('hex')

export const me = (s: Session, background = false) =>
  request('/v1/operator/sessions/current', 'GET', '/v1/operator/sessions/current', { ...bearer(s), ...(background ? { 'TG-Background-Refresh': 'true' } : {}) })

export const list = (s: Session, query: Record<string, string | number> = {}) =>
  request('/v1/operator/verifications', 'GET', `/v1/operator/verifications?${new URLSearchParams(query as Record<string, string>)}`, bearer(s))

export const read = (s: Session, id: string) =>
  request('/v1/operator/verifications/{verification_id}', 'GET', `/v1/operator/verifications/${id}`, bearer(s))

export const decide = (s: Session, id: string, body: unknown, key = newKey(), csrf = s.csrf) =>
  request('/v1/operator/verifications/{verification_id}/decision', 'POST', `/v1/operator/verifications/${id}/decision`,
    { ...bearer(s), 'TG-CSRF-Token': csrf, 'Idempotency-Key': key }, body)

export const block = (s: Session, id: string, body: unknown, key = newKey(), csrf = s.csrf) =>
  request('/v1/operator/verifications/{verification_id}/block-evidence', 'POST', `/v1/operator/verifications/${id}/block-evidence`,
    { ...bearer(s), 'TG-CSRF-Token': csrf, 'Idempotency-Key': key }, body)

export const REASON = 'Customer confirmed by the support desk'

/** An approval that acknowledges exactly what the case says is missing. */
export async function approve(s: Session, id: string, key = newKey()) {
  const view = await read(s, id)
  return decide(s, id, { decision: 'approve', reason: REASON, review_version: view.body.review.version, acknowledged_gaps: view.body.review.required_gaps ?? [] }, key)
}
export const reject = (s: Session, id: string, version = 1, key = newKey()) =>
  decide(s, id, { decision: 'reject', reason: REASON, review_version: version }, key)

/* The database, for what no API does */

export function sql(statement: string): string {
  return execFileSync(process.env['TG_REAL_PSQL'] || 'psql', [env('TG_REAL_DB'), '-v', 'ON_ERROR_STOP=1', '-Atqc', statement], { encoding: 'utf8' }).trim()
}

const quoted = (value: string) => `'${value.replaceAll("'", "''")}'`

/** Moves an operator's sessions into the past, as if `minutes` had passed for that column only. */
export function age(subject: string, column: 'last_seen_at' | 'auth_time' | 'ends_at' | 'created_at', seconds: number) {
  sql(`UPDATE tg.operator_sessions SET ${column} = ${column} - interval '${Math.round(seconds)} seconds' WHERE operator_id = ${quoted(operatorId(subject))} AND revoked_at IS NULL`)
}
export const setRole = (subject: string, role: 'viewer' | 'reviewer') =>
  sql(`UPDATE tg.operators SET role = ${quoted(role)} WHERE operator_id = ${quoted(operatorId(subject))}`)
export const setDisabled = (subject: string, disabled: boolean) =>
  sql(`UPDATE tg.operators SET disabled_at = ${disabled ? 'tg.clock()' : 'NULL'} WHERE operator_id = ${quoted(operatorId(subject))}`)

/* Cases, made through the tenant API as the screens make them */

export function tenantKey(tenant: 'demo-a' | 'demo-b', name: 'web' | 'relying'): string {
  const file = JSON.parse(readFileSync(realService().keysPath, 'utf8'))
  return file.tenants.find((t: { name: string }) => t.name === tenant).keys.find((k: { name: string }) => k.name === name).key
}

export interface Made {
  id: string
  number: string
  /** The number as the service holds it: digits after +44. */
  digits: string
  transaction: { id: string; digest: string }
  binding: string
  status: string
}

export interface Make {
  scenario?: string
  tenant?: 'demo-a' | 'demo-b'
  initiator?: string
  endUser?: string
  number?: string
  methods?: string[]
  /** `code`: stop once the code is sent. `start`: send nothing. */
  until?: 'start' | 'code'
}

export async function make({ scenario = 'manual_review', tenant = 'demo-a', initiator, endUser, number = freshNumber(), methods = ['sms_otp'], until }: Make = {}): Promise<Made> {
  const key = tenantKey(tenant, 'web')
  const binding = randomBytes(32).toString('base64url')
  const ip = `10.${randomInt(256)}.${randomInt(256)}.${randomInt(1, 255)}`
  const transaction = { id: `txn_${randomBytes(8).toString('hex')}`, digest: randomBytes(32).toString('base64url') }
  const headers = () => ({ Authorization: `Bearer ${key}`, 'TG-Session-Binding': binding, 'Idempotency-Key': newKey() })
  const started = await request('/v1/verifications', 'POST', '/v1/verifications', headers(), {
    phone_number: number, country: 'GB', methods, purpose: 'transaction', audience: 'routekit', transaction,
    session_binding: binding, initiator_ref: initiator ?? `demo_${randomBytes(8).toString('hex')}`,
    ...(endUser ? { end_user_ref: endUser } : {}), end_user_ip: ip, demo_scenario: scenario,
  })
  if (started.status !== 201) throw new Error(`start: ${started.status} ${started.body?.code}`)
  const made = { id: started.body.verification_id, number, digits: number.replace(/\D/g, '').slice(1), transaction, binding, status: started.body.status as string }
  if (until === 'start' || made.status !== 'code_available') return made
  const path = `/v1/verifications/${made.id}`
  const sent = await request('/v1/verifications/{verification_id}/code', 'POST', `${path}/code`, headers(), { channel: 'sms' })
  if (sent.status !== 200) throw new Error(`send: ${sent.status} ${sent.body?.code} ${sent.body?.limit_scope ?? ''}`)
  if (until === 'code') return { ...made, status: 'code_sent' }
  const code = await inbox(made, tenant)
  const checked = await request('/v1/verifications/{verification_id}/otp', 'POST', `${path}/otp`, headers(), { code, end_user_ip: ip })
  return { ...made, status: checked.body.status }
}

export async function inbox(made: { id: string; binding: string }, tenant: 'demo-a' | 'demo-b' = 'demo-a'): Promise<string> {
  const answer = await request('/v1/demo/inbox', 'GET', `/v1/demo/inbox?verification_id=${made.id}`, {
    Authorization: `Bearer ${tenantKey(tenant, 'web')}`, 'TG-Session-Binding': made.binding,
  })
  return answer.body.messages[0].code
}

/** Issues evidence for an allowed case, as the relying service does. */
export function issue(made: Made, nonce = randomBytes(24).toString('base64url'), tenant: 'demo-a' | 'demo-b' = 'demo-a') {
  return request('/v1/verifications/{verification_id}/evidence', 'POST', `/v1/verifications/${made.id}/evidence`,
    { Authorization: `Bearer ${tenantKey(tenant, 'relying')}`, 'Idempotency-Key': newKey() }, { nonce, transaction: made.transaction }).then((a) => ({ ...a, nonce }))
}

export const consume = (made: Made, evidence: unknown, nonce: string) =>
  request('/v1/evidence/verify', 'POST', '/v1/evidence/verify', { Authorization: `Bearer ${tenantKey('demo-a', 'relying')}` },
    { evidence, audience: 'routekit', purpose: 'transaction', transaction: made.transaction, nonce, accepted_environments: ['mock'] })

/**
 * Rejects everything waiting, so that one test's cases do not take another's places in the queue. Takes two
 * reviewers: a case may be one of the first one's own.
 */
export async function emptyQueue(...reviewers: Session[]) {
  for (const s of reviewers) {
    const page = await list(s, { review_state: 'pending', limit: 100 })
    for (const c of page.body.items) {
      if (c.review.allowed_actions.includes('reject')) await reject(s, c.verification_id, c.review.version)
    }
  }
}
