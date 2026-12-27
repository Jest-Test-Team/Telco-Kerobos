import 'server-only'
import { StandIn } from './standin/core'
import { httpUpstream, type Upstream } from './upstream'

export interface Config {
  upstream: Upstream
  audience: string
  /** Header a trusted reverse proxy sets to the person's address. Unset: nothing from the client is believed. */
  clientIpHeader: string | undefined
  secureCookies: boolean
}

const shared = globalThis as unknown as { telcoguardStandIn?: StandIn }

/**
 * Read on every request, so one build can run with any configuration.
 * There is no fallback: a missing or contradictory setting is an error, and a failing service is never
 * replaced by the stand-in.
 */
export function loadConfig(env: NodeJS.ProcessEnv = process.env): Config {
  const backend = env['TELCOGUARD_BACKEND']
  let upstream: Upstream
  if (backend === 'standin') {
    if (env['TELCOGUARD_API_URL'] || env['TELCOGUARD_API_KEY']) {
      throw new Error('TELCOGUARD_BACKEND=standin conflicts with a configured real service')
    }
    upstream = (shared.telcoguardStandIn ??= new StandIn()).upstream
  } else if (backend === 'api') {
    const apiKey = env['TELCOGUARD_API_KEY']
    if (!apiKey) throw new Error('TELCOGUARD_API_KEY is not set')
    upstream = httpUpstream({
      apiKey,
      apiUrl: env['TELCOGUARD_API_URL'] || 'http://127.0.0.1:8080',
      timeoutMs: 9_500,
    })
  } else {
    throw new Error('TELCOGUARD_BACKEND must be "api" or "standin"')
  }
  return {
    upstream,
    audience: env['TELCOGUARD_AUDIENCE'] || 'routekit',
    clientIpHeader: env['TELCOGUARD_CLIENT_IP_HEADER']?.toLowerCase(),
    secureCookies: env['TELCOGUARD_SECURE_COOKIES'] !== 'false',
  }
}
