import { useRef } from 'react'
import { newId } from '@/lib/api'
import type { OperatorReply } from '@/shared/operator'

/**
 * Answers that do not settle a request: nothing came back, or the service stores no answer (5xx and 429) or
 * has none yet (contract, "Idempotency"). Every other answer is definite.
 */
const UNSETTLED = [
  'network', 'internal_error', 'service_unavailable', 'not_implemented', 'rate_limited', 'idempotency_in_progress',
]

/**
 * The press id behind each request's idempotency key. A request keeps its id until it has a definite answer,
 * whatever is pressed in between, so the service can tell that it is the same one. After that it is
 * forgotten, so the same content is a new request and no stored refusal is replayed to it.
 *
 * In memory only: it goes when the case is left.
 */
export function usePressIds() {
  const ids = useRef(new Map<string, string>())
  return {
    idFor(request: object): string {
      const of = JSON.stringify(request)
      const id = ids.current.get(of) ?? newId()
      ids.current.set(of, id)
      return id
    },
    answered(request: object, reply: OperatorReply<unknown>): void {
      // `unsent`: our own server refused it, so the service was never asked.
      if (reply.ok || (!reply.problem.unsent && !UNSETTLED.includes(reply.problem.code))) {
        ids.current.delete(JSON.stringify(request))
      }
    },
  }
}
