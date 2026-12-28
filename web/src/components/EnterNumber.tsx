'use client'

import { useLocale, useTranslations } from 'next-intl'
import { useEffect, useRef } from 'react'
import { pauseLeft, useNow, usePauseText, type Pause } from '@/lib/time'
import { COUNTRIES, DEMO_SCENARIOS, type Country, type DemoScenario } from '@/shared/types'
import { ErrorText, Heading, Live } from './ui'

export interface FormValues {
  country: Country
  phone: string
  scenario: DemoScenario
}
export const emptyForm: FormValues = { country: 'GB', phone: '', scenario: 'network_confirms' }
export type FormError = 'invalid_number' | 'unsupported_number' | 'start_failed'

export function EnterNumber({ values, onChange, error, pause, onPauseOver, onSubmit }: {
  values: FormValues
  onChange: (values: FormValues) => void
  error: FormError | null
  pause: Pause | null
  onPauseOver: () => void
  onSubmit: (locale: string) => void
}) {
  const t = useTranslations()
  const locale = useLocale()
  const now = useNow()
  const pauseText = usePauseText()
  const phone = useRef<HTMLInputElement>(null)
  const waiting = pause !== null && pauseLeft(pause) > 0
  const fieldError = error === 'invalid_number' || error === 'unsupported_number'

  useEffect(() => { if (fieldError) phone.current?.focus() }, [fieldError, error])
  useEffect(() => { if (pause && pauseLeft(pause) <= 0) onPauseOver() }, [pause, now, onPauseOver])

  return (
    <form
      // `post` so that a number can never end up in the address bar.
      method="post"
      noValidate
      className="space-y-4"
      onSubmit={(event) => {
        event.preventDefault()
        if (!waiting) onSubmit(locale)
      }}
    >
      <Heading>{t('form.title')}</Heading>
      <div>
        <label htmlFor="country" className="mb-1 block font-medium">{t('form.country')}</label>
        <select id="country" className="field" value={values.country} onChange={(e) => onChange({ ...values, country: e.target.value as Country })}>
          {COUNTRIES.map((country) => <option key={country} value={country}>{t(`form.countries.${country}`)}</option>)}
        </select>
      </div>
      <div className="space-y-1">
        <label htmlFor="phone" className="block font-medium">{t('form.phone')}</label>
        <input
          ref={phone} id="phone" type="tel" inputMode="tel" autoComplete="tel" className="field"
          value={values.phone} onChange={(e) => onChange({ ...values, phone: e.target.value })}
          aria-invalid={fieldError} aria-describedby={fieldError ? 'phone-error intro' : 'intro'}
        />
        {fieldError && (
          <ErrorText id="phone-error">
            {error === 'unsupported_number' ? t('form.unsupported') : values.country === 'GB' ? t('form.invalidExample') : t('form.invalid')}
          </ErrorText>
        )}
      </div>
      <p id="intro">{t('form.intro')}</p>
      <Live>
        {error === 'start_failed' && <ErrorText>{t('form.startFailed')}</ErrorText>}
      </Live>
      {/* Not live: a countdown must not be read out every second. */}
      {pause && waiting && <div role="group"><ErrorText id="pause">{pauseText(pause)}</ErrorText></div>}
      <button type="submit" className="btn-primary w-full" disabled={waiting} aria-describedby={waiting ? 'pause' : undefined}>{t('form.continue')}</button>
      <div className="border-t border-slate-300 pt-4">
        <label htmlFor="scenario" className="mb-1 block font-medium">{t('form.scenario')}</label>
        <select id="scenario" className="field" value={values.scenario} onChange={(e) => onChange({ ...values, scenario: e.target.value as DemoScenario })}>
          {DEMO_SCENARIOS.map((scenario) => <option key={scenario} value={scenario}>{t(`scenario.${scenario}`)}</option>)}
        </select>
      </div>
    </form>
  )
}
