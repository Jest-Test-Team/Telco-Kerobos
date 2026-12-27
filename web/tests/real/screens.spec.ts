import { randomInt } from 'node:crypto'
import { expect, test as base, type Page } from '@playwright/test'
import { LOCALES, TEXT, button, checkScreen, enter, fill, heading, inboxCode, open, wrongFor, type Locale } from '../e2e/helpers.ts'
import { closeWaitingCases, freshNumber, realService } from './settings.ts'

// Random, not counted: Playwright starts a new worker after a failure, and a counter would start over.
const address = () => `10.${randomInt(256)}.${randomInt(256)}.${randomInt(1, 255)}`

const test = base.extend({
  extraHTTPHeaders: async ({}, use) => { await use({ 'x-forwarded-for': address() }) },
})

/** Numbers that may have left a case waiting for review in the running test. */
const queued: string[] = []
test.afterEach(async () => {
  for (const number of queued.splice(0)) await closeWaitingCases(number)
})

async function begin(page: Page, locale: Locale, scenario: string, number = freshNumber()) {
  await open(page, locale)
  await fill(page, locale, scenario, number)
  await button(page, TEXT[locale].continue).click()
}
async function codeStep(page: Page, locale: Locale, scenario: string, channel: 'sms' | 'voice' = 'sms', number = freshNumber()) {
  await begin(page, locale, scenario, number)
  await button(page, TEXT[locale][channel]).click()
  await expect(heading(page, TEXT[locale].codeTitle)).toBeVisible()
}
async function review(page: Page, locale: Locale, scenario = 'manual_review', number = freshNumber()) {
  queued.push(number)
  await codeStep(page, locale, scenario, 'sms', number)
  await enter(page, locale, await inboxCode(page))
}

const W = {
  en: {
    invalid: 'Enter a valid mobile number', tooMany: /Too many attempts\. Try again (at|in) /,
    paused: /Codes are paused\. You can use one again (at|in) /, noSms: "We can't send texts right now",
    noVoice: "We can't make calls right now", unknownDelivery: 'We may not have reached your phone',
    empty: 'No simulated message arrived', incorrect: "That code isn't right", expired: 'This code has expired',
    resend: 'Send a new code', resent: 'New code sent', replaced: 'Replaced', noMore: 'No more codes can be sent',
  },
  'zh-Hant-TW': {
    invalid: '請輸入有效的手機號碼', tooMany: /嘗試次數過多，請於 .* 後再試/,
    paused: /驗證碼暫停使用，請於 .* 後再試/, noSms: '目前無法傳送簡訊',
    noVoice: '目前無法撥打電話', unknownDelivery: '可能未能送達您的手機',
    empty: '沒有收到模擬訊息', incorrect: '驗證碼不正確', expired: '驗證碼已過期',
    resend: '重新傳送驗證碼', resent: '已傳送新的驗證碼', replaced: '已由新驗證碼取代', noMore: '此次驗證無法再傳送驗證碼',
  },
}

for (const locale of LOCALES) {
  test.describe(locale, () => {
    const t = TEXT[locale]
    const w = W[locale]

    test('S1 form and a number the service calls invalid', async ({ page }) => {
      await open(page, locale)
      await checkScreen(page, locale)
      await fill(page, locale, 'network_confirms', '07700 9')
      await button(page, t.continue).click()
      await expect(page.getByText(w.invalid)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('verified by the network, and kept across a reload', async ({ page }) => {
      await begin(page, locale, 'network_confirms')
      await expect(heading(page, t.verified)).toBeVisible()
      await checkScreen(page, locale)
      await page.reload()
      await expect(heading(page, t.verified)).toBeVisible()
    })

    for (const scenario of ['network_not_confirmed', 'network_unavailable', 'unsupported_connection']) {
      test(`S3 to a verified result (${scenario})`, async ({ page }) => {
        const number = freshNumber()
        if (scenario === 'network_not_confirmed') queued.push(number)
        await begin(page, locale, scenario, number)
        await expect(heading(page, t.fallbackTitle)).toBeVisible()
        await checkScreen(page, locale)
        await button(page, t.sms).click()
        await expect(heading(page, t.codeTitle)).toBeVisible()
        await checkScreen(page, locale)
        await enter(page, locale, await inboxCode(page))
        // A reported other number is never verified by a code alone.
        await expect(heading(page, scenario === 'network_not_confirmed' ? t.reviewTitle : t.verified)).toBeVisible()
        await checkScreen(page, locale)
      })
    }

    test('a code by call', async ({ page }) => {
      await codeStep(page, locale, 'network_unavailable', 'voice')
      await checkScreen(page, locale)
      await enter(page, locale, await inboxCode(page))
      await expect(heading(page, t.verified)).toBeVisible()
    })

    for (const [scenario, channel, other, text] of [['sms_unavailable', 'sms', 'voice', 'noSms'], ['voice_unavailable', 'voice', 'sms', 'noVoice']] as const) {
      test(`${scenario}: the other way works`, async ({ page }) => {
        await begin(page, locale, scenario)
        await button(page, t[channel]).click()
        await expect(page.getByText(w[text])).toBeVisible()
        await checkScreen(page, locale)
        await button(page, t[other]).click()
        await expect(heading(page, t.codeTitle)).toBeVisible()
      })
    }

    test('delivery unknown', async ({ page }) => {
      await codeStep(page, locale, 'send_ambiguous')
      await expect(page.getByText(w.unknownDelivery)).toBeVisible()
      await expect(page.getByText(w.empty)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('wrong codes to the end, then codes are paused for that number', async ({ page, context }) => {
      const number = freshNumber()
      await codeStep(page, locale, 'network_unavailable', 'sms', number)
      const wrong = wrongFor(await inboxCode(page))
      for (let n = 0; n < 4; n++) {
        await enter(page, locale, wrong)
        await expect(page.getByText(w.incorrect)).toBeVisible()
        await expect(button(page, t.verify)).toBeEnabled()
      }
      await checkScreen(page, locale)
      await enter(page, locale, wrong)
      await expect(heading(page, t.failed)).toBeVisible()
      await checkScreen(page, locale)
      await button(page, t.startAgain).click()
      await fill(page, locale, 'network_unavailable', number)
      await button(page, t.continue).click()
      await button(page, t.sms).click()
      await expect(page.getByText(w.paused)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('an expired code, and a resend that replaces it', async ({ page }) => {
      await codeStep(page, locale, 'code_expires_quickly')
      await expect(page.getByText(w.expired)).toBeVisible({ timeout: 20_000 })
      await checkScreen(page, locale)
      await expect(button(page, w.resend)).toBeEnabled({ timeout: 70_000 })
      await button(page, w.resend).click()
      await expect(page.getByText(w.resent)).toBeVisible()
      await expect(page.locator('section[aria-labelledby="inbox-title"] li').nth(1)).toContainText(w.replaced)
      await checkScreen(page, locale)
    })

    /** Sends the second code of the verification on screen, once the 60 s wait is over. */
    async function secondSend(page: Page) {
      await expect(button(page, w.resend)).toBeEnabled({ timeout: 70_000 })
      await button(page, w.resend).click()
      await expect(page.getByText(w.resent)).toBeVisible()
    }

    test('no send is offered after the second send', async ({ page }) => {
      await codeStep(page, locale, 'network_unavailable')
      await secondSend(page)
      await expect(page.getByText(w.noMore)).toBeVisible()
      for (const name of [w.resend, t.voice]) await expect(button(page, name)).toHaveCount(0)
      await expect(button(page, t.differentNumber)).toBeEnabled()
      await checkScreen(page, locale)
      await expect(page.locator('section[aria-labelledby="inbox-title"] li')).toHaveCount(2)
      await enter(page, locale, await inboxCode(page))
      await expect(heading(page, t.verified)).toBeVisible()
    })

    // Contract, "Rate limits": a session's share of one number's sends is 2 an hour.
    test('a third send, from a second verification of the number, is refused by the hourly limit', async ({ page }) => {
      const number = freshNumber()
      await codeStep(page, locale, 'network_unavailable', 'sms', number)
      await secondSend(page)
      await button(page, t.differentNumber).click()
      await fill(page, locale, 'network_unavailable', number)
      await button(page, t.continue).click()
      const answer = page.waitForResponse((r) => r.url().endsWith('/api/verification/code'))
      await button(page, t.sms).click()
      const third = await answer
      expect(third.status()).toBe(429)
      expect(await third.json()).toMatchObject({ problem: { code: 'rate_limited', limit_scope: 'source' } })
      await expect(page.getByText(w.tooMany)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('the verification runs out of time', async ({ page }) => {
      await codeStep(page, locale, 'verification_expires_quickly')
      await expect(heading(page, t.timeout)).toBeVisible({ timeout: 40_000 })
      await checkScreen(page, locale)
    })

    // Contract, "Rate limits": 10 starts in 10 minutes from one address.
    test('too many starts from one address', async ({ page }) => {
      await open(page, locale)
      for (let n = 0; n < 11; n++) {
        await fill(page, locale, 'network_confirms', freshNumber())
        await button(page, t.continue).click()
        if (n === 10) break
        await expect(heading(page, t.verified)).toBeVisible()
        await button(page, t.done).click()
        await expect(heading(page, t.formTitle)).toBeVisible()
      }
      await expect(page.getByText(w.tooMany)).toBeVisible()
      await checkScreen(page, locale)
    })

    for (const scenario of ['manual_review', 'review_missing_signals', 'sim_swap_unavailable', 'sim_swap_insufficient_history']) {
      test(`waiting for review (${scenario})`, async ({ page }) => {
        await review(page, locale, scenario)
        await expect(heading(page, t.reviewTitle)).toBeVisible()
        await expect(page.locator('main')).not.toContainText(/SIM|swap|換卡/i)
        await checkScreen(page, locale)
        await button(page, t.checkAgain).click()
        await expect(heading(page, t.reviewTitle)).toBeVisible()
      })
    }

    test('review ran out of time', async ({ page }) => {
      await review(page, locale, 'review_expires_quickly')
      await expect(heading(page, t.reviewTitle)).toBeVisible()
      await expect(heading(page, t.reviewTimeout)).toBeVisible({ timeout: 40_000 })
      await checkScreen(page, locale)
    })

    test('a later SIM swap detection closes the waiting case with the neutral refusal', async ({ page, browser }) => {
      const number = freshNumber()
      await review(page, locale, 'manual_review', number)
      await expect(heading(page, t.reviewTitle)).toBeVisible()
      const other = await browser.newContext({ extraHTTPHeaders: { 'x-forwarded-for': address() } })
      const second = await other.newPage()
      await second.goto(`${new URL(page.url()).origin}/${locale}/verify`)
      await fill(second, locale, 'sim_swap_detected', number)
      await button(second, t.continue).click()
      await expect(heading(second, t.denied)).toBeVisible()
      await checkScreen(second, locale)
      await other.close()
      await button(page, t.checkAgain).click()
      await expect(heading(page, t.denied)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('the fifth waiting case of one session is not queued', async ({ page }) => {
      for (let n = 1; n <= 5; n++) {
        await review(page, locale)
        await expect(heading(page, n < 5 ? t.reviewTitle : t.unavailable)).toBeVisible()
        if (n < 5) {
          // What "start again" does: forget this one and keep the session, as the share is per session.
          await page.evaluate(() => fetch('/api/verification', { method: 'DELETE' }))
        }
      }
      await checkScreen(page, locale)
    })

    test('denied by policy', async ({ page }) => {
      await begin(page, locale, 'denied')
      await expect(heading(page, t.denied)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('SIM swap found at the start: denied, with no reason', async ({ page }) => {
      await begin(page, locale, 'sim_swap_detected')
      await expect(heading(page, t.denied)).toBeVisible()
      await expect(page.locator('main')).not.toContainText(/SIM|swap|換卡/i)
      await checkScreen(page, locale)
    })

    test('session ended, and another session’s verification is not found', async ({ page, context, browser }) => {
      await codeStep(page, locale, 'network_unavailable')
      const held = (await context.cookies()).find((c) => c.name === 'tg_vrf')!
      const other = await browser.newContext()
      const thief = await other.newPage()
      const origin = new URL(page.url()).origin
      await thief.goto(`${origin}/${locale}/verify`)
      await expect(heading(thief, t.formTitle)).toBeVisible()
      await other.addCookies([held])
      expect(await thief.evaluate(async () => (await fetch('/api/verification/inbox')).text())).toBe('{"state":"not_found"}')
      await other.addCookies([held])
      await thief.reload()
      await expect(heading(thief, t.notFound)).toBeVisible()
      await checkScreen(thief, locale)
      await other.close()
      await context.clearCookies({ name: 'tg_session' })
      await page.reload()
      await expect(heading(page, t.sessionEnded)).toBeVisible()
      await checkScreen(page, locale)
    })
  })
}

test('nothing secret reaches the browser from the real service', async ({ page }) => {
  const { key } = realService()
  const received: string[] = []
  page.on('response', async (response) => {
    if (response.url().includes('/api/')) received.push(await response.text().catch(() => ''))
  })
  const number = freshNumber()
  await review(page, 'en', 'sim_swap_unavailable', number)
  await expect(heading(page, TEXT.en.reviewTitle)).toBeVisible()
  await page.waitForLoadState('networkidle')
  const text = received.join('\n')
  expect(text).toContain('phone_masked')
  expect(text).not.toContain(key)
  expect(text).not.toContain(number.replace(/\D/g, '').slice(1))
  expect(text).not.toMatch(/signals|decision|sim_swap|verification_id|vrf_/)
})
