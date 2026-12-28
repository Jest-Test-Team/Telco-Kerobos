/** S1 and S2. */
import { expect } from '@playwright/test'
import {
  LOCALES, TEXT, button, checkScreen, control, fill, heading, open, pageNow, problemReply, start, test, timeText,
} from './helpers.ts'

const W = {
  en: {
    invalid: 'Enter a valid mobile number, for example 07700 900123', unsupported: "We can't verify this type of number",
    failed: "We couldn't start the check. Try again", asking: 'Asking the mobile network', slow: 'This is taking longer than usual',
    offline: "You're offline. We'll continue when you reconnect", source: 'Too many attempts. Try again at {time}',
    countdown: /Too many attempts\. Try again in 1:\d\d/, service: "We can't send codes right now. Try again later",
    number: "We can't send another code to this number yet. Try again at {time}",
    paused: 'Codes are paused. You can use one again at {time}',
    notConfirmed: "We couldn't confirm this number with the network", netUnavailable: "The mobile network check isn't available right now",
    notChecked: "This connection can't be checked",
  },
  'zh-Hant-TW': {
    invalid: '請輸入有效的手機號碼，例如 07700 900123', unsupported: '我們無法驗證此類型的號碼',
    failed: '無法開始查核，請重試', asking: '正在向電信網路查詢', slow: '這次花費的時間比平常久',
    offline: '您目前離線，恢復連線後將繼續', source: '嘗試次數過多，請於 {time} 後再試',
    countdown: /嘗試次數過多，請於 1:\d\d 後再試/, service: '目前無法傳送驗證碼，請稍後再試',
    number: '目前還無法再傳送驗證碼至此門號，請於 {time} 後再試',
    paused: '驗證碼暫停使用，請於 {time} 後再試',
    notConfirmed: '電信網路無法確認此門號', netUnavailable: '電信網路查核目前無法使用', notChecked: '目前的連線方式無法查核',
  },
}

for (const locale of LOCALES) {
  test.describe(locale, () => {
    const t = TEXT[locale]
    const w = W[locale]

    test('S1 default form', async ({ page }) => {
      await open(page, locale)
      await checkScreen(page, locale)
    })

    test('S1 invalid and unsupported numbers, with focus on the field', async ({ page }) => {
      await open(page, locale)
      const field = page.getByLabel(t.phone, { exact: true })
      for (const [number, message] of [['', w.invalid], ['12', w.invalid], ['07700 9', w.invalid], ['+44 20 7946 0000', w.unsupported]] as const) {
        await field.fill(number)
        await button(page, t.continue).click()
        await expect(page.getByText(message)).toBeVisible()
        await expect(field).toBeFocused()
        await expect(field).toHaveAttribute('aria-invalid', 'true')
        await expect(field).toHaveValue(number)
      }
      await checkScreen(page, locale)
    })

    test('S1 rate limited: the button returns at zero', async ({ page }) => {
      await page.clock.install()
      const refused = page.waitForResponse((r) => r.url().endsWith('/api/verification') && r.request().method() === 'POST')
      const from = Date.now()
      await start(page, locale, 'rate_limited')
      const wait: number = (await (await refused).json()).problem.retry_after_seconds * 1000
      await expect(page.getByText(await timeText(page, locale, w.source, from + wait, (await pageNow(page)) + wait))).toBeVisible()
      await expect(button(page, t.continue)).toBeDisabled()
      await checkScreen(page, locale)
      await page.clock.fastForward(200_000)
      await expect(page.getByText(w.countdown)).toBeVisible()
      await page.clock.fastForward(100_000)
      await expect(button(page, t.continue)).toBeEnabled()
      await expect(page.getByText(w.countdown)).toBeHidden()
    })

    for (const [scope, text] of [['number', 'number'], ['code_checks', 'paused'], ['tenant', 'service'], ['global', 'service'], ['destination', 'service'], ['source', 'source']] as const) {
      test(`S1 wording for limit_scope ${scope}`, async ({ page }) => {
        await control('fault', { operation: 'start', reply: problemReply(429, 'rate_limited', { limit_scope: scope, retry_after_seconds: 900 }) })
        const from = Date.now() + 900_000
        await start(page, locale, 'network_confirms')
        const sentence = w[text]
        const shown = sentence.includes('{time}') ? await timeText(page, locale, sentence, from, Date.now() + 900_000) : sentence
        await expect(page.getByText(shown)).toBeVisible()
        await checkScreen(page, locale)
      })
    }

    for (const [name, status, code] of [['service unavailable', 503, 'service_unavailable'], ['internal error', 500, 'internal_error']] as const) {
      test(`S1 ${name}: input kept, then the same number works`, async ({ page }) => {
        await control('fault', { operation: 'start', reply: problemReply(status, code) })
        await start(page, locale, 'network_confirms')
        await expect(page.getByText(w.failed)).toBeVisible()
        await expect(page.getByLabel(t.phone, { exact: true })).toHaveValue('07700 900123')
        await checkScreen(page, locale)
        await button(page, t.continue).click()
        await expect(heading(page, t.verified)).toBeVisible()
      })
    }

    test('S1 offline when pressing Continue', async ({ page, context }) => {
      await open(page, locale)
      await fill(page, locale, 'network_confirms')
      await context.setOffline(true)
      await button(page, t.continue).click()
      await expect(page.getByText(w.failed)).toBeVisible()
      await checkScreen(page, locale)
      await context.setOffline(false)
    })

    test('S1 no answer in 10 seconds', async ({ page }) => {
      // The browser's own limit; our server's answer is held back past it.
      await page.route('**/api/verification', async (route) => {
        if (route.request().method() === 'POST') return
        await route.continue()
      })
      await start(page, locale, 'network_confirms')
      await expect(heading(page, t.checking)).toBeVisible()
      await expect(page.getByText(w.failed)).toBeVisible({ timeout: 15_000 })
      await expect(page.getByLabel(t.phone, { exact: true })).toHaveValue('07700 900123')
      await checkScreen(page, locale)
    })

    test('S2 checking, slow, one submit only', async ({ page }) => {
      await control('fault', { operation: 'start', delayMs: 6000 })
      await start(page, locale, 'network_confirms')
      await expect(heading(page, t.checking)).toBeFocused()
      await expect(page.getByText(w.asking)).toBeVisible()
      await expect(button(page, t.continue)).toHaveCount(0)
      await checkScreen(page, locale)
      await expect(page.getByText(w.slow)).toBeVisible({ timeout: 6000 })
      await checkScreen(page, locale)
      await expect(heading(page, t.verified)).toBeVisible({ timeout: 10_000 })
    })

    test('S2 use a different number', async ({ page }) => {
      await control('fault', { operation: 'start', delayMs: 3000 })
      await start(page, locale, 'network_confirms')
      await button(page, t.differentNumber).click()
      await expect(heading(page, t.formTitle)).toBeVisible()
      await expect(page.getByLabel(t.phone, { exact: true })).toHaveValue('')
      await page.waitForTimeout(3500) // the abandoned start must not bring its result back
      await page.reload()
      await expect(heading(page, t.formTitle)).toBeVisible()
    })

    test('S2 connection lost, then continues when it returns', async ({ page, context }) => {
      // The start reaches our server, but its answer is lost with the connection.
      let cut = () => {}
      const lost = new Promise<void>((resolve) => { cut = resolve })
      let first = true
      await page.route('**/api/verification', async (route) => {
        if (route.request().method() !== 'POST' || !first) return route.continue()
        first = false
        await route.fetch()
        await lost
        await route.abort('internetdisconnected')
      })
      await start(page, locale, 'network_confirms')
      await expect(heading(page, t.checking)).toBeVisible()
      await context.setOffline(true)
      cut()
      await expect(page.getByText(w.offline)).toBeVisible()
      await checkScreen(page, locale)
      await context.setOffline(false)
      await expect(heading(page, t.verified)).toBeVisible()
      expect((await control('log')).filter((r: any) => r.operation === 'start')).toHaveLength(1)
    })

    test('S2 reload while checking repeats the same start', async ({ page }) => {
      await control('fault', { operation: 'start', delayMs: 3000, times: 2 })
      await start(page, locale, 'network_confirms')
      await expect(heading(page, t.checking)).toBeVisible()
      // "Checking" shows as soon as the button is pressed. Reload only once the start has got through.
      await expect.poll(async () => (await control('log')).filter((r: any) => r.operation === 'start').length).toBe(1)
      await page.reload()
      await expect(heading(page, t.checking)).toBeVisible()
      await checkScreen(page, locale)
      await expect(heading(page, t.verified)).toBeVisible({ timeout: 15_000 })
      const starts = (await control('log')).filter((r: any) => r.operation === 'start')
      expect(starts).toHaveLength(2)
      expect(starts[1].headers['Idempotency-Key']).toBe(starts[0].headers['Idempotency-Key'])
      expect(starts[1].body).toEqual(starts[0].body)
    })

    test('S2 idempotency_in_progress: keeps waiting and retries', async ({ page }) => {
      await control('fault', { operation: 'start', times: 2, reply: problemReply(409, 'idempotency_in_progress') })
      await start(page, locale, 'network_confirms')
      await expect(heading(page, t.checking)).toBeVisible()
      await expect(heading(page, t.verified)).toBeVisible({ timeout: 10_000 })
    })

    test('S2 reserved checking_network status', async ({ page }) => {
      await control('fault', { operation: 'start', merge: { status: 'checking_network', next_actions: [], method: null } })
      await start(page, locale, 'network_confirms')
      await expect(heading(page, t.checking)).toBeVisible()
      await checkScreen(page, locale)
    })

    test('S2 to S5: network confirms', async ({ page }) => {
      await start(page, locale, 'network_confirms')
      await expect(heading(page, t.verified)).toBeFocused()
      await checkScreen(page, locale)
    })

    for (const [scenario, reason] of [['network_not_confirmed', 'notConfirmed'], ['network_unavailable', 'netUnavailable'], ['unsupported_connection', 'notChecked']] as const) {
      test(`S3 ready after ${scenario}`, async ({ page }) => {
        await start(page, locale, scenario)
        await expect(heading(page, t.fallbackTitle)).toBeFocused()
        await expect(page.getByText(w[reason])).toBeVisible()
        await expect(button(page, t.sms)).toBeVisible()
        await expect(button(page, t.voice)).toBeVisible()
        await checkScreen(page, locale)
      })

      test(`S2 to S5 without a code allowed: ${reason}`, async ({ page }) => {
        const result = { network_not_confirmed: 'denied', network_unavailable: 'unavailable', unsupported_connection: 'unavailable' }[scenario]
        await control('fault', { operation: 'start', merge: { status: result, next_actions: ['restart'] } })
        await start(page, locale, scenario)
        await expect(heading(page, result === 'denied' ? t.denied : t.unavailable)).toBeVisible()
        await checkScreen(page, locale)
      })
    }
  })
}
