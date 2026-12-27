'use client'

import { useLocale, useTranslations } from 'next-intl'
import { useEffect, useState } from 'react'
import type { LimitScope } from '@/shared/types'

export function useNow(intervalMs = 1000): number {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), intervalMs)
    return () => clearInterval(timer)
  }, [intervalMs])
  return now
}

export const countdown = (ms: number) => {
  const seconds = Math.max(0, Math.ceil(ms / 1000))
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`
}

export function useFormats() {
  const t = useTranslations('common')
  const locale = useLocale() === 'en' ? 'en-GB' : 'zh-Hant-TW'
  const clock = (at: number) => {
    const time = new Intl.DateTimeFormat(locale, { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).format(at)
    if (new Date(at).toDateString() === new Date().toDateString()) return time
    const day = new Intl.DateTimeFormat(locale, { day: 'numeric', month: 'short' }).format(at)
    return t('tomorrowAt', { day, time })
  }
  const dateTime = (at: number) =>
    new Intl.DateTimeFormat(locale, {
      day: 'numeric', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit', hourCycle: 'h23',
    }).format(at)
  return { clock, dateTime }
}

export interface Pause {
  scope: LimitScope
  /** Local time, ms. */
  until: number
}

/** The wording follows `limit_scope` and never suggests the person is suspected. */
export function usePauseText() {
  const t = useTranslations('wait')
  const { clock } = useFormats()
  return (pause: Pause, now: number): string => {
    if (pause.scope === 'tenant' || pause.scope === 'global' || pause.scope === 'destination') return t('service')
    const family = pause.scope === 'code_checks' ? 'codeChecks' : pause.scope === 'number' ? 'number' : 'source'
    const left = pause.until - now
    return left < 120_000
      ? t(`${family}In`, { time: countdown(left) })
      : t(`${family}At`, { time: clock(pause.until) })
  }
}
