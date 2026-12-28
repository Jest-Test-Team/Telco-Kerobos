/**
 * The verification screens while this computer's clock is changed under them. `setSystemTime` moves only the
 * computer's clock, as setting it does (or a sleep that stops the steady clock); `fastForward` and `runFor`
 * are time passing. After a change, `runFor` lets the screen draw again before anything is read.
 */
import { expect, type Page } from '@playwright/test'
import {
  LOCALES, TEXT, button, checkScreen, control, fill, heading, messages, open, problemReply, start, test, toCode, toReview,
} from './helpers.ts'

const HOUR = 60 * 60_000
const changeClock = async (page: Page, ms: number) => {
  await page.clock.setSystemTime((await page.evaluate(() => Date.now())) + ms)
  await page.clock.runFor(2000)
}
/** A sentence of the messages with its time filled by `time`, a pattern. */
const timed = (sentence: string, time: string) =>
  new RegExp(sentence.replace(/[.*+?^$()|[\]\\]/g, '\\$&').replace('{time}', `(?<!\\d)${time}`))
const views = async () => (await control('log')).filter((r: any) => r.operation === 'view').length
const answered = (page: Page) =>
  page.waitForResponse((r) => r.url().endsWith('/api/verification') && r.request().method() === 'GET')

for (const locale of LOCALES) {
  test.describe(locale, () => {
    const t = TEXT[locale]
    const m = messages(locale)
    /** The code screen's countdown and resend wait, both still close to their full 5:00 and 1:00. */
    const fresh = async (page: Page) => {
      await expect(page.getByText(timed(m.code.expiresIn, '4:[45]\\d'))).toBeVisible()
      await expect(page.getByRole('button', { name: timed(m.code.resendIn, '0:[45]\\d') })).toBeDisabled()
    }

    for (const [name, change] of [['set back', -HOUR], ['set forward', 2 * 60_000]] as const) {
      test(`clock ${name}: the code screen keeps the remaining time and the resend wait`, async ({ page }) => {
        await page.clock.install()
        await toCode(page, locale, 'network_unavailable')
        await fresh(page)
        await changeClock(page, change)
        await fresh(page)
        await checkScreen(page, locale)
      })
    }

    test('a computer that slept shows the time left after it wakes', async ({ page }) => {
      await page.clock.install()
      await toCode(page, locale, 'network_unavailable')
      // Slept, with a steady clock that stopped: only the computer's clock has moved. The service's clock
      // moves 30 seconds more, so that its answer can be told from this device's own count, which shows 2:5x.
      await control('advance', { seconds: 150 })
      await changeClock(page, 120_000)
      // The answer is on the screen. Before that, a later move of the service's clock would leave an old
      // answer to arrive after the next sleep.
      await expect(page.getByText(timed(m.code.expiresIn, '2:[0-2]\\d'))).toBeVisible()
      // Slept, with a steady clock that went on.
      await control('advance', { seconds: 120 })
      await page.clock.fastForward(120_000)
      await expect(page.getByText(timed(m.code.expiresIn, '0:[0-2]\\d'))).toBeVisible()
    })

    test('clock set back: the code screen still reaches "timed out"', async ({ page }) => {
      await page.clock.install()
      await toCode(page, locale, 'verification_expires_quickly')
      await changeClock(page, -HOUR)
      await control('advance', { seconds: 16 })
      await page.clock.runFor(20_000)
      await expect(heading(page, t.timeout)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('clock set back after an early question: the code screen still asks again', async ({ page }) => {
      await page.clock.install()
      await toCode(page, locale, 'verification_expires_quickly')
      const early = answered(page)
      await page.clock.fastForward(16_000) // this device reaches the end; the service has not
      expect((await (await early).json()).view.status).toBe('code_sent')
      await changeClock(page, -HOUR)
      await control('advance', { seconds: 16 })
      await page.clock.runFor(20_000)
      await expect(heading(page, t.timeout)).toBeVisible()
    })

    for (const screen of ['form', 'code offer', 'code entry'] as const) {
      test(`clock set back: a rate limit pause on the ${screen} still ends on time`, async ({ page }) => {
        const limited = problemReply(429, 'rate_limited', { limit_scope: 'ip', retry_after_seconds: 60 })
        await page.clock.install()
        if (screen === 'form') {
          await control('fault', { operation: 'start', reply: limited })
          await start(page, locale, 'network_unavailable')
        } else if (screen === 'code offer') {
          await control('fault', { operation: 'code', reply: limited })
          await start(page, locale, 'network_unavailable')
          await button(page, t.sms).click()
        } else {
          await toCode(page, locale, 'network_unavailable')
          await control('fault', { operation: 'otp', reply: limited })
          await page.getByLabel(t.codeLabel).fill('000000')
          await button(page, t.verify).click()
        }
        const pause = page.getByText(timed(m.wait.sourceIn, '0:[45]\\d'))
        await expect(pause).toBeVisible()
        await changeClock(page, -HOUR)
        await expect(pause).toBeVisible()
        await checkScreen(page, locale)
        await page.clock.runFor(61_000)
        await expect(page.locator('#pause')).toHaveCount(0)
        if (screen === 'form') await expect(button(page, t.continue)).toBeEnabled()
        if (screen === 'code offer') await expect(button(page, t.sms)).toBeEnabled()
      })
    }

    test('clock set back: the review screen keeps checking and announces its closing time', async ({ page }) => {
      await page.clock.install()
      await toReview(page, locale)
      await changeClock(page, -HOUR)
      for (let check = 0; check < 2; check++) {
        const before = await views()
        const answer = answered(page)
        await page.clock.runFor(31_000)
        await answer
        expect(await views()).toBeGreaterThan(before)
        await expect(button(page, t.checkAgain)).toBeEnabled()
      }
      const announcement = page.getByTestId('closing-announcement')
      await expect(announcement).toHaveText('')
      await control('advance', { seconds: 15 * 60 })
      await page.clock.fastForward(15 * 60_000)
      await expect(announcement).not.toHaveText('')
      await checkScreen(page, locale)
    })

    test('clock set back: the review screen still reaches its closing time', async ({ page }) => {
      await page.clock.install()
      await toReview(page, locale, 'review_expires_quickly')
      await changeClock(page, -HOUR)
      await control('advance', { seconds: 16 })
      await page.clock.runFor(16_000)
      await expect(heading(page, t.reviewTimeout)).toBeVisible()
    })

    test('clock set back: a Retry-After on the review screen still ends', async ({ page }) => {
      await page.clock.install()
      await toReview(page, locale, 'review_expires_quickly')
      await control('fault', { operation: 'view', reply: { ...problemReply(429, 'rate_limited', { limit_scope: 'tenant', retry_after_seconds: 60 }), headers: { 'Retry-After': '60' } } })
      const refused = answered(page)
      await button(page, t.checkAgain).click()
      await refused
      await expect(button(page, t.checkAgain)).toBeEnabled()
      await changeClock(page, -HOUR)
      await control('advance', { seconds: 16 })
      await page.clock.runFor(62_000)
      await expect(heading(page, t.reviewTimeout)).toBeVisible()
    })

    test('clock set forward: the review screen still checks at its real closing time', async ({ page }) => {
      await page.clock.install()
      await toReview(page, locale, 'review_expires_quickly')
      const after = answered(page)
      await changeClock(page, HOUR)
      await after
      await expect(button(page, t.checkAgain)).toBeEnabled()
      await control('advance', { seconds: 16 })
      // Past the closing time, and well before the next 30-second check.
      await page.clock.runFor(18_000)
      await expect(heading(page, t.reviewTimeout)).toBeVisible()
    })
  })
}
