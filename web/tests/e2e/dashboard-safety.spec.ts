/** "Must hold": what never reaches the operator, what the server refuses, keyboard, narrow screens, setup. */
import type { Page } from '@playwright/test'
import { APP, FAKE_KEY } from '../fake/settings.ts'
import {
  ANY_FULL_NUMBER, GOOD_REASON, LOCALES, TEXT, button, choose, confirm, decision, dialog, expect, heading, openCase,
  reasonBox, screen, signIn, test,
} from './dashboard-helpers.ts'

const PLANT = '+44 7700 900123'

/** Everything the browser is given or keeps while `run` happens. */
async function capture(page: Page, run: () => Promise<void>) {
  const received: string[] = []
  const urls: string[] = []
  const console_: string[] = []
  const tokens: string[] = []
  page.on('request', (request) => urls.push(request.url()))
  page.on('console', (message) => console_.push(message.text()))
  page.on('response', async (response) => {
    const headers = await response.allHeaders().catch(() => ({}) as Record<string, string>)
    const { 'set-cookie': cookie, ...visible } = headers
    const token = /tg_operator=([^;\n]+)/.exec(cookie ?? '')?.[1]
    if (token) tokens.push(token)
    if (!response.url().includes('/_next/static/')) received.push(JSON.stringify(visible), await response.text().catch(() => ''))
  })
  await run()
  await page.waitForLoadState('networkidle')
  const stored = await page.evaluate(async () =>
    JSON.stringify([{ ...localStorage }, { ...sessionStorage }, document.cookie, await indexedDB.databases(), await caches.keys()]))
  return { received: received.join('\n'), urls: urls.join('\n'), console: console_.join('\n'), stored, html: await page.content(), tokens }
}

for (const locale of LOCALES) {
  const t = TEXT[locale]

  test(`${locale}: a full number planted in a service answer never reaches the operator`, async ({ page, service }) => {
    const ids = await service.seed('approved', 'waiting')
    await service.control('history', { id: ids[0], change: { reason: `Rang ${PLANT} to check` } })
    const extra = { phone_number: '+447700900123', signals_raw: PLANT, initiator_ref: PLANT }
    await service.control('fault', { operation: 'list', merge: { extra }, times: 9 })
    await service.control('fault', { operation: 'case', merge: extra, times: 9 })
    const seen = await capture(page, async () => {
      await signIn(page, locale)
      await expect(page.getByRole('table')).toBeVisible()
      await page.goto(`/${locale}/dashboard/${ids[0]}`)
      await expect(page.getByTestId('history')).toContainText(t.reasonHidden)
      await screen(page, locale)
      await page.goto(`/${locale}/dashboard/${ids[1]}`)
      await expect(decision(page)).toBeVisible()
    })
    expect(seen.received).toContain('phone_masked')
    for (const name of ['received', 'urls', 'console', 'stored', 'html'] as const) expect(seen[name], name).not.toMatch(ANY_FULL_NUMBER)
  })

  for (const [field, merge] of [
    ['the masked number', { phone_masked: '+447700900123' }],
    ['the support reference', { support_reference: '447700900123' }],
    ['the audience', { audience: '447700900123' }],
    ['an unknown status', { status: '+447700900123' }],
  ] as const) {
    test(`${locale}: a full number in place of ${field} is refused outright`, async ({ page, service }) => {
      await service.control('fault', { operation: 'case', merge })
      const [id] = await service.seed('waiting')
      const seen = await capture(page, async () => {
        await signIn(page, locale, 'reviewer_a', `/${id}`)
        await expect(page.getByText(t.loadFailed)).toBeVisible()
      })
      for (const name of ['received', 'html'] as const) expect(seen[name], name).not.toMatch(/447700900123/)
    })
  }

  test(`${locale}: reasons are plain text`, async ({ page, service }) => {
    const [id] = await service.seed('approved')
    const markup = '<img src=x onerror="console.log(1)"><b>bold</b>'
    await service.control('history', { id, change: { reason: markup } })
    await signIn(page, locale, 'reviewer_a', `/${id}`)
    await expect(page.getByTestId('history-reason')).toHaveText(`“${markup}”`)
    await expect(page.getByTestId('history').locator('img, b')).toHaveCount(0)
  })

  test(`${locale}: the token stays on the server; the key and the token never meet`, async ({ page, service }) => {
    const seen = await capture(page, async () => {
      await openCase(page, locale, service, 'waiting')
      await choose(page, locale, 'approve')
      await confirm(page, locale, 'approve')
      await expect(page.getByTestId('notice')).toContainText(t.approved)
    })
    const cookie = (await page.context().cookies()).find((c) => c.name === '__Host-tg_operator')!
    expect(cookie).toMatchObject({ httpOnly: true, secure: true, sameSite: 'Strict', path: '/' })
    expect(seen.received + seen.html + seen.stored + seen.urls + seen.console).not.toContain(cookie.value)
    expect(seen.received + seen.html).not.toContain(FAKE_KEY)
    // Nothing in storage. The one cookie script can see is the chosen language.
    expect(seen.stored.replace(/NEXT_LOCALE=(en|zh-Hant-TW)/, '')).toBe(JSON.stringify([{}, {}, '', [], []]))
    expect(seen.urls).not.toContain(GOOD_REASON)

    const log = await service.log()
    const operator = log.filter((r) => r.path.startsWith('/v1/operator/'))
    expect(operator.length).toBeGreaterThan(3)
    expect(JSON.stringify(operator)).not.toContain(FAKE_KEY)
    const write = operator.find((r) => r.operation === 'decision')!
    expect(write.headers['Authorization']).toBe(`Bearer ${cookie.value}`)
    expect(write.headers['TG-CSRF-Token']).toBeTruthy()
    expect(write.headers['Idempotency-Key']).toMatch(/^[A-Za-z0-9_-]{16,128}$/)

    // The person's verification screens use the key, and never the operator's session.
    await page.goto(`/${locale}/verify`)
    await page.locator('select').last().selectOption('network_confirms')
    await page.locator('input[autocomplete="tel"]').fill('07700 900123')
    await page.locator('form button[type="submit"]').click()
    await expect.poll(async () => (await service.log()).some((r) => r.path === '/v1/verifications')).toBe(true)
    const tenant = (await service.log()).filter((r) => !r.path.startsWith('/v1/operator/'))
    expect(JSON.stringify(tenant)).not.toContain(cookie.value)
  })

  test(`${locale}: direct requests that skip the screens are refused by the server`, async ({ page, request, service }) => {
    const [waiting, unproven, other] = await service.seed('waiting', 'unproven', 'other_tenant')
    const direct = (path: string, init: { method?: string; headers?: Record<string, string>; body?: unknown } = {}) =>
      page.evaluate(async ({ path, init }) => {
        const response = await fetch(`/api/operator/${path}`, {
          method: init.method, headers: init.headers, body: init.body === undefined ? undefined : JSON.stringify(init.body),
        })
        return { status: response.status, body: await response.json() }
      }, { path, init })
    const approval = { decision: 'approve', reason: GOOD_REASON, review_version: 1, acknowledged_gaps: ['sim_swap'], press_id: 'p'.repeat(32) }
    const post = (path: string, csrf: string | undefined, body: unknown = approval) =>
      direct(path, { method: 'POST', body, headers: { 'Content-Type': 'application/json', ...(csrf ? { 'TG-CSRF-Token': csrf } : {}) } })
    const csrfOf = async () => (await direct('session')).body.data.csrf_token as string

    // Signed out, and with a tenant key in place of a session.
    await page.goto(`/${locale}/dashboard`)
    expect((await direct('verifications', { headers: { Authorization: `Bearer ${FAKE_KEY}` } })).status).toBe(401)
    expect((await post(`verifications/${waiting}/decision`, 'x')).status).toBe(401)

    // A view-only operator.
    await signIn(page, locale, 'viewer')
    let csrf = await csrfOf()
    expect((await post(`verifications/${waiting}/decision`, csrf)).body.problem.code).toBe('forbidden')
    expect((await post(`verifications/${waiting}/block-evidence`, csrf, { reason: GOOD_REASON, press_id: 'b'.repeat(32) })).body.problem.code).toBe('forbidden')

    await button(page, t.signOut).click()
    await signIn(page, locale, 'reviewer_a')
    csrf = await csrfOf()
    // No CSRF token, a wrong one, and a request from elsewhere.
    for (const value of [undefined, 'wrong']) {
      expect((await post(`verifications/${waiting}/decision`, value)).body.problem.code).toBe('csrf_failed')
    }
    const cookie = (await page.context().cookies()).find((c) => c.name === '__Host-tg_operator')!
    for (const origin of ['https://elsewhere.example', undefined]) {
      const response = await request.post(`/api/operator/verifications/${waiting}/decision`, {
        headers: { cookie: `${cookie.name}=${cookie.value}`, 'TG-CSRF-Token': csrf, ...(origin ? { origin } : {}) },
        data: approval,
      })
      expect(response.status()).toBe(403)
    }
    // A number that was never proven, and another tenant's case.
    expect((await post(`verifications/${unproven}/decision`, csrf)).body.problem.code).toBe('possession_not_proven')
    expect((await direct(`verifications/${other}`)).status).toBe(404)
    expect((await post(`verifications/${other}/decision`, csrf)).status).toBe(404)
    // Naming an operator in the request changes nothing: it is not passed on.
    const named = await post(`verifications/${waiting}/decision`, csrf, { ...approval, decision: 'reject', acknowledged_gaps: undefined, operator_id: `opr_${'b'.repeat(32)}`, actor: 'Test Reviewer B' })
    expect(named.status).toBe(200)
    expect(named.body.data.review.history[0].actor.display_name).toBe('Test Reviewer A')

    const records = await service.control<{ id: string; status: string }[]>('records')
    expect(records.find((r) => r.id === unproven)!.status).toBe('denied')
    expect(records.find((r) => r.id === other)!.status).toBe('manual_review')
    expect(records.find((r) => r.id === waiting)!.status).toBe('denied')
  })

  test(`${locale}: a waiting case the service never proved has no approve action, whatever it lists`, async ({ page, service }) => {
    const [id] = await service.seed('waiting')
    await service.control('fault', { operation: 'case', merge: { possession: 'not_verified' }, times: 9 })
    await signIn(page, locale, 'reviewer_a', `/${id}`)
    await expect(decision(page)).toContainText(t.unproven)
    await expect(decision(page).getByRole('button', { name: t.approve })).toHaveCount(0)
    await screen(page, locale)
  })

  test(`${locale}: a configured service that answers 501 shows an error, never the stand-in`, async ({ page, service }) => {
    for (const operation of ['list', 'case']) await service.control('fault', { operation, reply: { status: 501, body: null }, times: 9 })
    const [id] = await service.seed('waiting')
    await signIn(page, locale)
    await expect(page.getByText(t.listFailed)).toBeVisible()
    await expect(page.getByText(t.notImplemented)).toBeVisible()
    await expect(page.getByRole('table')).toHaveCount(0)
    await screen(page, locale)
    await page.goto(`/${locale}/dashboard/${id}`)
    await expect(page.getByText(t.notImplemented)).toBeVisible()
    await screen(page, locale)
  })

  test(`${locale}: the simulated sign-in does not exist when a real service is configured`, async ({ page, request }) => {
    for (const base of ['', `http://127.0.0.1:${APP.down}`]) {
      for (const method of ['get', 'post'] as const) {
        const response = await request[method](`${base}/api/standin/idp?state=x&choice=reviewer_a`)
        expect(response.status()).toBe(404)
      }
    }
    await page.goto(`http://127.0.0.1:${APP.down}/${locale}/dashboard`)
    await button(page, t.signIn).click()
    await expect(page.getByText(t.unavailable)).toBeVisible()
    await screen(page, locale)
  })

  test(`${locale}: the built-in stand-in: a person waits, an operator approves, the person sees it`, async ({ page, browser }) => {
    const base = `http://127.0.0.1:${APP.standin}`
    await page.goto(`${base}/${locale}/verify`)
    await page.locator('input[autocomplete="tel"]').fill('07700 900123')
    await page.locator('select').last().selectOption('manual_review')
    await page.locator('form button[type="submit"]').click()
    await page.locator('main button.btn-primary').first().click()
    const code = (await page.locator('section[aria-labelledby="inbox-title"] li .font-mono').first().innerText()).match(/\d{6}/)![0]
    await page.locator('input[autocomplete="one-time-code"]').fill(code)
    await page.locator('input[autocomplete="one-time-code"]').press('Enter')
    await expect(page.getByTestId('last-checked')).toBeVisible()

    const context = await browser.newContext({ baseURL: base })
    const operator = await context.newPage()
    await signIn(operator, locale, 'reviewer_a', '?view=waiting')
    await operator.getByRole('row').filter({ hasText: '123' }).getByRole('link').click()
    await choose(operator, locale, 'approve')
    await confirm(operator, locale, 'approve')
    await expect(operator.getByTestId('notice')).toContainText(t.approved)
    await screen(operator, locale)
    await context.close()

    await page.locator('main button.btn-primary').first().click()
    await expect(page.getByRole('heading', { level: 1 })).toContainText(locale === 'en' ? 'Review complete' : '審核完成')
  })

  test(`${locale}: keyboard only, from sign-in to a saved decision`, async ({ page, service }) => {
    const [id] = await service.seed('waiting')
    const tabTo = async (target: ReturnType<Page['locator']>) => {
      for (let i = 0; i < 60; i++) {
        if (await target.evaluate((node) => node === document.activeElement)) return
        await page.keyboard.press('Tab')
      }
      throw new Error('not reachable with Tab')
    }
    await page.goto(`/${locale}/dashboard`)
    await tabTo(button(page, t.signIn))
    await page.keyboard.press('Enter')
    await tabTo(page.locator('button[value="reviewer_a"]'))
    await page.keyboard.press('Enter')
    const row = page.getByRole('table').getByRole('link')
    await expect(row).toBeVisible()
    await tabTo(row)
    await page.keyboard.press('Enter')
    await expect(page).toHaveURL(new RegExp(id!))
    await expect(page.getByRole('heading', { level: 1 })).toBeFocused()
    await tabTo(reasonBox(page, locale))
    await page.keyboard.type(GOOD_REASON)
    await tabTo(decision(page).getByRole('button', { name: t.approve }))
    await page.keyboard.press('Enter')
    await expect(dialog(page).getByRole('heading')).toBeFocused()
    await tabTo(dialog(page).getByRole('checkbox'))
    await page.keyboard.press('Space')
    await tabTo(dialog(page).getByRole('button', { name: t.confirmApprove, exact: true }))
    await page.keyboard.press('Enter')
    await expect(page.getByTestId('notice')).toContainText(t.approved)
  })

  test(`${locale}: fits a 320px screen with large enough targets`, async ({ page, service }) => {
    await page.setViewportSize({ width: 320, height: 640 })
    const fits = async () => {
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(320)
      for (const control of await page.locator('button:visible, select:visible, textarea:visible, main a:visible').all()) {
        expect((await control.boundingBox())!.height).toBeGreaterThanOrEqual(43.5)
      }
    }
    const [, id] = await service.seed('verified_consumed', 'waiting_gaps', 'approved_issued')
    await page.goto(`/${locale}/dashboard`)
    await expect(button(page, t.signIn)).toBeVisible()
    await fits()
    await signIn(page, locale)
    await expect(page.getByRole('table')).toBeVisible()
    await expect(page.locator('td').first()).toHaveAttribute('data-label', /.+/)
    await fits()
    await screen(page, locale)
    await page.goto(`/${locale}/dashboard?view=waiting`)
    await expect(page.getByRole('table')).toBeVisible()
    await fits()
    await screen(page, locale)
    await page.goto(`/${locale}/dashboard/${id}`)
    await expect(decision(page)).toBeVisible()
    await fits()
    await screen(page, locale)
    await choose(page, locale, 'approve')
    await fits()
    await screen(page, locale)
  })
}

test('switching language keeps the page, the view and what was typed', async ({ page, service }) => {
  await openCase(page, 'en', service, 'waiting')
  await reasonBox(page, 'en').fill(GOOD_REASON)
  await button(page, '中文').click()
  await expect(reasonBox(page, 'zh-Hant-TW')).toHaveValue(GOOD_REASON)
  await screen(page, 'zh-Hant-TW')
  await page.getByRole('link', { name: '驗證案件' }).click()
  await expect(page).toHaveURL(/\/zh-Hant-TW\/dashboard$/)
  await page.goto('/en/dashboard?view=waiting')
  await button(page, '中文').click()
  await expect(page).toHaveURL(/\/zh-Hant-TW\/dashboard\?view=waiting$/)
  await expect(page).toHaveTitle('(1) TelcoGuard 儀表板')
  await expect(heading(page, TEXT['zh-Hant-TW'].list)).toBeVisible()
})

test('returning addresses are limited to the dashboard', async ({ page }) => {
  await page.goto('/en/dashboard')
  for (const return_to of ['https://elsewhere.example/', '//elsewhere.example', '/en/verify', '/en/dashboard?next=x']) {
    const status = await page.evaluate(async (return_to) =>
      (await fetch('/api/operator/sign-in', { method: 'POST', body: JSON.stringify({ return_to }) })).status, return_to)
    expect(status, return_to).toBe(400)
  }
})
