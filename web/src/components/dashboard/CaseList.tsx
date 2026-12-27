'use client'

import { useTranslations } from 'next-intl'
import { useCallback, useEffect, useRef, useState } from 'react'
import type { Case, CasePage, OperatorProblem } from '@/shared/operator'
import { STATUSES } from '@/shared/types'
import { Heading, Live, Masked } from '../ui'
import { moment, NEVER, since } from '@/lib/time'
import { useDash } from './context'
import { Icon, Link, LoadFailed, Placeholders, statusKey, useTimes } from './parts'

const REFRESH_MS = 30_000
const SOON_MS = 5 * 60_000

export function CaseList({ view }: { view: 'all' | 'waiting' }) {
  const t = useTranslations()
  const { call, base, setWaiting, serverNow } = useDash()
  const { at, full } = useTimes()
  const waiting = view === 'waiting'
  const [status, setStatus] = useState('')
  const [cursor, setCursor] = useState<string>()
  const [page, setPage] = useState<CasePage>()
  const [problem, setProblem] = useState<OperatorProblem>()
  const [busy, setBusy] = useState(true)
  const latest = useRef(0)
  const loadedAt = useRef(NEVER)

  const load = useCallback(
    async (background: boolean) => {
      const turn = ++latest.current
      loadedAt.current = moment()
      if (!background) setBusy(true)
      const query = new URLSearchParams(waiting ? { review_state: 'pending', sort: 'longest_waiting' } : { sort: 'newest' })
      if (!waiting && status) query.set('status', status)
      if (cursor) query.set('cursor', cursor)
      const reply = await call<CasePage>('GET', `verifications?${query}`, { background })
      if (turn !== latest.current) return
      setBusy(false)
      if (reply.ok) {
        setPage(reply.data)
        setProblem(undefined)
        setWaiting(reply.data.pending_review_count)
      } else setProblem(reply.problem)
    },
    [call, waiting, status, cursor, setWaiting],
  )

  // A new filter or page starts from placeholders, so rows of one are never shown under another.
  useEffect(() => {
    setPage(undefined)
    setProblem(undefined)
    void load(false)
  }, [load])

  // The queue refreshes by itself while it can be seen. These reads are marked, so they keep nobody signed in.
  useEffect(() => {
    if (waiting && document.visibilityState === 'visible' && since(loadedAt.current) >= REFRESH_MS) void load(true)
  }, [serverNow, waiting, load])

  const tabs = (
    <nav aria-label={t('dash.list.views')} className="flex flex-wrap gap-4">
      <Link to={base} current={!waiting} className="btn-link aria-[current]:font-bold aria-[current]:no-underline">{t('dash.list.all')}</Link>
      <Link to={`${base}?view=waiting`} current={waiting} className="btn-link aria-[current]:font-bold aria-[current]:no-underline">
        {page ? t('dash.list.waitingCount', { count: page.pending_review_count }) : t('dash.list.waiting')}
      </Link>
    </nav>
  )

  const masked = (c: Case) => (
    <Link to={`${base}/${c.verification_id}`} className="btn-link"><Masked value={c.phone_masked} /></Link>
  )

  const table = (columns: string[], row: (c: Case) => React.ReactNode[]) => (
    <table role="table" className="cases" aria-busy={busy}>
      <caption className="sr-only">{waiting ? t('dash.list.waiting') : t('dash.list.heading')}</caption>
      <thead role="rowgroup">
        <tr role="row">{columns.map((c) => <th key={c} role="columnheader" scope="col">{c}</th>)}</tr>
      </thead>
      <tbody role="rowgroup">
        {page!.items.map((c) => (
          <tr role="row" key={c.verification_id}>
            {row(c).map((content, i) => (
              <td role="cell" key={columns[i]} data-label={columns[i]}>{content}</td>
            ))}
          </tr>
        ))}
      </tbody>
    </table>
  )

  const rows = () => {
    if (!page) return null
    if (!page.items.length) {
      if (waiting) return <p>{t('dash.list.nothingWaiting')}</p>
      if (!status) return <p>{t('dash.list.empty')}</p>
      return (
        <div className="space-y-2">
          <p>{t('dash.list.noMatch')}</p>
          <button type="button" className="btn-secondary" onClick={() => { setStatus(''); setCursor(undefined) }}>{t('dash.list.clear')}</button>
        </div>
      )
    }
    if (!waiting) {
      return table(
        [t('dash.list.time'), t('dash.list.number'), t('dash.list.possession'), t('dash.list.status'), t('dash.list.evidence')],
        (c) => [
          full(c.created_at),
          masked(c),
          t(`dash.possession.${c.possession}`),
          t(`dash.status.${statusKey(c)}`),
          t(`dash.evidenceShort.${c.evidence.state}`),
        ],
      )
    }
    return table(
      [t('dash.list.waited'), t('dash.list.closesIn'), t('dash.list.number'), t('dash.list.reason'), t('dash.list.noAnswer')],
      (c) => {
        const closes = c.review.expires_at ? Date.parse(c.review.expires_at) - serverNow : undefined
        const since = c.review.requested_at ? serverNow - Date.parse(c.review.requested_at) : 0
        const minutes = (ms: number) => t('dash.list.minutes', { count: Math.max(0, Math.floor(ms / 60_000)) })
        const reasons = c.decision_reasons.map((r) => t(`dash.reasons.${r}`)).join(' · ')
        return [
          minutes(since),
          closes === undefined ? (
            '—'
          ) : closes <= 0 ? (
            <strong><Icon>×</Icon>{t('dash.list.closed')}</strong>
          ) : (
            <>
              {t('dash.list.minutes', { count: Math.ceil(closes / 60_000) })}
              {closes < SOON_MS && <strong className="ml-2"><Icon>!</Icon>{t('dash.list.closingSoon')}</strong>}
            </>
          ),
          masked(c),
          reasons || '—',
          c.review.required_gaps?.includes('no_risk_checks')
            ? t('dash.signals.none')
            : t('dash.list.signalCount', { count: c.unresolved_signal_count ?? c.review.required_gaps?.length ?? 0 }),
        ]
      },
    )
  }

  return (
    <div className="space-y-4">
      <Heading>{t('dash.list.heading')}</Heading>
      {tabs}
      <div className="flex flex-wrap items-end gap-3">
        {!waiting && (
          <label className="block">
            <span className="block font-medium">{t('dash.list.status')}</span>
            <select className="field" value={status} onChange={(e) => { setStatus(e.target.value); setCursor(undefined) }}>
              <option value="">{t('dash.list.all')}</option>
              {STATUSES.map((s) => <option key={s} value={s}>{t(`dash.filter.${s}`)}</option>)}
            </select>
          </label>
        )}
        <button type="button" className="btn-secondary" disabled={busy} onClick={() => void load(false)}>{t('dash.list.refresh')}</button>
      </div>
      {waiting && page && page.pending_review_count >= page.pending_review_limit && (
        <p className="warning"><Icon>⚠</Icon>{t('dash.list.full', { limit: page.pending_review_limit })}</p>
      )}
      {waiting && page && <p className="text-sm">{t('dash.list.ofLimit', { count: page.pending_review_count, limit: page.pending_review_limit })}</p>}
      <Live>
        {problem && page && (
          <p className="warning"><Icon>⚠</Icon>{t('dash.list.stale', { time: at(page.server_time) })}</p>
        )}
      </Live>
      {!page && busy && <Placeholders label={t('common.loading')} />}
      {!page && !busy && problem && (
        <LoadFailed
          message={t(problem.code === 'forbidden' ? 'dash.detail.forbidden' : 'dash.list.failed')}
          code={problem.code}
          retry={problem.retry_after_seconds}
          onRetry={() => void load(false)}
        />
      )}
      {rows()}
      {page && (page.previous_cursor || page.next_cursor) && (
        <div className="flex gap-3">
          <button type="button" className="btn-secondary" disabled={!page.previous_cursor || busy} onClick={() => setCursor(page.previous_cursor!)}>{t('dash.list.previous')}</button>
          <button type="button" className="btn-secondary" disabled={!page.next_cursor || busy} onClick={() => setCursor(page.next_cursor!)}>{t('dash.list.next')}</button>
        </div>
      )}
    </div>
  )
}
