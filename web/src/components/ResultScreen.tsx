'use client'

import { useTranslations } from 'next-intl'
import { useCallback, useEffect, useRef, useState } from 'react'
import { api } from '@/lib/api'
import { jumped, moment, since, useFormats, useNow, type Moment } from '@/lib/time'
import type { StepProps } from './VerifyFlow'
import { ErrorText, Heading, Live, Masked } from './ui'

/** The states in which our server has nothing about the verification to show. */
export function NotShown({ kind, onRestart }: { kind: 'session_ended' | 'not_found'; onRestart: () => void }) {
  const t = useTranslations()
  if (kind === 'session_ended') {
    return (
      <div className="space-y-4">
        <Heading>{t('result.sessionTitle')}</Heading>
        <p>{t('result.sessionBody')}</p>
      </div>
    )
  }
  return (
    <div className="space-y-4">
      <Heading>{t('result.notFoundTitle')}</Heading>
      <button type="button" className="btn-primary" onClick={onRestart}>{t('common.startAgain')}</button>
    </div>
  )
}

export function ResultScreen(props: StepProps) {
  return props.snapshot.view.status === 'manual_review' ? <WaitingForReview {...props} /> : <Final {...props} />
}

function Final({ snapshot, restart }: StepProps) {
  const t = useTranslations()
  const { clock, dateTime } = useFormats()
  const { view } = snapshot
  const number = () => <Masked value={view.phone_masked} />
  const reference = <p>{t('common.reference', { reference: view.support_reference })}</p>
  const canRestart = view.next_actions.includes('restart')

  const [title, body, action]: [string, React.ReactNode, 'done' | 'restart' | 'both'] = (() => {
    switch (view.status) {
      case 'verified':
        return [
          t('result.verifiedTitle'),
          <>
            <p>{t.rich('result.control', { number })}</p>
            <dl className="grid grid-cols-[auto_1fr] gap-x-4">
              {view.method && (<><dt className="font-medium">{t('result.method')}</dt><dd>{t(`result.methods.${view.method}`)}</dd></>)}
              {view.completed_at && (<><dt className="font-medium">{t('result.when')}</dt><dd>{dateTime(Date.parse(view.completed_at))}</dd></>)}
            </dl>
          </>,
          'done',
        ]
      case 'approved':
        return [t('result.approvedTitle'), <><p>{t('result.approvedBody')}</p><p><Masked value={view.phone_masked} /></p></>, 'done']
      case 'denied':
        return [t('result.deniedTitle'), reference, canRestart ? 'both' : 'done']
      case 'failed':
        return [
          t('result.failedTitle'),
          <>
            {view.restart_available_at && <p>{t('result.failedPause', { time: clock(Date.parse(view.restart_available_at)) })}</p>}
            {reference}
          </>,
          'restart',
        ]
      case 'expired':
        return view.expired_reason === 'review_timeout'
          ? [t('result.reviewTimeoutTitle'), <><p>{t('result.reviewTimeoutBody')}</p>{reference}</>, 'restart']
          : [t('result.timeoutTitle'), reference, 'restart']
      default:
        return [t('result.unavailableTitle'), <><p>{t('result.unavailableBody')}</p>{reference}</>, 'restart']
    }
  })()

  return (
    <div className="space-y-4">
      <Heading>{view.status === 'verified' || view.status === 'approved' ? <><span aria-hidden="true">✓ </span>{title}</> : title}</Heading>
      {body}
      <div className="flex flex-col gap-3">
        {action !== 'restart' && <button type="button" className="btn-primary" onClick={restart}>{t('common.done')}</button>}
        {action !== 'done' && (
          <button type="button" className={action === 'both' ? 'btn-secondary' : 'btn-primary'} onClick={restart}>{t('common.startAgain')}</button>
        )}
      </div>
    </div>
  )
}

const POLL_MS = 30_000

function WaitingForReview({ snapshot, receive }: StepProps) {
  const t = useTranslations()
  const { clock } = useFormats()
  const now = useNow()
  const { view, serverTime, readAt, tookMs } = snapshot
  const closesAt = Date.parse(view.expires_at)
  const [failed, setFailed] = useState(false)
  const [checking, setChecking] = useState(false)
  /** When the next check of our own is due: so long after a moment. */
  const nextCheck = useRef({ from: readAt, ms: POLL_MS })
  /** The one extra check at closing time. */
  const atClose = useRef<'ahead' | 'due' | 'asked'>('ahead')
  const busy = useRef(false)
  /** Retry-After of the last answer: no check of our own before this. */
  const retryAfter = useRef<{ from: Moment; ms: number } | null>(null)
  /** The answer already asked about after a jump of this device's clock. */
  const jumpAsked = useRef<Moment | null>(null)

  const check = useCallback(async () => {
    if (busy.current) return
    busy.current = true
    setChecking(true)
    nextCheck.current = { from: moment(), ms: POLL_MS }
    const reply = await api('GET')
    if (receive(reply)) {
      setFailed(false)
      retryAfter.current = null
    } else {
      setFailed(true)
      const retry = reply.state === 'problem' ? reply.problem.retry_after_seconds : undefined
      if (retry) {
        retryAfter.current = { from: moment(), ms: retry * 1000 }
        nextCheck.current = { from: moment(), ms: Math.max(retry * 1000, POLL_MS) }
      }
    }
    setChecking(false)
    busy.current = false
  }, [receive])

  useEffect(() => {
    if (document.visibilityState !== 'visible') return
    const ahead = jumped(readAt)
    // Remembered once due: an answer that was slow to arrive carries an old server time. A time reached by
    // a jump of this device's clock does not count. This check is made only once, so it allows for the time
    // the request took: asking before the closing time would leave the answer for the next 30-second check.
    if (atClose.current === 'ahead' && !ahead && serverTime + since(readAt) - tookMs >= closesAt) atClose.current = 'due'
    // It waits for a check in flight and for Retry-After.
    const free = !busy.current && (!retryAfter.current || since(retryAfter.current.from) >= retryAfter.current.ms)
    const closed = atClose.current === 'due' && free
    if (closed) atClose.current = 'asked'
    // After such a jump, ask once for the service's time rather than trust this device's.
    const afterJump = ahead && free && jumpAsked.current !== readAt
    if (afterJump) jumpAsked.current = readAt
    // A Retry-After still holds if a later check by the person failed without one.
    if (closed || afterJump || (free && since(nextCheck.current.from) >= nextCheck.current.ms)) void check()
  }, [now, serverTime, readAt, tookMs, closesAt, check, checking])

  const closingSoon = closesAt - (serverTime + since(readAt)) <= 5 * 60_000

  return (
    <div className="space-y-4">
      <Heading>{t('review.title')}</Heading>
      <p>{t('review.person')}</p>
      <p>{t('review.incomplete')}</p>
      <p>{t('review.closes', { time: clock(closesAt) })}</p>
      <dl className="grid grid-cols-[auto_1fr] gap-x-4">
        <dt className="font-medium">{t('review.number')}</dt><dd><Masked value={view.phone_masked} /></dd>
        <dt className="font-medium">{t('review.reference')}</dt><dd>{view.support_reference}</dd>
        <dt className="font-medium">{t('review.checked')}</dt><dd data-testid="last-checked">{clock(readAt.wall)}</dd>
      </dl>
      <Live>{failed && <ErrorText>{t('review.stale', { time: clock(readAt.wall) })}</ErrorText>}</Live>
      {/* Announced once, when five minutes are left. */}
      <div aria-live="polite" className="sr-only" data-testid="closing-announcement">
        {closingSoon ? t('review.closes', { time: clock(closesAt) }) : ''}
      </div>
      <button type="button" className="btn-primary" disabled={checking} onClick={() => void check()}>{t('review.check')}</button>
      <p>{t('review.return')}</p>
    </div>
  )
}
