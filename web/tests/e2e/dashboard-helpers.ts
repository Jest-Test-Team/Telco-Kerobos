/**
 * Each dashboard worker has its own fake service and its own copy of the app pointed at it, so the tests run
 * side by side. Wording is typed out here from the UX draft rather than read from the app's files.
 */
import { spawn, type ChildProcess } from 'node:child_process'
import { expect, test as base, type Browser, type Page } from '@playwright/test'
import type { Case } from '../../src/shared/operator.ts'
import { FAKE_KEY, PORT_BASE, ZONE } from '../fake/settings.ts'
import { checkScreen, timeText, type Locale } from './helpers.ts'

export { LOCALES, anyTime, checkScreen, heading, button, pageNow, problemReply, timeText, type Locale } from './helpers.ts'
export { expect }

interface Stack {
  app: string
  fake: string
}

const root = new URL('../..', import.meta.url).pathname

async function serve(args: string[], env: Record<string, string>, url: string): Promise<ChildProcess> {
  // A port that already answers belongs to someone else: stop rather than test their server.
  if (await fetch(url).then(() => true, () => false)) throw new Error(`${url} is already in use; set TG_TEST_PORTS`)
  const child = spawn(process.execPath, args, {
    cwd: root,
    env: { ...process.env, NEXT_TELEMETRY_DISABLED: '1', ...env },
    stdio: ['ignore', 'ignore', 'inherit'],
  })
  for (let i = 0; i < 600; i++) {
    if (child.exitCode !== null) throw new Error(`server for ${url} stopped`)
    if (await fetch(url).then(() => true, () => false)) return child
    await new Promise((resolve) => setTimeout(resolve, 100))
  }
  child.kill()
  throw new Error(`no server at ${url}`)
}

export interface Service {
  control: <T = unknown>(name: string, body?: unknown) => Promise<T>
  seed: (...kinds: string[]) => Promise<string[]>
  log: () => Promise<{ operation: string; method: string; path: string; headers: Record<string, string>; body?: any; query?: Record<string, string>; forwarded: string[]; raw: string[] }[]>
}

export const test = base.extend<{ service: Service; fresh: void }, { stack: Stack }>({
  stack: [
    async ({}, use, info) => {
      const fakePort = PORT_BASE + 10 + info.parallelIndex
      const appPort = PORT_BASE + 20 + info.parallelIndex
      const fake = `http://127.0.0.1:${fakePort}`
      const app = `http://127.0.0.1:${appPort}`
      const children: ChildProcess[] = []
      try {
        children.push(await serve(['tests/fake/server.ts'], { FAKE_PORT_OVERRIDE: String(fakePort) }, `${fake}/__test/x`))
        children.push(
          await serve(
            ['--require', './preload/peer.cjs', 'node_modules/next/dist/bin/next', 'start', '-H', '127.0.0.1', '-p', String(appPort)],
            { TELCOGUARD_BACKEND: 'api', TELCOGUARD_API_URL: fake, TELCOGUARD_API_KEY: FAKE_KEY },
            `${app}/en/dashboard`,
          ),
        )
        await use({ app, fake })
      } finally {
        for (const child of children) child.kill()
      }
    },
    { scope: 'worker', timeout: 90_000 },
  ],
  baseURL: async ({ stack }, use) => use(stack.app),
  service: async ({ stack }, use) => {
    const control = async <T,>(name: string, body: unknown = {}) =>
      (await (await fetch(`${stack.fake}/__test/${name}`, { method: 'POST', body: JSON.stringify(body) })).json()) as T
    await use({
      control,
      seed: (...kinds) => control<string[]>('seed', { kinds }),
      log: () => control('log'),
    })
  },
  fresh: [async ({ service }, use) => { await service.control('reset'); await use() }, { auto: true }],
})

export const TEXT = {
  en: {
    yourDecision: 'Your decision', decisionHeading: 'Decision', refusedReason: "The service didn't accept this reason", needReason: 'Enter a reason', hiddenCharacter: "This reason has a hidden character that can't be saved. Type it again",
    title: 'TelcoGuard dashboard', intro: 'Sign in to view and review verifications.', signIn: 'Sign in', signingIn: 'Signing in…',
    signOut: 'Sign out', signedOut: "You're signed out", another: 'Use another account', failed: "We couldn't sign you in. Try again",
    tooMany: /Too many attempts\. Try again in [45]:\d\d/, unavailable: "Sign-in isn't available right now",
    noAccess: "Your account doesn't have access to this dashboard", old: "Your sign-in page didn't ask you to sign in again, so you can't decide yet", ending: /You'll be signed out in \d minutes?/, stay: 'Stay signed in',
    limit: /reached the 8-hour limit, so this can't be extended/, ended: "You've been signed out. Sign in to continue",
    notSaved: 'Your decision was not saved', notImplemented: "doesn't offer the dashboard yet. Nothing was switched to a stand-in",
    tryAgain: 'Try again', reviewer: 'Reviewer', viewer: 'View only',
    list: 'Verifications', all: 'All', waiting: 'Waiting for review', status: 'Status', refresh: 'Refresh', nothingWaiting: 'No cases are waiting for review',
    empty: 'No verifications yet', noMatch: 'No verifications match', clear: 'Clear filter', listFailed: "Couldn't load verifications",
    lastUpdated: 'Last updated {time}', queueFull: 'Not reviewed: queue full', queueIsFull: /The queue is full \(20\)/,
    closedTime: 'Closed: not reviewed in time', closingSoon: 'closing soon', next: 'Next', previous: 'Previous',
    proven: 'Proven', notProven: 'Not proven', inProgress: 'In progress', notYet: 'Not yet available',
    approvedStatus: 'Approved by review', rejectedStatus: 'Rejected by review', reviewExpired: 'Not reviewed in time', closedSim: 'Closed: recent SIM swap found',
    verified: 'Verified', loadFailed: "Couldn't load this verification", notFound: "We can't find this verification", forbidden: "You aren't allowed to view this",
    noChecks: 'No risk checks were made', earlier: 'an earlier check found a recent SIM swap',
    detected: 'Detected', notDetected: 'Not detected', notChecked: 'Not checked', providerUnavailable: 'Provider unavailable',
    notClean: 'This is not a clean result', reason: 'Reason (required)', approve: 'Approve…', reject: 'Reject…', confirmApprove: 'Approve', confirmReject: 'Reject',
    approveTitle: 'Approve this verification?', rejectTitle: 'Reject this verification?', back: 'Go back', tick: /I understand \d signals? (has|have) no result/,
    tickNone: 'I understand no risk checks were made', tickMissing: "Confirm that you've seen the missing results", final: "This can't be undone.",
    signInAgain: 'Sign in again to decide', lapsed: 'Sign in again to decide. Nothing was saved', lastMinute: 'You have 1 minute left to decide',
    ownCase: 'This case is linked to your own account. Another reviewer must decide it', closing: 'this case closes at {time}',
    ranOutOpen: 'closed at {time} because no one decided in time. Nothing you typed was saved', closedLater: 'Closed automatically at {time}: a recent SIM swap was found',
    badReason: /Enter a reason|at least 5 characters|200 characters or fewer|6 or more digits/,
    unproven: "This case can't be approved: the number isn't proven", csrf: 'Reload the page and try again. Nothing was saved',
    approved: 'Approved. Risk signals and possession are unchanged', rejected: 'Rejected', saving: 'Saving…', saveFailed: 'Your decision was not saved. Try again',
    unknown: "We can't tell whether your decision was saved",
    reading: "Reading the case again now. You can't try again until it has been read",
    readAgain: 'The case has been read again: check it before trying again',
    notRead: "the case could not be read again. You can't try again yet. Use “Try again” above to read it",
    queueWasFull: 'Not reviewed: the queue was full', autoSim: 'Denied automatically: recent SIM swap',
    autoUnproven: 'Denied automatically: number not proven', viewOnly: 'You can view this case but not decide it',
    permissionGone: 'You no longer have permission to decide this case. Nothing was saved', already: (n: string, what: 'approve' | 'reject') => new RegExp(`${n} ${what === 'approve' ? 'approved' : 'rejected'} this case at \\d\\d:\\d\\d\\. Your decision was not saved`),
    changed: 'This case has changed. Check the results again before deciding', notPending: 'This case is no longer waiting for review',
    block: 'Block evidence…', blockTitle: 'Block evidence for this case?', blockConfirm: 'Block evidence', blocked: 'Evidence blocked at {time}. TelcoGuard had not seen it used',
    blockedUsed: 'Blocked, but a service already used this evidence at {time}', blockedTag: 'Evidence blocked', blockedAt: 'Blocked at {time}',
    neverApproved: 'Only approved cases can be blocked', blockSignIn: 'Sign in again to block evidence',
    noReview: 'No review was needed', sentToReview: 'Sent to manual review', closedNotReviewed: 'Closed, not reviewed in time', closedSimHistory: 'Closed, recent SIM swap found',
    reasonGone: 'Reason no longer available', reasonHidden: 'Reason hidden', historyFailed: "Couldn't load the decision history", gapsHistory: /Approved with \d signals? without a result/,
    evidence: {
      in_progress: 'Not issued: verification still in progress', awaiting_review: 'Not issued: waiting for review', rejected_by_review: 'Not issued: rejected by review',
      decision_not_allow: 'Not issued: the verification was not allowed', until: 'Not requested yet. The service can ask until {time}',
      never: 'Never requested, and it no longer can be', valid: 'Valid', expired: 'Expired at {time}', used: 'Used at {time}', blocked: 'Blocked at {time}',
    },
  },
  'zh-Hant-TW': {
    yourDecision: '您的審核決定', decisionHeading: '審核結果', refusedReason: '服務未接受此理由', needReason: '請輸入理由', hiddenCharacter: '理由含有無法儲存的隱藏字元，請重新輸入',
    title: 'TelcoGuard 儀表板', intro: '請登入以檢視及審核驗證案件。', signIn: '登入', signingIn: '登入中…',
    signOut: '登出', signedOut: '您已登出', another: '改用其他帳號', failed: '無法登入，請再試一次',
    tooMany: /嘗試次數過多，請於 [45]:\d\d 後再試/, unavailable: '目前無法使用登入服務',
    noAccess: '您的帳號沒有此儀表板的使用權限', old: '登入頁面沒有要求您重新登入', ending: /您將在 \d 分鐘後登出/, stay: '保持登入',
    limit: /已達 8 小時上限，無法延長/, ended: '您已被登出，請登入以繼續',
    notSaved: '您的決定並未儲存', notImplemented: '尚未提供儀表板功能。系統並未改用替身服務',
    tryAgain: '重試', reviewer: '審核員', viewer: '僅能檢視',
    list: '驗證案件', all: '全部', waiting: '等待審核', status: '狀態', refresh: '重新整理', nothingWaiting: '目前沒有等待審核的案件',
    empty: '尚無驗證案件', noMatch: '沒有符合的驗證案件', clear: '清除篩選', listFailed: '無法載入驗證案件',
    lastUpdated: '最後更新時間 {time}', queueFull: '未審核：審核佇列已滿', queueIsFull: /審核佇列已滿（20）/,
    closedTime: '已關閉：逾時未審核', closingSoon: '即將關閉', next: '下一頁', previous: '上一頁',
    proven: '已證實持有', notProven: '未證實持有', inProgress: '進行中', notYet: '尚無資料',
    approvedStatus: '經人工審核核准', rejectedStatus: '經人工審核拒絕', reviewExpired: '逾時未審核', closedSim: '已關閉：發現近期更換 SIM 卡',
    verified: '已驗證', loadFailed: '無法載入此驗證案件', notFound: '找不到此次驗證', forbidden: '您沒有檢視權限',
    noChecks: '未進行任何風險檢查', earlier: '先前的查核發現此門號近期更換過 SIM 卡',
    detected: '已偵測到', notDetected: '未偵測到', notChecked: '未檢查', providerUnavailable: '服務供應商暫時無法使用',
    notClean: '這不代表沒有風險', reason: '理由（必填）', approve: '核准…', reject: '拒絕…', confirmApprove: '核准', confirmReject: '拒絕',
    approveTitle: '要核准此驗證嗎？', rejectTitle: '要拒絕此驗證嗎？', back: '返回', tick: /我了解有 \d 項訊號沒有結果/,
    tickNone: '我了解未進行任何風險檢查', tickMissing: '請確認您已看過缺少的查核結果', final: '此操作無法復原。',
    signInAgain: '請重新登入以進行審核', lapsed: '請重新登入以進行審核。尚未儲存任何內容', lastMinute: '您還有 1 分鐘可審核',
    ownCase: '此案件與您自己的帳號有關，須由其他審核人員處理', closing: '本案件將於 {time} 關閉',
    ranOutOpen: '已於 {time} 關閉。您輸入的內容並未儲存', closedLater: '已於 {time} 自動關閉：發現近期更換 SIM 卡',
    badReason: /請輸入理由|請至少輸入 5 個字元|請勿超過 200 個字元|6 位數以上的號碼/,
    unproven: '此案件無法核准：尚未證實持有此門號', csrf: '請重新載入頁面後再試。尚未儲存任何內容',
    approved: '已核准。風險訊號與門號持有結果維持不變', rejected: '已拒絕', saving: '儲存中…', saveFailed: '您的決定並未儲存，請再試一次',
    unknown: '無法確定您的決定是否已儲存',
    reading: '正在重新讀取案件，讀取完成前無法再試',
    readAgain: '案件已重新讀取，請確認後再試',
    notRead: '案件無法重新讀取。目前無法再試，請使用上方的「重試」讀取案件',
    queueWasFull: '未審核：審核佇列已滿', autoSim: '自動拒絕：近期更換過 SIM 卡',
    autoUnproven: '自動拒絕：尚未證實持有此門號', viewOnly: '您可以檢視此案件，但無法審核',
    permissionGone: '您已沒有審核此案件的權限。尚未儲存任何內容', already: (n: string, what: 'approve' | 'reject') => new RegExp(`${n} 已於 \\d\\d:\\d\\d ${what === 'approve' ? '核准' : '拒絕'}此案件。您的決定並未儲存`),
    changed: '此案件已變更，請重新確認結果後再決定', notPending: '此案件已不在等待審核中',
    block: '封鎖驗證憑證…', blockTitle: '要封鎖此案件的驗證憑證嗎？', blockConfirm: '封鎖驗證憑證', blocked: '驗證憑證已於 {time} 封鎖。TelcoGuard 未見其被使用',
    blockedUsed: '已封鎖，但已有服務於 {time} 使用過此憑證', blockedTag: '驗證憑證已封鎖', blockedAt: '已於 {time} 封鎖',
    neverApproved: '僅能封鎖已核准案件的憑證', blockSignIn: '請重新登入以封鎖驗證憑證',
    noReview: '不需要人工審核', sentToReview: '送交人工審核', closedNotReviewed: '已關閉，逾時未審核', closedSimHistory: '已關閉，發現近期更換 SIM 卡',
    reasonGone: '理由已不再保存', reasonHidden: '理由已隱藏', historyFailed: '無法載入審核紀錄', gapsHistory: /在 \d 項訊號無結果下核准/,
    evidence: {
      in_progress: '未核發：驗證仍在進行中', awaiting_review: '未核發：等待審核', rejected_by_review: '未核發：經人工審核拒絕',
      decision_not_allow: '未核發：此驗證未獲允許', until: '尚未申請。服務方可於 {time} 前申請',
      never: '從未申請，現已無法申請', valid: '有效', expired: '已於 {time} 到期', used: '已於 {time} 被服務使用', blocked: '已於 {time} 封鎖',
    },
  },
} as const

export const GOOD_REASON = 'Customer details confirmed by branch'

/** A full number, however it is spaced, in any of the forms used here. */
export const ANY_FULL_NUMBER = /(\+?44[\s-]?|0)7700[\s-]?900[\s-]?123/

export type Account = 'reviewer_a' | 'reviewer_b' | 'viewer' | 'stranger' | 'reviewer_a:old' | 'reviewer_a:fail'

/** Picks an account on the simulated sign-in page. */
export const pick = (page: Page, account: Account) => page.locator(`button[value="${account}"]`).click()

/** Signs in from wherever the path is, and ends on it. */
export async function signIn(page: Page, locale: Locale, account: Account = 'reviewer_a', path = '') {
  await page.goto(`/${locale}/dashboard${path}`)
  await page.getByRole('button', { name: TEXT[locale].signIn, exact: true }).click()
  await pick(page, account)
  await expect(page.getByTestId('operator')).toBeVisible()
}

/**
 * Does something that shows a list or a case, and waits for the session read the page makes by itself after
 * that. Left in flight, that read can take a fault meant for a later one, or bring the service's new time in
 * the middle of a clock jump.
 */
export async function withOwnRead(page: Page, action: () => Promise<unknown>) {
  const read = page.waitForResponse(
    (r) => r.url().endsWith('/api/operator/session') && r.request().headers()['tg-background-refresh'] === 'true',
  )
  await action()
  await (await read).finished()
}

/** Signed in and looking at one seeded case. */
export async function openCase(page: Page, locale: Locale, service: Service, kind: string, account: Account = 'reviewer_a') {
  const [id] = await service.seed(kind)
  await signIn(page, locale, account, `/${id}`)
  await expect(page.getByTestId('decision')).toBeVisible()
  return id!
}

/** The case on the screen, as the page is given it: where a test takes the times it expects from. */
export const shownCase = (page: Page): Promise<Case> =>
  page.evaluate(async () => {
    const id = /vrf_[0-9a-f]{32}/.exec(location.pathname)![0]
    return (await (await fetch(`/api/operator/verifications/${id}`)).json()).data
  })

/** A line of the evidence section; one with a time has it from the case. */
export async function expectEvidence(page: Page, locale: Locale, line: string) {
  const evidence = page.getByTestId('evidence')
  if (!line.includes('{time}')) return expect(evidence).toContainText(line)
  const t = TEXT[locale]
  const held = (await shownCase(page)).evidence
  const at = line === t.evidence.until ? held.collect_by : line === t.evidence.used ? held.consumed_at
    : line === t.evidence.blocked || line === t.blockedAt ? held.blocked_at : held.expires_at
  await expect(evidence).toContainText(await timeText(page, locale, line, at!))
}

export const decision = (page: Page) => page.getByTestId('decision')
export const reasonBox = (page: Page, locale: Locale) => decision(page).getByLabel(TEXT[locale].reason)
export const dialog = (page: Page) => page.getByRole('dialog')

/** Types a reason and opens the confirmation step. */
export async function choose(page: Page, locale: Locale, what: 'approve' | 'reject', reason: string = GOOD_REASON) {
  await reasonBox(page, locale).fill(reason)
  await decision(page).getByRole('button', { name: TEXT[locale][what], exact: true }).click()
  await expect(dialog(page)).toBeVisible()
}

export const confirmButton = (page: Page, locale: Locale, what: 'approve' | 'reject') =>
  dialog(page).getByRole('button', { name: TEXT[locale][what === 'approve' ? 'confirmApprove' : 'confirmReject'], exact: true })

export async function confirm(page: Page, locale: Locale, what: 'approve' | 'reject') {
  const box = dialog(page).getByRole('checkbox')
  if (what === 'approve' && (await box.count())) await box.check()
  await confirmButton(page, locale, what).click()
}

/** A second person, in a browser of their own. */
export async function another(browser: Browser, baseURL: string, locale: Locale, account: Account, path: string) {
  const context = await browser.newContext({ baseURL, timezoneId: ZONE })
  const page = await context.newPage()
  await signIn(page, locale, account, path)
  return { context, page }
}

export const screen = checkScreen
