'use client'

import { NextIntlClientProvider, useTranslations } from 'next-intl'
import { usePathname } from 'next/navigation'
import { useEffect, useState } from 'react'
import en from '../../messages/en.json'
import zh from '../../messages/zh-Hant-TW.json'
import type { Locale } from '@/i18n/routing'
import { Banner } from './Banner'

const messages = { en, 'zh-Hant-TW': zh }

/**
 * Switching language swaps the text in place, so the person stays on the same step with what they typed.
 * The address changes without a navigation, so a reload keeps the choice.
 */
export function LocaleShell({ initialLocale, children }: { initialLocale: Locale; children: React.ReactNode }) {
  const [locale, setLocale] = useState(initialLocale)
  // The dashboard names its own pages: the title carries the waiting count.
  const dashboard = /^\/[^/]+\/dashboard(\/|$)/.test(usePathname())

  useEffect(() => {
    document.documentElement.lang = locale
    if (!dashboard) document.title = messages[locale].meta.title
  }, [locale, dashboard])

  const change = (next: Locale) => {
    setLocale(next)
    window.history.replaceState(window.history.state, '', window.location.pathname.replace(/^\/[^/]+/, `/${next}`) + window.location.search)
    document.cookie = `NEXT_LOCALE=${next}; path=/; SameSite=Strict`
  }

  return (
    <NextIntlClientProvider locale={locale} messages={messages[locale]} timeZone="UTC">
      <Frame locale={locale} change={change} wide={dashboard}>{children}</Frame>
    </NextIntlClientProvider>
  )
}

function Frame({ locale, change, wide, children }: { locale: Locale; change: (next: Locale) => void; wide: boolean; children: React.ReactNode }) {
  const t = useTranslations()
  return (
    <>
      <header>
        <Banner>{t('banner')}</Banner>
        <nav aria-label={t('switch.label')} className={`mx-auto flex ${wide ? 'max-w-5xl' : 'max-w-md'} justify-end gap-3 px-4`}>
          {([['zh-Hant-TW', '中文'], ['en', 'EN']] as const).map(([value, label]) => (
            <button key={value} type="button" lang={value} className="btn-link min-w-11 justify-center aria-pressed:font-bold aria-pressed:no-underline" aria-pressed={locale === value} onClick={() => change(value)}>
              {label}
            </button>
          ))}
        </nav>
      </header>
      <main className={`mx-auto ${wide ? 'max-w-5xl' : 'max-w-md'} px-4 pt-2 pb-12`}>{children}</main>
    </>
  )
}
