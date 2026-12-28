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
    await (response ? route.fulfill({ response }) : route.continue())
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
  })
}
