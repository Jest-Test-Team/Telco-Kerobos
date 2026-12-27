/** One request to the verification API, and its answer. The stand-in implements the same shape. */
export interface UpstreamRequest {
  method: 'GET' | 'POST' | 'DELETE'
  /** `/v1/...` path. */
  path: string
  query?: Record<string, string>
  headers?: Record<string, string>
  body?: unknown
}

export interface UpstreamResponse {
  status: number
  headers?: Record<string, string>
  body: unknown
}

export type Upstream = (request: UpstreamRequest) => Promise<UpstreamResponse>

/** Why no answer could be read. The cause is dropped: its text can quote the answer. */
export class UpstreamError extends Error {
  constructor(readonly failure: 'not JSON' | 'timed out' | 'unreachable') {
    super(failure)
  }
}

const upstreamError = (error: unknown) => {
  const name = (error as { name?: unknown }).name
  return new UpstreamError(name === 'SyntaxError' ? 'not JSON' : name === 'TimeoutError' ? 'timed out' : 'unreachable')
}

export function httpUpstream(options: {
  apiUrl: string
  apiKey: string
  timeoutMs: number
}): Upstream {
  return async ({ method, path, query, headers, body }) => {
    const url = new URL(options.apiUrl.replace(/\/$/, '') + path)
    for (const [name, value] of Object.entries(query ?? {})) url.searchParams.set(name, value)
    try {
      const response = await fetch(url, {
        method,
        headers: {
          ...headers,
          Authorization: `Bearer ${options.apiKey}`,
          ...(body === undefined ? {} : { 'Content-Type': 'application/json' }),
        },
        body: body === undefined ? undefined : JSON.stringify(body),
        cache: 'no-store',
        redirect: 'error',
        signal: AbortSignal.timeout(options.timeoutMs),
      })
      const retryAfter = response.headers.get('retry-after')
      return {
        status: response.status,
        headers: (retryAfter ? { 'retry-after': retryAfter } : {}) as Record<string, string>,
        body: await response.json(),
      }
    } catch (error) {
      throw upstreamError(error)
    }
  }
}

/**
 * The operator routes of the real service. No API key is added: the only credential is the operator's
 * own session token, which the caller puts in `Authorization`.
 */
export function operatorUpstream(options: { apiUrl: string; timeoutMs: number }): Upstream {
  return async ({ method, path, query, headers, body }) => {
    const url = new URL(options.apiUrl.replace(/\/$/, '') + path)
    for (const [name, value] of Object.entries(query ?? {})) url.searchParams.set(name, value)
    const response = await fetch(url, {
      method,
      headers: { ...headers, ...(body === undefined ? {} : { 'Content-Type': 'application/json' }) },
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: 'no-store',
      redirect: 'error',
      signal: AbortSignal.timeout(options.timeoutMs),
    }).catch((error: unknown) => { throw upstreamError(error) })
    const retryAfter = response.headers.get('retry-after')
    return {
      status: response.status,
      headers: (retryAfter ? { 'retry-after': retryAfter } : {}) as Record<string, string>,
      // A 204 has no body, and a route that is not built may answer with something that is not JSON.
      body: await response.json().catch(() => null),
    }
  }
}
