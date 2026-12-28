/**
 * The operator screens against the real phase 3 service. Settings: operator.ts and playwright.real.config.ts.
 * Time is not waited for: a session's own times are moved in the throwaway database (operator.ts, `age`).
 * Every test also checks that no full number, session token or address reaches the page, its address, its
 * storage or an answer to it.
 */
import { readFileSync } from 'node:fs'
import { expect, test as base, type Browser, type Page } from '@playwright/test'
import { PORT_BASE } from '../fake/settings.ts'
import {
  GOOD_REASON, TEXT, anyTime, choose, confirm, confirmButton, decision, dialog, expectEvidence, reasonBox, shownCase, timeText,
} from '../e2e/dashboard-helpers.ts'
import { LOCALES, checkScreen, heading, button, type Locale } from '../e2e/helpers.ts'
import {
  SUBJECTS, age, approve, consume, emptyQueue, inbox, issue, make, newKey, reject, setDisabled, setRole, signIn as apiSignIn,
  sql, operatorId as idOf, request, tenantKey, type Made,
} from './operator.ts'
import { closeWaitingCases } from './settings.ts'

const proxy = `http://127.0.0.1:${PORT_BASE + 6}/__proxy`
const service = async (name: 'log' | 'reset' | 'lose', body?: unknown) =>
  (await (await fetch(`${proxy}/${name}`, { method: 'POST', body: JSON.stringify(body ?? {}) })).json()) as {
    log: { method: string; path: string; status: number; key?: string; replayed: boolean; lost?: string }[]
    faults: string[]
  }
const writes = async (end: string) => (await service('log')).log.filter((e) => e.method === 'POST' && e.path.endsWith(end))

/** Every number made in this process, to look for in whatever reaches a browser. */
const numbers: string[] = []
async function made(options: Parameters<typeof make>[0] = {}): Promise<Made> {
  const one = await make(options)
  numbers.push(one.digits.slice(-10))
  return one
}

const holdsNumber = (text: string) => {
  const digits = text.replace(/(?<=\d)[\s().-]+(?=\d)/g, '')
  return numbers.find((n) => digits.includes(n)) ?? /(\+44|\b0)7700900\d{3}/.exec(digits)?.[0]
}

const test = base.extend<{ private_: void }>({
  private_: [async ({ context }, use) => {
    const seen: { url: string; text: string }[] = []
    context.on('response', (response) => {
      if (!response.url().startsWith('http://127.0.0.1:' + (PORT_BASE + 4))) return
      seen.push({ url: response.url(), text: '' })
      const at = seen.length - 1
      response.text().then((text) => { seen[at]!.text = text }, () => {})
      response.allHeaders().then((h) => { seen[at]!.url += `\n${h['location'] ?? ''}` }, () => {})
    })
    await service('reset')
    await use()
    const tokens = (await context.cookies()).filter((c) => c.name.endsWith('tg_operator') && c.value).map((c) => c.value)
    for (const { url, text } of seen) {
      expect(holdsNumber(url), `a full number in an address: ${url.split('?')[0]}`).toBeUndefined()
      // The built scripts hold the example the public form shows as a hint. That one text, in those files only.
      const checkedText = url.includes('/_next/static/') ? text.replaceAll('07700 900123', '') : text
      expect(holdsNumber(checkedText), `a full number in the answer of ${url.split('?')[0]}`).toBeUndefined()
      for (const token of tokens) expect(text.includes(token), `the session token in ${url.split('?')[0]}`).toBe(false)
      if (url.includes('/api/operator/')) expect(text).not.toMatch(/session_token|@[a-z]+\./i)
    }
    for (const page of context.pages()) {
      if (!page.url().startsWith('http')) continue
      const held = await page.evaluate(() => JSON.stringify([{ ...localStorage }, { ...sessionStorage }, document.cookie, location.href, document.body.innerText]))
      expect(holdsNumber(held), 'a full number on the page or in storage').toBeUndefined()
      for (const token of tokens) expect(held.includes(token), 'the session token readable by the page').toBe(false)
    }
  }, { auto: true }],
})

const idpButton = (page: Page, subject: string, acr = 'mfa') =>
  page.locator('form').filter({ has: page.locator(`input[value="${subject}"]`) }).locator(`button[value="${acr}"]`)
const pick = (page: Page, subject: string, acr = 'mfa') => idpButton(page, subject, acr).click()

async function signIn(page: Page, locale: Locale, subject: string = SUBJECTS.reviewerA, path = '') {
  await page.goto(`/${locale}/dashboard${path}`)
  await button(page, TEXT[locale].signIn).click()
  await pick(page, subject)
  await expect(page.getByTestId('operator')).toBeVisible()
}
async function openCase(page: Page, locale: Locale, id: string, subject: string = SUBJECTS.reviewerA) {
  await signIn(page, locale, subject, `/${id}`)
  await expect(page.getByTestId('decision')).toBeVisible()
}
async function second(browser: Browser, locale: Locale, subject: string, path: string) {
  const context = await browser.newContext({ baseURL: `http://127.0.0.1:${PORT_BASE + 4}`, timezoneId: 'Asia/Taipei' })
  const page = await context.newPage()
  await signIn(page, locale, subject, path)
  return { context, page }
}

const status = (page: Page) => page.getByTestId('case-status')
const block = (page: Page) => page.getByTestId('block')
async function openBlock(page: Page, locale: Locale) {
  await block(page).getByRole('button', { name: TEXT[locale].block }).click()
  await dialog(page).getByLabel(TEXT[locale].reason).fill(GOOD_REASON)
}
const confirmBlock = (page: Page, locale: Locale) => dialog(page).getByRole('button', { name: TEXT[locale].blockConfirm, exact: true }).click()
const approvedCase = async () => {
  const one = await made()
  const a = await apiSignIn(SUBJECTS.reviewerA)
  expect((await approve(a, one.id)).status).toBe(200)
  return one
}
const clearQueue = async () => emptyQueue(await apiSignIn(SUBJECTS.reviewerA), await apiSignIn(SUBJECTS.reviewerB))

/** A sign-in begun in the page, stopped at the provider. */
async function atProvider(page: Page, locale: Locale) {
  await page.goto(`/${locale}/dashboard`)
  await button(page, TEXT[locale].signIn).click()
  await page.waitForURL(/\/authorize\?/)
  return new URL(page.url())
}

for (const locale of LOCALES) {
  const t = TEXT[locale]

  test.describe(`${locale}: 1 sign-in`, () => {
    test('normal sign-in, a cookie the page cannot read, and the role shown', async ({ page }) => {
      await page.goto(`/${locale}/dashboard`)
      await checkScreen(page, locale)
      await signIn(page, locale)
      await expect(page.getByTestId('operator')).toContainText(`Test Reviewer A (${t.reviewer})`)
      const cookie = (await page.context().cookies()).find((c) => c.name.endsWith('tg_operator'))!
      expect([cookie.name, cookie.httpOnly, cookie.secure, cookie.sameSite]).toEqual(['__Host-tg_operator', true, true, 'Strict'])
      await checkScreen(page, locale)
    })

    test('comes back to the page asked for: a case, and the waiting view', async ({ page }) => {
      const one = await made()
      await signIn(page, locale, SUBJECTS.reviewerA, `/${one.id}`)
      await expect(page).toHaveURL(new RegExp(`/${locale}/dashboard/${one.id}$`))
      await button(page, t.signOut).click()
      await signIn(page, locale, SUBJECTS.reviewerA, '?view=waiting')
      await expect(page).toHaveURL(new RegExp(`/${locale}/dashboard\\?view=waiting$`))
    })

    test('cancelled at the provider', async ({ page }) => {
      const url = await atProvider(page, locale)
      // The test provider has no cancel button: this is where a provider sends a person who cancels.
      await page.goto(`${url.searchParams.get('redirect_uri')}?error=access_denied&state=${url.searchParams.get('state')}`)
      await expect(page.getByText(t.failed)).toBeVisible()
      await expect(page.getByTestId('operator')).toHaveCount(0)
      await checkScreen(page, locale)
    })

    for (const what of ['a code the provider did not give', 'an altered state'] as const) {
      test(`failed: ${what}`, async ({ page }) => {
        const url = await atProvider(page, locale)
        const state = url.searchParams.get('state')!
        const sent = what === 'an altered state' ? `${state.slice(0, -1)}${state.endsWith('A') ? 'B' : 'A'}` : state
        await page.goto(`${url.searchParams.get('redirect_uri')}?code=not-a-code&state=${sent}`)
        await expect(page.getByText(t.failed)).toBeVisible()
        await expect(page.getByTestId('operator')).toHaveCount(0)
      })
    }

    test('a used state reads like a failed sign-in', async ({ page }) => {
      const returns: string[] = []
      page.on('request', (r) => { if (r.url().includes('/api/operator/callback')) returns.push(r.url()) })
      await signIn(page, locale)
      await page.context().clearCookies({ name: /tg_/ })
      await page.goto(returns[0]!)
      await expect(page.getByText(t.failed)).toBeVisible()
    })

    test('an expired state reads like a failed sign-in', async ({ page }) => {
      await atProvider(page, locale)
      sql("UPDATE tg.oidc_states SET expires_at = tg.clock() - interval '1 second'")
      await pick(page, SUBJECTS.reviewerA)
      await expect(page.getByText(t.failed)).toBeVisible()
    })

    test('a stranger, a disabled account and a password-only sign-in have no access', async ({ page }) => {
      for (const [subject, acr] of [[SUBJECTS.stranger, 'mfa'], [SUBJECTS.disabled, 'mfa'], [SUBJECTS.reviewerA, 'pwd']] as const) {
        await page.context().clearCookies()
        await atProvider(page, locale)
        await pick(page, subject, acr)
        await expect(page.getByText(t.noAccess)).toBeVisible()
        await expect(page.getByTestId('operator')).toHaveCount(0)
      }
      await checkScreen(page, locale)
      await button(page, t.another).click()
      await pick(page, SUBJECTS.viewer)
      await expect(page.getByTestId('operator')).toContainText(`Test Viewer (${t.viewer})`)
    })

    test('sign out ends the session at the service, and Back shows nothing', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      const token = (await page.context().cookies()).find((c) => c.name.endsWith('tg_operator'))!.value
      await button(page, t.signOut).click()
      await expect(heading(page, t.signedOut)).toBeVisible()
      await checkScreen(page, locale)
      const after = await request('/v1/operator/sessions/current', 'GET', '/v1/operator/sessions/current', { Authorization: `Bearer ${token}` })
      expect(after.status).toBe(401)
      await page.goBack()
      await expect(page.getByTestId('operator')).toHaveCount(0)
      expect(await page.content()).not.toMatch(/•••|TG-/)
    })

    test('a fresh sign-in is needed to decide after 5 minutes, and comes back to the case', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      age(SUBJECTS.reviewerA, 'auth_time', 301)
      await page.reload()
      await expect(button(page, t.signInAgain)).toBeVisible()
      await expect(decision(page).getByRole('textbox')).toHaveCount(0)
      await checkScreen(page, locale)
      const asked = page.waitForRequest(/\/authorize\?/)
      await button(page, t.signInAgain).click()
      const url = new URL((await asked).url())
      expect([url.searchParams.get('prompt'), url.searchParams.get('max_age')]).toEqual(['login', '0'])
      await pick(page, SUBJECTS.reviewerA)
      await expect(page).toHaveURL(new RegExp(`/${locale}/dashboard/${one.id}$`))
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(status(page)).toHaveText(t.rejectedStatus)
    })

    test('the sign-in ran out while deciding: nothing saved, sign in again', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      await choose(page, locale, 'reject')
      age(SUBJECTS.reviewerA, 'auth_time', 301)
      await confirmButton(page, locale, 'reject').click()
      await expect(page.getByText(t.lapsed)).toBeVisible()
      await expect(dialog(page)).toHaveCount(0)
      await expect(button(page, t.signInAgain)).toBeVisible()
      await expect(status(page)).not.toHaveText(t.rejectedStatus)
      await checkScreen(page, locale)
    })

    test('the fresh sign-in answered with an old authentication: viewing works, deciding does not', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      age(SUBJECTS.reviewerA, 'auth_time', 301)
      await page.reload()
      await button(page, t.signInAgain).click()
      await page.waitForURL(/\/authorize\?/)
      sql("UPDATE tg.oidc_states SET created_at = created_at + interval '2 minutes'")
      await pick(page, SUBJECTS.reviewerA)
      await expect(page.getByText(t.old)).toBeVisible()
      await expect(page.getByTestId('signals')).toBeVisible()
      await expect(button(page, t.signInAgain)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('idle: a warning, stay signed in, then signed out after 15 minutes', async ({ page }) => {
      await page.clock.install()
      const one = await made()
      await openCase(page, locale, one.id)
      age(SUBJECTS.reviewerA, 'last_seen_at', 13 * 60 + 30)
      await page.clock.fastForward(31_000)
      await expect(page.getByTestId('session-warning')).toContainText(t.ending)
      await checkScreen(page, locale)
      await button(page, t.stay).click()
      await expect(page.getByTestId('session-warning')).toHaveCount(0)
      age(SUBJECTS.reviewerA, 'last_seen_at', 15 * 60 + 1)
      await page.clock.fastForward(31_000)
      await expect(page.getByText(t.ended)).toBeVisible()
      expect(await page.content()).not.toMatch(/•••|TG-/)
      await checkScreen(page, locale)
      await button(page, t.signIn).click()
      await pick(page, SUBJECTS.reviewerA)
      await expect(page).toHaveURL(new RegExp(`/${locale}/dashboard/${one.id}$`))
    })

    test('the automatic refresh of the queue is not activity', async ({ page }) => {
      await page.clock.install()
      await signIn(page, locale, SUBJECTS.viewer, '?view=waiting')
      await expect(page.getByRole('button', { name: t.refresh })).toBeEnabled()
      await page.waitForLoadState('networkidle')
      const seen = () => sql(`SELECT max(last_seen_at) FROM tg.operator_sessions WHERE operator_id = '${idOf(SUBJECTS.viewer)}' AND revoked_at IS NULL`)
      age(SUBJECTS.viewer, 'last_seen_at', 5 * 60)
      const before = seen()
      await service('reset')
      await page.clock.fastForward(31_000)
      await expect.poll(async () => (await service('log')).log.map((e) => e.path)).toContain('/v1/operator/verifications')
      await page.waitForLoadState('networkidle')
      expect(seen()).toBe(before)
    })

    test('the 8-hour limit cannot be extended, and says so', async ({ page }) => {
      await page.clock.install()
      await signIn(page, locale)
      age(SUBJECTS.reviewerA, 'ends_at', 8 * 3600 - 90)
      await page.clock.fastForward(31_000)
      await expect(page.getByTestId('session-warning')).toContainText(t.limit)
      await expect(button(page, t.stay)).toHaveCount(0)
      await checkScreen(page, locale)
    })
  })

  test.describe(`${locale}: 2 queue and list`, () => {
    test('waiting cases: masked number, reason, counts; a case shows its support reference', async ({ page }) => {
      await clearQueue()
      const cases = [await made(), await made({ scenario: 'review_missing_signals', methods: ['number_verification', 'sms_otp'] })]
      await signIn(page, locale, SUBJECTS.reviewerA, '?view=waiting')
      const rows = page.getByRole('table').locator('tbody tr')
      await expect(rows).toHaveCount(2)
      for (const [i, one] of cases.entries()) await expect(rows.nth(i)).toContainText(`+44 ••••••• ${one.digits.slice(-3)}`)
      await expect(page).toHaveTitle(new RegExp(`^\\(2\\) `))
      await checkScreen(page, locale)
      await rows.first().getByRole('link').click()
      await expect(page.getByText(/^TG-[0-9A-Z]{6,12}$/)).toBeVisible()
      await expect(page).toHaveURL(new RegExp(`/dashboard/${cases[0]!.id}$`))
    })

    test('nothing waiting; a filter that matches nothing; another tenant', async ({ page }) => {
      await clearQueue()
      await signIn(page, locale, SUBJECTS.otherViewer)
      await page.getByRole('combobox').selectOption('checking_network')
      await expect(page.getByText(t.noMatch)).toBeVisible()
      await checkScreen(page, locale)
      await button(page, t.clear).click()
      await page.context().clearCookies()
      await signIn(page, locale, SUBJECTS.reviewerA, '?view=waiting')
      await expect(page.getByText(t.nothingWaiting)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('status filter and paging', async ({ page }) => {
      for (let n = 0; n < 26; n++) await made({ scenario: 'denied' })
      await signIn(page, locale)
      const rows = page.getByRole('table').locator('tbody tr')
      await expect(rows).toHaveCount(25)
      await expect(button(page, t.previous)).toBeDisabled()
      const first = await rows.first().innerText()
      const firstLink = await rows.first().getByRole('link').getAttribute('href')
      await button(page, t.next).click()
      await expect(rows.first().getByRole('link')).not.toHaveAttribute('href', firstLink!)
      await checkScreen(page, locale)
      await button(page, t.previous).click()
      await expect(rows.first().getByRole('link')).toHaveAttribute('href', firstLink!)
      expect(first).toContain('•')
      await page.getByRole('combobox').selectOption('denied')
      await expect(rows).toHaveCount(25)
    })
  })

  test.describe(`${locale}: 3 case`, () => {
    test('pending cases: signals, gaps, history and evidence state', async ({ page }) => {
      await clearQueue()
      await signIn(page, locale)
      const kinds = [
        ['manual_review', 'unavailable', 'not_checked'], ['sim_swap_unavailable', 'unavailable', 'not_checked'],
        ['sim_swap_insufficient_history', 'unavailable', 'not_checked'], ['review_missing_signals', 'unavailable', 'unavailable'],
        ['network_not_confirmed', 'not_detected', 'detected'],
      ] as const
      for (const [scenario, sim, net] of kinds) {
        const one = await made({ scenario, ...(scenario.startsWith('network') || scenario === 'review_missing_signals' ? { methods: ['number_verification', 'sms_otp'] } : {}) })
        await page.goto(`/${locale}/dashboard/${one.id}`)
        await expect(page.getByTestId('signal-sim_swap')).toHaveAttribute('data-state', sim)
        await expect(page.getByTestId('signal-network_number_mismatch')).toHaveAttribute('data-state', net)
        await expect(page.getByTestId('history')).toContainText(t.sentToReview)
        await expect(page.getByTestId('evidence')).toContainText(t.evidence.awaiting_review)
        await expect(decision(page).getByRole('button', { name: t.approve })).toBeEnabled()
        await checkScreen(page, locale)
      }
    })

    test('finished cases, one by one', async ({ page }) => {
      await clearQueue()
      const a = await apiSignIn(SUBJECTS.reviewerA)
      const approved = await made()
      await approve(a, approved.id)
      const rejected = await made()
      await reject(a, rejected.id)
      const closed = await made()
      await closeWaitingCases(closed.number)
      const expired = await made({ scenario: 'review_expires_quickly' })
      const short = await made({ scenario: 'verification_expires_quickly', until: 'code' })
      const verified = await made({ scenario: 'network_confirms', methods: ['number_verification', 'sms_otp'] })
      const swapped = await made({ scenario: 'sim_swap_detected' })
      const denied = await made({ scenario: 'denied' })
      const full = await made({ scenario: 'review_queue_full' })
      const sent = await made({ until: 'code' })
      const fresh = await made({ until: 'start' })
      const failed = await made({ until: 'code' })
      const code = await inbox(failed)
      for (let n = 0; n < 5; n++) {
        await request('/v1/verifications/{verification_id}/otp', 'POST', `/v1/verifications/${failed.id}/otp`,
          { Authorization: `Bearer ${tenantKey('demo-a', 'web')}`, 'TG-Session-Binding': failed.binding, 'Idempotency-Key': newKey() },
          { code: code === '000000' ? '111111' : '000000', end_user_ip: '10.1.2.3' })
      }
      await new Promise((resolve) => setTimeout(resolve, 22_000))
      await signIn(page, locale)
      const expected: [Made, string, RegExp | string, string | undefined][] = [
        [approved, t.approvedStatus, t.evidence.until, undefined],
        [rejected, t.rejectedStatus, t.evidence.rejected_by_review, undefined],
        [closed, t.closedSim, t.evidence.decision_not_allow, undefined],
        [expired, t.reviewExpired, t.evidence.decision_not_allow, undefined],
        [verified, t.verified, /./, t.noReview],
        [swapped, '', t.evidence.decision_not_allow, t.noReview],
        [denied, '', t.evidence.decision_not_allow, t.noReview],
        [full, t.queueFull, /./, t.noReview],
        [sent, t.inProgress, t.evidence.in_progress, t.noReview],
        [fresh, t.inProgress, t.evidence.in_progress, t.noReview],
        [short, '', /./, t.noReview],
        [failed, '', /./, t.noReview],
      ]
      for (const [one, heading_, evidence, history] of expected) {
        await page.goto(`/${locale}/dashboard/${one.id}`)
        await expect(page.getByTestId('decision')).toBeVisible()
        if (heading_) await expect(status(page)).toHaveText(heading_)
        if (typeof evidence === 'string') await expectEvidence(page, locale, evidence)
        else await expect(page.getByTestId('evidence')).toContainText(evidence)
        if (history) console.log(`${locale} screen, history of a case that needed no review: ${(await page.getByTestId('history').innerText()).replace(/\s+/g, ' ')}`)
        await expect(decision(page).getByRole('button')).toHaveCount(0)
        console.log(`${locale} screen: ${await status(page).innerText()} | ${(await page.getByTestId('decision').innerText()).replace(/\s+/g, ' ')} | ${(await page.getByTestId('evidence').innerText()).replace(/\s+/g, ' ')}`)
        await checkScreen(page, locale)
      }
      // History is newest first.
      await page.goto(`/${locale}/dashboard/${approved.id}`)
      const items = page.getByTestId('history').locator('li')
      await expect(items).toHaveCount(2)
      await expect(items.nth(1)).toContainText(t.sentToReview)
    })

    // FAILS at 669ed40. The contract leaves `review.history` out when no review was required
    // (openapi.yaml, `OperatorVerification.review.history`: "In the single view for every state except
    // `not_required`"), and History.tsx takes a missing list for one that could not be loaded.
    test('a case that needed no review says so, not that its history could not be loaded', async ({ page }) => {
      const one = await made({ scenario: 'network_confirms', methods: ['number_verification', 'sms_otp'] })
      await openCase(page, locale, one.id)
      await expect(page.getByTestId('history')).toContainText(t.noReview)
      await expect(page.getByTestId('history')).not.toContainText(t.historyFailed)
    })

    test('evidence valid, used and expired', async ({ page }) => {
      const one = await approvedCase()
      const issued = await issue(one)
      expect(issued.status).toBe(201)
      await openCase(page, locale, one.id)
      await expect(page.getByTestId('evidence')).toContainText(t.evidence.valid)
      expect((await consume(one, issued.body.evidence, issued.nonce)).body.valid).toBe(true)
      await page.reload()
      await expectEvidence(page, locale, t.evidence.used)
      await new Promise((resolve) => setTimeout(resolve, Math.max(0, Date.parse(issued.body.expires_at) - Date.now()) + 1500))
      await page.reload()
      await expectEvidence(page, locale, t.evidence.expired)
      await checkScreen(page, locale)
    })

    test('an unknown case', async ({ page }) => {
      await signIn(page, locale, SUBJECTS.reviewerA, `/vrf_${'0'.repeat(32)}`)
      await expect(heading(page, t.notFound)).toBeVisible()
      await checkScreen(page, locale)
    })
  })

  test.describe(`${locale}: 4 decisions`, () => {
    test.beforeEach(clearQueue)

    test('approve with gaps: only after they are acknowledged', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      await choose(page, locale, 'approve')
      await confirmButton(page, locale, 'approve').click()
      await expect(dialog(page).getByText(t.tickMissing)).toBeVisible()
      expect(await writes('/decision')).toEqual([])
      await checkScreen(page, locale)
      await confirm(page, locale, 'approve')
      await expect(page.getByTestId('notice')).toContainText(t.approved)
      await expect(status(page)).toHaveText(t.approvedStatus)
      await expect(page.getByTestId('history')).toContainText(GOOD_REASON)
      await expect(page.getByTestId('history')).toContainText(t.gapsHistory)
      await checkScreen(page, locale)
    })

    test('approve with no gaps to acknowledge', async ({ page }) => {
      const one = await made({ scenario: 'network_not_confirmed', methods: ['number_verification', 'sms_otp'] })
      await openCase(page, locale, one.id)
      await choose(page, locale, 'approve')
      await expect(dialog(page).getByRole('checkbox')).toHaveCount(0)
      await confirmButton(page, locale, 'approve').click()
      await expect(status(page)).toHaveText(t.approvedStatus)
    })

    test('reject, and the reason rules on screen', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      for (const bad of ['', 'no', 'Ticket 123456 checked', 'Mail someone@example.invalid']) {
        await reasonBox(page, locale).fill(bad)
        await decision(page).getByRole('button', { name: t.reject, exact: true }).click()
        await expect(decision(page).getByText(t.badReason)).toBeVisible()
        await expect(dialog(page)).toHaveCount(0)
      }
      expect(await writes('/decision')).toEqual([])
      await choose(page, locale, 'reject', '  工單１２３Ａ４５６已確認  ')
      await confirm(page, locale, 'reject')
      await expect(status(page)).toHaveText(t.rejectedStatus)
      await expect(page.getByTestId('history')).toContainText('工單１２３Ａ４５６已確認')
    })

    test('a number not proven has nothing to approve', async ({ page }) => {
      const one = await made({ until: 'code' })
      await openCase(page, locale, one.id)
      await expect(decision(page)).toContainText(t.unproven)
      await expect(decision(page).getByRole('button')).toHaveCount(0)
      await checkScreen(page, locale)
    })

    test('own case', async ({ page }) => {
      const one = await made({ initiator: 'staff_reviewer_a' })
      await openCase(page, locale, one.id)
      await expect(decision(page).getByText(t.ownCase)).toBeVisible()
      await expect(decision(page).getByRole('button')).toHaveCount(0)
      await checkScreen(page, locale)
    })

    test('two operators at once: one winner, the other is told who', async ({ page, browser }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      const other = await second(browser, locale, SUBJECTS.reviewerB, `/${one.id}`)
      await choose(page, locale, 'approve')
      await choose(other.page, locale, 'reject')
      await confirm(page, locale, 'approve')
      await expect(status(page)).toHaveText(t.approvedStatus)
      await confirm(other.page, locale, 'reject')
      await expect(other.page.getByTestId('notice')).toContainText(t.already('Test Reviewer A', 'approve'))
      await expect(status(other.page)).toHaveText(t.approvedStatus)
      await checkScreen(other.page, locale)
      await other.context.close()
    })

    test('closed by a SIM swap while deciding', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      await choose(page, locale, 'approve')
      await closeWaitingCases(one.number)
      await confirm(page, locale, 'approve')
      await expect(page.getByTestId('notice')).toContainText(t.notPending)
      await expect(status(page)).toHaveText(t.closedSim)
      const found = (await shownCase(page)).review.history!.find((h) => h.decision === 'closed_sim_swap')!.decided_at
      await expect(decision(page)).toContainText(await timeText(page, locale, t.closedLater, found))
      await checkScreen(page, locale)
    })

    test('ran out of time while deciding', async ({ page }) => {
      const one = await made({ scenario: 'review_expires_quickly' })
      await openCase(page, locale, one.id)
      await reasonBox(page, locale).fill(GOOD_REASON)
      await expect(status(page)).toHaveText(t.reviewExpired, { timeout: 40_000 })
      await expect(decision(page).getByRole('textbox')).toHaveCount(0)
      const closed = (await shownCase(page)).review.expires_at!
      await expect(decision(page)).toContainText(await timeText(page, locale, t.ranOutOpen, closed))
      await checkScreen(page, locale)
    })
  })

  test.describe(`${locale}: 5 block evidence`, () => {
    test('block an approved case; no second block is offered; the service refuses its evidence', async ({ page, browser }) => {
      const one = await approvedCase()
      const issued = await issue(one)
      await openCase(page, locale, one.id)
      const other = await second(browser, locale, SUBJECTS.reviewerB, `/${one.id}`)
      await openBlock(other.page, locale)
      await openBlock(page, locale)
      await checkScreen(page, locale)
      await confirmBlock(page, locale)
      await expect(page.getByTestId('blocked-tag')).toBeVisible()
      await expect(block(page)).toContainText(await timeText(page, locale, t.blocked, (await shownCase(page)).evidence.blocked_at!))
      await expect(page.getByTestId('blocked-tag')).toBeVisible()
      await expectEvidence(page, locale, t.evidence.blocked)
      await expect(block(page).getByRole('button')).toHaveCount(0)
      await checkScreen(page, locale)
      // The second reviewer's dialog was open all along.
      await confirmBlock(other.page, locale)
      await expect(other.page.getByTestId('blocked-tag')).toBeVisible()
      await expectEvidence(other.page, locale, t.evidence.blocked)
      await expect(other.page.getByTestId('history').locator('li')).toHaveCount(3)
      console.log(`${locale} screen, second block: ${(await block(other.page).innerText()).replace(/\s+/g, ' ')}`)
      expect((await consume(one, issued.body.evidence, issued.nonce)).body.reasons).toEqual(['evidence_blocked'])
      await other.context.close()
    })

    test('evidence already used: the screen says so', async ({ page }) => {
      const one = await approvedCase()
      const issued = await issue(one)
      expect((await consume(one, issued.body.evidence, issued.nonce)).body.valid).toBe(true)
      await openCase(page, locale, one.id)
      await openBlock(page, locale)
      await confirmBlock(page, locale)
      await expect(page.getByTestId('blocked-tag')).toBeVisible()
      const used = (await shownCase(page)).evidence.consumed_at!
      await expect(block(page)).toContainText(await timeText(page, locale, t.blockedUsed, used))
      await checkScreen(page, locale)
    })

    test('never approved: no block is offered', async ({ page }) => {
      const one = await made()
      const a = await apiSignIn(SUBJECTS.reviewerA)
      await reject(a, one.id)
      await openCase(page, locale, one.id)
      await expect(block(page).getByRole('button')).toHaveCount(0)
    })

    test('a sign-in too old: sign in again first, also when it ran out in the dialog', async ({ page }) => {
      const one = await approvedCase()
      await openCase(page, locale, one.id)
      await openBlock(page, locale)
      age(SUBJECTS.reviewerA, 'auth_time', 301)
      await confirmBlock(page, locale)
      await expect(page.getByText(t.lapsed)).toBeVisible()
      await expect(block(page).getByRole('button', { name: t.blockSignIn })).toBeVisible()
      await expect(page.getByTestId('evidence')).not.toContainText(anyTime(t.evidence.blocked))
      await checkScreen(page, locale)
    })
  })

  test.describe(`${locale}: 6 idempotency and lost answers`, () => {
    test.beforeEach(clearQueue)

    test('the answer to a decision is lost after it was saved', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      await choose(page, locale, 'reject')
      await service('lose', { what: 'answer', match: '/decision' })
      await confirm(page, locale, 'reject')
      await expect(page.getByTestId('notice')).toContainText(t.unknown)
      await expect(status(page)).toHaveText(t.rejectedStatus)
      await expect(page.getByTestId('history').locator('li')).toHaveCount(2)
      console.log(`${locale} screen, lost answer: ${(await page.getByTestId('notice').innerText()).replace(/\s+/g, ' ')}`)
      await checkScreen(page, locale)
    })

    test('the request is lost: the same press again carries the same key and is saved once', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      await choose(page, locale, 'reject')
      await service('lose', { what: 'request', match: '/decision' })
      await confirm(page, locale, 'reject')
      await expect(page.getByTestId('notice')).toContainText(t.unknown)
      await expect(page.getByTestId('notice')).toContainText(t.readAgain)
      if (!(await dialog(page).count())) await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(status(page)).toHaveText(t.rejectedStatus)
      const sent = await writes('/decision')
      expect(sent.map((e) => [e.status, e.lost])).toEqual([[0, 'request'], [200, undefined]])
      expect(sent[1]!.key).toBe(sent[0]!.key)
    })

    test('the request of a block is lost: again with the same key', async ({ page }) => {
      const one = await approvedCase()
      await openCase(page, locale, one.id)
      await openBlock(page, locale)
      await service('lose', { what: 'request', match: '/block-evidence' })
      await confirmBlock(page, locale)
      await expect(block(page)).toContainText(t.unknown)
      await openBlock(page, locale)
      await confirmBlock(page, locale)
      await expect(page.getByTestId('blocked-tag')).toBeVisible()
      await expect(block(page)).toContainText(await timeText(page, locale, t.blocked, (await shownCase(page)).evidence.blocked_at!))
      const sent = await writes('/block-evidence')
      expect(sent.map((e) => e.status)).toEqual([0, 200])
      expect(sent[1]!.key).toBe(sent[0]!.key)
    })

    test('the answer to a block is lost after it was saved', async ({ page }) => {
      const one = await approvedCase()
      await openCase(page, locale, one.id)
      await openBlock(page, locale)
      await service('lose', { what: 'answer', match: '/block-evidence' })
      await confirmBlock(page, locale)
      await expect(block(page)).toContainText(t.unknown)
      await expect(page.getByTestId('blocked-tag')).toBeVisible()
      await expectEvidence(page, locale, t.evidence.blocked)
      await expect(block(page).getByRole('button')).toHaveCount(0)
      await checkScreen(page, locale)
    })

    test('a double click sends one decision', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id)
      await choose(page, locale, 'reject')
      await confirmButton(page, locale, 'reject').dblclick()
      await expect(status(page)).toHaveText(t.rejectedStatus)
      expect(await writes('/decision')).toHaveLength(1)
    })
  })

  test.describe(`${locale}: 7 access`, () => {
    test.beforeEach(clearQueue)
    test.afterEach(() => {
      setDisabled(SUBJECTS.reviewerB, false)
      setRole(SUBJECTS.reviewerB, 'reviewer')
    })

    test('a viewer reads and is offered nothing', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id, SUBJECTS.viewer)
      await expect(decision(page).getByText(t.viewOnly)).toBeVisible()
      await expect(decision(page).getByRole('button')).toHaveCount(0)
      await expect(block(page).getByRole('button')).toHaveCount(0)
      await checkScreen(page, locale)
    })

    test('disabled during a session', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id, SUBJECTS.reviewerB)
      await choose(page, locale, 'reject')
      setDisabled(SUBJECTS.reviewerB, true)
      await confirm(page, locale, 'reject')
      await expect(page.getByText(t.ended)).toBeVisible()
      await expect(page.getByText(t.notSaved)).toBeVisible()
      expect(await page.content()).not.toMatch(/•••|TG-/)
      await checkScreen(page, locale)
      await button(page, t.signIn).click()
      await pick(page, SUBJECTS.reviewerB)
      await expect(page.getByText(t.noAccess)).toBeVisible()
    })

    test('role lowered during a session, then restored', async ({ page }) => {
      const one = await made()
      await openCase(page, locale, one.id, SUBJECTS.reviewerB)
      await choose(page, locale, 'reject')
      setRole(SUBJECTS.reviewerB, 'viewer')
      await confirm(page, locale, 'reject')
      await expect(page.getByTestId('notice')).toContainText(t.permissionGone)
      await expect(page.getByTestId('operator')).toContainText(t.viewer)
      await expect(decision(page).getByRole('button')).toHaveCount(0)
      await checkScreen(page, locale)
      setRole(SUBJECTS.reviewerB, 'reviewer')
      await page.reload()
      await choose(page, locale, 'reject')
      await confirm(page, locale, 'reject')
      await expect(status(page)).toHaveText(t.rejectedStatus)
    })

    test('an operator of another tenant cannot open the case', async ({ page }) => {
      const one = await made()
      await signIn(page, locale, SUBJECTS.otherReviewer, `/${one.id}`)
      await expect(heading(page, t.notFound)).toBeVisible()
      expect(await page.content()).not.toMatch(/•••|TG-/)
      await checkScreen(page, locale)
    })
  })

  test.describe(`${locale}: 8 queue full`, () => {
    test('a full queue on screen, and the case that was turned away', async ({ page }) => {
      await clearQueue()
      for (let n = 0; n < 20; n++) await made()
      const extra = await made()
      expect(extra.status).toBe('unavailable')
      await signIn(page, locale, SUBJECTS.reviewerA, '?view=waiting')
      await expect(page.getByText(t.queueIsFull)).toBeVisible()
      await checkScreen(page, locale)
      await page.goto(`/${locale}/dashboard/${extra.id}`)
      await expect(status(page)).toHaveText(t.queueFull)
      await expect(decision(page)).toContainText(t.queueWasFull)
      await expect(decision(page).getByRole('button')).toHaveCount(0)
      await checkScreen(page, locale)
      await clearQueue()
    })
  })
}

test('9: every answer the web app received matched the contract', async () => {
  expect([...new Set((await service('log')).faults)]).toEqual([])
})

test('10: the web server log holds no number, token or address', async () => {
  const path = process.env['TG_REAL_WEB_LOG']
  expect(path, 'set TG_REAL_WEB_LOG').toBeTruthy()
  const log = readFileSync(path!, 'utf8')
  expect(holdsNumber(log)).toBeUndefined()
  expect(log).not.toMatch(/tg_[0-9a-f]{12}_|Bearer |@[a-z]+\.[a-z]/i)
  // A session token or state is 43 characters of base64url.
  expect(log).not.toMatch(/(?<![A-Za-z0-9_-])[A-Za-z0-9_-]{43}(?![A-Za-z0-9_-])/)
  console.log(log.split('\n').filter((l) => l.includes('failed')).join('\n') || 'no failure lines in the web server log')
})
