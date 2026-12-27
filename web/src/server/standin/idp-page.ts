/**
 * The page of the simulated sign-in service. It belongs to the stand-in: it takes no password, checks nothing
 * about who is asking, and exists only so that a demo and its tests can be "signed in" as a made-up operator.
 */
import type { StandIn } from './core.ts'
import { ACCOUNTS, type AccountName } from './operator.ts'

const TEXT = {
  en: {
    banner: 'Demo: simulated network. All providers are simulated and nothing real is sent.',
    title: 'Simulated sign-in (fake)',
    intro: 'This is not a real sign-in page. It is part of the demo stand-in: there is no password, and these people do not exist.',
    pick: 'Sign in as',
    reviewer_a: 'Test Reviewer A (can review)', reviewer_b: 'Test Reviewer B (can review)',
    viewer: 'Test Viewer (view only)', stranger: 'Someone without dashboard access',
    other: 'Try a sign-in that goes wrong',
    old: 'Reuse an old sign-in as Test Reviewer A', fail: 'Fail the sign-in',
    expired: 'That sign-in expired. Go back to the dashboard and try again.',
  },
  'zh-Hant-TW': {
    banner: '示範：模擬電信網路。所有服務供應商均為模擬，不會實際傳送任何訊息。',
    title: '模擬登入（假的）',
    intro: '這不是真正的登入頁面。它是示範替身的一部分：不需要密碼，這些人員也並不存在。',
    pick: '登入身分',
    reviewer_a: '測試審核員 A（可審核）', reviewer_b: '測試審核員 B（可審核）',
    viewer: '測試檢視員（僅能檢視）', stranger: '沒有儀表板權限的人',
    other: '模擬登入出問題',
    old: '沿用舊的登入（測試審核員 A）', fail: '讓登入失敗',
    expired: '此次登入已失效，請回到儀表板再試一次。',
  },
} as const

const escape = (value: string) =>
  value.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`)

const button = 'display:block;width:100%;min-height:44px;margin:8px 0;padding:8px 12px;font:inherit;border:1px solid #64748b;border-radius:6px;background:#fff;color:#0f172a;cursor:pointer'

function html(lang: keyof typeof TEXT, content: string): string {
  const t = TEXT[lang]
  return `<!doctype html><html lang="${lang}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="robots" content="noindex"><title>${t.title}</title></head>
<body style="margin:0;background:#f8fafc;color:#0f172a;font-family:system-ui,sans-serif;line-height:1.5">
<header><div role="note" data-testid="simulated-banner" style="background:#fef3c7;color:#451a03;border-bottom:1px solid #b45309;padding:8px 16px;text-align:center">${t.banner}</div></header>
<main style="max-width:28rem;margin:0 auto;padding:16px">${content}</main></body></html>`
}

/** `GET`: the choices. `POST`: one was picked; answers where to go next. */
export function idpPage(standIn: StandIn, params: URLSearchParams): { status: number; html: string } | { redirect: string } {
  const lang = params.get('ui_locales') === 'zh-Hant-TW' ? 'zh-Hant-TW' : 'en'
  const t = TEXT[lang]
  const state = params.get('state') ?? ''
  const choice = params.get('choice')
  if (choice) {
    const [who, outcome = 'ok'] = choice.split(':')
    const account = ACCOUNTS.find((a): a is AccountName => a === who)
    const target = account && ['ok', 'old', 'fail'].includes(outcome)
      ? standIn.operators.signIn(state, account, outcome as 'ok' | 'old' | 'fail')
      : null
    if (target) return { redirect: target }
  }
  if (!standIn.operators.knows(state)) {
    return { status: 400, html: html(lang, `<h1>${t.title}</h1><p>${t.expired}</p>`) }
  }
  const pick = (value: string, text: string) => `<button type="submit" name="choice" value="${value}" style="${button}">${text}</button>`
  return {
    status: 200,
    html: html(lang, `<h1>${t.title}</h1><p>${t.intro}</p>
<form method="post"><input type="hidden" name="state" value="${escape(state)}"><input type="hidden" name="ui_locales" value="${lang}">
<h2>${t.pick}</h2>${ACCOUNTS.map((a) => pick(a, t[a])).join('')}
<h2>${t.other}</h2>${pick('reviewer_a:old', t.old)}${pick('reviewer_a:fail', t.fail)}</form>`),
  }
}
