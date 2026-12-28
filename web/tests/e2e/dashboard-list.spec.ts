/** D1: the list and the review queue, every state in the draft, in both languages. */
import { LOCALES, TEXT, anyTime, button, expect, heading, problemReply, screen, signIn, test, timeText } from './dashboard-helpers.ts'
import type { Page } from '@playwright/test'

const rows = (page: Page) => page.getByRole('table').locator('tbody tr')
const toWaiting = (page: Page, waiting: string) => page.getByRole('link', { name: new RegExp(waiting) }).click()

for (const locale of LOCALES) {
  const t = TEXT[locale]
  test.describe(`${locale}: D1`, () => {
    test('loading, then all cases newest first', async ({ page, service }) => {
      await service.seed('verified_expired', 'unproven', 'approved', 'waiting')
      await service.control('fault', { operation: 'list', delayMs: 2500 })
      await signIn(page, locale)
      await expect(page.getByRole('status').filter({ hasText: /Loading|載入/ })).toBeVisible()
      await screen(page, locale)
      await expect(rows(page)).toHaveCount(4)
      await expect(heading(page, t.list)).toBeVisible()
      await expect(rows(page).nth(0)).toContainText(t.waiting)
      await expect(rows(page).nth(0)).toContainText('231')
      await expect(rows(page).nth(1)).toContainText(t.approvedStatus)
      await expect(rows(page).nth(2)).toContainText(t.notProven)
      await expect(rows(page).nth(3)).toContainText(t.verified)
      await expect(page).toHaveTitle(`(1) ${t.title}`)
      await screen(page, locale)
    })

    test('waiting for review: longest wait first, with closing times and missing results', async ({ page, service }) => {
      await service.seed('waiting_gaps', 'waiting_mismatch', 'verified_valid', 'waiting_closing')
      await service.control('seed-one', { kind: 'waiting', digits: '999', minutes: 18 })
      await signIn(page, locale)
      await toWaiting(page, t.waiting)
      await expect(page).toHaveURL(/\?view=waiting$/)
      await expect(rows(page)).toHaveCount(4)
      await expect(rows(page).nth(0)).toContainText('999')
      await expect(rows(page).nth(0)).toContainText(t.closingSoon)
      await expect(page.getByLabel(t.status)).toHaveCount(0)
      expect((await service.log()).filter((r) => r.operation === 'list').at(-1)!.query).toEqual({ review_state: 'pending', sort: 'longest_waiting' })
      await screen(page, locale)
      // Its own link.
      await page.reload()
      await expect(rows(page)).toHaveCount(4)
    })

    test('nothing waiting', async ({ page, service }) => {
      await service.seed('verified_valid')
      await signIn(page, locale, 'reviewer_a', '?view=waiting')
      await expect(page.getByText(t.nothingWaiting)).toBeVisible()
      await screen(page, locale)
    })

    test('queue full: says so, and cases turned away appear only under All', async ({ page, service }) => {
      await service.seed(...Array(20).fill('waiting'), 'queue_full')
      await signIn(page, locale)
      await expect(rows(page).filter({ hasText: t.queueFull })).toHaveCount(1)
      await toWaiting(page, t.waiting)
      await expect(rows(page)).toHaveCount(20)
      await expect(page.getByText(t.queueIsFull)).toBeVisible()
      await expect(rows(page).filter({ hasText: t.queueFull })).toHaveCount(0)
      await screen(page, locale)
    })

    test('a case that closed since loading is marked until the next refresh', async ({ page, service }) => {
      await page.clock.install()
      await service.seed('waiting_closing')
      await signIn(page, locale, 'reviewer_a', '?view=waiting')
      await expect(rows(page)).toHaveCount(1)
      // The list cannot be read again, so the row is what was loaded, marked by its closing time.
      await service.control('fault', { operation: 'list', reply: problemReply(503, 'service_unavailable'), times: 99 })
      // The session check's answer is held back, then let through: the row is marked both before and after.
      let release = () => {}
      const released = new Promise<void>((resolve) => (release = resolve))
      await page.route('**/api/operator/session', async (route) => {
        await released
        await route.continue()
      })
      // Five minutes pass for the service and for this device.
      await service.control('advance', { seconds: 5 * 60 })
      await page.clock.fastForward(5 * 60_000)
      await expect(rows(page).nth(0)).toContainText(t.closedTime)
      const answered = page.waitForResponse('**/api/operator/session')
      release()
      await (await answered).finished()
      await page.clock.runFor(2000) // the page has ticked on the answer
      await expect(rows(page).nth(0)).toContainText(t.closedTime)
      await screen(page, locale)
    })

    test("this computer's clock set back: a closed case is still marked, and the page keeps checking", async ({ page, service }) => {
      await page.clock.install()
      await service.seed('waiting_closing')
      await signIn(page, locale, 'reviewer_a', '?view=waiting')
      await expect(rows(page).nth(0)).toContainText(t.closingSoon)
      const asked = async (operation: string) => (await service.log()).filter((r) => r.operation === operation).length
      const before = { list: await asked('list'), session: await asked('session') }
      await service.control('fault', { operation: 'list', reply: problemReply(503, 'service_unavailable'), times: 99 })
      await page.clock.setSystemTime(Date.now() - 60 * 60_000)
      await service.control('advance', { seconds: 5 * 60 })
      await page.clock.fastForward(5 * 60_000)
      await expect(rows(page).nth(0)).toContainText(t.closedTime)
      await expect.poll(() => asked('list')).toBeGreaterThan(before.list)
      await expect.poll(() => asked('session')).toBeGreaterThan(before.session)
      await expect(rows(page).nth(0)).toContainText(t.closedTime)
      await screen(page, locale)
    })

    test('a case decided since loading stays until refresh, and opening it shows the decision', async ({ page, service }) => {
      const [id] = await service.seed('waiting')
      await signIn(page, locale)
      await expect(rows(page)).toHaveCount(1)
      await service.control('decide-case', { id, decision: 'reject' })
      await expect(rows(page).nth(0)).toContainText(t.waiting)
      await rows(page).nth(0).getByRole('link').click()
      await expect(heading(page, t.rejectedStatus)).toBeVisible()
      await screen(page, locale)
    })

    test('empty, then a filter with no matches', async ({ page, service }) => {
      await signIn(page, locale)
      await expect(page.getByText(t.empty)).toBeVisible()
      await screen(page, locale)
      await service.seed('verified_valid')
      await button(page, t.refresh).click()
      await expect(rows(page)).toHaveCount(1)
      await page.getByLabel(t.status).selectOption('failed')
      await expect(page.getByText(t.noMatch)).toBeVisible()
      await screen(page, locale)
      await button(page, t.clear).click()
      await expect(rows(page)).toHaveCount(1)
    })

    test('load failed, then try again', async ({ page, service }) => {
      await service.seed('verified_valid')
      await service.control('fault', { operation: 'list', reply: problemReply(500, 'internal_error') })
      await signIn(page, locale)
      await expect(page.getByText(t.listFailed)).toBeVisible()
      await screen(page, locale)
      await button(page, t.tryAgain).click()
      await expect(rows(page)).toHaveCount(1)
    })

    test('refresh failed: old rows are kept, with when they were read', async ({ page, service }) => {
      await service.seed('verified_valid')
      const listed = page.waitForResponse((r) => r.url().includes('/api/operator/verifications'))
      await signIn(page, locale)
      const readAt: string = (await (await listed).json()).data.server_time
      await expect(rows(page)).toHaveCount(1)
      await service.control('fault', { operation: 'list', reply: problemReply(503, 'service_unavailable') })
      await button(page, t.refresh).click()
      await expect(page.getByText(await timeText(page, locale, t.lastUpdated, readAt))).toBeVisible()
      await expect(rows(page)).toHaveCount(1)
      await screen(page, locale)
    })

    test('a signed-out or refused read leads to the sign-in states', async ({ page, service }) => {
      await signIn(page, locale)
      // Otherwise the first list, still on its way, takes the fault meant for the refresh.
      await expect(page.getByText(t.empty)).toBeVisible()
      await service.control('fault', { operation: 'list', reply: problemReply(403, 'forbidden') })
      await button(page, t.refresh).click()
      await expect(page.getByText(t.empty).or(page.getByText(anyTime(t.lastUpdated))).first()).toBeVisible()
      await service.control('fault', { operation: 'list', reply: problemReply(401, 'unauthorized') })
      await button(page, t.refresh).click()
      await expect(page.getByText(t.ended)).toBeVisible()
    })

    test('refused on first load: says so, and shows no rows', async ({ page, service }) => {
      await service.seed('waiting')
      await service.control('fault', { operation: 'list', reply: problemReply(403, 'forbidden') })
      await signIn(page, locale)
      await expect(page.getByText(t.forbidden)).toBeVisible()
      await expect(page.getByRole('table')).toHaveCount(0)
      await screen(page, locale)
    })

    test('pages forwards and back', async ({ page, service }) => {
      await service.seed(...Array(27).fill('verified_valid'))
      await signIn(page, locale)
      await expect(rows(page)).toHaveCount(25)
      await expect(button(page, t.previous)).toBeDisabled()
      await button(page, t.next).click()
      await expect(rows(page)).toHaveCount(2)
      await screen(page, locale)
      await button(page, t.previous).click()
      await expect(rows(page)).toHaveCount(25)
    })

    test('the queue refreshes itself every 30 seconds while visible, without keeping anyone signed in', async ({ page, service }) => {
      await page.clock.install()
      await signIn(page, locale, 'reviewer_a', '?view=waiting')
      await expect(page.getByText(t.nothingWaiting)).toBeVisible()
      const lists = async () => (await service.log()).filter((r) => r.operation === 'list')
      const before = (await lists()).length
      await service.seed('waiting')
      await page.clock.fastForward(31_000)
      await expect(rows(page)).toHaveCount(1)
      await expect(page).toHaveTitle(`(1) ${t.title}`)
      const automatic = (await lists()).slice(before)
      expect(automatic.every((r) => r.headers['TG-Background-Refresh'] === 'true')).toBe(true)

      const visibility = (state: string) =>
        page.evaluate((value) => Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => value }), state)
      await visibility('hidden')
      const hiddenAt = (await lists()).length
      await page.clock.fastForward(5 * 60_000)
      await page.clock.runFor(2000)
      expect((await lists()).length).toBe(hiddenAt)
      await visibility('visible')

      // Fifteen idle minutes later the refreshing page has not stayed signed in.
      await service.control('advance', { seconds: 15 * 60 + 1 })
      await page.clock.fastForward(31_000)
      await expect(page.getByText(t.ended)).toBeVisible()
    })
  })
}
