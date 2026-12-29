// The request limit on the session read, and numbers that are written in the singular for one.
import { LOCALES, TEXT, button, checkScreen, expect, problemReply, signIn, test, withOwnRead } from './dashboard-helpers.ts'

const WORDS = {
  en: {
    tooMany: 'Too many requests. Try again in a moment',
    retry: ['Try again in 1 second.', 'Try again in 2 seconds.'],
    hours: ['looks back 1 hour', 'looks back 2 hours'],
    places: ['0 of 1 place in the queue is in use.', '0 of 2 places in the queue are in use.'],
  },
  'zh-Hant-TW': {
    tooMany: '請求次數過多，請稍後再試',
    retry: ['請於 1 秒後再試。', '請於 2 秒後再試。'],
    hours: ['回溯 1 小時', '回溯 2 小時'],
    places: ['審核佇列已使用 0／1 個名額。', '審核佇列已使用 0／2 個名額。'],
  },
}

const limited = (seconds: number) => problemReply(429, 'rate_limited', { limit_scope: 'ip', retry_after_seconds: seconds })

for (const locale of LOCALES) {
  const t = TEXT[locale]
  const w = WORDS[locale]
  test.describe(`${locale}: limits`, () => {
    test('a reload at the request limit says so, keeps the operator signed in, and recovers', async ({ page, service }) => {
      await withOwnRead(page, () => signIn(page, locale))
      await expect(page.getByText(t.empty)).toBeVisible()
      const cookie = async () => (await page.context().cookies()).find((c) => c.name === '__Host-tg_operator')?.value
      const before = await cookie()
      expect(before).toBeTruthy()
      await service.control('fault', { operation: 'session', reply: limited(30), times: 2 })

      await page.reload()
      await expect(page.getByText(w.tooMany)).toBeVisible()
      await expect(page.getByText(t.unavailable)).toHaveCount(0)
      expect(await cookie()).toBe(before)
      await checkScreen(page, locale)
      // Still at the limit: the same text again.
      await button(page, t.tryAgain).click()
      await expect(page.getByText(w.tooMany)).toBeVisible()
      await button(page, t.tryAgain).click()
      await expect(page.getByTestId('operator')).toBeVisible()
      await expect(page.getByText(w.tooMany)).toHaveCount(0)
      expect(await cookie()).toBe(before)
    })

    test('a second tab at the request limit says the same', async ({ page, context, service }) => {
      await withOwnRead(page, () => signIn(page, locale))
      await expect(page.getByText(t.empty)).toBeVisible()
      await service.control('fault', { operation: 'session', reply: limited(30) })
      const second = await context.newPage()
      await second.goto(`/${locale}/dashboard`)
      await expect(second.getByText(w.tooMany)).toBeVisible()
      await button(second, t.tryAgain).click()
      await expect(second.getByTestId('operator')).toBeVisible()
    })

    test('the background check at the request limit changes nothing on the screen', async ({ page, service }) => {
      await page.clock.install()
      await withOwnRead(page, () => signIn(page, locale))
      await expect(page.getByText(t.empty)).toBeVisible()
      await service.control('fault', { operation: 'session', reply: limited(30) })
      const answered = page.waitForResponse((r) => r.url().endsWith('/api/operator/session'))
      await page.clock.fastForward(31_000)
      expect((await answered).status()).toBe(429)
      await expect(page.getByText(t.empty)).toBeVisible()
      await expect(page.getByText(w.tooMany)).toHaveCount(0)
      await expect(page.getByText(t.unavailable)).toHaveCount(0)
    })

    test('a sign-in service that is out still reads as unavailable', async ({ page, service }) => {
      await withOwnRead(page, () => signIn(page, locale))
      await expect(page.getByText(t.empty)).toBeVisible()
      await service.control('fault', { operation: 'session', reply: problemReply(503, 'service_unavailable') })
      await page.reload()
      await expect(page.getByText(t.unavailable)).toBeVisible()
      await expect(page.getByText(w.tooMany)).toHaveCount(0)
    })

    for (const [i, seconds] of [1, 2].entries()) {
      test(`the wait is written for ${seconds}`, async ({ page, service }) => {
        await service.control('fault', { operation: 'list', reply: limited(seconds) })
        await signIn(page, locale)
        await expect(page.getByText(w.retry[i]!, { exact: true })).toBeVisible()
      })

      test(`hours looked back and places in the queue are written for ${seconds}`, async ({ page, service }) => {
        const [id] = await service.seed('waiting')
        await service.control('fault', { operation: 'list', merge: { pending_review_count: 0, pending_review_limit: seconds }, times: 9 })
        await signIn(page, locale, 'reviewer_a', '?view=waiting')
        await expect(page.getByText(w.places[i]!, { exact: true })).toBeVisible()
        await service.control('fault', { operation: 'case', merge: { signals: { sim_swap: { state: 'not_detected', window_hours: seconds }, network_number_mismatch: { state: 'not_checked' } } }, times: 9 })
        await page.goto(`/${locale}/dashboard/${id}`)
        await expect(page.getByTestId('signal-sim_swap')).toContainText(w.hours[i]!)
        if (locale === 'en' && seconds === 1) await expect(page.getByTestId('signal-sim_swap')).not.toContainText('1 hours')
      })
    }
  })
}
