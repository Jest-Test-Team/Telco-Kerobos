'use client'

import { useTranslations } from 'next-intl'
import { useEffect, useRef } from 'react'

/** The masked number, with a spoken form that names only its last digits. */
export function Masked({ value }: { value: string }) {
  const t = useTranslations('common')
  return (
    <span className="whitespace-nowrap">
      <span aria-hidden="true">{value}</span>
      <span className="sr-only">{t('endingIn', { digits: value.slice(-3).split('').join(' ') })}</span>
    </span>
  )
}

/** A step's heading. Focus moves to it when the step changes, not on the first load. */
let anyStepShown = false
export function Heading({ children }: { children: React.ReactNode }) {
  const ref = useRef<HTMLHeadingElement>(null)
  useEffect(() => {
    if (anyStepShown) ref.current?.focus()
    anyStepShown = true
  }, [])
  return <h1 ref={ref} tabIndex={-1}>{children}</h1>
}

export function ErrorText({ id, children }: { id?: string; children: React.ReactNode }) {
  return (
    <p id={id} className="error">
      <span aria-hidden="true">⚠</span>
      <span>{children}</span>
    </p>
  )
}

/** Always in the page, so that text put into it is announced. */
export function Live({ children }: { children?: React.ReactNode }) {
  return <div role="status" aria-live="polite" className="space-y-2">{children}</div>
}
