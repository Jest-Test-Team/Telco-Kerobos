/** D0: every sign-in and session state in the draft, in both languages. */
import { LOCALES, TEXT, button, expect, heading, openCase, choose, confirmButton, decision, pick, problemReply, screen, signIn, test } from './dashboard-helpers.ts'

for (const locale of LOCALES) {
  const t = TEXT[locale]
  test.describe(`${locale}: D0`, () => {
    test('signed out: no verification data loads', async ({ page, service }) => {
      await service.seed('waiting')
      await page.goto(`/${locale}/dashboard`)
      await expect(page.getByText(t.intro)).toBeVisible()
      await expect(button(page, t.signIn)).toBeEnabled()
      await expect(page).toHaveTitle(t.title)
      expect((await service.log()).filter((r) => r.path.startsWith('/v1/operator'))).toEqual([])
      expect(await page.content()).not.toMatch(/•••/)
      await screen(page, locale)
    })

    test('signing in: the button is busy', async ({ page, service }) => {
      await service.control('fault', { operation: 'authorize', delayMs: 3000 })
      await page.goto(`/${locale}/dashboard`)
      await button(page, t.signIn).click()
      await expect(button(page, t.signingIn)).toBeDisabled()
      await screen(page, locale)
    })

    test('sign-in failed, without saying which part was wrong', async ({ page }) => {
      await page.goto(`/${locale}/dashboard`)
      await button(page, t.signIn).click()
      await page.waitForURL(/\/idp\?/)
      await screen(page, locale) // the simulated sign-in page
      await pick(page, 'reviewer_a:fail')
      await expect(page.getByText(t.failed)).toBeVisible()
      await expect(page).toHaveURL(new RegExp(`/${locale}/dashboard$`))
      await screen(page, locale)
    })

    test('too many attempts, with a countdown', async ({ page, service }) => {
      await service.control('fault', { operation: 'authorize', reply: problemReply(429, 'rate_limited', { limit_scope: 'ip', retry_after_seconds: 299 }) })
      await page.goto(`/${locale}/dashboard`)
      await button(page, t.signIn).click()
      await expect(page.getByText(t.tooMany)).toBeVisible()
      await expect(button(page, t.signIn)).toBeDisabled()
      await screen(page, locale)
    })

    for (const status of [503, 501]) {
      test(`sign-in unavailable (${status}), and try again`, async ({ page, service }) => {
        const reply = status === 501 ? { status, body: null } : problemReply(503, 'service_unavailable')
        await service.control('fault', { operation: 'authorize', reply })
        await page.goto(`/${locale}/dashboard`)
        await button(page, t.signIn).click()
        await expect(page.getByText(t.unavailable)).toBeVisible()
        await expect(page.getByText(t.notImplemented)).toHaveCount(status === 501 ? 1 : 0)
        await screen(page, locale)
        await button(page, t.tryAgain).click()
        await expect(button(page, t.signIn)).toBeVisible()
      })
    }

    test('signed in without dashboard access, then another account', async ({ page }) => {
      await page.goto(`/${locale}/dashboard`)
      await button(page, t.signIn).click()
      await pick(page, 'stranger')
      await expect(page.getByText(t.noAccess)).toBeVisible()
      await screen(page, locale)
      await button(page, t.another).click()
      await pick(page, 'viewer')
      await expect(page.getByTestId('operator')).toContainText('Test Viewer')
    })

    test('view only: list and case work, and the panel says why', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting', 'viewer')
      await expect(page.getByTestId('operator')).toContainText(t.viewer)
      await expect(decision(page).getByText(t.viewOnly)).toBeVisible()
      await expect(decision(page).getByRole('button')).toHaveCount(0)
      await expect(page.getByTestId('block').getByRole('button')).toHaveCount(0)
      await screen(page, locale)
    })

    test('can review: approve and reject are offered', async ({ page, service }) => {
      await openCase(page, locale, service, 'waiting')
      await expect(page.getByTestId('operator')).toContainText(`Test Reviewer A (${t.reviewer})`)
      await expect(decision(page).getByRole('button', { name: t.approve })).toBeEnabled()
      await expect(decision(page).getByRole('button', { name: t.reject })).toBeEnabled()
      await screen(page, locale)
    })

    test('a fresh sign-in is needed to decide, and comes back to the same case', async ({ page, service }) => {
      await page.clock.install()
      const id = await openCase(page, locale, service, 'waiting')
      await service.control('advance', { seconds: 5 * 60 + 1 })
      await page.clock.fastForward((5 * 60 + 1) * 1000)
      await expect(button(page, t.signInAgain)).toBeVisible()
      await expect(decision(page).getByRole('textbox')).toHaveCount(0)
      await screen(page, locale)
      await button(page, t.signInAgain).click()
      await pick(page, 'reviewer_a')
      await expect(page).toHaveURL(new RegExp(`/${locale}/dashboard/${id}$`))
      await expect(decision(page).getByRole('textbox')).toBeVisible()
      const fresh = (await service.log()).filter((r) => r.operation === 'authorize').at(-1)!
      expect(fresh.body.fresh_login).toBe(true)
    })

    test('the provider reused an old sign-in: viewing still works, deciding does not', async ({ page, service }) => {
      await page.clock.install()
      const id = await openCase(page, locale, service, 'waiting')
      await service.control('advance', { seconds: 5 * 60 + 1 })
      await page.clock.fastForward((5 * 60 + 1) * 1000)
      await button(page, t.signInAgain).click()
      await pick(page, 'reviewer_a:old')
      await expect(page.getByText(t.old)).toBeVisible()
      await expect(page).toHaveURL(new RegExp(`/${locale}/dashboard/${id}$`))
      await expect(page.getByTestId('signals')).toBeVisible()
      await expect(button(page, t.signInAgain)).toBeVisible()
      await screen(page, locale)
    })

    test('a sign-in that was already used, or took too long', async ({ page }) => {
      const returns: string[] = []
      page.on('request', (r) => { if (r.url().includes('/api/operator/callback')) returns.push(r.url()) })
      await signIn(page, locale)
      await page.context().clearCookies({ name: /tg_/ })
      await page.goto(returns[0]!)
      await expect(page.getByText(t.expired)).toBeVisible()
      await expect(page.getByTestId('operator')).toHaveCount(0)
    })

    test('the sign-in that expired is explained on the dashboard page', async ({ page }) => {
      await page.goto(`/api/operator/callback?state=unknown&code=x`)
      // Without a language to return to, the dashboard opens in English; the switch keeps the message.
      await button(page, locale === 'en' ? 'EN' : '中文').click()
      await expect(page.getByText(t.expired)).toBeVisible()
      await screen(page, locale)
    })

    test('session ending soon, and staying signed in', async ({ page, service }) => {
      await page.clock.install()
      await signIn(page, locale)
      await expect(page.getByRole('table')).toHaveCount(0)
      await service.control('advance', { seconds: 13 * 60 + 30 })
      await page.clock.fastForward((13 * 60 + 30) * 1000)
      await expect(page.getByTestId('session-warning')).toContainText(t.ending)
      await screen(page, locale)
      await button(page, t.stay).click()
      await expect(page.getByTestId('session-warning')).toHaveCount(0)
    })

    test('at the 8-hour limit it cannot be extended, and says so', async ({ page, service }) => {
      await page.clock.install()
      await signIn(page, locale)
      // Kept busy for almost eight hours.
      for (let done = 0; done < 8 * 60 - 1; ) {
        const step = Math.min(10, 8 * 60 - 1 - done)
        await service.control('advance', { seconds: step * 60 })
        await page.evaluate(() => fetch('/api/operator/session'))
        done += step
      }
      await page.clock.fastForward(31_000)
      await expect(page.getByTestId('session-warning')).toContainText(t.limit)
      await expect(button(page, t.stay)).toHaveCount(0)
      await screen(page, locale)
    })

    test('session ended while viewing: data goes, and signing in returns to the same page', async ({ page, service }) => {
      await page.clock.install()
      const id = await openCase(page, locale, service, 'waiting')
      await service.control('advance', { seconds: 15 * 60 + 1 })
      await page.clock.fastForward((15 * 60 + 1) * 1000)
      await expect(page.getByText(t.ended)).toBeVisible()
      expect(await page.content()).not.toMatch(/•••/)
      await expect(page.getByText(t.notSaved)).toHaveCount(0)
      await screen(page, locale)
      await button(page, t.signIn).click()
      await pick(page, 'reviewer_a')
      await expect(page).toHaveURL(new RegExp(`/${locale}/dashboard/${id}$`))
    })

    test('session ended while deciding: says the decision was not saved, and the reason is gone', async ({ page, service }) => {
      const id = await openCase(page, locale, service, 'waiting')
      await choose(page, locale, 'reject')
      await service.control('fault', { operation: 'decision', reply: problemReply(401, 'unauthorized') })
      await confirmButton(page, locale, 'reject').click()
      await expect(page.getByText(t.ended)).toBeVisible()
      await expect(page.getByText(t.notSaved)).toBeVisible()
      await screen(page, locale)
      expect(await page.evaluate(() => JSON.stringify([{ ...localStorage }, { ...sessionStorage }]))).toBe('[{},{}]')
      await button(page, t.signIn).click()
      await pick(page, 'reviewer_a')
      await expect(page).toHaveURL(new RegExp(`/${locale}/dashboard/${id}$`))
      await expect(decision(page).getByRole('textbox')).toHaveValue('')
    })

    test('signed out by choice: the Back button shows no earlier data', async ({ page, service }) => {
      const [id] = await service.seed('waiting')
      await signIn(page, locale)
      await page.getByRole('table').getByRole('link').click()
      await expect(page.getByTestId('decision')).toBeVisible()
      await button(page, t.signOut).click()
      await expect(heading(page, t.signedOut)).toBeVisible()
      await screen(page, locale)
      for (let i = 0; i < 2; i++) {
        await page.goBack()
        await expect(page.getByTestId('operator')).toHaveCount(0)
        expect(await page.content()).not.toContain('•••')
        expect(await page.content()).not.toContain('TG-')
      }
      expect((await service.log()).some((r) => r.operation === 'signout' && r.headers['TG-CSRF-Token'])).toBe(true)
      expect((await page.context().cookies()).filter((c) => c.name.includes('tg_operator'))).toEqual([])
      await page.goto(`/${locale}/dashboard/${id}`)
      await expect(button(page, t.signIn)).toBeVisible()
    })
  })
}
