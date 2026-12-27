import type { OperatorReply } from '@/shared/operator'

/** Talks to our own server only. `network` means no usable answer arrived. */
export async function operatorApi<T>(
  method: 'GET' | 'POST' | 'DELETE',
  path: string,
  options: { body?: unknown; csrf?: string; background?: boolean } = {},
): Promise<OperatorReply<T>> {
  try {
    const response = await fetch(`/api/operator/${path}`, {
      method,
      headers: {
        ...(options.body === undefined ? {} : { 'Content-Type': 'application/json' }),
        ...(options.csrf ? { 'TG-CSRF-Token': options.csrf } : {}),
        ...(options.background ? { 'TG-Background-Refresh': 'true' } : {}),
      },
      body: options.body === undefined ? undefined : JSON.stringify(options.body),
      cache: 'no-store',
      signal: AbortSignal.timeout(10_000),
    })
    const reply = (await response.json()) as OperatorReply<T>
    if (typeof reply?.ok === 'boolean') return reply
  } catch {}
  return { ok: false, problem: { code: 'network' } }
}
