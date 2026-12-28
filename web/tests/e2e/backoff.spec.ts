/**
 * How often the verification screens ask on their own while the answers fail. The clock is paused, so time
 * passes only in `pass`, a second at a time, and the second of every read is exact.
 */
import { expect, type Page } from '@playwright/test'
import {
  LOCALES, TEXT, button, control, enter, heading, inboxCode, messages, open, fill, problemReply, test, toCode, toReview,
  wrongFor,
} from './helpers.ts'

const HOUR = 60 * 60_000
const timed = (sentence: string, time: string) =>
  new RegExp(sentence.replace(/[.*+?^$()|[\]\\]/g, '\\$&').replace('{time}', `(?<!\\d)${time}`))

const LIMITED = (seconds: number) => ({
  ...problemReply(429, 'rate_limited', { limit_scope: 'ip', retry_after_seconds: seconds }),
  headers: { 'Retry-After': String(seconds) },
})
const DOWN = problemReply(503, 'service_unavailable')

const pause = async (page: Page) => {
  await page.clock.pauseAt((await page.evaluate(() => Date.now())) + 5000)
}
const moveClock = async (page: Page, ms: number) => {
  await page.clock.setSystemTime((await page.evaluate(() => Date.now())) + ms)
}

/**
 * Watches the page's requests of one kind, and lets time pass, noting the second in which each one was made.
 * Counted in the page: each second ends only when the screen has taken in every answer so far.
 */
async function watch(page: Page, method: 'GET' | 'POST' = 'GET') {
  await page.evaluate((method) => {
    const w = window as any
    const real = w.fetch.bind(w)
    w.sent = 0
    w.taken = 0
    w.fetch = async (input: string, init?: RequestInit) => {
      if (input !== '/api/verification' || (init?.method ?? 'GET') !== method) return real(input, init)
      w.sent++
      try {
        const response = await real(input, init)
        const json = response.json.bind(response)
        response.json = () => json().finally(() => w.taken++)
        return response
      } catch (error) {
        w.taken++
        throw error
      }
    }
  }, method)
  let second = 0
  const at: number[] = []
  /** Waits until no answer is outstanding, then dates the requests made since the last look. */
  const note = async () => {
    await expect.poll(() => page.evaluate(() => (window as any).sent - (window as any).taken)).toBe(0)
    const sent = await page.evaluate(() => (window as any).sent as number)
    while (at.length < sent) at.push(second)
  }
  const pass = async (seconds: number) => {
    for (let i = 0; i < seconds; i++) {
      await note()
      second++
      await page.clock.runFor(1000)
      await note()
    }
  }
  return { at, pass }
}

for (const locale of LOCALES) {
  test.describe(locale, () => {
    const t = TEXT[locale]
    const m = messages(locale)
    const expiresIn = (page: Page, time: string) => page.getByText(timed(m.code.expiresIn, time))

    /** The code screen with nothing still being read, and the clock paused. */
    const settled = async (page: Page) => {
      await page.clock.install()
      await toCode(page, locale, 'network_unavailable')
      await inboxCode(page)
      await pause(page)
    }
    /** What makes the code screen ask on its own. The service's clock is not moved, so a good answer shows. */
    const REASONS = {
      'a jump of the clock': async (page: Page) => moveClock(page, 2 * 60_000),
      'the code expiring': async (page: Page) => page.clock.fastForward(301_000),
    }

    for (const [reason, happen] of Object.entries(REASONS)) {
      test(`${reason}: reads answering 429 wait for Retry-After`, async ({ page }) => {
        await settled(page)
        await control('fault', { operation: 'view', reply: LIMITED(30) })
        const reads = await watch(page)
        await happen(page)
        await reads.pass(25)
        expect(reads.at).toHaveLength(1)
        await reads.pass(10)
        expect(reads.at).toHaveLength(2)
        expect(reads.at[1]! - reads.at[0]!).toBe(30)
        await expect(expiresIn(page, '4:\\d\\d')).toBeVisible()
      })

      test(`${reason}: reads answering 503 wait longer each time`, async ({ page }) => {
        await settled(page)
        await control('fault', { operation: 'view', times: 3, reply: DOWN })
        const reads = await watch(page)
        await happen(page)
        await reads.pass(12)
        expect(reads.at).toHaveLength(3)
        await reads.pass(8)
        expect(reads.at.map((s) => s - reads.at[0]!)).toEqual([0, 2, 6, 14])
        await expect(expiresIn(page, '4:\\d\\d')).toBeVisible()
      })
    }

    for (const setBack of [false, true]) {
      for (const failure of ['503', 'no answer'] as const) {
        test(`waits grow to 30 seconds and stay: ${failure}${setBack ? ', after the clock is set back' : ''}`, async ({ page }) => {
          await settled(page)
          if (failure === '503') await control('fault', { operation: 'view', times: 1000, reply: DOWN })
          else await page.route('**/api/verification', (route) => route.abort())
          const reads = await watch(page)
          await page.clock.fastForward(301_000)
          await reads.pass(2)
          if (setBack) await moveClock(page, -HOUR)
          await reads.pass(92)
          expect(reads.at.map((s) => s - reads.at[0]!)).toEqual([0, 2, 6, 14, 30, 60, 90])
        })
      }
    }

    test('the clock set forward ends a wait once, and the next failure waits again', async ({ page }) => {
      await settled(page)
      await control('fault', { operation: 'view', times: 1000, reply: LIMITED(60) })
      const reads = await watch(page)
      await moveClock(page, 2 * 60_000)
      await reads.pass(5)
      expect(reads.at).toHaveLength(1)
      await moveClock(page, 2 * 60_000)
      await reads.pass(50)
      expect(reads.at.map((s) => s - reads.at[0]!)).toEqual([0, 5])
    })

    test('while its own reads wait, a person can still send a code and ask for another', async ({ page }) => {
      await settled(page)
      const code = await inboxCode(page)
      await control('fault', { operation: 'view', reply: LIMITED(600) })
      const reads = await watch(page)
      await control('advance', { seconds: 61 })
      await moveClock(page, 2 * 60_000)
      await reads.pass(3)
      expect(reads.at).toHaveLength(1)
      await enter(page, locale, wrongFor(code))
      await expect(page.locator('#code-message')).toBeVisible()
      // A good answer: the wait and the count are over, so a new failure waits 2 seconds again.
      await button(page, m.code.resend).click()
      await expect(page.getByText(m.code.resent)).toBeVisible()
      await reads.pass(1)
      await control('fault', { operation: 'view', times: 1, reply: DOWN })
      const before = reads.at.length
      await moveClock(page, 2 * 60_000)
      await reads.pass(5)
      expect(reads.at.slice(before).map((s) => s - reads.at[before]!)).toEqual([0, 2])
    })

    test('no second read while one is in flight', async ({ page }) => {
      await settled(page)
      let asked = 0
      let release = () => {}
      const held = new Promise<void>((resolve) => { release = resolve })
      await page.route('**/api/verification', async (route) => {
        asked++
        await held
        await route.continue()
      })
      await page.clock.fastForward(301_000)
      for (let second = 0; second < 8; second++) {
        await page.clock.runFor(1000)
        await page.waitForTimeout(50)
      }
      expect(asked).toBe(1)
      release()
    })

    test('the review screen keeps to a Retry-After after a check by the person fails without one', async ({ page }) => {
      await page.clock.install()
      await toReview(page, locale)
      await pause(page)
      const reads = await watch(page)
      for (const reply of [LIMITED(120), DOWN]) {
        await control('fault', { operation: 'view', reply })
        await button(page, t.checkAgain).click()
        await reads.pass(1)
        await expect(button(page, t.checkAgain)).toBeEnabled()
      }
      await reads.pass(100)
      expect(reads.at).toHaveLength(2)
      await reads.pass(25)
      expect(reads.at).toHaveLength(3)
    })

    test('a repeated start waits for Retry-After', async ({ page }) => {
      await page.clock.install()
      await open(page, locale)
      await fill(page, locale, 'network_confirms')
      await pause(page)
      await control('fault', {
        operation: 'start', reply: problemReply(409, 'idempotency_in_progress', { retry_after_seconds: 10 }),
      })
      const starts = await watch(page, 'POST')
      await button(page, t.continue).click()
      await starts.pass(8)
      expect(starts.at).toHaveLength(1)
      await starts.pass(4)
      expect(starts.at).toHaveLength(2)
      await expect(heading(page, t.verified)).toBeVisible()
    })
  })
}
