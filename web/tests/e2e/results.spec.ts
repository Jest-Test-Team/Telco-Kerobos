/** S5. */
import { expect } from '@playwright/test'
import {
  LOCALES, TEXT, anyTime, button, checkScreen, control, enter, heading, inboxCode, open, pageNow, problemReply, shownView, start, test, timeText, toCode, toReview,
} from './helpers.ts'

const W = {
  en: {
    control: 'You control', mobile: 'Mobile network', sms: 'Text message', approved: 'You can continue. You control this number',
    approvedTitle: 'Review complete', reference: /Reference: TG-(?![0-9A-Z]*\d{6})[0-9A-Z]{6,12}/, noRefusal: "This isn't a refusal",
    nothingWrong: 'you did nothing wrong', closes: 'If no one can review it by {time}, it will close',
    stale: "We couldn't check for an update. This was the status at {time}",
  },
  'zh-Hant-TW': {
    control: '您持有並可使用', mobile: '電信網路', sms: '簡訊', approved: '您可以繼續。您持有並可使用此門號',
    approvedTitle: '審核完成', reference: /參考編號：TG-(?![0-9A-Z]*\d{6})[0-9A-Z]{6,12}/, noRefusal: '這並不代表拒絕',
    nothingWrong: '您也沒有做錯任何事', closes: '若 {time} 前無人審核，此申請將關閉',
    stale: '無法查詢最新狀態，以下為 {time} 時的狀態',
  },
}

for (const locale of LOCALES) {
  test.describe(locale, () => {
    const t = TEXT[locale]
    const w = W[locale]

    test('verified: method, then Done returns to the form', async ({ page }) => {
      await start(page, locale, 'network_confirms')
      await expect(page.getByText(w.control)).toContainText('+44 ••••••• 123')
      await expect(page.getByText(w.mobile, { exact: true })).toBeVisible()
      await checkScreen(page, locale)
      await button(page, t.done).click()
      await expect(heading(page, t.formTitle)).toBeVisible()
      await page.reload()
      await expect(heading(page, t.formTitle)).toBeVisible()
    })

    test('verified survives a reload', async ({ page }) => {
      await start(page, locale, 'network_confirms')
      await expect(heading(page, t.verified)).toBeVisible()
      await page.reload()
      await expect(heading(page, t.verified)).toBeVisible()
    })

    for (const scenario of ['network_not_confirmed', 'manual_review', 'review_missing_signals', 'sim_swap_unavailable', 'sim_swap_insufficient_history']) {
      test(`waiting for review (${scenario}) shows no signal`, async ({ page }) => {
        await toReview(page, locale, scenario)
        await expect(heading(page, t.reviewTitle)).toBeFocused()
        const closes: string = (await shownView(page)).expires_at
        await expect(page.getByText(await timeText(page, locale, w.closes, closes)).first()).toBeVisible()
        await expect(button(page, t.checkAgain)).toBeVisible()
        await expect(page.locator('main')).not.toContainText(/SIM|swap|換卡/i)
        await checkScreen(page, locale)
      })
    }

    test('review: the page checks by itself every 30 seconds and shows the approval', async ({ page }) => {
      await page.clock.install()
      await toReview(page, locale)
      await control('decide', { decision: 'approve' })
      await page.clock.fastForward(31_000)
      await expect(heading(page, w.approvedTitle)).toBeFocused()
      await expect(page.getByText(w.approved)).toBeVisible()
      await expect(button(page, t.done)).toBeVisible()
      await checkScreen(page, locale)
    })

    for (const decision of ['reject', 'sim_swap']) {
      test(`review ends in the same neutral refusal (${decision}), via Check again`, async ({ page }) => {
        await toReview(page, locale)
        await control('decide', { decision })
        await button(page, t.checkAgain).click()
        await expect(heading(page, t.denied)).toBeVisible()
        await expect(page.getByText(w.reference)).toBeVisible()
        await expect(button(page, t.startAgain)).toBeVisible()
        await expect(page.locator('main')).not.toContainText(/SIM|swap|operator|換卡/i)
        await checkScreen(page, locale)
      })
    }

    test('review: does not check while the page is hidden', async ({ page }) => {
      await page.clock.install()
      await toReview(page, locale)
      const views = async () => (await control('log')).filter((r: any) => r.operation === 'view').length
      const before = await views()
      const visibility = (state: string) =>
        page.evaluate((value) => Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => value }), state)
      await visibility('hidden')
      await page.clock.runFor(95_000)
      expect(await views()).toBe(before)
      await visibility('visible')
      await page.clock.runFor(2000)
      await expect.poll(views).toBe(before + 1)
    })

    test('review: announces five minutes left once, and the server decides when it ran out', async ({ page }) => {
      await page.clock.install()
      await toReview(page, locale)
      const announcement = page.getByTestId('closing-announcement')
      await expect(announcement).toHaveText('')
      // The page checks by itself when its clock jumps. Each such check has to be answered before the
      // service's clock moves again, or it is answered with the later time.
      const answered = () =>
        page.waitForResponse((r) => r.url().endsWith('/api/verification') && r.request().method() === 'GET')
      await control('advance', { seconds: 15 * 60 + 5 })
      const atFiveMinutes = answered()
      await page.clock.fastForward((15 * 60 + 5) * 1000)
      await atFiveMinutes
      await expect(announcement).toHaveText(await timeText(page, locale, w.closes, (await shownView(page)).expires_at))
      await checkScreen(page, locale)
      // The browser's clock passes the closing time, but the service still says waiting.
      const atClose = answered()
      await page.clock.fastForward(5 * 60_000)
      await atClose
      await expect(button(page, t.checkAgain)).toBeEnabled()
      await expect(heading(page, t.reviewTitle)).toBeVisible()
      await control('advance', { seconds: 5 * 60 })
      await button(page, t.checkAgain).click()
      await expect(heading(page, t.reviewTimeout)).toBeVisible()
      await expect(page.getByText(w.nothingWrong)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('review: a check in flight at closing time is followed by one more, at once', async ({ page }) => {
      await page.clock.install()
      await toReview(page, locale, 'review_expires_quickly')
      let release = () => {}
      let fetched = () => {}
      const released = new Promise<void>((resolve) => (release = resolve))
      const holding = new Promise<void>((resolve) => (fetched = resolve))
      let asked = 0
      await page.route('**/api/verification', async (route) => {
        if (route.request().method() !== 'GET' || ++asked > 1) return route.continue()
        const response = await route.fetch() // answered while the review is still waiting
        fetched()
        await released
        await route.fulfill({ response })
      })
      // The review closes after 16 seconds and a request is given up after 10, so start the check at 8.
      await page.clock.fastForward(8_000)
      await button(page, t.checkAgain).click()
      await holding
      await control('advance', { seconds: 16 })
      await page.clock.fastForward(9_000) // past closing, well before the next 30-second check
      await expect(heading(page, t.reviewTitle)).toBeVisible()
      expect(asked).toBe(1) // never two at once
      release()
      await expect(heading(page, t.reviewTimeout)).toBeVisible({ timeout: 5000 })
      expect(asked).toBe(2)
    })

    test('review: Retry-After is respected when closing time passes', async ({ page }) => {
      const from = Date.now()
      await page.clock.install()
      await toReview(page, locale, 'review_expires_quickly')
      await control('fault', { operation: 'view', reply: { ...problemReply(429, 'rate_limited', { limit_scope: 'tenant', retry_after_seconds: 60 }), headers: { 'Retry-After': '60' } } })
      await button(page, t.checkAgain).click()
      await expect(page.getByText(await timeText(page, locale, w.stale, from, await pageNow(page)))).toBeVisible()
      const views = async () => (await control('log')).filter((r: any) => r.operation === 'view').length
      const before = await views()
      await control('advance', { seconds: 16 })
      await page.clock.runFor(30_000)
      expect(await views()).toBe(before)
      await page.clock.runFor(32_000)
      await expect(heading(page, t.reviewTimeout)).toBeVisible()
    })

    test('review ran out quickly', async ({ page }) => {
      await page.clock.install()
      await toReview(page, locale, 'review_expires_quickly')
      await control('advance', { seconds: 16 })
      await page.clock.fastForward(16_000)
      await expect(heading(page, t.reviewTimeout)).toBeVisible()
      await button(page, t.startAgain).click()
      await expect(heading(page, t.formTitle)).toBeVisible()
    })

    test('review: cannot refresh keeps the last status, and obeys Retry-After', async ({ page }) => {
      const from = Date.now()
      await page.clock.install()
      await toReview(page, locale)
      await control('fault', { operation: 'view', reply: { ...problemReply(429, 'rate_limited', { limit_scope: 'tenant', retry_after_seconds: 120 }), headers: { 'Retry-After': '120' } } })
      await button(page, t.checkAgain).click()
      await expect(page.getByText(await timeText(page, locale, w.stale, from, await pageNow(page)))).toBeVisible()
      await expect(heading(page, t.reviewTitle)).toBeVisible()
      await checkScreen(page, locale)
      const views = async () => (await control('log')).filter((r: any) => r.operation === 'view').length
      const before = await views()
      await page.clock.runFor(60_000)
      expect(await views()).toBe(before)
      await page.clock.runFor(62_000)
      await expect.poll(views).toBeGreaterThan(before)
      await expect(page.getByText(anyTime(w.stale))).toBeHidden()
    })

    test('review: lost connection', async ({ page, context }) => {
      const from = Date.now()
      await toReview(page, locale)
      await context.setOffline(true)
      await button(page, t.checkAgain).click()
      await expect(page.getByText(await timeText(page, locale, w.stale, from, await pageNow(page)))).toBeVisible()
      await checkScreen(page, locale)
      await context.setOffline(false)
    })

    test('review queue full: unavailable, and the queue is not mentioned', async ({ page }) => {
      await toCode(page, locale, 'review_queue_full')
      await enter(page, locale, await inboxCode(page))
      await expect(heading(page, t.unavailable)).toBeVisible()
      await expect(page.getByText(w.noRefusal)).toBeVisible()
      await expect(page.locator('main')).not.toContainText(/queue|佇列/)
      await expect(button(page, t.startAgain)).toBeVisible()
      await checkScreen(page, locale)
    })

    for (const scenario of ['denied', 'sim_swap_detected']) {
      test(`denied by policy (${scenario}) gives no reason`, async ({ page }) => {
        await start(page, locale, scenario)
        await expect(heading(page, t.denied)).toBeVisible()
        await expect(page.getByText(w.reference)).toBeVisible()
        await expect(page.locator('main')).not.toContainText(/SIM|swap|換卡/i)
        await expect(button(page, t.done)).toBeVisible()
        await expect(button(page, t.startAgain)).toBeVisible()
        await checkScreen(page, locale)
      })
    }

    test('denied without restart in next_actions offers Done only', async ({ page }) => {
      await control('fault', { operation: 'start', merge: { next_actions: [] } })
      await start(page, locale, 'denied')
      await expect(button(page, t.done)).toBeVisible()
      await expect(button(page, t.startAgain)).toHaveCount(0)
    })

    test('verification timed out', async ({ page }) => {
      await start(page, locale, 'verification_expires_quickly')
      // The service's clock must not move until the start is answered, or it is created after the jump.
      await expect(heading(page, t.fallbackTitle)).toBeVisible()
      await control('advance', { seconds: 16 })
      await page.reload()
      await expect(heading(page, t.timeout)).toBeVisible()
      await expect(button(page, t.startAgain)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('not found', async ({ page }) => {
      await start(page, locale, 'network_confirms')
      await expect(heading(page, t.verified)).toBeVisible()
      await control('fault', { operation: 'view', reply: problemReply(404, 'not_found') })
      await page.reload()
      await expect(heading(page, t.notFound)).toBeVisible()
      await checkScreen(page, locale)
      await button(page, t.startAgain).click()
      await expect(heading(page, t.formTitle)).toBeVisible()
    })

    test('returned after the session ended: no status, no number', async ({ page, context }) => {
      await start(page, locale, 'network_confirms')
      await expect(heading(page, t.verified)).toBeVisible()
      await context.clearCookies({ name: 'tg_session' })
      await page.reload()
      await expect(heading(page, t.sessionEnded)).toBeVisible()
      await expect(page.locator('main')).not.toContainText('•')
      await expect(page.locator('main button')).toHaveCount(0)
      await checkScreen(page, locale)
    })

    test('reload that cannot reach our server', async ({ page }) => {
      await page.route('**/api/verification', (route) => route.abort())
      await page.goto(`/${locale}/verify`)
      await expect(button(page, locale === 'en' ? 'Try again' : '重試')).toBeVisible()
      await checkScreen(page, locale)
      await page.unroute('**/api/verification')
      await button(page, locale === 'en' ? 'Try again' : '重試').click()
      await expect(heading(page, t.formTitle)).toBeVisible()
    })

    test('unknown address still says providers are simulated', async ({ page }) => {
      await page.goto(`/${locale}/nothing-here`)
      await checkScreen(page, locale)
      await open(page, locale)
    })
  })
}
