'use client'

import { useLocale, useTranslations } from 'next-intl'
import { useEffect, useRef, useState } from 'react'
import { api, newId } from '@/lib/api'
import { countdown, jumped, moment, pauseFor, pauseLeft, since, useNow, usePauseText, type Moment, type Pause } from '@/lib/time'
import type { Channel, Problem } from '@/shared/types'
import { SimulatedInbox } from './SimulatedInbox'
import type { StepProps } from './VerifyFlow'
import { ErrorText, Heading, Live, Masked } from './ui'

const ASK_AGAIN_MS = 2000
/** After a read of our own fails without a Retry-After: 2, 4, 8, 16, then every 30 seconds. */
const backoffMs = (failures: number) => Math.min(1000 * 2 ** failures, 30_000)

type Message =
  | { key: 'incomplete' | 'outcomeUnknown' | 'submitFailed' | 'cantResend' | 'expired' }
  | { key: 'incorrect'; count: number }
  | { key: 'resent' }

export function EnterCode({ snapshot, receive, restart }: StepProps) {
  const t = useTranslations()
  const locale = useLocale()
  const now = useNow()
  const pauseText = usePauseText()
  const input = useRef<HTMLInputElement>(null)
  const [value, setValue] = useState('')
  const [busy, setBusy] = useState<'submit' | 'send' | null>(null)
  const [message, setMessage] = useState<Message | null>(null)
  const [pause, setPause] = useState<Pause | null>(null)
  const [noMore, setNoMore] = useState(false)
  const press = useRef<{ id: string; code: string } | null>(null)
  const asked = useRef<{ what: string; at: Moment } | null>(null)
  const reading = useRef(false)
  /** Our own reads that failed since the answer read at `answer`, and the wait the last one set. */
  const failed = useRef<{ answer: Moment; count: number; from: Moment; ms: number } | null>(null)

  const { view, serverTime, readAt, late } = snapshot
  const code = view.code!
  const serverNow = serverTime + since(readAt)
  const codeEnds = Date.parse(code.expires_at)
  const allEnds = Date.parse(view.expires_at)
  const codeExpired = serverNow >= codeEnds
  const resendWait = Date.parse(code.resend_available_at) - serverNow
  const waiting = pause !== null && pauseLeft(pause) > 0
  const codesPaused = waiting && pause.scope === 'code_checks'

  // When a clock runs out, ask the service what that means rather than deciding here.
  // This device can get there a moment early (the service's times may be whole seconds), so an
  // answer that the verification is still open is not the last word: ask about its end again.
  useEffect(() => {
    const over = serverNow >= allEnds
    // After a jump of this device's clock the countdown may be wrong, and an answer taken in late may be out of
    // date (with a steady clock that ran through the sleep, nothing jumped): a new answer puts it right.
    const due = late || jumped(readAt) ? `jump ${readAt.wall}`
      : over ? `all ${view.expires_at}` : codeExpired ? `code ${code.expires_at}` : null
    if (!due || reading.current) return
    // A newer answer, from whatever asked for it, ends the wait and the count.
    const failure = failed.current?.answer === readAt ? failed.current : null
    if (failure && since(failure.from) < failure.ms) return
    if (asked.current?.what === due && !(over && since(asked.current.at) >= ASK_AGAIN_MS)) return
    asked.current = { what: due, at: moment() }
    reading.current = true
    void api('GET').then((reply) => {
      reading.current = false
      if (receive(reply)) return
      asked.current = null
      const count = (failure?.count ?? 0) + 1
      const retry = reply.state === 'problem' ? reply.problem.retry_after_seconds : undefined
      failed.current = { answer: readAt, count, from: moment(), ms: retry ? retry * 1000 : backoffMs(count) }
    })
  }, [now, serverNow, readAt, late, allEnds, codeExpired, view.expires_at, code.expires_at, receive])

  // "The current code still works" stops being true when that code expires.
  useEffect(() => {
    if (codeExpired) setMessage((shown) => (shown?.key === 'cantResend' ? null : shown))
  }, [codeExpired])

  const limited = (problem: Problem) => {
    if (problem.code !== 'rate_limited' || !problem.retry_after_seconds) return false
    setPause(pauseFor(problem.limit_scope ?? 'ip', problem.retry_after_seconds))
    return true
  }
  const follow = async (problem: Problem) => {
    if (!['invalid_state', 'attempts_exhausted', 'verification_expired', 'code_expired'].includes(problem.code)) return false
    receive(await api('GET'))
    return true
  }

  const submit = async () => {
    const digits = value.replace(/\s/g, '')
    if (!/^\d{6}$/.test(digits)) {
      setMessage({ key: 'incomplete' })
      input.current?.focus()
      return
    }
    setBusy('submit')
    setMessage(null)
    // A repeat after a lost answer keeps its id, so it is not counted twice.
    if (press.current?.code !== digits) press.current = { id: newId(), code: digits }
    const reply = await api('POST', '/otp', { code: digits, press_id: press.current.id })
    if (receive(reply)) press.current = null
    else {
      const problem = reply.state === 'problem' ? reply.problem : undefined
      if (problem?.code === 'code_incorrect') {
        press.current = null
        setMessage({ key: 'incorrect', count: problem.attempts_remaining ?? 0 })
        input.current?.focus()
        input.current?.select()
      } else if (problem?.code === 'check_outcome_unknown') {
        press.current = null
        setMessage({ key: 'outcomeUnknown' })
      } else if (problem && limited(problem)) press.current = null
      else if (problem && (await follow(problem))) {
        press.current = null
        if (problem.code === 'code_expired') setMessage({ key: 'expired' })
      } else setMessage({ key: 'submitFailed' })
    }
    setBusy(null)
  }

  const send = async (channel: Channel) => {
    setBusy('send')
    setMessage(null)
    setPause(null)
    const reply = await api('POST', '/code', { channel, locale, press_id: newId() })
    if (receive(reply)) {
      if (reply.state === 'view' && reply.view.status === 'code_sent') {
        setValue('')
        press.current = null
        setMessage({ key: 'resent' })
      }
    } else {
      const problem = reply.state === 'problem' ? reply.problem : undefined
      if (problem?.code === 'send_limit_reached') {
        setNoMore(true)
        // This page was behind, for example after a send from another tab.
        receive(await api('GET'))
      } else if (!problem || (!limited(problem) && !(await follow(problem)))) {
        setMessage({ key: 'cantResend' })
        // The answer may have been lost after the code went out.
        if (reply.state === 'network') receive(await api('GET'))
      }
    }
    setBusy(null)
  }

  const number = () => <Masked value={view.phone_masked} />
  const resends = (['sms', 'voice'] as const).filter((channel) =>
    view.next_actions.includes(channel === code.channel ? 'resend_code' : channel === 'sms' ? 'send_sms' : 'send_voice'),
  )
  // What the service offers decides this; nothing here counts sends.
  const noSends = noMore || resends.length === 0
  const resendLabel = (channel: Channel) => {
    if (channel === code.channel) {
      const base = channel === 'sms' ? 'resend' : 'recall'
      return resendWait > 0 ? t(`code.${base}In`, { time: countdown(resendWait) }) : t(`code.${base}`)
    }
    return t(`fallback.${channel}`)
  }
  const shownError = message && message.key !== 'resent' ? message : null
  const expired = codeExpired || message?.key === 'expired'

  return (
    <div className="space-y-4">
      <Heading>{t('code.title')}</Heading>
      <p>{t.rich(code.channel === 'sms' ? 'code.sentTo' : 'code.calling', { number })}</p>
      {code.delivery === 'unknown' && (
        <p className="notice">
          <span aria-hidden="true">ⓘ</span>
          {noSends ? t('code.unknownDeliveryNoMore')
            : resendWait > 0 ? t('code.unknownDeliveryIn', { time: countdown(resendWait) }) : t('code.unknownDelivery')}
        </p>
      )}
      <form method="post" noValidate className="space-y-2" onSubmit={(event) => { event.preventDefault(); void submit() }}>
        <label htmlFor="code" className="block font-medium">{t('code.label')}</label>
        <input
          ref={input} id="code" className="field text-xl tracking-widest" inputMode="numeric" autoComplete="one-time-code"
          value={value} onChange={(e) => setValue(e.target.value)} disabled={codesPaused}
          aria-invalid={message?.key === 'incorrect' || message?.key === 'incomplete'}
          aria-describedby={shownError ? 'code-message' : undefined}
        />
        <Live>
          {shownError && (
            <ErrorText id="code-message">
              {shownError.key === 'incorrect' ? t('code.incorrect', { count: shownError.count })
                : shownError.key === 'outcomeUnknown' && noSends ? t('code.outcomeUnknownNoMore')
                : shownError.key === 'cantResend' && codeExpired ? t('fallback.cantSend')
                : t(`code.${shownError.key}`)}
            </ErrorText>
          )}
          {codeExpired && message?.key !== 'expired' && <ErrorText>{t('code.expired')}</ErrorText>}
          {message?.key === 'resent' && <p className="notice"><span aria-hidden="true">✓</span>{t('code.resent')}</p>}
          {noSends && <p className="notice"><span aria-hidden="true">ⓘ</span>{t('code.noMore')}</p>}
        </Live>
        {!expired && (
          <p className="text-slate-700">
            {codeEnds <= allEnds
              ? t('code.expiresIn', { time: countdown(codeEnds - serverNow) })
              : t('code.verificationExpiresIn', { time: countdown(allEnds - serverNow) })}
          </p>
        )}
        {pause && waiting && <div role="group"><ErrorText id="pause">{pauseText(pause)}</ErrorText></div>}
        <button type="submit" className="btn-primary w-full" disabled={busy !== null || codesPaused}>
          {busy === 'submit' ? t('code.verifying') : t('code.verify')}
        </button>
      </form>
      {!noSends && (
        <div className="flex flex-wrap items-center gap-x-4">
          <span>{t('code.didntGet')}</span>
          {resends.map((channel) => (
            <button key={channel} type="button" className="btn-link text-left"
              disabled={busy !== null || codesPaused || waiting || (channel === code.channel && resendWait > 0)}
              onClick={() => void send(channel)}>
              {resendLabel(channel)}
            </button>
          ))}
        </div>
      )}
      <div className="flex flex-col gap-3">
        <button type="button" className="btn-secondary" onClick={restart}>{t('common.differentNumber')}</button>
        {(codesPaused || (noSends && expired && view.next_actions.includes('restart'))) && <button type="button" className="btn-secondary" onClick={restart}>{t('common.startAgain')}</button>}
      </div>
      <SimulatedInbox sent={code.expires_at} />
    </div>
  )
}
