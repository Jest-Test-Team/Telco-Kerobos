/** One request to the verification API, and its answer. The stand-in implements the same shape. */
export interface UpstreamRequest {
  method: 'GET' | 'POST'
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

export function httpUpstream(options: {
  apiUrl: string
  apiKey: string
  timeoutMs: number
}): Upstream {
  return async ({ method, path, query, headers, body }) => {
    const url = new URL(options.apiUrl.replace(/\/$/, '') + path)
    for (const [name, value] of Object.entries(query ?? {})) url.searchParams.set(name, value)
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
  }
}
