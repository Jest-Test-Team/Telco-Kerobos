'use client'

import { useLocale, useTranslations } from 'next-intl'
import { useEffect, useRef } from 'react'
import { useFormats } from '@/lib/time'
import type { Case, Signal } from '@/shared/operator'
import { useDash } from './context'

/** Which of the contract's outcomes this is, told apart the way the draft names them. */
export function statusKey(c: Case): string {
  if (c.review.state === 'closed') return 'closed'
  if (c.status === 'unavailable' && c.decision_reasons.includes('review_queue_full')) return 'queueFull'
  if (c.status === 'denied' && c.review.state === 'rejected') return 'rejected'
  if (c.status === 'expired' && c.review.state === 'expired') return 'reviewExpired'
  if (['code_available', 'code_sent', 'checking_network'].includes(c.status)) return 'inProgress'
  return c.status
}

export const SIGNAL_ICON = { detected: '!', not_detected: '○', not_checked: '–', unavailable: '×' } as const

export function Icon({ children }: { children: React.ReactNode }) {
  return <span aria-hidden="true" className="inline-block w-5 shrink-0 text-center font-bold">{children}</span>
}

/** Only `detected` uses the warning colour; no answer and not checked are never shown as safe. */
export const signalClass = (state: Signal['state']) =>
  state === 'detected' ? 'warning' : state === 'not_detected' ? 'flex gap-2 rounded-md border border-slate-300 p-3' : 'unknown'

/** Times of today show the hour; other days show the day too. */
export function useTimes() {
  const { clock } = useFormats()
  const locale = useLocale() === 'en' ? 'en-GB' : 'zh-Hant-TW'
  const at = (iso: string) => clock(Date.parse(iso))
  const full = (iso: string) =>
    new Intl.DateTimeFormat(locale, { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).format(
      Date.parse(iso),
    )
  return { at, full }
}

export function Placeholders({ label }: { label: string }) {
  return (
    <div role="status" className="space-y-2">
      <span className="sr-only">{label}</span>
      {[0, 1, 2].map((i) => (
        <div key={i} aria-hidden="true" className="h-10 animate-pulse rounded-md bg-slate-200 motion-reduce:animate-none" />
      ))}
    </div>
  )
}

/** A failed read, with a way to try again. */
export function LoadFailed({ message, code, retry, onRetry }: { message: string; code: string; retry?: number; onRetry: () => void }) {
  const t = useTranslations()
  return (
    <div className="space-y-3">
      <div role="alert" className="warning">
        <Icon>⚠</Icon>
        <div>
          <p>{message}</p>
          {code === 'not_implemented' && <p>{t('dash.notImplemented')}</p>}
          {retry && <p>{t('dash.retryIn', { seconds: retry })}</p>}
        </div>
      </div>
      <button type="button" className="btn-secondary" onClick={onRetry}>{t('common.tryAgain')}</button>
    </div>
  )
}

/**
 * A confirmation step. The keyboard stays inside, Escape closes it without doing anything, and focus
 * returns to the button that opened it. Focus starts on the heading, not on the button that acts.
 */
export function Dialog({ title, busy, onClose, children }: { title: string; busy: boolean; onClose: () => void; children: React.ReactNode }) {
  const t = useTranslations()
  const ref = useRef<HTMLDialogElement>(null)
  const heading = useRef<HTMLHeadingElement>(null)
  useEffect(() => {
    const dialog = ref.current!
    const opener = document.activeElement as HTMLElement | null
    dialog.showModal()
    heading.current?.focus()
    return () => {
      dialog.close()
      if (opener?.isConnected) opener.focus()
    }
  }, [])
  return (
    <dialog
      ref={ref}
      className="dialog"
      aria-labelledby="dialog-title"
      onKeyDown={(event) => {
        if (event.key !== 'Escape') return
        event.preventDefault()
        if (!busy) onClose()
      }}
      onCancel={(event) => event.preventDefault()}
    >
      {/* The page's own notice is behind the backdrop while this is open. */}
      <p className="text-sm">{t('dash.simulated')}</p>
      <h2 id="dialog-title" ref={heading} tabIndex={-1}>{title}</h2>
      {children}
    </dialog>
  )
}

export function Link({ to, children, className, current }: { to: string; children: React.ReactNode; className?: string; current?: boolean }) {
  const { navigate } = useDash()
  return (
    <a
      href={to}
      className={className ?? 'btn-link'}
      aria-current={current ? 'page' : undefined}
      onClick={(event) => {
        if (event.metaKey || event.ctrlKey || event.shiftKey || event.button !== 0) return
        event.preventDefault()
        navigate(to)
      }}
    >
      {children}
    </a>
  )
}

/** What to say after an outcome we don't know: it depends on where reading the case again stands. */
export const unknownKey = (reading: boolean, unread: boolean) =>
  reading ? 'dash.decision.unknownReading' : unread ? 'dash.decision.unknownNotRead' : 'dash.decision.unknown'
