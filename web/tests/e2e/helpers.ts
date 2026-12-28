import { readFileSync } from 'node:fs'
import AxeBuilder from '@axe-core/playwright'
import { expect, test as base, type Page } from '@playwright/test'
import { FAKE_PORT } from '../fake/settings.ts'

export const LOCALES = ['en', 'zh-Hant-TW'] as const
export type Locale = (typeof LOCALES)[number]

/** Wording expected on screen, typed out here from the UX draft rather than read from the app's files. */
export const TEXT = {
  en: {
    banner: 'All providers are simulated', phone: 'Phone number', country: 'Country/region', scenario: 'Demo only: scenario',
    continue: 'Continue', formTitle: 'Verify your phone number', checking: 'Checking your number',
    fallbackTitle: 'We can send you a code instead', sms: 'Text me a code', voice: 'Call me with a code',
    codeTitle: 'Enter the code', codeLabel: '6-digit code', verify: 'Verify', verified: 'Number verified', done: 'Done',
    startAgain: 'Start again', differentNumber: 'Use a different number', checkAgain: 'Check again',
    reviewTitle: 'We need to take a closer look', denied: "We can't complete this verification",
    failed: "We couldn't confirm this number", unavailable: "We can't finish this verification right now",
    reviewTimeout: "We couldn't review this in time", timeout: 'This verification timed out',
    notFound: "We can't find this verification", sessionEnded: "We can't show this verification here",
  },
  'zh-Hant-TW': {
    banner: '所有服務供應商均為模擬', phone: '手機號碼', country: '國家／地區', scenario: '僅供示範：情境',
    continue: '繼續', formTitle: '驗證您的手機門號', checking: '正在查核您的門號',
    fallbackTitle: '我們可以改傳驗證碼給您', sms: '傳送簡訊驗證碼', voice: '語音來電告知驗證碼',
    codeTitle: '輸入驗證碼', codeLabel: '6 位數驗證碼', verify: '驗證', verified: '門號驗證成功', done: '完成',
    startAgain: '重新開始', differentNumber: '改用其他門號', checkAgain: '再次查詢',
    reviewTitle: '需要人工審核', denied: '我們無法完成此次驗證',
    failed: '我們無法確認此門號', unavailable: '目前無法完成驗證',
    reviewTimeout: '我們未能及時完成審核', timeout: '此次驗證已逾時',
    notFound: '找不到此次驗證', sessionEnded: '無法在此顯示這次驗證',
  },
} as const

/** The fictional number in the contract's examples. */
export const NUMBER = '07700 900123'
export const FULL_NUMBER = /7700\s?900\s?123/
export const RISK_WORDS = /sim_swap|number_mismatch|signals|decision|review_queue|operator|insufficient_history/

const fake = `http://127.0.0.1:${FAKE_PORT}/__test`
export const control = async (name: string, body: unknown = {}) => {
  const response = await fetch(`${fake}/${name}`, { method: 'POST', body: JSON.stringify(body) })
  return response.json()
}
export const problemReply = (status: number, code: string, extra: Record<string, unknown> = {}) => ({
  status,
  body: { type: `https://telcoguard.example/problems/${code}`, title: code, status, code, request_id: 'req_test', ...extra },
})

export const test = base.extend<{ fresh: void }>({
  fresh: [async ({}, use) => { await control('reset'); await use() }, { auto: true }],
})

/** Every screen: says providers are simulated, and passes axe for WCAG 2.2 AA. */
export async function checkScreen(page: Page, locale: Locale) {
  await expect(page.getByTestId('simulated-banner')).toBeVisible()
  await expect(page.getByTestId('simulated-banner')).toContainText(TEXT[locale].banner)
  await expect(page.locator('html')).toHaveAttribute('lang', locale)
  const results = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa']).analyze()
  expect(results.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target).join(' ')}`)).toEqual([])
}

/**
 * A time as the screens write it: the hour alone today, with the day on any other. Written by the page itself,
 * so with its time zone and its idea of today.
 */
const written = (page: Page, locale: Locale, at: number) =>
  page.evaluate(([english, at]) => {
    const tag = english ? 'en-GB' : 'zh-Hant-TW'
    const part = (options: Intl.DateTimeFormatOptions) => new Intl.DateTimeFormat(tag, options).format(at)
    const time = part({ hour: '2-digit', minute: '2-digit', hourCycle: 'h23' })
    if (new Date(at).toDateString() === new Date().toDateString()) return time
    const day = part({ day: 'numeric', month: 'short' })
    return english ? `${time} on ${day}` : `${day} ${time}`
  }, [locale === 'en', at] as const)

const literal = (text: string) => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')

/**
 * `sentence` with its `{time}` written for the moment `from`, or for any minute from `from` to `to` where the
 * test can only tell between which two moments it lies. Nothing may be left of a day the screen should not show.
 */
export async function timeText(page: Page, locale: Locale, sentence: string, from: number | string, to: number | string = from) {
  const [first, last] = [from, to].map((at) => (typeof at === 'string' ? Date.parse(at) : at)) as [number, number]
  expect(Number.isFinite(first) && Number.isFinite(last), `no time for "${sentence}"`).toBe(true)
  const times = new Set<string>()
  for (let at = first; at < last; at += 60_000) times.add(await written(page, locale, at))
  times.add(await written(page, locale, last))
  const [before, after] = sentence.split('{time}') as [string, string]
  return new RegExp(`${literal(before)}(?:${[...times].map(literal).join('|')})(?! on )${literal(after)}`)
}

/** `sentence` with anything for its `{time}`: only to say that it is not on the screen, or that some such line is. */
export const anyTime = (sentence: string) => new RegExp(sentence.split('{time}').map(literal).join('.*'))

export const pageNow = (page: Page) => page.evaluate(() => Date.now())

/** The verification this page is on, as our own server gives it. */
export const shownView = (page: Page) =>
  page.evaluate(async () => (await (await fetch('/api/verification')).json()).view)

export const heading = (page: Page, name: string) => page.getByRole('heading', { level: 1, name })
export const button = (page: Page, name: string) => page.getByRole('button', { name, exact: true })

export async function open(page: Page, locale: Locale) {
  await page.goto(`/${locale}/verify`)
  await expect(heading(page, TEXT[locale].formTitle)).toBeVisible()
}

export async function fill(page: Page, locale: Locale, scenario: string, number: string = NUMBER) {
  await page.getByLabel(TEXT[locale].phone, { exact: true }).fill(number)
  await page.getByLabel(TEXT[locale].scenario).selectOption(scenario)
}

export async function start(page: Page, locale: Locale, scenario: string) {
  await open(page, locale)
  await fill(page, locale, scenario)
  await button(page, TEXT[locale].continue).click()
}

export async function toCode(page: Page, locale: Locale, scenario: string, channel: 'sms' | 'voice' = 'sms') {
  await start(page, locale, scenario)
  await button(page, TEXT[locale][channel]).click()
  await expect(heading(page, TEXT[locale].codeTitle)).toBeVisible()
}

/** Reads the newest code from the simulated inbox, as a person would. */
export async function inboxCode(page: Page): Promise<string> {
  const item = page.locator('section[aria-labelledby="inbox-title"] li').first()
  await expect(item).toBeVisible()
  return (await item.locator('.font-mono').innerText()).match(/\d{6}/)![0]
}
export const wrongFor = (code: string) => (code === '000000' ? '111111' : '000000')

export async function enter(page: Page, locale: Locale, code: string) {
  await page.getByLabel(TEXT[locale].codeLabel).fill(code)
  await button(page, TEXT[locale].verify).click()
}

export async function toReview(page: Page, locale: Locale, scenario = 'manual_review') {
  await toCode(page, locale, scenario)
  await enter(page, locale, await inboxCode(page))
  await expect(heading(page, TEXT[locale].reviewTitle)).toBeVisible()
}

export const messages = (locale: Locale) =>
  JSON.parse(readFileSync(new URL(`../../messages/${locale}.json`, import.meta.url), 'utf8'))
