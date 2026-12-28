import { useRef } from 'react'
import { newId } from '@/lib/api'
import { settlesPress, type OperatorReply } from '@/shared/operator'

/**
 * The press id behind each request's idempotency key. A request keeps its id until an answer settles it
 * (`settlesPress`), whatever is pressed in between, so the service can tell that it is the same one. After
 * that it is forgotten, and the same content is a new request.
 *
 * In memory only: it goes when the case is left, the page is loaded again or another operator takes over.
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
      if (settlesPress(reply)) ids.current.delete(JSON.stringify(request))
    },
  }
}
