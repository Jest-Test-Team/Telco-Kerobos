/** What must never reach the browser, keyboard use, language, and configuration. */
import { expect, type Page } from '@playwright/test'
import { APP, FAKE_KEY } from '../fake/settings.ts'
import {
  FULL_NUMBER, LOCALES, NUMBER, RISK_WORDS, TEXT, button, checkScreen, control, enter, fill, heading, inboxCode, messages,
  open, start, test, toCode, toReview,
} from './helpers.ts'

/** Everything the browser is given or keeps, gathered while `run` happens. */
async function capture(page: Page, run: () => Promise<void>) {
  const received: string[] = []
  // Built files are fixed at build time and hold the form's example number and the demo's scenario
  // names, so they are searched for the key only.
  const assets: string[] = []
  const urls: string[] = []
  const console_: string[] = []
  page.on('request', (request) => urls.push(request.url()))
  page.on('console', (message) => console_.push(message.text()))
  page.on('response', async (response) => {
    // Cookies are HTTP-only (checked below), so page script never sees what they hold.
    const { 'set-cookie': _cookies, ...visible } = await response.allHeaders().catch(() => ({}) as Record<string, string>)
    const headers = JSON.stringify(visible)
    const bucket = response.url().includes('/_next/static/') ? assets : received
    bucket.push(headers, await response.text().catch(() => ''))
  })
  await run()
  const stored = await page.evaluate(async () =>
    JSON.stringify([{ ...localStorage }, { ...sessionStorage }, document.cookie, await indexedDB.databases(), await caches.keys()]))
  const cookies = JSON.stringify(await page.context().cookies())
  await page.waitForLoadState('networkidle')
  return { assets: assets.join('\n'), received: received.join('\n'), urls: urls.join('\n'), console: console_.join('\n'), stored, cookies, html: await page.content() }
}

test('the API key, the full number and risk signals never reach the browser', async ({ page }) => {
  // A service that answers with more than the contract allows.
  const extra = {
    signals: { sim_swap: { state: 'detected' } }, decision_reasons: ['sim_swap_detected'],
    review: { state: 'pending' }, phone_number: '+447700900123',
  }
  for (const operation of ['start', 'code', 'otp', 'view']) await control('fault', { operation, merge: extra, times: 20 })
  const seen = await capture(page, async () => {
    await toReview(page, 'en')
    await button(page, TEXT.en.checkAgain).click()
    await page.reload()
    await expect(heading(page, TEXT.en.reviewTitle)).toBeVisible()
  })
  expect(seen.received).toContain('phone_masked') // the capture did see our server's answers
  expect(seen.assets.length).toBeGreaterThan(0)
  for (const [name, text] of Object.entries(seen)) {
    expect(text, name).not.toContain(FAKE_KEY)
    if (name !== 'assets') expect(text, name).not.toMatch(FULL_NUMBER)
  }
  expect(seen.received).not.toMatch(/"signals"|"decision|sim_swap_detected|"review"\s*:\s*\{"state|verification_id|vrf_/)
  expect(seen.urls + seen.stored + seen.console).not.toMatch(RISK_WORDS)

  // The number went to the service once, with the key, from our server.
  const log = await control('log')
  expect(log.filter((r: any) => JSON.stringify(r).match(FULL_NUMBER))).toHaveLength(1)
})

test('the number is not put in the address, storage or logs while it is typed and sent', async ({ page }) => {
  const seen = await capture(page, async () => {
    await start(page, 'en', 'network_unavailable')
    await expect(heading(page, TEXT.en.fallbackTitle)).toBeVisible()
  })
  expect(seen.urls + seen.stored + seen.cookies + seen.console + seen.received).not.toMatch(FULL_NUMBER)
})

test('cookies are HTTP-only, secure and same-site', async ({ page, context }) => {
  await start(page, 'en', 'network_confirms')
  await expect(heading(page, TEXT.en.verified)).toBeVisible()
  const cookies = (await context.cookies()).filter((c) => c.name.startsWith('tg_'))
  expect(cookies.map((c) => c.name).sort()).toEqual(['tg_session', 'tg_vrf'])
  for (const cookie of cookies) expect(cookie).toMatchObject({ httpOnly: true, secure: true, sameSite: 'Strict' })
})

test('the inbox is refused to another browser session, before it is asked', async ({ page, browser }) => {
  await toCode(page, 'en', 'network_unavailable')
  await inboxCode(page)
  const stolen = (await page.context().cookies()).find((c) => c.name === 'tg_vrf')!
  const other = await browser.newContext()
  const thief = await other.newPage()
  await open(thief, 'en')
  await other.addCookies([stolen])
  const inboxCalls = async () => (await control('log')).filter((r: any) => r.operation === 'inbox').length
  const before = await inboxCalls()
  const answer = await thief.evaluate(async () => (await fetch('/api/verification/inbox')).text())
  expect(answer).toBe('{"state":"not_found"}')
  expect(await inboxCalls()).toBe(before)
  // And with no session at all.
  const bare = await (await browser.newContext()).newPage()
  await bare.goto('/en/verify')
  expect(await bare.evaluate(async () => (await fetch('/api/verification/inbox')).text())).toBe('{"state":"not_found"}')
  await other.close()
})

test('requests from another origin are refused', async ({ request }) => {
  for (const origin of ['https://elsewhere.example', undefined]) {
    const response = await request.post('/api/verification', { headers: origin ? { origin } : {}, data: {} })
    expect(response.status()).toBe(403)
  }
  expect(await control('log')).toEqual([])
})

test('a service that is not in mock mode is refused', async ({ page }) => {
  await control('fault', { operation: 'start', merge: { provider_mode: 'production' } })
  await start(page, 'en', 'network_confirms')
  await expect(page.getByText("We couldn't start the check. Try again")).toBeVisible()
})

for (const locale of LOCALES) {
  test(`${locale}: a configured service that is down shows the error, never the stand-in`, async ({ page }) => {
    await page.goto(`http://127.0.0.1:${APP.down}/${locale}/verify`)
    await fill(page, locale, 'network_confirms')
    await button(page, TEXT[locale].continue).click()
    await expect(page.getByText(messages(locale).form.startFailed)).toBeVisible()
    await expect(heading(page, TEXT[locale].verified)).toHaveCount(0)
    await checkScreen(page, locale)
  })

  test(`${locale}: the built-in stand-in runs a whole code verification`, async ({ page }) => {
    await page.goto(`http://127.0.0.1:${APP.standin}/${locale}/verify`)
    await fill(page, locale, 'network_unavailable')
    await button(page, TEXT[locale].continue).click()
    await button(page, TEXT[locale].sms).click()
    await enter(page, locale, await inboxCode(page))
    await expect(heading(page, TEXT[locale].verified)).toBeVisible()
    await checkScreen(page, locale)
    expect(await control('log')).toEqual([])
  })

  test(`${locale}: keyboard only, from number to result`, async ({ page }) => {
    const t = TEXT[locale]
    await open(page, locale)
    const tabTo = async (target: ReturnType<Page['locator']>) => {
      for (let i = 0; i < 25; i++) {
        if (await target.evaluate((node) => node === document.activeElement)) return
        await page.keyboard.press('Tab')
      }
      throw new Error('not reachable with Tab')
    }
    await tabTo(page.getByLabel(t.phone, { exact: true }))
    await page.keyboard.type(NUMBER)
    await tabTo(page.getByLabel(t.scenario))
    await page.getByLabel(t.scenario).selectOption('network_unavailable')
    await page.getByLabel(t.phone, { exact: true }).focus()
    await page.keyboard.press('Enter')
    await expect(heading(page, t.fallbackTitle)).toBeFocused()
    await tabTo(button(page, t.sms))
    await page.keyboard.press('Enter')
    await expect(heading(page, t.codeTitle)).toBeFocused()
    const code = await inboxCode(page)
    await tabTo(page.getByLabel(t.codeLabel))
    await page.keyboard.type(code)
    await page.keyboard.press('Enter')
    await expect(heading(page, t.verified)).toBeFocused()
    await tabTo(button(page, t.done))
    await page.keyboard.press('Space')
    await expect(heading(page, t.formTitle)).toBeVisible()
  })

  test(`${locale}: fits a 320px screen with large enough targets`, async ({ page }) => {
    await page.setViewportSize({ width: 320, height: 640 })
    const fits = async () => {
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(320)
      for (const control_ of await page.locator('button:visible, input:visible, select:visible').all()) {
        expect((await control_.boundingBox())!.height).toBeGreaterThanOrEqual(43.5)
      }
    }
    await open(page, locale)
    await fits()
    await fill(page, locale, 'network_unavailable')
    await button(page, TEXT[locale].continue).click()
    await expect(heading(page, TEXT[locale].fallbackTitle)).toBeVisible()
    await fits()
    await button(page, TEXT[locale].sms).click()
    await inboxCode(page)
    await fits()
  })
}

test('switching language keeps the step and what was typed', async ({ page }) => {
  await open(page, 'en')
  await page.getByLabel(TEXT.en.phone, { exact: true }).fill(NUMBER)
  await button(page, '中文').click()
  await expect(heading(page, TEXT['zh-Hant-TW'].formTitle)).toBeVisible()
  await expect(page.getByLabel(TEXT['zh-Hant-TW'].phone, { exact: true })).toHaveValue(NUMBER)
  await expect(page).toHaveURL(/\/zh-Hant-TW\/verify$/)
  await checkScreen(page, 'zh-Hant-TW')

  await page.getByLabel(TEXT['zh-Hant-TW'].scenario).selectOption('network_unavailable')
  await button(page, TEXT['zh-Hant-TW'].continue).click()
  await button(page, TEXT['zh-Hant-TW'].sms).click()
  await page.getByLabel(TEXT['zh-Hant-TW'].codeLabel).fill('12')
  await button(page, 'EN').click()
  await expect(heading(page, TEXT.en.codeTitle)).toBeVisible()
  await expect(page.getByLabel(TEXT.en.codeLabel)).toHaveValue('12')
  await expect(page).toHaveURL(/\/en\/verify$/)
  await checkScreen(page, 'en')
  await button(page, 'Call me with a code').click()
  await expect.poll(async () => (await control('log')).filter((r: any) => r.operation === 'code').at(-1)?.body.locale).toBe('en')
})

for (const [browserLocale, path] of [['zh-TW', 'zh-Hant-TW'], ['en-GB', 'en'], ['fr-FR', 'en']] as const) {
  test(`first visit follows the browser language (${browserLocale})`, async ({ browser }) => {
    const context = await browser.newContext({ locale: browserLocale })
    const page = await context.newPage()
    await page.goto('/')
    await expect(page).toHaveURL(new RegExp(`/${path}/verify$`))
    await context.close()
  })
}

test('reduced motion stops the spinner', async ({ page }) => {
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await control('fault', { operation: 'start', delayMs: 2000 })
  await start(page, 'en', 'network_confirms')
  await expect(page.locator('main span.rounded-full')).toHaveCSS('animation-name', 'none')
})
