'use client'

import { useTranslations } from 'next-intl'
import { useEffect, useRef, useState } from 'react'
import { reasonProblem, type Case, type ReasonProblem } from '@/shared/operator'
import { ErrorText, Live, Masked } from '../ui'
import { useDash } from './context'
import { Dialog, Icon, unknownKey, useTimes } from './parts'
import { usePressIds } from './press'

/** For a wrong approval. It is not an undo, so it sits apart from approve and reject. */
export function BlockEvidence({ found, load, reading, unread }: {
  found: Case
  load: () => Promise<boolean>
  /** The case is being read, or the last read failed: what is on screen may be out of date. */
  reading: boolean
  unread: boolean
}) {
  const t = useTranslations()
  const { at } = useTimes()
  const { session, serverNow, call, signInAgain } = useDash()
  const [asking, setAsking] = useState(false)
  const [reason, setReason] = useState('')
  const [fieldError, setFieldError] = useState<ReasonProblem | 'reason_invalid'>()
  const [saving, setSaving] = useState(false)
  const [refused, setRefused] = useState(false)
  const [message, setMessage] = useState<{ text: string; warn: boolean }>()
  const sending = useRef(false)
  const press = usePressIds()
  const messageLine = useRef<HTMLParagraphElement>(null)
  const unknown = message?.text === 'unknown'
  useEffect(() => {
    if (unknown && !saving && !reading && document.activeElement === document.body) messageLine.current?.focus()
  }, [unknown, saving, reading])

  const c = found
  // Never without the decision history: whoever blocks has to see who approved, and whether it is blocked already.
  const available =
    !!c.review.history && c.review.allowed_actions.includes('block_evidence') && c.evidence.state !== 'blocked' &&
    session.operator.permissions.includes('review_verifications')
  const stale = refused || serverNow >= Date.parse(session.decision_auth_expires_at)
  const winner = c.review.history?.find((h) => h.decision === 'approved')

  async function block() {
    if (sending.current) return
    const wrong = reasonProblem(reason)
    setFieldError(wrong ?? undefined)
    if (wrong) return
    sending.current = true
    setSaving(true)
    const body = { reason: reason.trim() }
    const press_id = press.idFor(body)
    const reply = await call<{ blocked_at: string; already_consumed: boolean }>(
      'POST', `verifications/${c.verification_id}/block-evidence`,
      { body: { ...body, press_id }, write: true, deciding: true },
    )
    press.answered(body, reply)
    let close = true
    if (reply.ok) {
      await load()
      setMessage(
        reply.data.already_consumed
          ? { text: 'usedAlready', warn: true }
          : { text: 'done', warn: false },
      )
      setReason('')
    } else {
      const code = reply.problem.code
      if (code === 'reason_invalid' || code === 'reason_required') { setFieldError(code); close = false }
      else if (code === 'reauth_required') { setRefused(true); setReason('') }
      else if (code !== 'unauthorized') {
        const text =
          code === 'invalid_state' ? 'neverApproved'
          : code === 'csrf_failed' ? 'csrf'
          : code === 'forbidden' ? 'noPermission'
          : code === 'network' || code === 'internal_error' || code === 'idempotency_in_progress' ? 'unknown'
          : 'failed'
        setMessage({ text, warn: true })
        await load()
      }
    }
    if (close) setAsking(false)
    setSaving(false)
    sending.current = false
  }

  const blockedAt = c.evidence.blocked_at
  const text = () => {
    if (!message) return null
    if (message.text === 'done') return t('dash.block.done', { time: blockedAt ? at(blockedAt) : '—' })
    if (message.text === 'usedAlready') {
      return t('dash.block.usedAlready', { time: c.evidence.consumed_at ? at(c.evidence.consumed_at) : '—' })
    }
    if (message.text === 'unknown') return t(unknownKey(reading, unread))
    return t(message.text === 'neverApproved' ? 'dash.block.neverApproved' : `dash.decision.${message.text}`)
  }

  return (
    <div className="space-y-2" data-testid="block">
      <Live>{message && <p className={message.warn ? 'warning' : 'notice'} ref={messageLine} tabIndex={-1}><Icon>{message.warn ? '⚠' : '✓'}</Icon>{text()}</p>}</Live>
      {refused && <p role="alert" className="warning"><Icon>⚠</Icon>{t('dash.decision.lapsed')}</p>}
      {available && (stale ? (
        <button type="button" className="btn-secondary" onClick={signInAgain}>{t('dash.block.signInAgain')}</button>
      ) : (
        <button type="button" className="btn-secondary" disabled={reading || unread} onClick={() => { setMessage(undefined); setFieldError(undefined); setAsking(true) }}>
          {t('dash.block.open')}
        </button>
      ))}
      {asking && available && !stale && (
        <Dialog title={t('dash.block.title')} busy={saving} onClose={() => { setAsking(false); setReason('') }}>
          <p>
            <Masked value={c.phone_masked} />
            {winner ? ` · ${t('dash.decision.approvedBy', { name: winner.actor.display_name ?? '—', time: at(winner.decided_at) })}` : ''}
          </p>
          <p>{t('dash.block.stops')}</p>
          <p>{t('dash.block.cannot')}</p>
          <ul className="list-disc pl-6">
            <li>{t('dash.block.cannotUndo')}</li>
            <li>{t('dash.block.cannotOffline')}</li>
          </ul>
          <div className="space-y-1">
            <label htmlFor="block-reason" className="font-medium">{t('dash.decision.reason')}</label>
            <textarea
              id="block-reason" className="field" rows={3} value={reason} disabled={saving} autoComplete="off"
              aria-invalid={!!fieldError} aria-describedby={fieldError ? 'block-error block-hint' : 'block-hint'}
              onChange={(event) => { setReason(event.target.value); setFieldError(undefined) }}
            />
            <p id="block-hint" className="text-sm">{t('dash.decision.hint')}</p>
            {fieldError && <div role="alert"><ErrorText id="block-error">{t(`dash.decision.field.${fieldError}`)}</ErrorText></div>}
          </div>
          <Live>{saving && unknown && <p className="warning"><Icon>⚠</Icon>{t('dash.decision.unknownReading')}</p>}</Live>
          <div className="flex flex-wrap gap-3">
            <button type="button" className="btn-secondary" disabled={saving} onClick={() => { setAsking(false); setReason('') }}>{t('dash.confirm.back')}</button>
            <button type="button" className="btn-primary" disabled={saving} aria-busy={saving} onClick={() => void block()}>
              {saving ? t('dash.confirm.saving') : t('dash.block.confirm')}
            </button>
          </div>
        </Dialog>
      )}
    </div>
  )
}
