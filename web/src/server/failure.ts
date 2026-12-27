import { ConfigError } from './config'
import { ContractError } from './sanitise'
import { UpstreamError } from './upstream'

/**
 * All that is logged about a failure, on the verification routes and the dashboard's. Only these words of
 * our own: the text of an error can quote an answer or a request, and those can hold a number, a code or
 * what a person typed.
 */
export const describeFailure = (error: unknown) =>
  error instanceof UpstreamError ? error.failure
    : error instanceof ContractError ? 'wrong shape'
      : error instanceof ConfigError ? 'bad configuration'
        : 'unexpected error'
