'use client'

import { useTranslations } from 'next-intl'
import type { Case } from '@/shared/operator'
import { Icon, useTimes } from './parts'

/** The record of decisions. Nothing here can be edited; reasons are shown as plain text. */
export function History({ found, onRetry }: { found: Case; onRetry: () => void }) {
  const t = useTranslations()
  const { full } = useTimes()
  const { history, state } = found.review
  return (
    <section aria-labelledby="history-title" className="card" data-testid="history">
      <h2 id="history-title">{t('dash.history.title')}</h2>
      {/* The contract leaves the history out when no review was required, and only then. */}
      {!history && state !== 'not_required' ? (
        <div className="space-y-2">
          <p className="warning"><Icon>⚠</Icon>{t('dash.history.failed')}</p>
          <button type="button" className="btn-secondary" onClick={onRetry}>{t('common.tryAgain')}</button>
        </div>
      ) : !history?.length ? (
        <p>{t(state === 'not_required' ? 'dash.history.none' : 'dash.history.empty')}</p>
      ) : (
        <ol className="space-y-3">
          {history.map((h, i) => (
            <li key={i} className="border-l-4 border-slate-300 pl-3">
              <p className="font-semibold wrap-anywhere">
                {full(h.decided_at)} · {h.actor.type === 'system' ? t('dash.history.system') : (h.actor.display_name ?? '—')} ·{' '}
                {t(`dash.history.decision.${h.decision}`)}
              </p>
              {h.actor.type === 'operator' && (
                <p className="wrap-anywhere whitespace-pre-wrap" data-testid="history-reason">
                  {!h.reason ? t('dash.history.reasonGone') : 'withheld' in h.reason ? t('dash.history.reasonHidden') : `“${h.reason.text}”`}
                </p>
              )}
              {h.reason_codes && h.reason_codes.length > 0 && <p>{h.reason_codes.map((r) => t(`dash.reasons.${r}`)).join(' · ')}</p>}
              {h.acknowledged_gaps && h.acknowledged_gaps.length > 0 && (
                <p>
                  {h.acknowledged_gaps.includes('no_risk_checks')
                    ? t('dash.history.withoutChecks')
                    : t('dash.history.gaps', { count: h.acknowledged_gaps.length })}
                  {' '}
                  {h.acknowledged_gaps.filter((g) => g !== 'no_risk_checks').map((g) => t(`dash.signalName.${g}`)).join(', ')}
                </p>
              )}
            </li>
          ))}
        </ol>
      )}
    </section>
  )
}
