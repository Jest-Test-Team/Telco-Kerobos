/**
 * The computer sleeps while an answer is on its way. The answer is held back in the page; `setSystemTime` moves
 * only this computer's clock, as a sleep that stops the steady clock does, and the service's clock moves with it.
 */
import { expect, type Page, type Route } from '@playwright/test'
import {
  LOCALES, TEXT, button, control, enter, heading, inboxCode, messages, start, test, toCode, type Locale,
} from './helpers.ts'

/** A sentence of the messages with its time filled by `time`, a pattern. */
const timed = (sentence: string, time: string) =>
  new RegExp(sentence.replace(/[.*+?^$()|[\]\\]/g, '\\$&').replace('{time}', `(?<!\\d)${time}`))

/** Holds the next request to `path`. With `answered`, the service answers it now and the page hears later. */
async function hold(page: Page, path: string, answered = true) {
  let release!: () => void
  const released = new Promise<void>((resolve) => (release = resolve))
  let arrived!: () => void
  const waiting = new Promise<void>((resolve) => (arrived = resolve))
  await page.route((url) => url.pathname === path, async (route: Route) => {
    const response = answered ? await route.fetch() : undefined
    arrived()
    await released
    await (response ? route.fulfill({ response }) : route.continue()).catch(() => {})
  }, { times: 1 })
  return { waiting, release }
}

/** Each answer that puts a countdown on the screen, asked for and left held. */
const ANSWERS: [string, (page: Page, locale: Locale) => Promise<{ release: () => void }>][] = [
  ['a read', async (page, locale) => {
    await toCode(page, locale, 'network_unavailable')
    const held = await hold(page, '/api/verification')
    // A first, short sleep makes the screen ask. It may have only one read of its own on the way.
    await page.clock.setSystemTime((await page.evaluate(() => Date.now())) + 10_000)
    await page.clock.runFor(2000)
    await held.waiting
    return held
  }],
  ['the answer to sending a code', async (page, locale) => {
    await start(page, locale, 'network_unavailable')
    const held = await hold(page, '/api/verification/code')
    await button(page, TEXT[locale].sms).click()
    await held.waiting
    return held
  }],
  ['the answer to sending a code again', async (page, locale) => {
    await toCode(page, locale, 'network_unavailable')
    await control('advance', { seconds: 61 })
    await page.clock.runFor(61_000)
    const held = await hold(page, '/api/verification/code')
    await button(page, messages(locale).code.resend).click()
    await held.waiting
    return held
  }],
]

/**
 * Holds, in the page, the answer to the next read: it has arrived, and the page takes it in when released. A held
 * route would not do for a sleep with a steady clock that runs on, where the request timeout fires meanwhile.
 */
async function holdRead(page: Page) {
  await page.evaluate(() => {
    const real = window.fetch
    const held = window as unknown as { release?: () => void }
    window.fetch = async (input, init) => {
      if (String(input) !== '/api/verification' || (init?.method ?? 'GET') !== 'GET') return real(input, init)
      window.fetch = real
      const response = await real(input, init)
      const body = await response.text()
      await new Promise<void>((resolve) => (held.release = resolve))
      return new Response(body, { status: response.status, headers: response.headers })
    }
  })
  return {
    arrived: () => expect.poll(() => page.evaluate(() => 'release' in window)).toBe(true),
    release: () => page.evaluate(() => (window as unknown as { release: () => void }).release()),
  }
}

/** Counts the reads the page makes from now on. */
function countReads(page: Page) {
  const reads = { count: 0 }
  page.on('request', (r) => { if (r.method() === 'GET' && new URL(r.url()).pathname === '/api/verification') reads.count++ })
  return reads
}

/** A sleep, with a steady clock that stops meanwhile or one that runs on (timers then fire on waking). */
const STEADY = ['stops', 'runs'] as const
async function sleep(page: Page, seconds: number, steady: (typeof STEADY)[number]) {
  await control('advance', { seconds })
  if (steady === 'stops') await page.clock.setSystemTime((await page.evaluate(() => Date.now())) + seconds * 1000)
  else await page.clock.fastForward(seconds * 1000)
}

/** The code screen's read at the code's expiry, or at what this device takes for the verification's end. */
const OWN_READS = {
  'code expiry': { scenario: 'network_unavailable', serverSeconds: 301, deviceSeconds: 301 },
  // The service is not moved on, so its answer says the verification is still open.
  'end of the verification': { scenario: 'verification_expires_quickly', serverSeconds: 0, deviceSeconds: 16 },
}
async function atOwnRead(page: Page, locale: Locale, which: keyof typeof OWN_READS) {
  const { scenario, serverSeconds, deviceSeconds } = OWN_READS[which]
  await page.clock.install()
  await toCode(page, locale, scenario)
  return async () => {
    await control('advance', { seconds: serverSeconds })
    await page.clock.fastForward(deviceSeconds * 1000)
  }
}

/** 200 s on, the code has expired and the verification is still open; 700 s on, it has timed out. */
async function endsOn(page: Page, locale: Locale, end: 'code expired' | 'timed out') {
  const t = TEXT[locale]
  const m = messages(locale)
  if (end === 'timed out') return expect(heading(page, t.timeout)).toBeVisible()
  await expect(heading(page, t.codeTitle)).toBeVisible()
  await expect(page.getByText(m.code.expired, { exact: true })).toBeVisible()
  await expect(page.getByText(timed(m.code.expiresIn, '\\d:\\d\\d'))).toHaveCount(0)
  await expect(button(page, m.code.resend)).toBeEnabled()
}

async function sleepFor(page: Page, seconds: number) {
  await control('advance', { seconds })
  await page.clock.setSystemTime((await page.evaluate(() => Date.now())) + seconds * 1000)
}

for (const locale of LOCALES) {
  test.describe(locale, () => {
    const t = TEXT[locale]
    const m = messages(locale)

    for (const [what, ask] of ANSWERS) {
      test(`slept with ${what} on its way: shows the minute that is left`, async ({ page }) => {
        await page.clock.install()
        const held = await ask(page, locale)
        await sleepFor(page, 240)
        held.release()
        await expect(heading(page, t.codeTitle)).toBeVisible()
        await page.clock.runFor(3000)
        await expect(page.getByText(timed(m.code.expiresIn, '0:[0-5]\\d'))).toBeVisible()
      })

      test(`slept with ${what} on its way: the code has expired`, async ({ page }) => {
        await page.clock.install()
        const held = await ask(page, locale)
        await sleepFor(page, 520)
        held.release()
        await expect(heading(page, t.codeTitle)).toBeVisible()
        await page.clock.runFor(3000)
        await expect(page.getByText(m.code.expired, { exact: true })).toBeVisible()
        await expect(page.getByText(timed(m.code.expiresIn, '\\d:\\d\\d'))).toHaveCount(0)
      })
    }

    test('a slow answer is not taken for a sleep: no further read', async ({ page }) => {
      await page.clock.install()
      await start(page, locale, 'network_unavailable')
      const held = await hold(page, '/api/verification/code')
      let reads = 0
      page.on('request', (r) => { if (r.method() === 'GET' && new URL(r.url()).pathname === '/api/verification') reads++ })
      await button(page, t.sms).click()
      await held.waiting
      await control('advance', { seconds: 4 })
      await page.clock.runFor(4000)
      held.release()
      await expect(page.getByText(timed(m.code.expiresIn, '4:[45]\\d'))).toBeVisible()
      await page.clock.runFor(20_000)
      await expect(page.getByText(timed(m.code.expiresIn, '4:[23]\\d'))).toBeVisible()
      expect(reads).toBe(0)
    })

    test('a request that was slow to leave: the review screen still asks at the closing time', async ({ page }) => {
      await page.clock.install()
      await toCode(page, locale, 'review_expires_quickly')
      const code = await inboxCode(page)
      const held = await hold(page, '/api/verification/otp', false)
      await enter(page, locale, code)
      await held.waiting
      await control('advance', { seconds: 4 })
      await page.clock.runFor(4000)
      held.release()
      await expect(heading(page, t.reviewTitle)).toBeVisible()
      // Second by second to just past the closing time, and well before the next 30-second check.
      for (let second = 0; second < 22 && !(await heading(page, t.reviewTimeout).isVisible()); second++) {
        await control('advance', { seconds: 1 })
        await page.clock.runFor(1000)
      }
      await expect(heading(page, t.reviewTimeout)).toBeVisible()
    })

    for (const steady of STEADY) {
      for (const [which, seconds, end] of [
        ['code expiry', 200, 'code expired'],
        ['code expiry', 700, 'timed out'],
        ['end of the verification', 200, 'timed out'],
      ] as const) {
        test(`slept ${seconds} s, steady clock ${steady}, during the read at ${which}: asks again, ${end}`, async ({ page }) => {
          const due = await atOwnRead(page, locale, which)
          const held = await holdRead(page)
          await due()
          await held.arrived()
          await sleep(page, seconds, steady)
          const reads = countReads(page)
          await held.release()
          await expect.poll(() => reads.count).toBeGreaterThan(0)
          await page.clock.runFor(3000)
          await endsOn(page, locale, end)
        })
      }

      for (const [seconds, end] of [[200, 'code expired'], [700, 'timed out']] as const) {
        test(`slept ${seconds} s, steady clock ${steady}, and the expiry read timed out: asks again, ${end}`, async ({ page }) => {
          const due = await atOwnRead(page, locale, 'code expiry')
          const held = await hold(page, '/api/verification')
          await due()
          await held.waiting
          const failed = page.waitForEvent('requestfailed', (r) => new URL(r.url()).pathname === '/api/verification')
          const reads = countReads(page)
          await sleep(page, seconds, steady)
          // The request timeout fires on waking, or once the steady clock has made it up.
          if (steady === 'stops') await page.clock.runFor(11_000)
          await failed
          held.release()
          // The wait after a first failed read is 2 s.
          await expect.poll(async () => { await page.clock.runFor(1000); return reads.count }).toBeGreaterThan(0)
          await page.clock.runFor(3000)
          await endsOn(page, locale, end)
        })
      }
    }
  })
}
