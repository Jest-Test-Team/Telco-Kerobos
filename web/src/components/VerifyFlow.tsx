'use client'

import { useTranslations } from 'next-intl'
import { useCallback, useEffect, useRef, useState } from 'react'
import { api, newId, TIMEOUT_MS, type Result as ApiResult } from '@/lib/api'
import { pauseFor, since, type Moment, type Pause } from '@/lib/time'
import type { VerificationView } from '@/shared/types'
import { Checking } from './Checking'
import { CodeFallback } from './CodeFallback'
import { EnterCode } from './EnterCode'
import { EnterNumber, emptyForm, type FormError, type FormValues } from './EnterNumber'
import { NotShown, ResultScreen } from './ResultScreen'
import { Heading } from './ui'

export interface Snapshot {
  view: VerificationView
  /** The service's time in this answer, ms. Its time now is this plus `since(readAt)`. */
  serverTime: number
  /** When that answer was asked for. */
  readAt: Moment
  /** How long the answer then took. */
  tookMs: number
  /** The answer was taken in later than a request can run: this computer slept, and it may be out of date. */
  late: boolean
}

type Screen =
  | { kind: 'loading' }
  | { kind: 'load_failed'; offline: boolean }
  | { kind: 'form' }
  | { kind: 'checking'; offline: boolean }
  | { kind: 'view'; snapshot: Snapshot }
  | { kind: 'session_ended' }
  | { kind: 'not_found' }

const sleep = (ms: number, signal: AbortSignal) =>
  new Promise<void>((resolve) => {
    const timer = setTimeout(resolve, ms)
    signal.addEventListener('abort', () => { clearTimeout(timer); resolve() }, { once: true })
  })

const reconnected = (signal: AbortSignal) =>
  new Promise<void>((resolve) => {
    window.addEventListener('online', () => resolve(), { once: true, signal })
    signal.addEventListener('abort', () => resolve(), { once: true })
  })

export function VerifyFlow() {
  const t = useTranslations()
  const [screen, setScreen] = useState<Screen>({ kind: 'loading' })
  const [form, setForm] = useState<FormValues>(emptyForm)
  const [formError, setFormError] = useState<FormError | null>(null)
  const [pause, setPause] = useState<Pause | null>(null)
  const running = useRef<AbortController | null>(null)
  const lastAttempt = useRef<{ id: string; input: string } | null>(null)

  /** Shows what our server said. Returns false when the answer says nothing about the verification. */
  const receive = useCallback((reply: ApiResult): boolean => {
    if (reply.state === 'view') {
      const tookMs = performance.now() - reply.sentAt.steady
      const late = since(reply.sentAt) > TIMEOUT_MS
      setScreen({ kind: 'view', snapshot: { view: reply.view, serverTime: Date.parse(reply.view.server_time), readAt: reply.sentAt, tookMs, late } })
    } else if (reply.state === 'session_ended' || reply.state === 'not_found') setScreen({ kind: reply.state })
    else if (reply.state === 'none') setScreen({ kind: 'form' })
    else return false
    return true
  }, [])

  const startFailed = useCallback((reply: ApiResult) => {
    setScreen({ kind: 'form' })
    const problem = reply.state === 'problem' ? reply.problem : undefined
    if (problem?.code === 'invalid_number' || problem?.code === 'unsupported_number') setFormError(problem.code)
    else if (problem?.code === 'rate_limited' && problem.retry_after_seconds) {
      setPause(pauseFor(problem.limit_scope ?? 'ip', problem.retry_after_seconds))
    } else setFormError('start_failed')
  }, [])

  /** Repeats `send` while the start is still running elsewhere or the connection is gone. */
  const follow = useCallback(async (send: (signal: AbortSignal) => Promise<ApiResult>) => {
    running.current?.abort()
    const controller = new AbortController()
    running.current = controller
    const { signal } = controller
    setScreen({ kind: 'checking', offline: false })
    while (!signal.aborted) {
      const reply = await send(signal)
      if (signal.aborted) return
      if (reply.state === 'network' && !navigator.onLine) {
        setScreen({ kind: 'checking', offline: true })
        await reconnected(signal)
        if (!signal.aborted) setScreen({ kind: 'checking', offline: false })
      } else if (reply.state === 'problem' && reply.problem.code === 'idempotency_in_progress') {
        await sleep(Math.max(2000, (reply.problem.retry_after_seconds ?? 0) * 1000), signal)
      } else {
        if (!receive(reply)) startFailed(reply)
        return
      }
    }
  }, [receive, startFailed])

  const load = useCallback(async () => {
    setScreen({ kind: 'loading' })
    const reply = await api('GET')
    if (reply.state === 'starting') await follow((signal) => api('GET', '?resume=1', undefined, signal))
    else if (reply.state === 'problem' && reply.during === 'start') startFailed(reply)
    else if (!receive(reply)) setScreen({ kind: 'load_failed', offline: !navigator.onLine })
  }, [follow, receive, startFailed])

  useEffect(() => {
    void load()
    return () => running.current?.abort()
  }, [load])

  const submit = (locale: string) => {
    setFormError(null)
    setPause(null)
    if (!navigator.onLine) return setFormError('start_failed')
    const input = JSON.stringify(form)
    // Pressing Continue again with the same input is the same attempt.
    if (lastAttempt.current?.input !== input) lastAttempt.current = { id: newId(), input }
    const body = { attempt_id: lastAttempt.current.id, phone_number: form.phone, country: form.country, demo_scenario: form.scenario, locale }
    void follow((signal) => api('POST', '', body, signal))
  }

  /** Leaves this verification behind. There is nothing to cancel on the service. */
  const restart = async () => {
    running.current?.abort()
    lastAttempt.current = null
    setForm((old) => ({ ...old, phone: '' }))
    setFormError(null)
    setPause(null)
    setScreen({ kind: 'loading' })
    await api('DELETE')
    setScreen({ kind: 'form' })
  }

  switch (screen.kind) {
    case 'loading':
      return <p role="status">{t('common.loading')}</p>
    case 'load_failed':
      return (
        <div className="space-y-4">
          <Heading>{screen.offline ? t('load.offline') : t('load.failed')}</Heading>
          <button type="button" className="btn-primary" onClick={() => void load()}>{t('common.tryAgain')}</button>
        </div>
      )
    case 'form':
      return <EnterNumber values={form} onChange={setForm} error={formError} pause={pause} onPauseOver={() => setPause(null)} onSubmit={submit} />
    case 'checking':
      return <Checking offline={screen.offline} onDifferentNumber={restart} />
    case 'session_ended':
      return <NotShown kind="session_ended" onRestart={restart} />
    case 'not_found':
      return <NotShown kind="not_found" onRestart={restart} />
    case 'view': {
      const { view } = screen.snapshot
      const props = { snapshot: screen.snapshot, receive, restart }
      if (view.status === 'checking_network') return <Checking offline={false} onDifferentNumber={restart} />
      if (view.status === 'code_available') return <CodeFallback {...props} />
      if (view.status === 'code_sent') return <EnterCode {...props} />
      return <ResultScreen key={view.status} {...props} />
    }
  }
}

export interface StepProps {
  snapshot: Snapshot
  receive: (reply: ApiResult) => boolean
  restart: () => void
}
