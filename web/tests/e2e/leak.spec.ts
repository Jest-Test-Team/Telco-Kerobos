/** An answer the server cannot read must not put what it holds into the server's output or the browser. */
import { spawn } from 'node:child_process'
import { expect } from '@playwright/test'
import { APP, FAKE_KEY, FAKE_PORT } from '../fake/settings.ts'
import { LOCALES, TEXT, button, control, fill, heading, messages, test } from './helpers.ts'

/** A fictional number and code. Short, so that a JSON parse error quotes all of it. */
const ANSWER = '+447700900456 314159'
const LEAKED = /7700\s?900\s?456|314159/

const origin = `http://127.0.0.1:${APP.logged}`
let output = ''
let app: ReturnType<typeof spawn>

// Its own copy of the app, so that everything the server prints can be read.
test.beforeAll(async () => {
  app = spawn(process.execPath, ['--require', './preload/peer.cjs', 'node_modules/next/dist/bin/next', 'start', '-H', '127.0.0.1', '-p', String(APP.logged)], {
    env: {
      ...process.env, NEXT_TELEMETRY_DISABLED: '1', TELCOGUARD_BACKEND: 'api',
      TELCOGUARD_API_URL: `http://127.0.0.1:${FAKE_PORT}`, TELCOGUARD_API_KEY: FAKE_KEY,
    },
  })
  app.stdout!.on('data', (chunk) => (output += chunk))
  app.stderr!.on('data', (chunk) => (output += chunk))
  await expect.poll(() => fetch(`${origin}/en/verify`).then((r) => r.status, () => 0)).toBe(200)
})
test.afterAll(() => void app.kill())

for (const locale of LOCALES) {
  test(`${locale}: an answer that is not JSON reaches neither the server output nor the browser`, async ({ page }) => {
    const t = TEXT[locale]
    const words = messages(locale)
    const answers: Promise<string>[] = []
    page.on('response', (response) => {
      if (response.url().includes('/api/')) answers.push(response.text())
    })
    const printed: string[] = []
    page.on('console', (message) => printed.push(message.text()))
    const broken = (operation: string) => control('fault', { operation, raw: ANSWER })
    /** The normal error is on screen, and nothing of the answer is. */
    const normal = async (text: string) => {
      await expect(page.getByText(text)).toBeVisible()
      expect(await page.content()).not.toMatch(LEAKED)
    }
    output = ''

    await broken('start')
    await page.goto(`${origin}/${locale}/verify`)
    await fill(page, locale, 'network_unavailable')
    await button(page, t.continue).click()
    await normal(words.form.startFailed)

    await button(page, t.continue).click()
    await broken('code')
    await button(page, t.sms).click()
    await normal(words.fallback.cantSend)

    await broken('inbox')
    await button(page, t.sms).click()
    await expect(heading(page, t.codeTitle)).toBeVisible()
    await normal(words.inbox.failed)

    await broken('view')
    await page.reload()
    await expect(heading(page, words.load.failed)).toBeVisible()
    expect(await page.content()).not.toMatch(LEAKED)

    await expect.poll(() => output.match(/verification route failed/g)?.length).toBe(4)
    expect(output).not.toMatch(LEAKED)
    expect(output.match(/verification route failed: .*/g)).toEqual(Array(4).fill('verification route failed: not JSON'))
    expect((await Promise.all(answers)).join()).not.toMatch(LEAKED)
    expect(printed.join()).not.toMatch(LEAKED)
  })
}
