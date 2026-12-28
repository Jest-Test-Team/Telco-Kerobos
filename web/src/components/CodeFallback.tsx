'use client'

import { useLocale, useTranslations } from 'next-intl'
import { useState } from 'react'
import { api, newId } from '@/lib/api'
import { pauseFor, pauseLeft, useNow, usePauseText, type Pause } from '@/lib/time'
import type { Channel } from '@/shared/types'
import type { StepProps } from './VerifyFlow'
import { ErrorText, Heading, Live, Masked } from './ui'

export function CodeFallback({ snapshot, receive, restart }: StepProps) {
  const t = useTranslations()
  const locale = useLocale()
  useNow() // renders each second while a pause counts down
  const pauseText = usePauseText()
  const [busy, setBusy] = useState<Channel | null>(null)
  const [error, setError] = useState<'noSms' | 'noVoice' | 'cantSend' | 'failed' | null>(null)
  const [pause, setPause] = useState<Pause | null>(null)
  const { view } = snapshot
  const waiting = pause !== null && pauseLeft(pause) > 0
  const reason = view.network_check.result

  const send = async (channel: Channel) => {
    setBusy(channel)
    setError(null)
    setPause(null)
    const reply = await api('POST', '/code', { channel, locale, press_id: newId() })
    if (!receive(reply)) {
      const problem = reply.state === 'problem' ? reply.problem : undefined
      if (problem?.code === 'rate_limited' && problem.retry_after_seconds) {
        setPause(pauseFor(problem.limit_scope ?? 'ip', problem.retry_after_seconds))
      } else if (problem?.code === 'provider_unavailable') setError(channel === 'sms' ? 'noSms' : 'noVoice')
      // Sending may be held for up to 24 hours, so this does not suggest pressing again now.
      else if (problem?.code === 'service_unavailable') setError('cantSend')
      else if (problem && ['invalid_state', 'verification_expired', 'attempts_exhausted', 'send_limit_reached'].includes(problem.code)) {
        receive(await api('GET'))
      } else setError('failed')
    }
    setBusy(null)
  }

  return (
    <div className="space-y-4">
      <Heading>{t('fallback.title')}</Heading>
      {reason !== 'confirmed' && <p>{t(`fallback.${reason}`)}</p>}
      <p>{t.rich('fallback.willSend', { number: () => <Masked value={view.phone_masked} /> })}</p>
      <Live>{error && <ErrorText>{t(`fallback.${error}`)}</ErrorText>}</Live>
      {pause && waiting && <div role="group"><ErrorText id="pause">{pauseText(pause)}</ErrorText></div>}
      <div className="flex flex-col gap-3">
        {(['sms', 'voice'] as const).map((channel) =>
          view.next_actions.includes(channel === 'sms' ? 'send_sms' : 'send_voice') && (
            <button key={channel} type="button" className={channel === 'sms' ? 'btn-primary' : 'btn-secondary'}
              disabled={busy !== null || waiting} aria-describedby={waiting ? 'pause' : undefined} onClick={() => void send(channel)}>
              {busy === channel ? t('fallback.sending') : t(`fallback.${channel}`)}
            </button>
          ))}
        <button type="button" className="btn-secondary" onClick={restart}>{t('common.differentNumber')}</button>
        {pause && waiting && <button type="button" className="btn-secondary" onClick={restart}>{t('common.startAgain')}</button>}
      </div>
    </div>
  )
}
