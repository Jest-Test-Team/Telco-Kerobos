'use client'

import { useTranslations } from 'next-intl'
import { useCallback, useEffect, useRef, useState } from 'react'
import { SIGNAL_NAMES, type Case, type OperatorProblem } from '@/shared/operator'
import { Heading, Live, Masked } from '../ui'
import { BlockEvidence } from './BlockEvidence'
import { useDash } from './context'
import { Decision } from './Decision'
import { History } from './History'
import { Icon, Link, LoadFailed, Placeholders, SIGNAL_ICON, signalClass, statusKey, useTimes, unknownKey } from './parts'

export interface Notice {
  key: string
  values?: Record<string, string>
  tone: 'good' | 'bad'
}

export function CaseDetail({ id }: { id: string }) {
  const t = useTranslations()
  const { call, base, serverNow } = useDash()
  const { at, full } = useTimes()
  const [found, setCase] = useState<Case>()
  const [problem, setProblem] = useState<OperatorProblem>()
  const [busy, setBusy] = useState(true)
  /** What happened to the last thing this operator tried. It outlives the panel it came from. */
  const [notice, setNotice] = useState<Notice>()
  const [seenWaiting, setSeenWaiting] = useState(false)
  const askedAtClose = useRef(false)

  const load = useCallback(async (): Promise<boolean> => {
    setBusy(true)
    const reply = await call<Case>('GET', `verifications/${id}`)
    setBusy(false)
    if (reply.ok) {
      setCase(reply.data)
      setProblem(undefined)
      if (reply.data.status === 'manual_review') setSeenWaiting(true)
      return true
    }
    setProblem(reply.problem)
    return false
  }, [call, id])

  useEffect(() => { void load() }, [load])

  // After an unknown outcome, if the button the operator used cannot take the focus back, the notice does.
  const unknown = notice?.key === 'dash.decision.unknown'
  const noticeLine = useRef<HTMLParagraphElement>(null)
  useEffect(() => {
    if (unknown && !busy && document.activeElement === document.body) noticeLine.current?.focus()
  }, [unknown, busy])

  // When the closing time passes, ask once; the service alone says whether the case has closed.
  const closesAt = found?.status === 'manual_review' && found.review.expires_at ? Date.parse(found.review.expires_at) : undefined
  useEffect(() => {
    if (closesAt === undefined || askedAtClose.current || serverNow < closesAt) return
    askedAtClose.current = true
    void load()
  }, [serverNow, closesAt, load])

  const back = <Link to={base}><span aria-hidden="true" className="mr-1">‹</span>{t('dash.detail.back')}</Link>

  if (!found) {
    return (
      <div className="space-y-4">
        {back}
        <Heading key={problem?.code ?? 'loading'}>
          {t(problem?.code === 'not_found' ? 'dash.detail.notFound' : problem?.code === 'forbidden' ? 'dash.detail.forbidden' : 'dash.detail.title')}
        </Heading>
        {busy && !problem && <Placeholders label={t('common.loading')} />}
        {problem && problem.code !== 'not_found' && problem.code !== 'forbidden' && (
          <LoadFailed message={t('dash.detail.failed')} code={problem.code} retry={problem.retry_after_seconds} onRetry={() => void load()} />
        )}
      </div>
    )
  }

  const c = found
  const key = statusKey(c)
  const inProgress = key === 'inProgress'
  const none = t('dash.detail.notYet')
  const simDetectedEarlier = c.decision_reasons.includes('sim_swap_detected') && c.signals !== undefined && c.signals.sim_swap.state !== 'detected'
  const e = c.evidence
  const evidenceText = (() => {
    if (e.state === 'blocked') return t('dash.evidence.blocked', { time: at(e.blocked_at!) })
    if (e.state === 'expired') return t('dash.evidence.expired', { time: e.expires_at ? at(e.expires_at) : '—' })
    if (e.state === 'valid') return t('dash.evidence.valid')
    if (e.not_issued_reason === 'not_requested') {
      return e.collect_by ? t('dash.evidence.until', { time: at(e.collect_by) }) : t('dash.evidence.never')
    }
    return e.not_issued_reason ? t(`dash.evidence.${e.not_issued_reason}`) : t('dash.evidenceShort.not_issued')
  })()

  return (
    <article className="space-y-4">
      {back}
      <div>
        <Heading key={key}>
          <span data-testid="case-status">{t(`dash.status.${key}`)}</span>
          {e.state === 'blocked' && <span data-testid="blocked-tag"> · {t('dash.evidenceBlocked')}</span>}
        </Heading>
        <p className="text-xl"><Masked value={c.phone_masked} /></p>
        {closesAt !== undefined && <p>{t('dash.detail.closesAt', { time: at(c.review.expires_at!) })}</p>}
      </div>
      {problem && (
        <LoadFailed message={t('dash.detail.failed')} code={problem.code} retry={problem.retry_after_seconds} onRetry={() => void load()} />
      )}
      <dl className="facts">
        <dt>{t('dash.detail.id')}</dt><dd>{c.verification_id}</dd>
        <dt>{t('dash.detail.reference')}</dt><dd>{c.support_reference}</dd>
        <dt>{t('dash.detail.created')}</dt><dd>{full(c.created_at)}</dd>
        <dt>{t('dash.detail.completed')}</dt><dd>{c.completed_at ? full(c.completed_at) : none}</dd>
        <dt>{t('dash.detail.purpose')}</dt><dd>{t(`dash.purpose.${c.purpose}`)}</dd>
        {c.audience && <><dt>{t('dash.detail.audience')}</dt><dd>{c.audience}</dd></>}
      </dl>

      <section aria-labelledby="possession-title" className="card" data-testid="possession">
        <h2 id="possession-title">{t('dash.possession.title')}</h2>
        <dl className="facts">
          <dt>{t('dash.possession.result')}</dt>
          <dd>
            {t(`dash.possession.${c.possession}`)}
            {c.possession === 'verified' && c.method ? ` (${t(`dash.method.${c.method}`)})` : ''}
          </dd>
          <dt>{t('dash.possession.network')}</dt>
          <dd>
            {c.network_check ? t(`dash.network.${c.network_check.result}`) : none}
            {c.network_check?.reason ? ` (${t(`dash.signalReason.${c.network_check.reason}`)})` : ''}
          </dd>
        </dl>
      </section>

      <section aria-labelledby="signals-title" className="card" data-testid="signals">
        <h2 id="signals-title">{t('dash.signals.title')}</h2>
        <p>{t('dash.signals.system', { decision: c.system_decision ? t(`dash.decisionValue.${c.system_decision}`) : none })}</p>
        {c.signals ? (
          <ul className="space-y-2">
            {SIGNAL_NAMES.map((name) => {
              const s = c.signals![name]
              return (
                <li key={name} className={signalClass(s.state)} data-testid={`signal-${name}`} data-state={s.state}>
                  <Icon>{SIGNAL_ICON[s.state]}</Icon>
                  <div>
                    <p className="font-semibold">{t('dash.pair', { label: t(`dash.signalName.${name}`), value: t(`dash.signalState.${s.state}`) })}</p>
                    <p>{t(`dash.signalMeaning.${s.state}`)}</p>
                    <p className="text-sm">
                      {[
                        s.reason && t(`dash.signalReason.${s.reason}`),
                        s.observed_at && t('dash.signals.observed', { time: full(s.observed_at) }),
                        s.source && `${s.source} (${t('dash.signals.mock')})`,
                        s.window_hours && t('dash.signals.window', { hours: s.window_hours }),
                      ].filter(Boolean).join(' · ')}
                    </p>
                  </div>
                </li>
              )
            })}
          </ul>
        ) : (
          <p className="unknown"><Icon>×</Icon>{inProgress ? none : t('dash.signals.none')}</p>
        )}
        {c.decision_reasons.length > 0 && (
          <p>{t('dash.signals.why', { reasons: c.decision_reasons.map((r) => t(`dash.reasons.${r}`)).join(' · ') })}</p>
        )}
        {simDetectedEarlier && <p className="warning"><Icon>!</Icon>{t('dash.signals.earlier')}</p>}
      </section>

      <section aria-labelledby="evidence-title" className="card" data-testid="evidence">
        <h2 id="evidence-title">{t('dash.evidence.title')}</h2>
        <p>
          {evidenceText}
          {e.consumed_at ? ` · ${t('dash.evidence.used', { time: at(e.consumed_at) })}` : ''}
        </p>
        {e.issued_at && (
          <dl className="facts">
            <dt>{t('dash.evidence.issued')}</dt><dd>{full(e.issued_at)}</dd>
            {e.expires_at && <><dt>{t('dash.evidence.expires')}</dt><dd>{full(e.expires_at)}</dd></>}
            {e.audience && <><dt>{t('dash.detail.audience')}</dt><dd>{e.audience}</dd></>}
            {e.purpose && <><dt>{t('dash.detail.purpose')}</dt><dd>{t(`dash.purpose.${e.purpose}`)}</dd></>}
            {e.crypto_profile && <><dt>{t('dash.evidence.profile')}</dt><dd>{e.crypto_profile}</dd></>}
            {e.decision_source && <><dt>{t('dash.evidence.decidedBy')}</dt><dd>{t(`dash.evidence.source.${e.decision_source}`)}</dd></>}
          </dl>
        )}
      </section>
      <BlockEvidence found={c} load={load} reading={busy} unread={!!problem} />

      <History found={c} onRetry={() => void load()} />

      <Decision found={c} load={load} notice={notice} setNotice={setNotice} seenWaiting={seenWaiting} reloading={busy || !!problem} />
      <Live>{notice && <p className={notice.tone === 'good' ? 'notice' : 'warning'} data-testid="notice" ref={noticeLine} tabIndex={-1}><Icon>{notice.tone === 'good' ? '✓' : '⚠'}</Icon>{t(unknown ? unknownKey(busy, !!problem) : notice.key, notice.values)}</p>}</Live>
    </article>
  )
}
