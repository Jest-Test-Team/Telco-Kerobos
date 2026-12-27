import type { ApiReply } from '@/shared/types'

export type Result = ApiReply | { state: 'network' }

/** Talks to our own server only. `network` means no usable answer arrived. */
export async function api(
  method: 'GET' | 'POST' | 'DELETE',
  path = '',
  body?: unknown,
  signal?: AbortSignal,
): Promise<Result> {
  const timeout = AbortSignal.timeout(10_000)
  try {
    const response = await fetch(`/api/verification${path}`, {
      method,
      headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: 'no-store',
      signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
    })
    const reply = (await response.json()) as ApiReply
    return typeof reply?.state === 'string' ? reply : { state: 'network' }
  } catch {
    return { state: 'network' }
  }
}

/** An id for one press of a button, so a repeat of the same press is not counted twice. */
export const newId = () =>
  Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, '0')).join('')
