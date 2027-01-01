/**
 * What the service is told about who is connected: one address on operator routes, the socket's own, and none
 * on tenant routes. The browser's address is made up by the test through tests/preload/socket-address.cjs,
 * which changes what the server's socket reports; nothing a browser sends can do that.
 */
import { spawn } from 'node:child_process'
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { connect } from 'node:net'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import type { Browser } from '@playwright/test'
import { FAKE_KEY, PORT_BASE } from '../fake/settings.ts'
import { expect, test, type Service } from './dashboard-helpers.ts'

const PUBLIC = '198.51.100.7'
const MADE_UP = '203.0.113.9'
const WARNING = 'started without preload/peer.cjs'

const root = new URL('../..', import.meta.url).pathname

interface App {
  host: string
  port: number
  origin: string
  output: () => string
  /** What each real socket address is reported as; `*` for any other. */
  peers: (map: Record<string, string>) => void
  stamp: () => string
  stop: () => Promise<void>
}

const answers = (host: string, port: number) =>
  new Promise<boolean>((resolve) => {
    const socket = connect({ host, port }, () => { socket.destroy(); resolve(true) })
    socket.on('error', () => resolve(false))
  })

/** Its own copy of the app. Waits for the port only, so that the test sends the first request. */
async function start(fake: string, { preload = true, host = '127.0.0.1', index = 0 } = {}): Promise<App> {
  const port = PORT_BASE + 30 + index
  const folder = mkdtempSync(join(tmpdir(), 'tg-peer-'))
  const peersFile = join(folder, 'peers.json')
  const stampFile = join(folder, 'stamp')
  const peers = (map: Record<string, string>) => writeFileSync(peersFile, JSON.stringify(map))
  peers({ '*': PUBLIC })
  if (await answers(host, port)) throw new Error(`port ${port} is already in use; set TG_TEST_PORTS`)
  const ours = preload ? ['--require', './preload/peer.cjs', '--require', './tests/preload/reveal-stamp.cjs'] : []
  const child = spawn(
    process.execPath,
    ['--require', './tests/preload/socket-address.cjs', ...ours, 'node_modules/next/dist/bin/next', 'start', '-H', host, '-p', String(port)],
    {
      cwd: root,
      env: {
        ...process.env, NEXT_TELEMETRY_DISABLED: '1', TELCOGUARD_BACKEND: 'api', TELCOGUARD_API_URL: fake,
        TELCOGUARD_API_KEY: FAKE_KEY, TG_TEST_PEERS: peersFile, TG_TEST_STAMP: stampFile,
      },
    },
  )
  let output = ''
  child.stdout.on('data', (chunk) => (output += chunk))
  child.stderr.on('data', (chunk) => (output += chunk))
  const stop = async () => {
    if (child.exitCode === null && child.signalCode === null) {
      const gone = new Promise((resolve) => child.once('exit', resolve))
      child.kill()
      await gone
    }
    rmSync(folder, { recursive: true, force: true })
  }
  try {
    await expect.poll(() => answers(host, port), { intervals: [50] }).toBe(true)
  } catch (error) {
    await stop()
    throw error
  }
  const shown = host.includes(':') ? `[${host}]` : host
  return {
    host, port, origin: `http://${shown}:${port}`, peers, stop,
    output: () => output,
    stamp: () => readFileSync(stampFile, 'utf8'),
  }
}

/** Sends requests one after another on one connection, with header lines exactly as written. */
async function rawRequests(app: App, service: Service, requests: { path: string; headers: string[]; body?: unknown }[]) {
  const socket = connect({ host: app.host, port: app.port })
  let received = ''
  socket.on('data', (chunk) => (received += chunk))
  const shown = new URL(app.origin).host
  try {
    for (const { path, headers, body } of requests) {
      const before = (await service.log()).length
      const sent = body === undefined ? '' : JSON.stringify(body)
      socket.write([
        `${body === undefined ? 'GET' : 'POST'} ${path} HTTP/1.1`, `Host: ${shown}`, `Origin: ${app.origin}`,
        ...(body === undefined ? [] : ['Content-Type: application/json', `Content-Length: ${Buffer.byteLength(sent)}`]),
        ...headers, '', sent,
      ].join('\r\n'))
      await expect.poll(async () => (await service.log()).length, { message: `no call for ${path}` }).toBe(before + 1)
    }
    // `100 Continue` comes before an answer and is not one.
    await expect.poll(() => received.match(/HTTP\/1\.1 [2-5]\d\d /g)?.length ?? 0).toBe(requests.length)
    expect(socket.destroyed, 'the connection was closed between requests').toBe(false)
  } finally {
    socket.destroy()
  }
  return received
}

const signIn = (headers: string[]) => ({ path: '/api/operator/sign-in', headers, body: { return_to: '/en/dashboard' } })
const session = (headers: string[]) =>
  ({ path: '/api/operator/session', headers: [`Cookie: __Host-tg_operator=${'x'.repeat(43)}`, ...headers] })
const startCheck = (headers: string[]) => ({
  path: '/api/verification', headers,
  body: { attempt_id: 'a'.repeat(32), phone_number: '07700 900123', country: 'GB', demo_scenario: 'network_unavailable' },
})

const forged = (stamp: string) => [
  `X-Forwarded-For: ${MADE_UP}`, `x-tg-peer: ${stamp} ${MADE_UP}`, `X-Real-IP: ${MADE_UP}`, `Forwarded: for=${MADE_UP}`,
]

/** Signs in, uses every operator route and signs out, then does a check as a person, forging on every request. */
async function journey(browser: Browser, app: App, service: Service, guess: string) {
  const [waiting, approved] = await service.seed('waiting', 'approved')
  const context = await browser.newContext({
    baseURL: app.origin,
    extraHTTPHeaders: {
      'X-Forwarded-For': `${MADE_UP}, 192.0.2.1`, 'X-Tg-Peer': `${guess} ${MADE_UP}`, 'X-Real-IP': MADE_UP,
      Forwarded: `for=${MADE_UP}`,
    },
  })
  const received: Promise<string>[] = []
  context.on('response', (response) => {
    received.push(Promise.all([response.allHeaders(), response.text().catch(() => '')])
      .then(([headers, text]) => `${JSON.stringify(headers)}\n${text}`))
  })
  const page = await context.newPage()
  await page.goto('/en/dashboard')
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
  await page.locator('button[value="reviewer_a"]').click()
  await expect(page.getByTestId('operator')).toBeVisible()

  const statuses = await page.evaluate(async ([waiting, approved]) => {
    const read = (path: string, headers: Record<string, string> = {}) => fetch(path, { headers })
    const session = (await (await read('/api/operator/session', { 'TG-Background-Refresh': 'true' })).json()).data
    const write = (path: string, method: string, body?: unknown) => fetch(path, {
      method, headers: { 'TG-CSRF-Token': session.csrf_token, 'Content-Type': 'application/json' }, body: JSON.stringify(body),
    })
    const seen = [
      await read('/api/operator/verifications'),
      await read(`/api/operator/verifications/${waiting}`),
      await write(`/api/operator/verifications/${waiting}/decision`, 'POST',
        { press_id: 'p'.repeat(32), decision: 'reject', reason: 'Customer details did not match', review_version: 1 }),
      await write(`/api/operator/verifications/${approved}/block-evidence`, 'POST',
        { press_id: 'q'.repeat(32), reason: 'Customer reported it as not theirs' }),
      await write('/api/operator/session', 'DELETE'),
    ]
    const person = (path: string, body?: unknown) => fetch(`/api/verification${path}`, body === undefined ? {} :
      { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
    seen.push(
      await person('', { attempt_id: 'a'.repeat(32), phone_number: '07700 900123', country: 'GB', demo_scenario: 'network_unavailable' }),
      await person(''),
      await person('/code', { channel: 'sms', press_id: 'r'.repeat(32) }),
      await person('/inbox'),
      await person('/otp', { code: '000000', press_id: 's'.repeat(32) }),
    )
    return seen.map((r) => r.status)
  }, [waiting!, approved!])
  for (const path of ['/en/verify', '/zh-Hant-TW/dashboard', '/en/nowhere', '/api/operator/verifications/nothing']) {
    await page.goto(path)
  }
  const bodies = (await Promise.all(received)).join('\n')
  await context.close()
  return { statuses, bodies, log: await service.log() }
}

const OPERATOR = ['authorize', 'signin', 'session', 'list', 'case', 'decision', 'block', 'signout']
const TENANT = ['start', 'view', 'code', 'inbox', 'otp']

let app: App | undefined
test.afterEach(async () => {
  await app?.stop()
  app = undefined
})

test('every operator call carries the socket’s address once, tenant calls none, and the stamp stays inside', async ({ browser, service, stack }, info) => {
  app = await start(stack.fake, { index: info.parallelIndex })
  const early = await fetch(`${app.origin}/en/dashboard`)
  expect(early.status).toBe(200)
  const stamp = app.stamp()
  expect(stamp).toMatch(/^[\w-]{43}$/)

  // A forger who knows the value is overwritten all the same.
  const { statuses, bodies, log } = await journey(browser, app, service, stamp)
  expect(statuses).toEqual([200, 200, 200, 200, 200, 200, 200, 200, 200, 409])
  expect(new Set(log.map((e) => e.operation))).toEqual(new Set([...OPERATOR, ...TENANT]))
  for (const entry of log) {
    expect(entry.forwarded, entry.operation).toEqual(OPERATOR.includes(entry.operation) ? [PUBLIC] : [])
    expect(entry.raw.join('\n').toLowerCase(), entry.operation).not.toContain('x-tg-peer')
  }
  // The person's own address in the body is unchanged by this: it is not taken from the browser.
  expect(log.find((e) => e.operation === 'start')!.body).toMatchObject({ end_user_ip: '127.0.0.1' })
  const sent = JSON.stringify(log)
  expect(sent).not.toContain(MADE_UP)
  expect(sent).not.toContain(stamp)
  expect(bodies.length).toBeGreaterThan(10_000)
  expect(bodies).not.toContain(stamp)
  expect(early.headers.get('x-middleware-request-x-tg-peer')).toBeNull()
  expect(app.output()).not.toContain(stamp)
  expect(app.output()).not.toContain(WARNING)
})

test('the first request after start, then several on one connection, with two lines and a list', async ({ service, stack }, info) => {
  app = await start(stack.fake, { index: info.parallelIndex })
  await rawRequests(app, service, [signIn(forged('guess'))])
  app.peers({ '*': '192.0.2.44' })
  const received = await rawRequests(app, service, [
    signIn([`X-Forwarded-For: ${MADE_UP}`, 'X-Forwarded-For: 192.0.2.1']),
    signIn([`X-Forwarded-For: ${MADE_UP}, 192.0.2.1`]),
    session([`x-tg-peer: ${app.stamp()} ${MADE_UP}`, `X-Tg-Peer: ${MADE_UP}`]),
    signIn(['X-Forwarded-For:', 'Expect: 100-continue']),
    startCheck(forged(app.stamp())),
    session([]),
  ])
  expect(received).not.toContain(app.stamp())
  const log = await service.log()
  expect(log.map((e) => [e.operation, e.forwarded])).toEqual([
    ['authorize', [PUBLIC]], ['authorize', ['192.0.2.44']], ['authorize', ['192.0.2.44']], ['session', ['192.0.2.44']],
    ['authorize', ['192.0.2.44']], ['start', []], ['session', ['192.0.2.44']],
  ])
  expect(JSON.stringify(log)).not.toContain(MADE_UP)
  expect(app.output()).not.toContain(app.stamp())
})

test('the address is one bare IP, or none', async ({ service, stack }, info) => {
  app = await start(stack.fake, { index: info.parallelIndex })
  const cases: [string, string[]][] = [
    [PUBLIC, [PUBLIC]],
    ['2001:db8::7', ['2001:db8::7']],
    ['::ffff:198.51.100.7', [PUBLIC]],
    ['::FFFF:198.51.100.7', [PUBLIC]],
    ['fe80::1%en0', ['fe80::1']],
    ['198.51.100.7:4411', []],
    ['not an address', []],
    ['', []],
  ]
  for (const [reported, expected] of cases) {
    app.peers({ '*': reported })
    await rawRequests(app, service, [signIn(forged('guess'))])
    expect((await service.log()).at(-1)!.forwarded, reported).toEqual(expected)
  }
})

for (const host of ['127.0.0.1', '::1']) {
  test(`a real connection from ${host} is named as it is`, async ({ service, stack }, info) => {
    app = await start(stack.fake, { host, index: info.parallelIndex })
    app.peers({})
    await rawRequests(app, service, [signIn(forged('guess')), session(forged('guess'))])
    for (const entry of await service.log()) expect(entry.forwarded).toEqual([host])
  })
}

test('started without the preload: no address, whatever is sent, and one warning', async ({ browser, service, stack }, info) => {
  app = await start(stack.fake, { preload: false, index: info.parallelIndex })
  await rawRequests(app, service, [signIn(forged('guess')), signIn([`x-tg-peer: undefined ${MADE_UP}`])])
  await service.control('reset')
  const { statuses, log } = await journey(browser, app, service, 'guess')
  expect(statuses).toEqual([200, 200, 200, 200, 200, 200, 200, 200, 200, 409])
  expect(new Set(log.map((e) => e.operation))).toEqual(new Set([...OPERATOR, ...TENANT]))
  for (const entry of log) {
    expect(entry.forwarded, entry.operation).toEqual([])
    expect(entry.raw.join('\n').toLowerCase(), entry.operation).not.toContain('x-tg-peer')
  }
  expect(JSON.stringify(log)).not.toContain(MADE_UP)
  expect(app.output().split(WARNING)).toHaveLength(2)
})
