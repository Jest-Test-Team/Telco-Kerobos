'use client'

import { useTranslations } from 'next-intl'
import { useEffect, useRef, useState } from 'react'
import { newId } from '@/lib/api'
import { reasonProblem, type Case, type Gap, type ReasonProblem, type SignalName } from '@/shared/operator'
import { ErrorText, Masked, Live } from '../ui'
import type { Notice } from './CaseDetail'
import { useDash } from './context'
import { Dialog, Icon, SIGNAL_ICON, signalClass, useTimes } from './parts'

type Choice = 'approve' | 'reject'

/** Everything with no result: what the service requires, and whatever the signals themselves show. */
function gapsOf(c: Case): Gap[] {
  const gaps = new Set<Gap>(c.review.required_gaps ?? [])
  if (!c.signals) gaps.add('no_risk_checks')
  else {
    for (const [name, s] of Object.entries(c.signals)) {
      if (s.state === 'not_checked' || s.state === 'unavailable') gaps.add(name as SignalName)
    }
  }
  return [...gaps]
}

/** What the operator must have in front of them: a reported risk first, then everything without a result. */
function BeforeDeciding({ found }: { found: Case }) {
  const t = useTranslations()
  const detected = found.signals
    ? (Object.entries(found.signals) as [SignalName, { state: string }][]).filter(([, s]) => s.state === 'detected')
    : []
  return (
    <ul className="space-y-2" data-testid="gaps">
      {detected.map(([name]) => (
        <li key={name} className={signalClass('detected')}>
          <Icon>{SIGNAL_ICON.detected}</Icon>
          {t('dash.pair', { label: t('dash.signalState.detected'), value: t(`dash.signalName.${name}`) })}
        </li>
      ))}
      {gapsOf(found).map((gap) => {
        if (gap === 'no_risk_checks') return <li key={gap} className="unknown"><Icon>×</Icon>{t('dash.signals.none')}</li>
        const state = found.signals?.[gap].state === 'not_checked' ? 'not_checked' : 'unavailable'
        return (
          <li key={gap} className="unknown">
            <Icon>{SIGNAL_ICON[state]}</Icon>
            {t('dash.pair', { label: t(`dash.decision.gap.${state}`), value: t(`dash.signalName.${gap}`) })}
          </li>
        )
      })}
    </ul>
  )
}

export function Decision({ found, load, notice, setNotice, seenWaiting, reloading }: {
  found: Case
  load: () => Promise<boolean>
  notice: Notice | undefined
  setNotice: (notice: Notice | undefined) => void
  seenWaiting: boolean
  reloading: boolean
}) {
  const t = useTranslations()
  const { at } = useTimes()
  const { session, serverNow, call, signInAgain, refreshSession } = useDash()
  const [reason, setReason] = useState('')
  const [fieldError, setFieldError] = useState<ReasonProblem | 'reason_invalid'>()
  const [confirming, setConfirming] = useState<Choice>()
  const [seen, setSeen] = useState(false)
  const [seenError, setSeenError] = useState(false)
  const [saving, setSaving] = useState(false)
  const [refused, setRefused] = useState(false)
  /** The sign-in ran out under this operator, who must be told that what they typed is gone. */
  const [lapsed, setLapsed] = useState(false)
  const sending = useRef(false)
  const press = useRef<{ of: string; id: string }>(undefined)
  const field = useRef<HTMLTextAreaElement>(null)

  const c = found
  const pending = c.status === 'manual_review' && c.review.state === 'pending'
  const proven = c.possession === 'verified'
  const simDetected = c.signals?.sim_swap.state === 'detected' || c.decision_reasons.includes('sim_swap_detected')
  const reviewer = session.operator.permissions.includes('review_verifications')
  const may = (action: Choice) => reviewer && c.review.allowed_actions.includes(action)
  // A number that was never proven has no approve action here, whatever the answer lists.
  const approve = may('approve') && proven
  const reject = may('reject')
  const freshUntil = Date.parse(session.decision_auth_expires_at)
  const stale = refused || serverNow >= freshUntil
  const open = pending && !simDetected && !!c.review.history && (approve || reject)
  const gaps = gapsOf(c)
  const closesAt = c.review.expires_at ? Date.parse(c.review.expires_at) : undefined
  const closingSoon = pending && closesAt !== undefined && closesAt - serverNow <= 5 * 60_000

  useEffect(() => {
    if (!open || !stale) return
    if (reason || confirming) setLapsed(true)
    setReason('')
    setConfirming(undefined)
  }, [open, stale, reason, confirming])
  useEffect(() => { if (!pending) { setConfirming(undefined); setReason('') } }, [pending])
  // A new version of the case is checked again from the start.
  useEffect(() => { setSeen(false) }, [c.review.version])

  const fieldMessage = fieldError ? t(`dash.decision.field.${fieldError}`) : undefined

  function choose(choice: Choice) {
    const wrong = reasonProblem(reason)
    setFieldError(wrong ?? undefined)
    setNotice(undefined)
    if (wrong) return field.current?.focus()
    setSeen(false)
    setSeenError(false)
    setConfirming(choice)
  }

  async function send(choice: Choice) {
    if (sending.current) return
    if (choice === 'approve' && gaps.length && !seen) return setSeenError(true)
    sending.current = true
    setSaving(true)
    const body = {
      decision: choice,
      reason: reason.trim(),
      review_version: c.review.version,
      ...(choice === 'approve' ? { acknowledged_gaps: c.review.required_gaps ?? [] } : {}),
    }
    // The same decision tried again keeps its key, so the service can answer it as it did the first time.
    const of = JSON.stringify(body)
    if (press.current?.of !== of) press.current = { of, id: newId() }
    const reply = await call<Case>('POST', `verifications/${c.verification_id}/decision`, {
      body: { ...body, press_id: press.current.id },
      write: true,
      deciding: true,
    })
    const finish = () => {
      setConfirming(undefined)
      setSaving(false)
      sending.current = false
    }
    const bad = (key: string, values?: Record<string, string>): Notice => ({ key: `dash.decision.${key}`, values, tone: 'bad' })

    if (reply.ok) {
      setNotice({ key: `dash.decision.${choice === 'approve' ? 'approved' : 'rejected'}`, tone: 'good' })
      setReason('')
      await load()
      return finish()
    }
    const problem = reply.problem
    switch (problem.code) {
      case 'unauthorized':
        break // The dashboard has already signed out and says the decision was not saved.
      case 'review_already_decided': {
        const winner = problem.winning_decision
        setNotice(
          winner
            ? bad(winner.decision === 'approve' ? 'wonApprove' : 'wonReject', { name: winner.actor_display_name, time: at(winner.decided_at) })
            : bad('notPending'),
        )
        setReason('')
        await load()
        break
      }
      case 'review_version_conflict':
        setSeen(false)
        setNotice(bad('changed'))
        await load()
        break
      case 'review_not_pending':
        setNotice(bad('notPending'))
        setReason('')
        await load()
        break
      case 'possession_not_proven':
        setNotice(bad('unproven'))
        await load()
        break
      case 'reauth_required':
        setRefused(true)
        setLapsed(true)
        setReason('')
        break
      case 'csrf_failed':
        setNotice(bad('csrf'))
        break
      case 'forbidden':
        setNotice(bad('noPermission'))
        setReason('')
        refreshSession()
        await load()
        break
      case 'self_review_forbidden':
        setNotice(bad('ownCase'))
        await load()
        break
      case 'reason_required':
      case 'reason_invalid':
        setFieldError(problem.code === 'reason_required' ? 'reason_required' : 'reason_invalid')
        break
      case 'acknowledgement_required':
        setNotice(bad('tick'))
        setSeen(false)
        await load()
        break
      case 'network':
      case 'internal_error':
      case 'idempotency_in_progress':
        setNotice(bad('unknown'))
        // Another try is allowed only once the case has been read again.
        await load()
        break
      case 'not_implemented':
        setNotice(bad('notImplemented'))
        break
      default:
        setNotice(bad('failed'))
    }
    finish()
  }

  const winner = c.review.history?.find((h) => h.decision === 'approved' || h.decision === 'rejected')
  const closing = c.review.history?.find((h) => h.decision === 'closed_sim_swap')

  /** Why there is no panel, or the panel itself. */
  const content = (() => {
    if (c.review.state === 'approved' || c.review.state === 'rejected') {
      return winner ? (
        <p>{t(`dash.decision.${c.review.state === 'approved' ? 'approvedBy' : 'rejectedBy'}`, { name: winner.actor.display_name ?? '—', time: at(winner.decided_at) })}</p>
      ) : null
    }
    if (c.review.state === 'expired') {
      const time = c.review.expires_at ? at(c.review.expires_at) : '—'
      return <p className="warning"><Icon>×</Icon>{t(seenWaiting ? 'dash.decision.ranOutOpen' : 'dash.decision.ranOut', { time })}</p>
    }
    if (c.review.state === 'closed') {
      return <p className="warning"><Icon>!</Icon>{t('dash.decision.closedSim', { time: at(closing?.decided_at ?? c.completed_at ?? c.created_at) })}</p>
    }
    if (!pending) {
      const queueFull = c.decision_reasons.includes('review_queue_full')
      return (
        <>
          {queueFull && <p className="unknown"><Icon>×</Icon>{t('dash.decision.queueFull')}</p>}
          {c.status === 'denied' && simDetected && <p className="warning"><Icon>!</Icon>{t('dash.decision.autoSim')}</p>}
          {c.status === 'denied' && !simDetected && !proven && <p className="unknown"><Icon>×</Icon>{t('dash.decision.autoUnproven')}</p>}
          {!proven && <p className="font-medium">{t('dash.decision.unproven')}</p>}
          {proven && !queueFull && c.status !== 'denied' && <p>{t('dash.history.none')}</p>}
        </>
      )
    }
    if (simDetected) return <p className="warning"><Icon>!</Icon>{t('dash.decision.autoSim')}</p>
    const unprovenNote = !proven && <p className="warning"><Icon>!</Icon>{t('dash.decision.unproven')}</p>
    if (!c.review.history) return <>{unprovenNote}<p>{t('dash.decision.needHistory')}</p></>
    if (!approve && !reject) {
      const why = !reviewer || c.review.unavailable_reason === 'view_only'
        ? 'viewOnly'
        : c.review.unavailable_reason === 'own_case' ? 'ownCase' : 'notPending'
      return <>{unprovenNote}<p className="notice"><Icon>ⓘ</Icon>{t(`dash.decision.${why}`)}</p></>
    }
    if (stale) {
      return (
        <>
          {unprovenNote}
          {lapsed && <p role="alert" className="warning"><Icon>⚠</Icon>{t('dash.decision.lapsed')}</p>}
          <button type="button" className="btn-primary" onClick={signInAgain}>{t('dash.decision.signInAgain')}</button>
        </>
      )
    }
    return (
      <>
        {unprovenNote}
        <p className="font-medium">{t('dash.decision.before')}</p>
        <BeforeDeciding found={c} />
        <p>{proven ? t('dash.decision.proven', { method: c.method ? t(`dash.method.${c.method}`) : '—' }) : t('dash.possession.not_verified')}</p>
        {freshUntil - serverNow <= 60_000 && <p role="status" className="warning"><Icon>⚠</Icon>{t('dash.decision.lastMinute')}</p>}
        <div className="space-y-1">
          <label htmlFor="reason" className="font-medium">{t('dash.decision.reason')}</label>
          <textarea
            id="reason" ref={field} className="field" rows={3} value={reason} autoComplete="off"
            aria-invalid={!!fieldError} aria-describedby={fieldError ? 'reason-error reason-hint' : 'reason-hint'}
            disabled={saving || reloading}
            onChange={(event) => { setReason(event.target.value); setFieldError(undefined) }}
          />
          <p id="reason-hint" className="text-sm">{t('dash.decision.hint')}</p>
          {fieldMessage && <ErrorText id="reason-error">{fieldMessage}</ErrorText>}
        </div>
        {/* The same weight for both, and neither chosen in advance. */}
        <div className="flex flex-wrap gap-3">
          {approve && <button type="button" className="btn-secondary min-w-32" disabled={saving || reloading} onClick={() => choose('approve')}>{t('dash.decision.approve')}</button>}
          {reject && <button type="button" className="btn-secondary min-w-32" disabled={saving || reloading} onClick={() => choose('reject')}>{t('dash.decision.reject')}</button>}
        </div>
      </>
    )
  })()

  return (
    <section aria-labelledby="decision-title" className="card" data-testid="decision">
      <h2 id="decision-title">{t(pending && !simDetected ? 'dash.decision.title' : 'dash.decision.outcome')}</h2>
      {pending && closesAt !== undefined && (
        <p>{t('dash.decision.closes', { time: at(c.review.expires_at!), minutes: Math.max(0, Math.ceil((closesAt - serverNow) / 60_000)) })}</p>
      )}
      {/* Announced once, when five minutes are left. */}
      <div aria-live="polite">
        {closingSoon && <p className="warning"><Icon>!</Icon>{t('dash.decision.closingSoon', { time: at(c.review.expires_at!) })}</p>}
      </div>
      {content}
      {confirming && open && !stale && (
        <Dialog title={t(`dash.confirm.${confirming}Title`)} busy={saving} onClose={() => setConfirming(undefined)}>
          <p><Masked value={c.phone_masked} /> · {t('dash.pair', { label: t('dash.detail.purpose'), value: t(`dash.purpose.${c.purpose}`) })}</p>
          {confirming === 'approve' ? <p className="font-medium">{t('dash.confirm.unchanged')}</p> : <p>{t('dash.confirm.rejectBody')}</p>}
          <BeforeDeciding found={c} />
          {confirming === 'approve' && gaps.length > 0 && (
            <div>
              <label className="flex min-h-11 items-center gap-3">
                <input
                  type="checkbox" className="size-6 shrink-0" checked={seen} disabled={saving}
                  aria-invalid={seenError} aria-describedby={seenError ? 'seen-error' : undefined}
                  onChange={(event) => { setSeen(event.target.checked); setSeenError(false) }}
                />
                <span>{gaps.includes('no_risk_checks') ? t('dash.confirm.tickNone') : t('dash.confirm.tick', { count: gaps.length })}</span>
              </label>
              {seenError && <div role="alert"><ErrorText id="seen-error">{t('dash.decision.tick')}</ErrorText></div>}
            </div>
          )}
          <p className="wrap-anywhere">{t('dash.confirm.reason', { reason: reason.trim() })}</p>
          <p className="font-medium">{t('dash.confirm.final')}</p>
          {/* The page's notice is out of reach behind this dialog, so the wait is told here. */}
          <Live>{saving && notice?.key === 'dash.decision.unknown' && <p className="warning"><Icon>⚠</Icon>{t('dash.decision.unknownReading')}</p>}</Live>
          <div className="flex flex-wrap gap-3">
            <button type="button" className="btn-secondary" disabled={saving} onClick={() => setConfirming(undefined)}>{t('dash.confirm.back')}</button>
            <button type="button" className="btn-primary" disabled={saving} aria-busy={saving} onClick={() => void send(confirming)}>
              {saving ? t('dash.confirm.saving') : t(`dash.confirm.${confirming}`)}
            </button>
          </div>
        </Dialog>
      )}
    </section>
  )
}
