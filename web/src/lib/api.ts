import type { ApiReply } from '@/shared/types'
import { moment, type Moment } from './time'

/**
 * `sentAt` is when the request left. A time in the answer is counted from then: the answer may be taken in long
 * after the service wrote it, after a sleep for one, and counting from the send can only show too little time.
 */
export type Result = (ApiReply | { state: 'network' }) & { sentAt: Moment }

/** A request still unanswered after this long is given up. */
export const TIMEOUT_MS = 10_000

/** Talks to our own server only. `network` means no usable answer arrived. */
export async function api(
  method: 'GET' | 'POST' | 'DELETE',
  path = '',
  body?: unknown,
  signal?: AbortSignal,
): Promise<Result> {
  const sentAt = moment()
  const timeout = AbortSignal.timeout(TIMEOUT_MS)
  try {
    const response = await fetch(`/api/verification${path}`, {
      method,
      headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: 'no-store',
      signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
    })
    const reply = (await response.json()) as ApiReply
    return typeof reply?.state === 'string' ? { ...reply, sentAt } : { state: 'network', sentAt }
  } catch {
    return { state: 'network', sentAt }
  }
}

/** An id for one press of a button, so a repeat of the same press is not counted twice. */
export const newId = () =>
  Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, '0')).join('')
