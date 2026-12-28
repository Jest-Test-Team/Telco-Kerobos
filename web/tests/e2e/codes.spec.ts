/** S3, S4 and the simulated inbox. */
import { expect } from '@playwright/test'
import {
  LOCALES, TEXT, button, checkScreen, control, enter, heading, inboxCode, open, problemReply, shownView, start, test, timeText, toCode, wrongFor,
} from './helpers.ts'

const W = {
  en: {
    sending: 'Sending…', noSms: "We can't send texts right now", noVoice: "We can't make calls right now",
    wrong: 'Something went wrong. Try again', cantSend: "We can't send a code right now. Try again later", sentTo: 'Sent to', calling: "We're calling", expiresIn: /Code expires in \d:\d\d/,
    verificationEnds: /This verification ends in \d:\d\d/, resendWait: /Send a new code \(available in 0:\d\d\)/,
    resend: 'Send a new code', recall: 'Call me again', unknownDelivery: 'We may not have reached your phone',
    text: 'Text message', call: 'Phone call', replaced: 'Replaced', empty: 'No simulated message arrived',
    inboxFailed: "Couldn't load the simulated messages", refresh: 'Refresh', inbox: 'Demo: simulated messages (nothing was really sent)',
    incomplete: 'Enter all 6 digits', checkingCode: 'Checking…', incorrect: "That code isn't right. Up to 4 attempts left",
    one: "That code isn't right. Up to 1 attempt left", expired: 'This code has expired',
    unknown: "We couldn't tell if that code was accepted", resent: 'New code sent. The earlier code no longer works',
    unknownDeliveryNoMore: 'We may not have reached your phone. If the code arrives, you can still enter it',
    unknownNoMore: "We couldn't tell if that code was accepted. Try it again", askAgain: /ask for a new/,
    submitFailed: "We couldn't check your code. Try again", cantResend: "We can't send a new code right now",
    noMore: 'No more codes can be sent', paused: 'Codes are paused. You can use one again at {time}',
    wait: /We can't send another code to this number yet\. Try again in 0:\d\d/, pausedSoon: /Codes are paused\. You can use one again in 0:\d\d/,
    ip: 'Too many attempts. Try again at {time}', maskedSpoken: 'number ending 1 2 3',
  },
  'zh-Hant-TW': {
    sending: '傳送中…', noSms: '目前無法傳送簡訊', noVoice: '目前無法撥打電話',
    wrong: '發生錯誤，請重試', cantSend: '目前無法傳送驗證碼，請稍後再試', sentTo: '已傳送至', calling: '我們正在撥打', expiresIn: /驗證碼將於 \d:\d\d 後過期/,
    verificationEnds: /此驗證流程將於 \d:\d\d 後結束/, resendWait: /重新傳送驗證碼（0:\d\d 後可用）/,
    resend: '重新傳送驗證碼', recall: '重新來電', unknownDelivery: '可能未能送達您的手機',
    text: '簡訊', call: '語音來電', replaced: '已由新驗證碼取代', empty: '沒有收到模擬訊息',
    inboxFailed: '無法載入模擬訊息', refresh: '重新整理', inbox: '示範：模擬訊息（並未實際傳送）',
    incomplete: '請輸入完整的 6 位數', checkingCode: '驗證中…', incorrect: '驗證碼不正確。最多還可嘗試 4 次',
    one: '驗證碼不正確。最多還可嘗試 1 次', expired: '驗證碼已過期',
    unknown: '無法確定該驗證碼是否已通過', resent: '已傳送新的驗證碼，先前的驗證碼已失效',
    unknownDeliveryNoMore: '可能未能送達您的手機。若您收到驗證碼，仍可在此輸入',
    unknownNoMore: '無法確定該驗證碼是否已通過，請再試一次', askAgain: /重新索取/,
    submitFailed: '無法檢查您的驗證碼，請重試', cantResend: '目前無法傳送新的驗證碼',
    noMore: '此次驗證無法再傳送驗證碼', paused: '驗證碼暫停使用，請於 {time} 後再試',
    wait: /目前還無法再傳送驗證碼至此門號，請於 0:\d\d 後再試/, pausedSoon: /驗證碼暫停使用，請於 0:\d\d 後再試/,
    ip: '嘗試次數過多，請於 {time} 後再試', maskedSpoken: '末三碼 1 2 3 的門號',
  },
}

for (const locale of LOCALES) {
  test.describe(locale, () => {
    const t = TEXT[locale]
    const w = W[locale]
    const inbox = (page: import('@playwright/test').Page) => page.getByRole('region', { name: w.inbox })

    test('S3 offers only what next_actions lists', async ({ page }) => {
      await control('fault', { operation: 'start', merge: { next_actions: ['send_voice', 'restart'] } })
      await start(page, locale, 'network_unavailable')
      await expect(button(page, t.voice)).toBeVisible()
      await expect(button(page, t.sms)).toHaveCount(0)
      await checkScreen(page, locale)
    })

    test('S3 sending, then S4', async ({ page }) => {
      await control('fault', { operation: 'code', delayMs: 2000 })
      await start(page, locale, 'network_unavailable')
      await button(page, t.sms).click()
      await expect(button(page, w.sending)).toBeDisabled()
      await expect(button(page, t.voice)).toBeDisabled()
      await checkScreen(page, locale)
      await expect(heading(page, t.codeTitle)).toBeFocused()
    })

    for (const [scenario, channel, other, text] of [['sms_unavailable', 'sms', 'voice', 'noSms'], ['voice_unavailable', 'voice', 'sms', 'noVoice']] as const) {
      test(`S3 ${scenario}: the other way still works`, async ({ page }) => {
        await start(page, locale, scenario)
        await button(page, t[channel]).click()
        await expect(page.getByText(w[text])).toBeVisible()
        await checkScreen(page, locale)
        await button(page, t[other]).click()
        await expect(heading(page, t.codeTitle)).toBeVisible()
      })
    }

    test('S3 rate limited, then paused codes', async ({ page }) => {
      await control('fault', { operation: 'code', reply: problemReply(429, 'rate_limited', { limit_scope: 'code_checks', retry_after_seconds: 840 }) })
      await start(page, locale, 'network_unavailable')
      const from = Date.now() + 840_000
      await button(page, t.sms).click()
      await expect(page.getByText(await timeText(page, locale, w.paused, from, Date.now() + 845_000))).toBeVisible()
      await expect(button(page, t.sms)).toBeDisabled()
      await expect(button(page, t.differentNumber)).toBeEnabled()
      await expect(button(page, t.startAgain)).toBeEnabled()
      await checkScreen(page, locale)
    })

    test('S3 service unavailable and lost connection', async ({ page, context }) => {
      await control('fault', { operation: 'code', reply: problemReply(503, 'service_unavailable') })
      await start(page, locale, 'network_unavailable')
      await button(page, t.sms).click()
      await expect(page.getByText(w.cantSend, { exact: true })).toBeVisible()
      await expect(page.getByText(w.wrong)).toHaveCount(0)
      await checkScreen(page, locale)
      await context.setOffline(true)
      await button(page, t.voice).click()
      await expect(page.getByText(w.wrong)).toBeVisible()
      await context.setOffline(false)
    })

    test('S3 by voice, a long sending pause: the same words, and nothing repeats by itself', async ({ page }) => {
      await page.clock.install()
      await control('fault', { operation: 'code', reply: problemReply(503, 'service_unavailable'), times: 5 })
      await start(page, locale, 'network_unavailable')
      await button(page, t.voice).click()
      await expect(page.getByText(w.cantSend, { exact: true })).toBeVisible()
      await page.clock.fastForward(120_000)
      await expect(button(page, t.sms)).toBeEnabled()
      expect((await control('log')).filter((r: any) => r.operation === 'code')).toHaveLength(1)
    })

    test('S3 code no longer allowed: moves to the result', async ({ page }) => {
      await control('fault', { operation: 'code', merge: { status: 'denied', next_actions: ['restart'], method: null, code: undefined } })
      await start(page, locale, 'network_unavailable')
      await button(page, t.sms).click()
      await expect(heading(page, t.denied)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('S4 waiting for a text, with masked number and inbox', async ({ page }) => {
      await toCode(page, locale, 'network_unavailable')
      await expect(page.getByText(w.sentTo)).toContainText('+44 ••••••• 123')
      await expect(page.getByText(w.sentTo)).toContainText(w.maskedSpoken)
      await expect(page.getByText(w.expiresIn)).toBeVisible()
      await expect(button(page, w.resend).or(page.getByRole('button', { name: w.resendWait }))).toBeDisabled()
      await expect(inbox(page).locator('li')).toContainText(w.text)
      await expect(page.getByLabel(t.codeLabel)).toHaveValue('')
      await expect(page.getByLabel(t.codeLabel)).toHaveAttribute('autocomplete', 'one-time-code')
      await checkScreen(page, locale)
    })

    test('S4 waiting for a call', async ({ page }) => {
      await toCode(page, locale, 'network_unavailable', 'voice')
      await expect(page.getByText(w.calling)).toBeVisible()
      await expect(inbox(page).locator('li')).toContainText(w.call)
      await checkScreen(page, locale)
    })

    test('S4 delivery unknown, nothing in the inbox', async ({ page }) => {
      await toCode(page, locale, 'send_ambiguous')
      await expect(page.getByText(w.unknownDelivery)).toBeVisible()
      await expect(page.getByText(w.empty)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('S4 inbox: load failed, refresh, then messages older than 10 minutes', async ({ page }) => {
      await control('fault', { operation: 'inbox', reply: problemReply(503, 'service_unavailable') })
      await toCode(page, locale, 'network_unavailable')
      await expect(page.getByText(w.inboxFailed)).toBeVisible()
      await checkScreen(page, locale)
      await button(page, w.refresh).click()
      await expect(inbox(page).locator('li')).toHaveCount(1)
      await control('clear-messages')
      await button(page, w.refresh).click()
      await expect(page.getByText(w.empty)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('S4 incomplete and wrong code, then the right one', async ({ page }) => {
      await toCode(page, locale, 'network_unavailable')
      const field = page.getByLabel(t.codeLabel)
      await enter(page, locale, '123')
      await expect(page.getByText(w.incomplete)).toBeVisible()
      await expect(field).toBeFocused()
      await checkScreen(page, locale)
      const code = await inboxCode(page)
      await enter(page, locale, wrongFor(code))
      await expect(page.getByText(w.incorrect)).toBeVisible()
      await expect(field).toBeFocused()
      await checkScreen(page, locale)
      await enter(page, locale, code)
      await expect(heading(page, t.verified)).toBeFocused()
      await checkScreen(page, locale)
    })

    test('S4 submitting: the button is busy', async ({ page }) => {
      await control('fault', { operation: 'otp', delayMs: 2000 })
      await toCode(page, locale, 'network_unavailable')
      await enter(page, locale, await inboxCode(page))
      await expect(button(page, w.checkingCode)).toBeDisabled()
      await checkScreen(page, locale)
      await expect(heading(page, t.verified)).toBeVisible()
    })

    test('S4 attempts run out: S5 failed, with the time codes return', async ({ page }) => {
      await toCode(page, locale, 'network_unavailable')
      const wrong = wrongFor(await inboxCode(page))
      for (let left = 4; left > 0; left--) {
        await enter(page, locale, wrong)
        await expect(page.getByText(new RegExp(locale === 'en' ? `Up to ${left} attempt` : `最多還可嘗試 ${left} 次`))).toBeVisible()
        await expect(button(page, t.verify)).toBeEnabled()
      }
      await enter(page, locale, wrong)
      await expect(heading(page, t.failed)).toBeVisible()
      const pause = locale === 'en' ? 'You can use a code again at {time}' : '您可於 {time} 後再次使用驗證碼'
      const again: string = (await shownView(page)).restart_available_at
      await expect(page.getByText(await timeText(page, locale, pause, again))).toBeVisible()
      await checkScreen(page, locale)
    })

    test('S4 expired code: replaced without typing the number again', async ({ page }) => {
      await page.clock.install()
      await toCode(page, locale, 'network_unavailable')
      const first = await inboxCode(page)
      await control('advance', { seconds: 301 })
      await page.clock.fastForward(301_000)
      await expect(page.getByText(w.expired)).toBeVisible()
      await checkScreen(page, locale)
      await button(page, w.resend).click()
      await expect(page.getByText(w.resent)).toBeVisible()
      await checkScreen(page, locale)
      await expect(inbox(page).locator('li')).toHaveCount(2)
      await expect(inbox(page).locator('li').nth(1)).toContainText(w.replaced)
      const second = await inboxCode(page)
      if (first !== second) {
        await enter(page, locale, first)
        await expect(page.getByText(w.incorrect)).toBeVisible()
      }
      await enter(page, locale, second)
      await expect(heading(page, t.verified)).toBeVisible()
    })

    test('S4 code expiry answered by the service on submit', async ({ page }) => {
      await toCode(page, locale, 'network_unavailable')
      await control('fault', { operation: 'otp', reply: problemReply(409, 'code_expired') })
      await enter(page, locale, await inboxCode(page))
      await expect(page.getByText(w.expired)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('S4 outcome unknown, then the same code is tried as a new press', async ({ page }) => {
      await toCode(page, locale, 'check_outcome_unknown')
      const code = await inboxCode(page)
      await enter(page, locale, code)
      await expect(page.getByText(w.unknown)).toBeVisible()
      await checkScreen(page, locale)
      await button(page, t.verify).click()
      await expect(heading(page, t.verified)).toBeVisible()
    })

    test('S4 codes paused while attempts are left', async ({ page }) => {
      await toCode(page, locale, 'code_cooldown')
      const code = await inboxCode(page)
      const refused = page.waitForResponse((r) => r.url().endsWith('/api/verification/otp'))
      const from = Date.now()
      await enter(page, locale, code)
      const wait: number = (await (await refused).json()).problem.retry_after_seconds * 1000
      await expect(page.getByText(await timeText(page, locale, w.paused, from + wait, Date.now() + wait))).toBeVisible()
      await expect(page.getByLabel(t.codeLabel)).toBeDisabled()
      await expect(button(page, t.verify)).toBeDisabled()
      await expect(page.getByRole('button', { name: w.resendWait })).toBeDisabled()
      await expect(button(page, t.voice)).toBeDisabled()
      await expect(button(page, t.differentNumber)).toBeEnabled()
      await expect(button(page, t.startAgain)).toBeEnabled()
      await checkScreen(page, locale)
    })

    test('S4 rate limited on resend and on submit', async ({ page }) => {
      await toCode(page, locale, 'network_unavailable')
      await control('fault', { operation: 'code', reply: problemReply(429, 'rate_limited', { limit_scope: 'number', retry_after_seconds: 45 }) })
      await button(page, t.voice).click()
      await expect(page.getByText(w.wait)).toBeVisible()
      await checkScreen(page, locale)
      await control('fault', { operation: 'otp', reply: problemReply(429, 'rate_limited', { limit_scope: 'ip', retry_after_seconds: 600 }) })
      const code = await inboxCode(page)
      const from = Date.now() + 600_000
      await enter(page, locale, code)
      await expect(page.getByText(await timeText(page, locale, w.ip, from, Date.now() + 605_000))).toBeVisible()
      await checkScreen(page, locale)
    })

    test('S4 a resend that failed says the code still works, only until that code has expired', async ({ page }) => {
      await page.clock.install()
      await toCode(page, locale, 'network_unavailable')
      await control('advance', { seconds: 61 }) // past the wait between sends
      await page.clock.fastForward(61_000)
      await control('fault', { operation: 'code', reply: problemReply(503, 'service_unavailable'), times: 2 })
      await button(page, w.resend).click()
      await expect(page.getByText(w.cantResend)).toBeVisible()
      await control('advance', { seconds: 240 })
      await page.clock.fastForward(240_000)
      await expect(page.getByText(w.expired)).toBeVisible()
      await expect(page.getByText(w.cantResend)).toHaveCount(0)
      await checkScreen(page, locale)
      // Asked again with the code expired: an answer, without a word about that code still working.
      await button(page, w.resend).click()
      await expect(page.getByText(w.cantSend, { exact: true })).toBeVisible()
      await expect(page.getByText(w.cantResend)).toHaveCount(0)
      await expect(page.getByText(w.expired)).toBeVisible()
      await checkScreen(page, locale)
    })

    /** The second and last send: the same way again, or the other one. */
    async function lastSend(page: import('@playwright/test').Page, channel: 'sms' | 'voice' = 'sms') {
      await control('advance', { seconds: 61 }) // past the wait between sends
      await page.reload()
      await button(page, channel === 'sms' ? w.resend : t.voice).click()
      await expect(page.getByText(w.noMore)).toBeVisible()
    }
    /** No way to ask for another code is left on the screen, and there is still a way on. */
    async function noSendOffered(page: import('@playwright/test').Page) {
      for (const name of [w.resend, w.recall, t.sms, t.voice]) await expect(button(page, name)).toHaveCount(0)
      await expect(page.getByRole('button', { name: w.resendWait })).toHaveCount(0)
      await expect(button(page, t.differentNumber)).toBeEnabled()
    }

    for (const [name, second] of [['text then text', 'sms'], ['text then call', 'voice']] as const) {
      test(`S4 no send after the second (${name}): the current code still works`, async ({ page }) => {
        await toCode(page, locale, 'network_unavailable')
        await lastSend(page, second)
        await expect(page.getByText(w.resent)).toBeVisible()
        await expect(page.getByText(second === 'voice' ? w.calling : w.sentTo)).toBeVisible()
        await noSendOffered(page)
        await checkScreen(page, locale)
        await page.reload()
        await expect(page.getByText(w.noMore)).toBeVisible()
        await noSendOffered(page)
        await expect(inbox(page).locator('li')).toHaveCount(2) // or the replaced code may be read
        await enter(page, locale, await inboxCode(page))
        await expect(heading(page, t.verified)).toBeVisible()
      })

      test(`S4 a late send request (${name}) answers 409 and is shown`, async ({ page, context }) => {
        await toCode(page, locale, 'network_unavailable')
        // A second tab sends the last code while this one still offers a call.
        await control('advance', { seconds: 61 })
        const other = await context.newPage()
        await other.goto(`/${locale}/verify`)
        await button(other, second === 'sms' ? w.resend : t.voice).click()
        await expect(other.getByText(w.noMore)).toBeVisible()
        await other.close()
        const answer = page.waitForResponse((r) => r.url().endsWith('/api/verification/code'))
        await button(page, t.voice).click()
        const late = await answer
        expect(late.status()).toBe(409)
        expect(await late.json()).toMatchObject({ problem: { code: 'send_limit_reached' } })
        await expect(page.getByText(w.noMore)).toHaveCount(1)
        await noSendOffered(page)
        // The screen has caught up with the newer code, and that code works.
        await expect(page.getByText(second === 'voice' ? w.calling : w.sentTo)).toBeVisible()
        await checkScreen(page, locale)
        await button(page, w.refresh).click()
        await expect(inbox(page).locator('li')).toHaveCount(2)
        await enter(page, locale, await inboxCode(page))
        await expect(heading(page, t.verified)).toBeVisible()
      })
    }

    test('S4 expired code after the second send: no dead end', async ({ page }) => {
      await page.clock.install()
      await toCode(page, locale, 'network_unavailable')
      await lastSend(page)
      await control('advance', { seconds: 301 })
      await page.clock.fastForward(301_000)
      await expect(page.getByText(w.expired)).toBeVisible()
      await noSendOffered(page)
      await checkScreen(page, locale)
      await button(page, t.startAgain).click()
      await expect(heading(page, t.formTitle)).toBeVisible()
    })

    test('S4 delivery unknown on the last send does not ask for another code', async ({ page }) => {
      await toCode(page, locale, 'send_ambiguous')
      await lastSend(page)
      await expect(page.getByText(w.unknownDeliveryNoMore)).toBeVisible()
      await expect(page.locator('main')).not.toContainText(w.askAgain)
      await noSendOffered(page)
      await checkScreen(page, locale)
    })

    test('S4 outcome unknown after the last send does not ask for another code', async ({ page }) => {
      await toCode(page, locale, 'check_outcome_unknown')
      await lastSend(page)
      await expect(inbox(page).locator('li')).toHaveCount(2)
      await enter(page, locale, await inboxCode(page))
      await expect(page.getByText(w.unknownNoMore)).toBeVisible()
      await expect(page.locator('main')).not.toContainText(w.askAgain)
      await checkScreen(page, locale)
      await button(page, t.verify).click()
      await expect(heading(page, t.verified)).toBeVisible()
    })

    test('S4 send_limit_reached answered by the service', async ({ page }) => {
      await toCode(page, locale, 'network_unavailable')
      await control('fault', { operation: 'code', reply: problemReply(409, 'send_limit_reached') })
      await button(page, t.voice).click()
      await expect(page.getByText(w.noMore)).toBeVisible()
      await expect(button(page, t.voice)).toHaveCount(0)
      await checkScreen(page, locale)
    })

    test('S4 provider unavailable on resend: the current code still works', async ({ page }) => {
      await toCode(page, locale, 'network_unavailable')
      const code = await inboxCode(page)
      await control('fault', { operation: 'code', reply: problemReply(503, 'provider_unavailable') })
      await button(page, t.voice).click()
      await expect(page.getByText(w.cantResend)).toBeVisible()
      await checkScreen(page, locale)
      await enter(page, locale, code)
      await expect(heading(page, t.verified)).toBeVisible()
    })

    test('S4 service unavailable and lost connection on submit: code kept, one press counted once', async ({ page, context }) => {
      await toCode(page, locale, 'network_unavailable')
      const code = await inboxCode(page)
      await control('fault', { operation: 'otp', reply: problemReply(503, 'service_unavailable') })
      await enter(page, locale, code)
      await expect(page.getByText(w.submitFailed)).toBeVisible()
      await expect(page.getByLabel(t.codeLabel)).toHaveValue(code)
      await checkScreen(page, locale)
      await context.setOffline(true)
      await button(page, t.verify).click()
      await expect(page.getByText(w.submitFailed)).toBeVisible()
      await context.setOffline(false)
      await button(page, t.verify).click()
      await expect(heading(page, t.verified)).toBeVisible()
      const keys = (await control('log')).filter((r: any) => r.operation === 'otp').map((r: any) => r.headers['Idempotency-Key'])
      expect(new Set(keys).size).toBe(1)
    })

    test('S4 verification expires: S5 timed out', async ({ page }) => {
      await page.clock.install()
      await toCode(page, locale, 'network_unavailable')
      // Less time left for the whole verification than for the code.
      await control('patch', { expiresAt: Date.now() + 60_000 })
      await page.reload()
      await expect(page.getByText(w.verificationEnds)).toBeVisible()
      await checkScreen(page, locale)
      await control('advance', { seconds: 61 })
      await page.clock.fastForward(61_000)
      await expect(heading(page, t.timeout)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('S4 time is up here before it is at the service: asks again, then timed out', async ({ page }) => {
      await page.clock.install()
      await toCode(page, locale, 'verification_expires_quickly')
      const early = page.waitForResponse((r) => r.url().endsWith('/api/verification') && r.request().method() === 'GET')
      await page.clock.fastForward(16_000) // this device reaches the end; the service has not
      expect((await (await early).json()).view.status).toBe('code_sent')
      await control('advance', { seconds: 16 })
      await page.clock.runFor(20_000)
      await expect(heading(page, t.timeout)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('S4 reload keeps the step', async ({ page }) => {
      await toCode(page, locale, 'network_unavailable')
      await page.reload()
      await expect(heading(page, t.codeTitle)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('use a different number from S4 returns to an empty form', async ({ page }) => {
      await toCode(page, locale, 'network_unavailable')
      await button(page, t.differentNumber).click()
      await expect(heading(page, t.formTitle)).toBeVisible()
      await expect(page.getByLabel(t.phone, { exact: true })).toHaveValue('')
      await open(page, locale)
    })
  })
}
