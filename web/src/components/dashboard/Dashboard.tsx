'use client'

import { useLocale, useTranslations } from 'next-intl'
import { usePathname, useSearchParams } from 'next/navigation'
import { useCallback, useEffect, useRef, useState } from 'react'
import { operatorApi } from '@/lib/operator-api'
import { countdown, moment, NEVER, since, useNow, type Moment } from '@/lib/time'
import type { OperatorReply, SessionView } from '@/shared/operator'
import { ErrorText, Heading, Live } from '../ui'
import { CaseDetail } from './CaseDetail'
import { CaseList } from './CaseList'
import { Dash, type DashboardContext } from './context'
import { Icon, Placeholders, useTimes } from './parts'

type Outcome = 'failed' | 'old' | 'no_access' | 'too_many' | 'unavailable'
type Auth =
  | { kind: 'loading' }
  | { kind: 'in'; session: SessionView; serverTime: number; readAt: Moment }
  | { kind: 'out'; why: 'none' | 'chosen' | 'ended' | 'endedDeciding' }
  | { kind: 'no_access' }
  | { kind: 'too_many_requests' }
  | { kind: 'unavailable'; notImplemented: boolean }

const WARN_MS = 2 * 60_000
const CHECK_MS = 30_000

export function Dashboard() {
  const t = useTranslations()
  const locale = useLocale()
  const pathname = usePathname()
  const search = useSearchParams()
  const [auth, setAuth] = useState<Auth>({ kind: 'loading' })
  const [outcome, setOutcome] = useState<{ kind: Outcome; until?: number }>()
  const [waiting, setWaiting] = useState<number>()
  const now = useNow()
  const authRef = useRef(auth)
  authRef.current = auth
  const lastCheck = useRef(NEVER)

  const base = `/${locale}/dashboard`
  const id = /\/dashboard\/(vrf_[0-9a-f]{32})$/.exec(pathname)?.[1]
  const view = search.get('view') === 'waiting' ? 'waiting' : 'all'
  const rest = pathname.replace(/^\/[^/]+\/dashboard\/?/, '')

  const signedIn = useCallback((session: SessionView) => {
    setAuth({ kind: 'in', session, serverTime: Date.parse(session.server_time), readAt: moment() })
  }, [])

  const endSession = useCallback((why: 'ended' | 'endedDeciding') => {
    setWaiting(undefined)
    setAuth((current) => (current.kind === 'in' ? { kind: 'out', why } : current))
  }, [])

  /** Reads who is signed in. A background read does not count as activity. */
  const readSession = useCallback(
    async (background: boolean) => {
      lastCheck.current = moment()
      const reply = await operatorApi<SessionView>('GET', 'session', { background })
      if (reply.ok) signedIn(reply.data)
      else if (reply.problem.code === 'unauthorized') {
        setAuth((current) => (current.kind === 'out' ? current : { kind: 'out', why: current.kind === 'in' ? 'ended' : 'none' }))
      } else if (authRef.current.kind !== 'in') {
        const { code } = reply.problem
        setAuth(
          code === 'forbidden'
            ? { kind: 'no_access' }
            : code === 'rate_limited'
              ? { kind: 'too_many_requests' }
              : { kind: 'unavailable', notImplemented: code === 'not_implemented' },
        )
      }
    },
    [signedIn],
  )

  useEffect(() => {
    // How a sign-in ended, told to us in the address by our own server. It is read once and removed.
    const url = new URL(window.location.href)
    const result = url.searchParams.get('signin') as Outcome | null
    if (result) {
      const retry = Number(url.searchParams.get('retry'))
      setOutcome({ kind: result, ...(retry > 0 ? { until: Date.now() + retry * 1000 } : {}) })
      url.searchParams.delete('signin')
      url.searchParams.delete('retry')
      window.history.replaceState(window.history.state, '', url.pathname + url.search)
    }
    void readSession(false)
    // A page restored by the Back button must not show what it held before signing out.
    const restored = (event: PageTransitionEvent) => {
      if (!event.persisted) return
      setAuth({ kind: 'loading' })
      void readSession(false)
    }
    window.addEventListener('pageshow', restored)
    return () => window.removeEventListener('pageshow', restored)
  }, [readSession])

  const session = auth.kind === 'in' ? auth.session : undefined
  // The service's time: what it last said, plus the time passed here. `now` only makes the page tick.
  const serverNow = auth.kind === 'in' ? auth.serverTime + since(auth.readAt) : now
  const endsAt = session ? Math.min(Date.parse(session.idle_expires_at), Date.parse(session.absolute_expires_at)) : Infinity
  const endingSoon = endsAt - serverNow <= WARN_MS
  const atLimit = session ? Date.parse(session.absolute_expires_at) <= Date.parse(session.idle_expires_at) : false

  useEffect(() => {
    if (!session) return
    // The service decides when the session has ended; we only ask more often as the time comes near.
    const due = serverNow >= endsAt ? 2000 : CHECK_MS
    if (since(lastCheck.current) >= due && document.visibilityState === 'visible') void readSession(true)
  }, [now, serverNow, endsAt, session, readSession])

  useEffect(() => {
    const title = t('dash.title')
    document.title = auth.kind === 'in' && waiting !== undefined ? `(${waiting}) ${title}` : title
  }, [t, waiting, auth.kind, pathname])

  const navigate = useCallback((to: string) => window.history.pushState(null, '', to), [])

  const returnTo = () => `${base}${id ? `/${id}` : ''}${!id && view === 'waiting' ? '?view=waiting' : ''}`
  const signIn = async (fresh: boolean): Promise<boolean> => {
    setOutcome(undefined)
    const reply = await operatorApi<{ authorization_url: string }>('POST', 'sign-in', {
      body: { return_to: returnTo(), fresh },
    })
    if (reply.ok) {
      window.location.assign(reply.data.authorization_url)
      return true
    }
    const retry = reply.problem.retry_after_seconds
    if (reply.problem.code === 'rate_limited') setOutcome({ kind: 'too_many', until: Date.now() + (retry ?? 60) * 1000 })
    else if (auth.kind === 'in') setOutcome({ kind: 'unavailable' })
    else setAuth({ kind: 'unavailable', notImplemented: reply.problem.code === 'not_implemented' })
    return false
  }

  const signOut = async () => {
    if (!session) return
    const reply = await operatorApi('DELETE', 'session', { csrf: session.csrf_token })
    setWaiting(undefined)
    setOutcome(undefined)
    // A refused check of the page itself leaves the session in place; anything else drops the cookie.
    if (!reply.ok && reply.problem.code === 'csrf_failed') return void readSession(false)
    setAuth({ kind: 'out', why: 'chosen' })
    navigate(base)
  }

  const call = useCallback<DashboardContext['call']>(
    async <T,>(method: 'GET' | 'POST', path: string, options: Parameters<DashboardContext['call']>[2] = {}) => {
      const current = authRef.current
      const csrf = current.kind === 'in' && options.write ? current.session.csrf_token : undefined
      const reply: OperatorReply<T> = await operatorApi<T>(method, path, {
        body: options.body,
        background: options.background,
        ...(csrf ? { csrf } : {}),
      })
      if (!reply.ok && reply.problem.code === 'unauthorized') endSession(options.deciding ? 'endedDeciding' : 'ended')
      // This request counted as activity, so the time left has moved.
      else if (!options.background) void readSession(true)
      return reply
    },
    [endSession, readSession],
  )

  if (auth.kind === 'loading') {
    return (
      <div className="space-y-4">
        <Heading>{t('dash.title')}</Heading>
        <Placeholders label={t('common.loading')} />
      </div>
    )
  }
  if (auth.kind !== 'in') {
    return <SignedOut auth={auth} outcome={outcome} onSignIn={signIn} onRetry={() => { setOutcome(undefined); setAuth({ kind: 'loading' }); void readSession(false) }} />
  }

  const context: DashboardContext = {
    session: auth.session,
    serverNow,
    call,
    signInAgain: () => void signIn(true),
    refreshSession: () => void readSession(true),
    navigate,
    base,
    setWaiting,
  }
  const operator = auth.session.operator
  const canReview = operator.permissions.includes('review_verifications')

  return (
    <Dash.Provider value={context}>
      <div className="mb-3 flex flex-wrap items-center justify-end gap-x-4 gap-y-2 border-b border-slate-300 pb-2">
        <p className="wrap-anywhere" data-testid="operator">
          {operator.display_name} ({canReview ? t('dash.roleReviewer') : t('dash.roleViewer')})
        </p>
        <button type="button" className="btn-secondary" onClick={() => void signOut()}>{t('dash.signOut')}</button>
      </div>
      <div aria-live="polite">
        {outcome && (
          <div className="warning mb-3">
            <Icon>⚠</Icon>
            <p>
              {outcome.kind === 'too_many' && outcome.until
                ? t('dash.signin.too_many', { time: countdown(outcome.until - now) })
                : t(`dash.signin.${outcome.kind === 'too_many' ? 'unavailable' : outcome.kind}`)}
            </p>
          </div>
        )}
      </div>
      {endingSoon && (
        <SessionWarning endsAt={endsAt} atLimit={atLimit} left={endsAt - serverNow} onStay={() => void readSession(false)} />
      )}
      {id ? (
        // Another operator, signed in from another tab, starts the case afresh: nothing typed or kept carries over.
        <CaseDetail key={`${operator.operator_id} ${id}`} id={id} />
      ) : rest ? (
        <div className="space-y-4">
          <Heading>{t('dash.detail.notFound')}</Heading>
          <a className="btn-link" href={base}>{t('dash.detail.back')}</a>
        </div>
      ) : (
        <CaseList key={view} view={view} />
      )}
    </Dash.Provider>
  )
}

function SessionWarning({ endsAt, atLimit, left, onStay }: { endsAt: number; atLimit: boolean; left: number; onStay: () => void }) {
  const t = useTranslations()
  const { at } = useTimes()
  const minutes = Math.max(1, Math.ceil(left / 60_000))
  return (
    <div className="warning mb-3" data-testid="session-warning">
      <Icon>⚠</Icon>
      <div className="space-y-2">
        {/* Announced when it appears; the text changes only once a minute. */}
        <p role="status">{t('dash.session.ending', { minutes })}</p>
        {atLimit ? (
          <p>{t('dash.session.limit', { time: at(new Date(endsAt).toISOString()) })}</p>
        ) : (
          <button type="button" className="btn-secondary" onClick={onStay}>{t('dash.session.stay')}</button>
        )}
      </div>
    </div>
  )
}

function SignedOut({ auth, outcome, onSignIn, onRetry }: {
  auth: Exclude<Auth, { kind: 'in' | 'loading' }>
  outcome: { kind: Outcome; until?: number } | undefined
  onSignIn: (fresh: boolean) => Promise<boolean>
  onRetry: () => void
}) {
  const t = useTranslations()
  const now = useNow()
  const [busy, setBusy] = useState(false)
  useEffect(() => {
    const restored = () => setBusy(false)
    window.addEventListener('pageshow', restored)
    return () => window.removeEventListener('pageshow', restored)
  }, [])
  const go = async (fresh: boolean) => {
    if (busy) return
    setBusy(true)
    if (!(await onSignIn(fresh))) setBusy(false)
  }
  const wait = outcome?.kind === 'too_many' && outcome.until && outcome.until > now ? outcome.until - now : 0

  if (auth.kind === 'too_many_requests' || auth.kind === 'unavailable' || outcome?.kind === 'unavailable') {
    return (
      <div className="space-y-4">
        <Heading key="unavailable">{t('dash.title')}</Heading>
        <div role="alert">
          <ErrorText>{t(auth.kind === 'too_many_requests' ? 'dash.tooManyRequests' : 'dash.signin.unavailable')}</ErrorText>
        </div>
        {auth.kind === 'unavailable' && auth.notImplemented && <p>{t('dash.notImplemented')}</p>}
        <button type="button" className="btn-primary" onClick={onRetry}>{t('common.tryAgain')}</button>
      </div>
    )
  }
  if (auth.kind === 'no_access' || outcome?.kind === 'no_access') {
    return (
      <div className="space-y-4">
        <Heading key="no_access">{t('dash.title')}</Heading>
        <ErrorText>{t('dash.signin.no_access')}</ErrorText>
        <button type="button" className="btn-primary" disabled={busy} onClick={() => void go(true)}>{t('dash.useAnother')}</button>
      </div>
    )
  }
  return (
    <div className="space-y-4">
      <Heading key={auth.why}>{auth.why === 'chosen' ? t('dash.signedOut') : t('dash.title')}</Heading>
      {auth.why === 'ended' || auth.why === 'endedDeciding' ? (
        <div role="alert" className="notice">
          <Icon>ⓘ</Icon>
          <div>
            <p>{t('dash.session.ended')}</p>
            {auth.why === 'endedDeciding' && <p className="font-medium">{t('dash.decision.notSaved')}</p>}
          </div>
        </div>
      ) : (
        <p>{t('dash.intro')}</p>
      )}
      <Live>
        {outcome && outcome.kind !== 'too_many' && <ErrorText>{t(`dash.signin.${outcome.kind}`)}</ErrorText>}
      </Live>
      {wait > 0 && <div role="alert"><ErrorText>{t('dash.signin.too_many', { time: countdown(wait) })}</ErrorText></div>}
      <button type="button" className="btn-primary" disabled={busy || wait > 0} aria-busy={busy} onClick={() => void go(false)}>
        {busy ? t('dash.signingIn') : t('dash.signIn')}
      </button>
    </div>
  )
}
