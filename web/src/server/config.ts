import 'server-only'
import { StandIn } from './standin/core'
import { seedAll } from './standin/seed'
import { httpUpstream, operatorUpstream, type Upstream } from './upstream'

export interface Config {
  upstream: Upstream
  /** The operator routes. It is never given the tenant API key. */
  operator: Upstream
  /** Set only with the stand-in: the one case in which the simulated sign-in service exists. */
  standIn: StandIn | undefined
  /** The address the dashboard is reached at, if the request's own cannot be used for the sign-in return. */
  publicOrigin: string | undefined
  audience: string
  /** Header a trusted reverse proxy sets to the person's address. Unset: nothing from the client is believed. */
  clientIpHeader: string | undefined
  secureCookies: boolean
}

export class ConfigError extends Error {}

const shared = globalThis as unknown as { telcoguardStandIn?: StandIn }

/**
 * Read on every request, so one build can run with any configuration.
 * There is no fallback: a missing or contradictory setting is an error, and a failing service is never
 * replaced by the stand-in.
 */
export function loadConfig(env: NodeJS.ProcessEnv = process.env): Config {
  const backend = env['TELCOGUARD_BACKEND']
  let upstream: Upstream
  let operator: Upstream
  let standIn: StandIn | undefined
  if (backend === 'standin') {
    if (env['TELCOGUARD_API_URL'] || env['TELCOGUARD_API_KEY']) {
      throw new ConfigError('TELCOGUARD_BACKEND=standin conflicts with a configured real service')
    }
    if (!shared.telcoguardStandIn) {
      shared.telcoguardStandIn = new StandIn()
      seedAll(shared.telcoguardStandIn)
    }
    standIn = shared.telcoguardStandIn
    upstream = operator = standIn.upstream
  } else if (backend === 'api') {
    const apiKey = env['TELCOGUARD_API_KEY']
    if (!apiKey) throw new ConfigError('TELCOGUARD_API_KEY is not set')
    const apiUrl = env['TELCOGUARD_API_URL'] || 'http://127.0.0.1:8080'
    upstream = httpUpstream({ apiKey, apiUrl, timeoutMs: 9_500 })
    operator = operatorUpstream({ apiUrl, timeoutMs: 8_000 })
  } else {
    throw new ConfigError('TELCOGUARD_BACKEND must be "api" or "standin"')
  }
  return {
    upstream,
    operator,
    standIn,
    publicOrigin: env['TELCOGUARD_PUBLIC_ORIGIN']?.replace(/\/$/, ''),
    audience: env['TELCOGUARD_AUDIENCE'] || 'routekit',
    clientIpHeader: env['TELCOGUARD_CLIENT_IP_HEADER']?.toLowerCase(),
    secureCookies: env['TELCOGUARD_SECURE_COOKIES'] !== 'false',
  }
}
